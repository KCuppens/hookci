// Package executor runs one run's setup, jobs and teardown for the
// scheduler: checkout, config, redaction, network namespace and egress
// proxy, caches, postgres, setup steps, job processes with their limits, and
// a teardown that always runs every step.
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KCuppens/hookci/agent/internal/cache"
	"github.com/KCuppens/hookci/agent/internal/capacity"
	"github.com/KCuppens/hookci/agent/internal/config"
	"github.com/KCuppens/hookci/agent/internal/egress"
	"github.com/KCuppens/hookci/agent/internal/isolation"
	"github.com/KCuppens/hookci/agent/internal/logpipe"
	"github.com/KCuppens/hookci/agent/internal/netns"
	"github.com/KCuppens/hookci/agent/internal/redact"
	"github.com/KCuppens/hookci/agent/internal/scheduler"
	"github.com/KCuppens/hookci/agent/internal/services"
	"github.com/KCuppens/hookci/agent/internal/source"
	"github.com/KCuppens/hookci/agent/internal/store"
)

var (
	// ErrNoRun is returned by RunJob and FinishRun for a run RunSetup never saw.
	ErrNoRun = errors.New("executor: unknown run")
	// ErrSetupFailed is wrapped by every RunSetup error. The error's message
	// is the redacted cause alone; the scheduler adds "setup failed: ".
	ErrSetupFailed = errors.New("executor: setup failed")
)

// builtinRedactor masks the builtin patterns until a run's config names its
// secrets.
var builtinRedactor, _ = redact.New(nil, nil)

// redactedError keeps its causes for errors.Is and As but reports msg, the
// causes' text after redaction, since its Error() ends up in a stored reason
// or the agent log.
type redactedError struct {
	msg    string
	causes []error
}

func (e *redactedError) Error() string   { return e.msg }
func (e *redactedError) Unwrap() []error { return e.causes }

// setupJob is the setup phase's job name and log name: logs/setup.log.
const setupJob = store.SetupJob

// defaultBackstopGrace is added to a job's timeout for the context deadline
// that catches a backend whose own timeout did not fire.
const defaultBackstopGrace = 30 * time.Second

// NetnsManager creates and removes a run's network namespace.
// *netns.Manager implements it.
type NetnsManager interface {
	Available() (bool, string)
	Setup(ctx context.Context, runID string, mode netns.Mode, hostProxyPort int, pidFile string) (*netns.Network, error)
	Teardown(ctx context.Context, n *netns.Network) error
}

// Proxy is a running egress proxy. *egress.Proxy implements it.
type Proxy interface {
	Port() int
	Close() error
}

// Postgres is a running postgres sidecar. *services.Postgres implements it.
type Postgres interface {
	Env() []string
	Stop(ctx context.Context) error
}

// Cache restores and saves setup step caches. *cache.Cache implements it.
type Cache interface {
	Restore(ctx context.Context, k cache.Key, workdir string) (hit bool, cleanup func() error, err error)
	Save(ctx context.Context, k cache.Key, p cache.Policy, workdir string) error
}

// Hooks are the executor's side effects outside isolation and source.
type Hooks struct {
	Netns         NetnsManager                                                      // nil: &netns.Manager{}
	StartProxy    func(context.Context, egress.Options) (Proxy, error)              // nil: egress.Start
	StartPostgres func(context.Context, services.PostgresOptions) (Postgres, error) // nil: services.StartPostgres
	Cache         Cache                                                             // nil: setup step caches are not restored or saved
}

// Options configures New.
type Options struct {
	StateDir  string
	Store     *store.Store
	Isolation isolation.Isolation
	// JobUser is who jobs run as: isolation.JobCredential under systemd,
	// which then owns the checkout, HOME and TMPDIR. Zero: the agent's user.
	JobUser JobUser
	Source  source.Source   // checkout of local runs, and of every run when Mirrors is nil
	Mirrors *source.Mirrors // shared clones of mirrored repos; nil: Source checks out everything
	// Config loads the run's checks from its checked-out tree.
	Config func(run store.Run, workdir string) (*config.ResolvedChecks, error)
	// CacheFallback is the branches, in order, whose caches a run restores
	// when its own branch has none; pull requests restore from these only.
	// The daemon builds one Executor per run with that run's pull request
	// base and the repo's default branch.
	CacheFallback []string
	// ChangedFiles is the run's changed files, nil when they are unknown
	// this run. The daemon fetches them once (applyPaths) and passes the
	// same list here; setup writes them to a file outside the checkout and
	// RunJob points HOOKCI_CHANGED_FILES at it.
	ChangedFiles []string
	// Policy is what the runs of this Executor may do; the daemon builds
	// one Executor per run with the policy of that run's trust.
	Policy        RunPolicy
	Hooks         Hooks
	Clock         func() time.Time // default time.Now; given to services
	Logger        *slog.Logger     // default slog.Default()
	Mirror        io.Writer        // optional copy of every redacted log line, e.g. verbose CLI
	BackstopGrace time.Duration    // default 30s
}

