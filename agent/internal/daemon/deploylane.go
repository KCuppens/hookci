package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/KCuppens/hookci/agent/internal/config"
	"github.com/KCuppens/hookci/agent/internal/deploy"
	"github.com/KCuppens/hookci/agent/internal/deploy/compose"
	"github.com/KCuppens/hookci/agent/internal/deploy/health"
	"github.com/KCuppens/hookci/agent/internal/deploy/strategies"
	"github.com/KCuppens/hookci/agent/internal/deploy/trigger"
	"github.com/KCuppens/hookci/agent/internal/doctor"
	"github.com/KCuppens/hookci/agent/internal/executor"
	"github.com/KCuppens/hookci/agent/internal/execx"
	"github.com/KCuppens/hookci/agent/internal/hubclient"
	"github.com/KCuppens/hookci/agent/internal/isolation"
	"github.com/KCuppens/hookci/agent/internal/protocol"
	"github.com/KCuppens/hookci/agent/internal/proxy"
	"github.com/KCuppens/hookci/agent/internal/proxy/caddy"
	"github.com/KCuppens/hookci/agent/internal/redact"
	"github.com/KCuppens/hookci/agent/internal/source"
	"github.com/KCuppens/hookci/agent/internal/store"
)

// newDeployScheduler builds the deploy lane: the engine that runs one
// deploy and the scheduler that orders deploys per env. Each run is checked
// out into deployWorkDir and runs in deploy units as deploy.DeployUser, with
// its output masked by deployRedactor. A run starts only while the docker
// root dir and the state dir have gc.min_free_bytes of agentCfg free, and
// writes route files only below deploy.route_dirs of agentCfg.
func (d *Daemon) newDeployScheduler(credential string, agentCfg config.AgentConfig, events deploy.EventSink) *deploy.Scheduler {
	load := func(ctx context.Context, run store.DeployRun) (config.Deployment, error) {
		cfg, err := d.deployConfig(ctx, run)
		if err != nil {
			return config.Deployment{}, err
		}
		dep, ok := cfg.Deployments[run.Env]
		if !ok {
			return config.Deployment{}, fmt.Errorf("daemon: .hookci.yml at %s has no deployments.%s", run.SHA, run.Env)
		}
		return dep, nil
	}
	o := d.o
	runner := o.DeployRunner
	if runner == nil {
		runner = execx.OS{}
	}
	routeDirs := deploy.RouteDirs(agentCfg)
	eng := &deploy.Engine{
		Store: d.st,
		Strategies: strategies.New(strategies.Deps{
			Store: d.st,
			Proxy: func(route config.DeploymentRoute) (proxy.ProxyAdapter, error) {
				return routeProxy(runner, route, routeDirs)
			},
			Health:   &health.Checker{Client: o.HealthClient, Clock: o.Clock},
			Clock:    o.Clock,
			StateDir: o.StateDir,
			WorkDir:  d.deployWorkDir,
			Access:   &compose.UnitAccess{Cred: d.deployCred},
			Changes:  func(run store.DeployRun) deploy.ChangeLister { return d.deployRefs(run) },
		}),
		Events:         events,
		Clock:          o.Clock,
		LoadDeployment: load,
		NewExecutor: func(ctx context.Context, run store.DeployRun, cfg config.Deployment) (deploy.Executor, error) {
			trusted, err := d.st.DeployRunAccepted(ctx, run.RunID)
			if err != nil {
				return nil, fmt.Errorf("daemon: %w", err)
			}
			var red *redact.Redactor
			if trusted {
				repoCfg, err := d.deployConfig(ctx, run)
				if err != nil {
					return nil, err
				}
				red = deployRedactor(credential, repoCfg)
			}
			return deploy.NewExecutorForRun(run, trusted, cfg, deploy.ExecutorDeps{Runner: runner, Redactor: red})
		},
		Checkout:  d.checkoutDeploy,
		Preflight: []deploy.PreflightFunc{deploy.DiskPreflight(runner, o.StateDir, deploy.MinFreeBytes(agentCfg), doctor.HostDiskFree)},
		LogPath:   d.deployLogPath,
		Logs:      d.logs,
		Logger:    d.log,
	}
	return &deploy.Scheduler{Store: d.st, Engine: eng, Events: events, Clock: o.Clock.Now, Logger: o.Logger, LoadDeployment: load}
}

// routeProxy returns the adapter of a deployments.<env>.route block, writing
// route files only below routeDirs, the agent's deploy.route_dirs.
func routeProxy(runner execx.Runner, route config.DeploymentRoute, routeDirs []string) (proxy.ProxyAdapter, error) {
	if route.Kind != config.DeploymentRouteKindCaddy {
		return nil, fmt.Errorf("daemon: route kind %q is not supported; use caddy", route.Kind)
	}
	a, err := caddy.New(runner, route.Reload, routeDirs)
	if err != nil {
		return nil, fmt.Errorf("daemon: %w", err)
	}
	return a, nil
}

