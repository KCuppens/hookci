package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KCuppens/hookci/agent/internal/agentconf"
	"github.com/KCuppens/hookci/agent/internal/capacity"
	"github.com/KCuppens/hookci/agent/internal/config"
	"github.com/KCuppens/hookci/agent/internal/executor"
	"github.com/KCuppens/hookci/agent/internal/hubclient"
	"github.com/KCuppens/hookci/agent/internal/protocol"
	"github.com/KCuppens/hookci/agent/internal/scheduler"
	"github.com/KCuppens/hookci/agent/internal/source"
	"github.com/KCuppens/hookci/agent/internal/store"
)

// newHarnessPool is newHarness with triggers admitted by pool instead of
// unconditionally, so the lane cap it derives (Daemon.maxLanes) applies.
func newHarnessPool(t *testing.T, src *fakeSource, runner *fakeRunner, pool *capacity.Pool, def Budget) *harness {
	t.Helper()
	stateDir := t.TempDir()
	runner.stateDir = stateDir
	st, err := store.Open(filepath.Join(stateDir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	src.started = make(chan struct{})
	runner.running = make(chan string, 16)
	h := &harness{t: t, st: st, src: src, runner: runner}
	exec := func(_ source.Checkout, checks *config.ResolvedChecks, policy executor.RunPolicy, cacheFallback []string, _ []string) (scheduler.JobRunner, error) {
		var names []string
		for _, j := range checks.Jobs {
			names = append(names, j.Name)
		}
		h.mu.Lock()
		h.execs = append(h.execs, names)
		h.policies = append(h.policies, policy)
		h.fallbacks = append(h.fallbacks, cacheFallback)
		h.mu.Unlock()
		return runner, nil
	}
	conf := &agentconf.AgentConfig{HubURL: "https://hub.invalid", AgentID: "agt_1", Credential: "hci_agent_x"}
	dialer := &idleDialer{dialed: make(chan struct{})}
	noHub := func(context.Context) (hubclient.HubInfo, error) {
		return hubclient.HubInfo{}, errors.New("hub unreachable")
	}
	h.d = New(conf, st, exec, Options{StateDir: stateDir, Dialer: dialer, Source: src, Slots: 2, Pool: pool, BudgetDefault: def, DeployRunner: noDeployUnits(), HubInfo: noHub, Changes: noChanges})

	ctx, cancel := context.WithCancel(context.Background())
	h.ctx = ctx
	done := make(chan error, 1)
	go func() { done <- h.d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != context.Canceled {
			t.Errorf("Run = %v, want context.Canceled", err)
		}
	})
	<-dialer.dialed
	return h
}

// finish ends the still-running trigger id (its run blocked in RunJob) by
// superseding it, the way lanes_test.go does.
func finish(h *harness, id string) {
	h.t.Helper()
	tr := h.waitTrigger(id, store.TriggerRunning)
	runID := tr.RunID
	h.send(protocol.Interrupt{RunId: &runID, Reason: protocol.InterruptReasonSuperseded, Seq: new(100)})
	h.waitTrigger(id, store.TriggerDone)
}

// TestDaemonLaneCapFromBudget: the agent never runs more lanes at once than
// its CPU budget covers at config.DefaultJobCPUs per lane, even though
// every lane here is otherwise free to start (idle, same trust).
func TestDaemonLaneCapFromBudget(t *testing.T) {
	src := &fakeSource{Head: map[string]string{ConfigFile: unitOnly}, Base: map[string]string{ConfigFile: unitOnly}}
	pool := capacity.New(capacity.Options{CPUCount: 16})
	h := newHarnessPool(t, src, &fakeRunner{Block: true}, pool, Budget{CPUs: 2 * config.DefaultJobCPUs})

	send := func(id, branch, sha string) {
		tr := h.trigger(id, false)
		tr.Ref = "refs/heads/" + branch
		tr.Sha = strings.Repeat(sha, 40)
		h.send(tr)
	}
	send("b1", "b1", "a")
	send("b2", "b2", "b")
	send("b3", "b3", "c")

	for range 2 {
		select {
		case <-h.runner.running:
		case <-time.After(10 * time.Second):
			t.Fatal("the two lanes the budget covers did not both start")
		}
	}
	select {
	case job := <-h.runner.running:
		t.Fatalf("a third lane %q started past the budget-derived cap", job)
	case <-time.After(100 * time.Millisecond):
	}
	h.waitTrigger("b3", store.TriggerAccepted)
}

// TestDaemonPriorityMasterBeforePR: with the lane cap holding a slot back,
// a push to the default branch queued after a pull request still starts
// first once a slot frees up.
func TestDaemonPriorityMasterBeforePR(t *testing.T) {
	src := &fakeSource{Head: map[string]string{ConfigFile: unitOnly}, Base: map[string]string{ConfigFile: unitOnly}}
	pool := capacity.New(capacity.Options{CPUCount: 16})
	h := newHarnessPool(t, src, &fakeRunner{Block: true}, pool, Budget{CPUs: config.DefaultJobCPUs})

	busy := h.trigger("busy", false)
	busy.Ref = "refs/heads/busy"
	busy.Sha = strings.Repeat("a", 40)
	h.send(busy)
	<-h.runner.running

	pr := h.trigger("pr_7", true)
	pr.Sha = strings.Repeat("b", 40)
	h.send(pr)
	master := h.trigger("master_1", false)
	master.Sha = strings.Repeat("c", 40)
	h.send(master)
	h.waitTrigger("pr_7", store.TriggerAccepted)
	h.waitTrigger("master_1", store.TriggerAccepted)

	finish(h, "busy")
	select {
	case <-h.runner.running:
	case <-time.After(10 * time.Second):
		t.Fatal("next trigger did not start once the lane freed up")
	}
	h.waitTrigger("master_1", store.TriggerRunning)
	h.waitTrigger("pr_7", store.TriggerAccepted)
}

// TestDaemonPriorityStagingBetweenMasterAndPR: push to "staging" starts
// before a pull request but after a push to the default branch.
func TestDaemonPriorityStagingBetweenMasterAndPR(t *testing.T) {
	src := &fakeSource{Head: map[string]string{ConfigFile: unitOnly}, Base: map[string]string{ConfigFile: unitOnly}}
	pool := capacity.New(capacity.Options{CPUCount: 16})
	h := newHarnessPool(t, src, &fakeRunner{Block: true}, pool, Budget{CPUs: config.DefaultJobCPUs})

	busy := h.trigger("busy", false)
	busy.Ref = "refs/heads/busy"
	busy.Sha = strings.Repeat("a", 40)
	h.send(busy)
	<-h.runner.running

	pr := h.trigger("pr_7", true)
	pr.Sha = strings.Repeat("b", 40)
	h.send(pr)
	staging := h.trigger("staging_1", false)
	staging.Ref = "refs/heads/staging"
	staging.Sha = strings.Repeat("c", 40)
	h.send(staging)
	h.waitTrigger("pr_7", store.TriggerAccepted)
	h.waitTrigger("staging_1", store.TriggerAccepted)

	finish(h, "busy")
	select {
	case <-h.runner.running:
	case <-time.After(10 * time.Second):
		t.Fatal("next trigger did not start once the lane freed up")
	}
	h.waitTrigger("staging_1", store.TriggerRunning)
	h.waitTrigger("pr_7", store.TriggerAccepted)
}

// TestDaemonPriorityTrustBarrierStopsScan: an untrusted trigger blocked by an
// active trusted run prevents a lower-ranked (or default-branch) push behind it
// from skipping ahead of it.
func TestDaemonPriorityTrustBarrierStopsScan(t *testing.T) {
	src := &fakeSource{Head: map[string]string{ConfigFile: unitOnly}, Base: map[string]string{ConfigFile: unitOnly}}
	pool := capacity.New(capacity.Options{CPUCount: 16})
	h := newHarnessPool(t, src, &fakeRunner{Block: true}, pool, Budget{CPUs: config.DefaultJobCPUs})

	// Start a trusted run (push to default branch).
	trustedRun := h.trigger("trusted", false)
	h.send(trustedRun)
	<-h.runner.running
	h.waitTrigger("trusted", store.TriggerRunning)

	// Queue an untrusted PR run (held back because a trusted run is active).
	untrustedPR := h.trigger("untrusted_pr", true)
	h.send(untrustedPR)
	h.waitTrigger("untrusted_pr", store.TriggerAccepted)

	// Queue another push to the default branch (different lane/sha).
	// Even though default-branch push has higher priority (0) than the PR (2),
	// pick() must stop at untrustedPR so the queue can drain and run untrustedPR next.
	master2 := h.trigger("master_2", false)
	master2.Sha = strings.Repeat("d", 40)
	master2.Ref = "refs/heads/master2"
	h.send(master2)
	h.waitTrigger("master_2", store.TriggerAccepted)

	// With the trusted run blocking untrustedPR, master2 must not start.
	select {
	case <-h.runner.running:
		t.Fatal("queued trigger started despite trust barrier stop")
	case <-time.After(200 * time.Millisecond):
	}

	// Now finish the trusted run. Once it finishes, untrustedPR is reachable and runs.
	finish(h, "trusted")
	select {
	case <-h.runner.running:
	case <-time.After(10 * time.Second):
		t.Fatal("untrustedPR did not start after trusted run finished")
	}
	h.waitTrigger("untrusted_pr", store.TriggerRunning)
	h.waitTrigger("master_2", store.TriggerAccepted)
}

func TestDaemonMaxLanesEdgeCases(t *testing.T) {
	d := &Daemon{}
	if got := d.maxLanes(); got != 0 {
		t.Errorf("maxLanes() with nil pool = %d, want 0", got)
	}

	d.o.Pool = capacity.New(capacity.Options{CPUs: 1, CPUCount: 16})
	if got := d.maxLanes(); got != 1 {
		t.Errorf("maxLanes() with 1 CPU budget (< DefaultJobCPUs) = %d, want 1", got)
	}

	d.o.Pool = capacity.New(capacity.Options{CPUs: 8, CPUCount: 16})
	if got := d.maxLanes(); got != 4 {
		t.Errorf("maxLanes() with 8 CPU budget = %d, want 4", got)
	}
}

func TestTierRanksMainStagingDevOther(t *testing.T) {
	str := func(s string) *string { return &s }
	pr := func(base string) protocol.Trigger {
		return protocol.Trigger{Ref: "refs/pull/7/head", Pr: &protocol.TriggerPr{BaseRef: str(base)}}
	}
	cases := []struct {
		name string
		trig protocol.Trigger
		want int
	}{
		{"push main", protocol.Trigger{Ref: "refs/heads/main"}, 0},
		{"push master", protocol.Trigger{Ref: "refs/heads/master"}, 0},
		{"push named default", protocol.Trigger{Ref: "refs/heads/trunk", DefaultBranch: str("trunk")}, 0},
		{"main is not default when another is named", protocol.Trigger{Ref: "refs/heads/main", DefaultBranch: str("trunk")}, 3},
		{"push staging", protocol.Trigger{Ref: "refs/heads/staging"}, 1},
		{"push dev", protocol.Trigger{Ref: "refs/heads/dev"}, 2},
		{"push feature", protocol.Trigger{Ref: "refs/heads/feat/x"}, 3},
		{"pr into main", pr("main"), 0},
		{"pr into staging", pr("staging"), 1},
		{"pr into dev", pr("dev"), 2},
		{"pr into feature", pr("feat/x"), 3},
		{"retry without base", protocol.Trigger{Ref: "refs/pull/7/head", Pr: &protocol.TriggerPr{}}, 3},
	}
	for _, c := range cases {
		if got := tier(c.trig); got != c.want {
			t.Errorf("%s: tier = %d, want %d", c.name, got, c.want)
		}
	}
}

// TestPickBestTierThenOldest: pick takes the best tier first and, within a
// tier, the trigger that arrived first, whatever the queue order.
func TestPickBestTierThenOldest(t *testing.T) {
	w := func(lane, ref string, seq uint64) *work {
		return &work{trig: protocol.Trigger{Ref: ref}, lane: lane, seq: seq}
	}
	dev := w("dev", "refs/heads/dev", 1)
	feat := w("feat", "refs/heads/feat", 2)
	stagingNew := w("staging-new", "refs/heads/staging", 6)
	stagingOld := w("staging-old", "refs/heads/staging", 3)
	mainNew := w("main-new", "refs/heads/main", 5)
	mainOld := w("main-old", "refs/heads/main", 4)
	d := &Daemon{queue: []*work{dev, feat, stagingNew, stagingOld, mainNew, mainOld}}

	for _, want := range []*work{mainOld, mainNew, stagingOld, stagingNew, dev, feat} {
		if got := d.pick(); got != want {
			t.Fatalf("picked %s, want %s", got.lane, want.lane)
		}
	}
	if got := d.pick(); got != nil {
		t.Fatalf("picked %s from an empty queue", got.lane)
	}
}