// Executor implements scheduler.JobRunner. One Executor serves every run of
// an agent; per-run state lives between RunSetup and FinishRun.
type Executor struct {
	o Options

	mu   sync.Mutex
	runs map[string]*runState
}

var _ scheduler.JobRunner = (*Executor)(nil)

// runState is one run's setup results. RunSetup fills it before any RunJob,
// and FinishRun runs after the last RunJob, so jobs only read it.
type runState struct {
	run      store.Run // SHA is the checked-out commit
	dir      RunDir
	trusted  bool
	cfg      *config.ResolvedChecks
	redactor *redact.Redactor
	setupLog *logpipe.Pipe // executor lines: egress decisions, cache and teardown notes
	log      *slog.Logger

	// changedFiles is the run's changed files, nil when unknown.
	// changedFilesPath is where setup wrote them, "" until it does.
	changedFiles     []string
	changedFilesPath string

	release    func() // mirror shared-clone release
	proxy      Proxy
	network    *netns.Network
	proxyEnv   []string
	pg         Postgres
	serviceEnv []string
	cacheKeys  []cache.Key
	cleanups   []func() error
	cacheMu    sync.Mutex // guards cacheKeys and cleanups: deferred setup jobs restore while jobs run

	stageN     int // setup stages started so far
	stageTotal int // stages in all once the config is read; 0 before

	setupPlanned bool     // the run has a setup job, so stage events are its step events
	setupTail    []string // last lines of the failing setup step's output
}