// deployWorkDir is the checkout of a deploy run, <StateDir>/deploy-work/<run_id>.
func (d *Daemon) deployWorkDir(run store.DeployRun) string {
	return filepath.Join(d.o.StateDir, "deploy-work", run.RunID)
}

// deployLogPath is a run's full log file, a sibling of its deployWorkDir
// checkout (named like checkoutDeploy's <dir>.partial) so it is never part
// of a build step's context. gc treats entries under deploy-work that are
// not a run's checkout as orphans and ages them out by mtime, same as this
// file once its run ends and the agent has uploaded it.
func (d *Daemon) deployLogPath(run store.DeployRun) string {
	return filepath.Join(d.o.StateDir, "deploy-work", run.RunID+".log")
}

// deployCred is the account deploy units run as.
func (d *Daemon) deployCred() (*syscall.Credential, error) {
	return isolation.LookupCredential(cmp.Or(d.o.DeployUser, deploy.DeployUser))
}

// checkoutDeploy fetches run's repo at its sha into deployWorkDir, owned by
// the deploy user, with a token the hub issues for the run. A finished
// checkout from an earlier pass is reused. The fetch goes to
// <dir>.partial first, so a pass cut short leaves no half tree at dir.
func (d *Daemon) checkoutDeploy(ctx context.Context, run store.DeployRun) error {
	dir := d.deployWorkDir(run)
	if _, err := os.Stat(dir); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("daemon: deploy checkout: %w", err)
	}
	cred, err := d.deployCred()
	if err != nil {
		return fmt.Errorf("daemon: deploy checkout: %w", err)
	}
	root := filepath.Dir(dir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("daemon: deploy checkout: %w", err)
	}
	if err := executor.OpenTo(d.o.StateDir, cred, root); err != nil {
		return fmt.Errorf("daemon: deploy checkout: hand %s to the deploy user: %w", root, err)
	}
	partial := dir + ".partial"
	if err := os.RemoveAll(partial); err != nil {
		return fmt.Errorf("daemon: deploy checkout: %w", err)
	}
	co, err := d.src.Checkout(ctx, source.Request{Repo: run.Repo, SHA: run.SHA, Ref: run.Ref, RunID: run.RunID, RunAs: cred}, partial)
	if err != nil {
		_ = os.RemoveAll(partial)
		return fmt.Errorf("daemon: deploy checkout: %w", err)
	}
	co.Release()
	if err := os.Rename(partial, dir); err != nil {
		return fmt.Errorf("daemon: deploy checkout: %w", err)
	}
	return nil
}

// deployRedactor masks the agent credential, the built-in secret patterns
// and the repo's redact: patterns in a deploy run's output.
func deployRedactor(credential string, repoCfg *config.Config) *redact.Redactor {
	var patterns []*regexp.Regexp
	if rc := repoCfg.Checks(); rc != nil {
		patterns = rc.Redact
	}
	red, _ := redact.New([]string{credential}, patterns)
	return red
}

// githubRefs returns the GitHub client of a deploy run, authenticated with
// a token the hub issues for the run.
func githubRefs(githubURL string, hc *http.Client, tokens func(ctx context.Context, runID string) (string, error)) func(store.DeployRun) *trigger.GitHubRefChecker {
	return func(run store.DeployRun) *trigger.GitHubRefChecker {
		return &trigger.GitHubRefChecker{BaseURL: githubURL, HTTP: hc, Token: func(ctx context.Context, _ string) (string, error) {
			return tokens(ctx, run.RunID)
		}}
	}
}

// githubConfig returns a loader of the .hookci.yml at a run's sha, fetched
// with the run's GitHub client from refs.
func githubConfig(refs func(store.DeployRun) *trigger.GitHubRefChecker) func(context.Context, store.DeployRun) (*config.Config, error) {
	return func(ctx context.Context, run store.DeployRun) (*config.Config, error) {
		cfg, err := refs(run).LoadConfig(ctx, run.Repo, run.SHA)
		if err != nil {
			return nil, fmt.Errorf("daemon: %w", err)
		}
		return cfg, nil
	}
}

// hubDeployEvents sends deploy frames through the hub client's outbox. A
// frame that cannot be stored is logged; the deploy goes on.
type hubDeployEvents struct {
	client *hubclient.Client
	log    *slog.Logger
}

func (h hubDeployEvents) DeployPlanned(p protocol.JobPlanned) {
	if _, err := h.client.Send(context.Background(), p); err != nil {
		h.log.Error("send deploy plan failed", "run", p.RunId, "err", err)
	}
}

func (h hubDeployEvents) DeployEvent(ev protocol.Event) {
	if _, err := h.client.Send(context.Background(), ev); err != nil {
		h.log.Error("send deploy event failed", "run", ev.RunId, "err", err)
	}
}