// New checks o and fills its defaults.
func New(o Options) (*Executor, error) {
	switch {
	case o.StateDir == "":
		return nil, errors.New("executor: StateDir is required")
	case o.Store == nil:
		return nil, errors.New("executor: Store is required")
	case o.Isolation == nil:
		return nil, errors.New("executor: Isolation is required")
	case o.Source == nil:
		return nil, errors.New("executor: Source is required")
	case o.Config == nil:
		return nil, errors.New("executor: Config is required")
	}
	if o.Hooks.Netns == nil {
		o.Hooks.Netns = &netns.Manager{}
	}
	if o.Hooks.StartProxy == nil {
		o.Hooks.StartProxy = startEgressProxy
	}
	if o.Hooks.StartPostgres == nil {
		o.Hooks.StartPostgres = startPostgres
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.BackstopGrace <= 0 {
		o.BackstopGrace = defaultBackstopGrace
	}
	return &Executor{o: o, runs: map[string]*runState{}}, nil
}

func startEgressProxy(ctx context.Context, o egress.Options) (Proxy, error) {
	p, err := egress.Start(ctx, o)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func startPostgres(ctx context.Context, o services.PostgresOptions) (Postgres, error) {
	p, err := services.StartPostgres(ctx, o)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (e *Executor) state(runID string) (*runState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, ok := e.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoRun, runID)
	}
	return rs, nil
}

// RunSetup checks the run out, loads its config, builds the redactor,
// network and egress proxy, restores caches, starts postgres and runs the
// setup steps. Every error wraps ErrSetupFailed, is redacted and is written
// to logs/setup.log; whatever was started is released by FinishRun. The
// outcome of a failed setup carries the tail of that log for the setup job.
func (e *Executor) RunSetup(ctx context.Context, run store.Run) (scheduler.JobOutcome, error) {
	rs := &runState{
		run:          run,
		trusted:      strings.HasPrefix(run.TrustDomain, "trusted:"),
		log:          e.o.Logger.With("run", run.ID),
		changedFiles: e.o.ChangedFiles,
	}
	e.mu.Lock()
	if _, dup := e.runs[run.ID]; dup {
		e.mu.Unlock()
		err := fmt.Errorf("run %s is already set up", run.ID)
		return scheduler.JobOutcome{}, &redactedError{msg: err.Error(), causes: []error{ErrSetupFailed, err}}
	}
	e.runs[run.ID] = rs
	e.mu.Unlock()

	rs.setupPlanned = e.hasSetupJob(ctx, run.ID)
	if err := e.setup(ctx, rs); err != nil {
		rs.logf("setup failed: %v", err)
		return scheduler.JobOutcome{Tail: rs.failureTail()}, &redactedError{msg: rs.redact(err.Error()), causes: []error{ErrSetupFailed, err}}
	}
	return scheduler.JobOutcome{}, nil
}

// hasSetupJob reports whether run was planned with a setup job. A store that
// cannot say counts as no.
func (e *Executor) hasSetupJob(ctx context.Context, runID string) bool {
	jobs, err := e.o.Store.Jobs(ctx, runID)
	if err != nil {
		e.o.Logger.Warn("executor: list jobs", "run", runID, "err", err)
		return false
	}
	return slices.ContainsFunc(jobs, func(j store.Job) bool { return j.Name == setupJob })
}

// failureTail is the output the hub shows for a failed setup: the failing
// setup step's, else the executor's own lines of logs/setup.log.
func (rs *runState) failureTail() []string {
	switch {
	case len(rs.setupTail) > 0:
		return rs.setupTail
	case rs.setupLog != nil:
		return rs.setupLog.Tail()
	}
	return nil
}

func (e *Executor) setup(ctx context.Context, rs *runState) error {
	dir, err := NewRunDir(e.o.StateDir, rs.run.ID, e.o.JobUser)
	if err != nil {
		return err
	}
	rs.dir = dir
	if rs.changedFiles != nil {
		path, err := writeChangedFiles(dir, rs.changedFiles)
		if err != nil {
			return fmt.Errorf("changed files: %w", err)
		}
		rs.changedFilesPath = path
	}
	// Until the config names the secrets, only the builtin patterns apply.
	if err := rs.openSetupLog(nil, e.o.Mirror, e.o.Clock); err != nil {
		return err
	}
	if rs.run.Kind == kindDeploy && !e.o.Policy.allowsDeploy() {
		return ErrDeployNotAllowed
	}

	if err := e.stage(ctx, rs, "Checking out", func() error { return e.checkout(ctx, rs) }); err != nil {
		return fmt.Errorf("checkout: %w", err)
	}

	var cfg *config.ResolvedChecks
	if err := e.stage(ctx, rs, "Reading config", func() (err error) {
		cfg, err = e.o.Config(rs.run, dir.Src())
		return err
	}); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if cfg == nil {
		return errors.New("config: no checks configured")
	}
	rs.cfg = cfg

	var literals []string
	for _, path := range cfg.EnvFiles {
		values, warnings, err := redact.LoadEnvFileValues(path)
		for _, w := range warnings {
			rs.logf("env_file %s: %s", path, w)
		}
		if err != nil {
			rs.logf("env_file %s: values not masked: %v", path, err)
			continue
		}
		literals = append(literals, values...)
	}
	r, warnings := redact.New(literals, cfg.Redact)
	rs.redactor = r
	if err := rs.openSetupLog(r, e.o.Mirror, e.o.Clock); err != nil {
		return err
	}
	for _, w := range warnings {
		rs.logf("redact: %s", w)
	}

	// Checkout and config come first, before the total is known; the rest are counted.
	rs.stageTotal = rs.stageN + 2 + len(config.PlainSetupSteps(cfg.Setup))
	if err := e.stage(ctx, rs, "Starting network", func() error { return e.startNetwork(ctx, rs) }); err != nil {
		return err
	}
	// Restoring caches copies files and starting postgres boots a container; neither needs the other and both finish before the setup steps, so they overlap.
	err = e.stage(ctx, rs, "Restoring caches and starting services", func() error {
		restored := make(chan struct{})
		go func() {
			defer close(restored)
			e.restoreCaches(ctx, rs)
		}()
		err := e.startServices(ctx, rs)
		<-restored
		return err
	})
	if err != nil {
		return err
	}
	return e.runSetupSteps(ctx, rs)
}

// changedFilesName is the file HOOKCI_CHANGED_FILES points at.
const changedFilesName = "changed-files"

// writeChangedFiles writes files, one per line, to a file in dir.Tmp() (so
// it is outside the checkout and readable by the job) and returns its path.
func writeChangedFiles(dir RunDir, files []string) (string, error) {
	path := filepath.Join(dir.Tmp(), changedFilesName)
	content := strings.Join(files, "\n")
	if len(files) > 0 {
		content += "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// stage tells the hub which setup stage the run is in, runs it, and logs how
// long it took so slow setups show where the time goes. Reporting is best
// effort: a failed write is logged and the stage still runs.
func (e *Executor) stage(ctx context.Context, rs *runState, name string, run func() error) error {
	idx := rs.stageN
	rs.stageN++
	if err := e.appendSetupStage(ctx, rs, name, idx, rs.stageTotal); err != nil {
		rs.logf("report stage %q: %v", name, err)
	}
	start := e.o.Clock()
	err := run()
	rs.logf("stage %q took %s", name, e.o.Clock().Sub(start).Round(time.Millisecond))
	return err
}

// checkout materialises the run into Src() as the job user. Mirrored repos
// get a clone whose release FinishRun calls; local runs, and every run when
// Mirrors is nil, go through Source, whose Release FinishRun calls too.
func (e *Executor) checkout(ctx context.Context, rs *runState) error {
	run := rs.run
	if e.o.Mirrors != nil && run.Event != "local" {
		release, err := e.o.Mirrors.CloneShared(ctx, run.Repo, run.SHA, rs.dir.Src(), e.o.JobUser.Cred)
		if err != nil {
			return err
		}
		rs.release = release
		rs.logf("checkout %s %s", run.Repo, run.SHA)
		return nil
	}
	co, err := e.o.Source.Checkout(ctx, source.Request{Repo: run.Repo, SHA: run.SHA, Ref: run.Ref, RunAs: e.o.JobUser.Cred}, rs.dir.Src())
	if err != nil {
		return err
	}
	rs.release = co.Release
	if co.SHA != "" {
		rs.run.SHA = co.SHA
	}
	rs.logf("checkout %s %s", run.Repo, rs.run.SHA)
	return nil
}

// cacheDomain is the trust domain naming the run's cache dir. Local runs
// keep "trusted:local/<name>" as their trust domain but store caches under
// source.LocalStorageRepo, which no GitHub repo can name.
func cacheDomain(run store.Run) string {
	if run.Event != "local" {
		return run.TrustDomain
	}
	prefix, repo, _ := strings.Cut(run.TrustDomain, ":")
	return prefix + ":" + source.LocalStorageRepo(repo)
}

// startNetwork decides the network mode and starts the egress proxy and,
// in netns mode, the namespace. Deny mode has no proxy and no allow list:
// systemd's IPAddressDeny blocks only host-local, private and reserved
// ranges, so public egress stays open and no egress decision is logged.
//
// An untrusted trust domain or Policy.EgressProxyOnly makes the run proxy
// only. Decide then requires a private namespace whose sole way out is the
// proxy (no fallback to deny mode, which has no proxy), the allow list drops
// the repo's egress additions, and with EgressProxyOnly jobs also get
// ALL_PROXY next to the HTTP(S) proxy variables. Isolation none shares the
// host network, so there the executor can only set the variables and warn
// that direct egress stays open.
func (e *Executor) startNetwork(ctx context.Context, rs *runState) error {
	proxyOnly := !rs.trusted || e.o.Policy.EgressProxyOnly
	available, why := e.o.Hooks.Netns.Available()
	mode, warning, err := netns.Decide(e.o.Isolation.Name(), !proxyOnly, available)
	if err != nil {
		if why != "" {
			return fmt.Errorf("%w (%s)", err, why)
		}
		return err
	}
	if warning != "" {
		rs.logf("network: %s", warning)
	}
	if mode == netns.ModeDeny {
		return nil
	}

	allow, warnings, err := egress.NewAllowList(!proxyOnly, rs.cfg.Egress)
	if err != nil {
		return fmt.Errorf("egress: %w", err)
	}
	for _, w := range warnings {
		rs.logf("egress: %s", w)
	}
	// The proxy and pasta outlive setup; FinishRun stops them.
	long := context.WithoutCancel(ctx)
	proxy, err := e.o.Hooks.StartProxy(long, egress.Options{
		RunID: rs.run.ID,
		Allow: allow,
		OnDecision: func(d egress.Decision) {
			verdict := "deny"
			if d.Allowed {
				verdict = "allow"
			}
			rs.logf("egress %s %s %s", verdict, d.Host, d.Reason)
		},
	})
	if err != nil {
		return fmt.Errorf("egress proxy: %w", err)
	}
	rs.proxy = proxy
	if mode == netns.ModeHost {
		rs.proxyEnv = netns.ProxyEnv(proxy.Port())
		if e.o.Policy.EgressProxyOnly {
			rs.logf("network: isolation none shares the host network: direct egress is not blocked")
			rs.proxyEnv = append(rs.proxyEnv, netns.AllProxyEnv(proxy.Port())...)
		}
		return nil
	}

	network, err := e.o.Hooks.Netns.Setup(long, rs.run.ID, mode, proxy.Port(), filepath.Join(rs.dir.Root, "pasta.pid"))
	if err != nil {
		return fmt.Errorf("network namespace: %w", err)
	}
	rs.network = network
	rs.proxyEnv = network.Env()
	if e.o.Policy.EgressProxyOnly {
		rs.proxyEnv = append(rs.proxyEnv, netns.AllProxyEnv(netns.InNSProxyPort)...)
	}
	return nil
}

// cachePath maps a setup cache path onto the run dir, the cache workdir:
// "~" and "~/x" are under home/, anything else is under src/.
func cachePath(p string) (string, error) {
	home, rel, err := config.SplitCachePath(p)
	if err != nil {
		return "", err
	}
	base := "src"
	if home {
		base = "home"
	}
	return filepath.ToSlash(filepath.Join(base, rel)), nil
}

func cachePaths(ps []string) ([]string, error) {
	out := make([]string, len(ps))
	for i, p := range ps {
		c, err := cachePath(p)
		if err != nil {
			return nil, err
		}
		out[i] = c
	}
	return out, nil
}

// restoreCaches restores the cache of every plain setup step before setup
// runs. Deferred steps restore their own in their job.
func (e *Executor) restoreCaches(ctx context.Context, rs *runState) {
	for i, step := range rs.cfg.Setup {
		if len(step.For) == 0 {
			e.restoreStepCache(ctx, rs, i, step)
		}
	}
}

// restoreStepCache computes the step's cache key before it runs, so Save
// stores what this lockfile produced even if setup rewrites it, and restores
// the first entry found along cacheScopes. A run saves under its own
// branch unless a fallback branch's entry hit: that entry already holds what
// the lockfile produced. Cache errors are logged and never fail the run.
func (e *Executor) restoreStepCache(ctx context.Context, rs *runState, i int, step config.SetupStep) {
	if e.o.Hooks.Cache == nil || step.Cache == nil {
		return
	}
	platform := runtime.GOOS + "-" + runtime.GOARCH
	scopes, ownScope := cacheScopes(rs.run, e.o.CacheFallback)
	if len(scopes) == 0 {
		rs.logf("cache setup[%d]: no branch to restore from", i)
		return
	}
	keyFiles := make([]string, len(step.Cache.Key))
	for j, f := range step.Cache.Key {
		keyFiles[j] = filepath.ToSlash(filepath.Join("src", f))
	}
	paths, err := cachePaths(step.Cache.Paths)
	if err != nil {
		rs.logf("cache setup[%d]: %v", i, err)
		return
	}
	k, err := cache.ComputeKey(cacheDomain(rs.run), scopes[0], platform, rs.dir.Root, keyFiles, paths)
	if err != nil {
		rs.logf("cache setup[%d]: key: %v", i, err)
		return
	}
	save := ownScope
	for j, scope := range scopes {
		lookup := k
		if j > 0 {
			lookup = k.InScope(scope)
		}
		hit, cleanup, err := e.o.Hooks.Cache.Restore(ctx, lookup, rs.dir.Root)
		if cleanup != nil {
			rs.cacheMu.Lock()
			rs.cleanups = append(rs.cleanups, cleanup)
			rs.cacheMu.Unlock()
		}
		if err != nil {
			rs.logf("cache setup[%d]: restore %s from %q: %v", i, lookup.Hash, scope, err)
			break
		}
		if hit {
			rs.logf("cache setup[%d]: hit %s from %q", i, lookup.Hash, scope)
			save = save && j == 0
			break
		}
		rs.logf("cache setup[%d]: miss %s in %q", i, lookup.Hash, scope)
	}
	if save {
		rs.cacheMu.Lock()
		rs.cacheKeys = append(rs.cacheKeys, k)
		rs.cacheMu.Unlock()
	}
}

// cacheScopes lists the scopes whose caches run restores from, in order: its
// own scope, then fallback, skipping empty and repeated names. The own scope
// is the run's branch (Ref without refs/heads/), or "pull/<n>" for a pull
// request, so a pull request never writes the branch caches that pushes read.
// own reports whether the first scope is the run's own. A run saves only
// under its own scope.
func cacheScopes(run store.Run, fallback []string) (scopes []string, own bool) {
	switch {
	case run.Event != "pull_request":
		own = true
		scopes = append(scopes, strings.TrimPrefix(run.Ref, "refs/heads/"))
	case run.PR != nil:
		own = true
		scopes = append(scopes, fmt.Sprintf("pull/%d", *run.PR))
	}
	for _, s := range fallback {
		if s != "" && !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	return scopes, own
}

// startServices starts postgres when configured. Its socket dir is PG().
func (e *Executor) startServices(ctx context.Context, rs *runState) error {
	pgc := rs.cfg.Services.Postgres
	if pgc == nil {
		return nil
	}
	lim := EffectiveLimits(rs.run, rs.cfg.Limits, config.ResolvedJob{})
	pg, err := e.o.Hooks.StartPostgres(ctx, services.PostgresOptions{
		RunID:       rs.run.ID,
		RunDir:      rs.dir.Root,
		Image:       pgc.Image,
		Tmpfs:       pgc.Tmpfs,
		CPUs:        lim.CPUs,
		MemoryBytes: lim.MemoryBytes,
		Clock:       e.o.Clock,
	})
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	rs.pg = pg
	rs.serviceEnv = pg.Env()
	rs.logf("postgres started")
	return nil
}

// runSetupSteps runs the plain setup[] steps in order under the check-level
// limits. Steps with for run later, as jobs.
func (e *Executor) runSetupSteps(ctx context.Context, rs *runState) error {
	if len(config.PlainSetupSteps(rs.cfg.Setup)) == 0 {
		return nil
	}
	pipe, err := logpipe.New(logpipe.Options{
		RunDir:   rs.dir.Root,
		Job:      setupJob,
		Redactor: rs.redactor,
		Workdir:  rs.dir.Src(),
		Mirror:   e.o.Mirror,
		Now:      e.o.Clock,
	})
	if err != nil {
		return err
	}
	defer pipe.Close()
	lim := EffectiveLimits(rs.run, rs.cfg.Limits, config.ResolvedJob{})
	for i, step := range rs.cfg.Setup {
		if len(step.For) > 0 {
			continue
		}
		rs.logf("setup[%d]: %s", i, step.Run)
		err := e.stage(ctx, rs, stepStageName(rs, i, step.Run), func() error {
			if out := e.execute(ctx, rs, setupJob, step.Run, lim, nil, pipe); out.State != store.JobSuccess {
				return fmt.Errorf("setup[%d] %s", i, out.Reason)
			}
			return nil
		})
		if err != nil {
			rs.setupTail = pipe.Tail()
			return err
		}
	}
	return nil
}

// runDeferredSetup runs the setup step behind the job named name: it
// restores the step's cache, runs the command under the check-level limits
// and logs to logs/<name>.log. The unit name, the log and the events carry the
// job name, so the step is a job like any other.
func (e *Executor) runDeferredSetup(ctx context.Context, rs *runState, name string) (scheduler.JobOutcome, error) {
	var step config.SetupStep
	idx, n := -1, 0
	for i, s := range rs.cfg.Setup {
		if len(s.For) == 0 {
			continue
		}
		n++
		if config.DeferredName(n) == name {
			step, idx = s, i
			break
		}
	}
	if idx < 0 {
		return scheduler.JobOutcome{}, fmt.Errorf("executor: job %s is not in the config", name)
	}
	pipe, err := logpipe.New(logpipe.Options{
		RunDir:   rs.dir.Root,
		Job:      name,
		Redactor: rs.redactor,
		Workdir:  rs.dir.Src(),
		Mirror:   e.o.Mirror,
		Now:      e.o.Clock,
	})
	if err != nil {
		return scheduler.JobOutcome{}, err
	}
	e.restoreStepCache(ctx, rs, idx, step)
	out := e.execute(ctx, rs, name, step.Run, EffectiveLimits(rs.run, rs.cfg.Limits, config.ResolvedJob{}), capacity.GrantFrom(ctx), pipe)
	if err := pipe.Close(); err != nil {
		rs.log.Warn("executor: close job log", "job", name, "err", err)
	}
	out.Tail = pipe.Tail()
	return out, nil
}

// setCPUsRetry is how long lendCPUs waits before trying a failed change
// again: a unit systemd has not started yet cannot be resized.
const setCPUsRetry = time.Second

// lendCPUs applies each change of grant to the running unit until the
// returned func is called. applied is the quota the unit was started with.
// It does nothing for a backend that cannot resize or a job with no grant.
func (e *Executor) lendCPUs(ctx context.Context, rs *runState, job string, grant *capacity.Grant, applied float64) (stop func()) {
	resizer, ok := e.o.Isolation.(isolation.CPUResizer)
	if grant == nil || !ok {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var retry <-chan time.Time
		failing := false
		apply := func(cpus float64) {
			retry = nil
			if math.Abs(cpus-applied) < 1e-9 {
				return
			}
			if err := resizer.SetCPUs(ctx, rs.run.ID, job, cpus); err != nil {
				if !failing {
					rs.log.Warn("executor: lend CPUs", "job", job, "cpus", cpus, "err", err)
				}
				failing = true
				retry = time.After(setCPUsRetry)
				return
			}
			failing = false
			applied = cpus
		}
		for {
			select {
			case <-ctx.Done():
				return
			case cpus := <-grant.Changed():
				apply(cpus)
			case <-retry:
				apply(grant.CPUs())
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// RunJob runs one job of a set-up run and maps the result to its outcome.
func (e *Executor) RunJob(ctx context.Context, run store.Run, job store.Job) (scheduler.JobOutcome, error) {
	rs, err := e.state(run.ID)
	if err != nil {
		return scheduler.JobOutcome{}, err
	}
	if config.IsDeferredName(job.Name) {
		return e.runDeferredSetup(ctx, rs, job.Name)
	}
	i := slices.IndexFunc(rs.cfg.Jobs, func(j config.ResolvedJob) bool { return j.Name == job.Name })
	if i < 0 {
		return scheduler.JobOutcome{}, fmt.Errorf("executor: job %s is not in the config", job.Name)
	}
	cj := rs.cfg.Jobs[i]
	steps := logpipe.CountStepMarkers(cj.Run)

	pipe, err := logpipe.New(logpipe.Options{
		RunDir:   rs.dir.Root,
		Job:      job.Name,
		Redactor: rs.redactor,
		Annotate: cj.Annotate,
		Workdir:  rs.dir.Src(),
		OnStep: func(s logpipe.StepEvent) {
			if err := e.appendStep(context.WithoutCancel(ctx), run.ID, job.Name, s, steps); err != nil {
				rs.log.Warn("executor: step event", "job", job.Name, "step", s.Name, "err", err)
			}
		},
		Mirror: e.o.Mirror,
		Now:    e.o.Clock,
	})
	if err != nil {
		return scheduler.JobOutcome{}, err
	}
	out := e.execute(ctx, rs, job.Name, cj.Run, EffectiveLimits(rs.run, rs.cfg.Limits, cj), capacity.GrantFrom(ctx), pipe)
	if err := pipe.Close(); err != nil {
		rs.log.Warn("executor: close job log", "job", job.Name, "err", err)
	}
	out.Tail = pipe.Tail()
	items, truncated := pipe.Annotations()
	if truncated > 0 {
		rs.log.Info("executor: annotations truncated", "job", job.Name, "dropped", truncated)
	}
	if err := e.appendAnnotations(context.WithoutCancel(ctx), run.ID, job.Name, items, truncated); err != nil {
		rs.log.Warn("executor: annotations", "job", job.Name, "err", err)
	}
	return out, nil
}

// execute runs script under isolation with a backstop deadline of the
// timeout plus BackstopGrace, for a backend whose own timeout never fires.
func (e *Executor) execute(ctx context.Context, rs *runState, job, script string, lim isolation.Limits, grant *capacity.Grant, pipe *logpipe.Pipe) scheduler.JobOutcome {
	runCtx := ctx
	if lim.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, lim.Timeout+e.o.BackstopGrace)
		defer cancel()
	}
	if grant != nil {
		lim.CPUs = grant.CPUs()
	}
	defer e.lendCPUs(runCtx, rs, job, grant, lim.CPUs)()
	var nsPath string
	if rs.network != nil {
		nsPath = rs.network.NSPath
	}
	res, err := e.o.Isolation.Run(runCtx, isolation.Spec{
		RunID: rs.run.ID,
		Job:   job,
		Argv:  []string{"/bin/sh", "-ec", script},
		Dir:   rs.dir.Src(),
		Env: BuildJobEnv(EnvInput{
			Run:          rs.run,
			Job:          job,
			Dir:          rs.dir,
			ProxyEnv:     rs.proxyEnv,
			ServiceEnv:   rs.serviceEnv,
			InheritPATH:  e.o.Isolation.Name() == "none",
			CPUs:         lim.CPUs,
			ChangedFiles: rs.changedFilesPath,
		}),
		Limits:         lim,
		NetNSPath:      nsPath,
		ReadWritePaths: []string{rs.dir.Src(), rs.dir.Home(), rs.dir.Tmp(), rs.dir.PG()},
		Hide:           filepath.Dir(rs.dir.Root),
		User:           isolation.DefaultUser,
		Stdout:         pipe.Stdout(),
		Stderr:         pipe.Stderr(),
	})
	failed := func(reason string) scheduler.JobOutcome {
		return scheduler.JobOutcome{State: store.JobFailed, ExitCode: res.ExitCode, Reason: rs.redact(reason)}
	}
	switch {
	case ctx.Err() != nil || res.Cancelled:
		return scheduler.JobOutcome{State: store.JobCancelled, ExitCode: res.ExitCode, Reason: "cancelled"}
	case res.TimedOut || runCtx.Err() != nil:
		return failed("timeout")
	case err != nil:
		return failed(err.Error())
	case res.ExitCode != 0:
		return failed("exit " + strconv.Itoa(res.ExitCode))
	default:
		return scheduler.JobOutcome{State: store.JobSuccess, ExitCode: 0}
	}
}

// FinishRun tears the run down. Every step runs even when an earlier one
// failed; the errors are joined and each is written to logs/setup.log.
// Order: stop leftover units, save caches (run success and policy allows),
// undo cache restores, stop postgres, remove the namespace, close the
// proxy, release the mirror clone, remove tmp/ and pg/. logs/ is kept.
func (e *Executor) FinishRun(ctx context.Context, run store.Run, final store.RunState) error {
	rs, err := e.state(run.ID)
	if err != nil {
		return err
	}
	defer func() {
		e.mu.Lock()
		delete(e.runs, run.ID)
		e.mu.Unlock()
	}()

	var errs []error
	note := func(what string, err error) {
		if err != nil {
			err = fmt.Errorf("%s: %w", what, err)
			errs = append(errs, err)
			rs.logf("teardown: %v", err)
		}
	}

	iso := e.o.Isolation
	units, err := iso.ListUnits(ctx, isolation.UnitPrefix+isolation.SanitizeUnitPart(run.ID)+"-")
	note("list units", err)
	for _, u := range units {
		note("stop unit "+u.Name, iso.Stop(ctx, u.Name))
	}

	if final == store.RunSuccess && e.o.Hooks.Cache != nil && len(rs.cacheKeys) > 0 {
		policy := cache.Policy{Kind: run.Kind, Event: run.Event, Trusted: rs.trusted}
		if cache.MaySave(policy) {
			for _, k := range rs.cacheKeys {
				err := e.o.Hooks.Cache.Save(ctx, k, policy, rs.dir.Root)
				note("cache save "+k.Hash, err)
				if err == nil {
					rs.logf("cache saved %s", k.Hash)
				}
			}
		}
	}
	for _, cleanup := range slices.Backward(rs.cleanups) {
		note("cache cleanup", cleanup())
	}
	if rs.pg != nil {
		note("stop postgres", rs.pg.Stop(ctx))
	}
	if rs.network != nil {
		note("network namespace teardown", e.o.Hooks.Netns.Teardown(ctx, rs.network))
	}
	if rs.proxy != nil {
		note("close egress proxy", rs.proxy.Close())
	}
	if rs.release != nil {
		rs.release()
	}
	if rs.dir.Root != "" {
		note("remove tmp", os.RemoveAll(rs.dir.Tmp()))
		note("remove pg", os.RemoveAll(rs.dir.PG()))
	}
	if rs.setupLog != nil {
		if err := rs.setupLog.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close setup log: %w", err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return &redactedError{msg: rs.redact(fmt.Sprintf("executor: teardown %s: %v", run.ID, err)), causes: []error{err}}
	}
	return nil
}

// openSetupLog (re)opens logs/setup.log with r. The file is appended to,
// so lines written before the redactor existed stay. now stamps its lines.
func (rs *runState) openSetupLog(r *redact.Redactor, mirror io.Writer, now func() time.Time) error {
	if rs.setupLog != nil {
		if err := rs.setupLog.Close(); err != nil {
			return err
		}
		rs.setupLog = nil
	}
	p, err := logpipe.New(logpipe.Options{RunDir: rs.dir.Root, Job: setupJob, Redactor: r, Mirror: mirror, Now: now})
	if err != nil {
		return err
	}
	rs.setupLog = p
	return nil
}

// logf writes one executor line to logs/setup.log, or to the logger before
// the run dir exists. It is safe for concurrent use: the proxy calls it.
func (rs *runState) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if rs.setupLog == nil {
		rs.log.Info("executor: " + rs.redact(line))
		return
	}
	if _, err := io.WriteString(rs.setupLog.Stderr(), line+"\n"); err != nil {
		rs.log.Warn("executor: setup log", "line", rs.redact(line), "err", err)
	}
}

// redact masks secrets in s with the run's redactor, or with the builtin
// patterns before the config is loaded.
func (rs *runState) redact(s string) string {
	if rs.redactor == nil {
		return builtinRedactor.Line(s)
	}
	return rs.redactor.Line(s)
}
