package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/git"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// oneRunMachine is a container provider whose machine is made for one run:
// removing the container starts to destroy it, and going more passes list it
// before it has gone. It runs commands on this machine, except the refusals
// next ones and any once it is going.
type oneRunMachine struct {
	sitePlacer
	labels   map[string]string
	refusals int
	going    int
	removing bool
	gone     bool
	looks    int
}

func (m *oneRunMachine) List(context.Context, extension.ResourceOwner) ([]extension.ContainerState, error) {
	if m.gone {
		return nil, nil
	}
	return []extension.ContainerState{{Ref: extension.ContainerRef{ID: "c1", Labels: m.labels}}}, nil
}

func (m *oneRunMachine) Remove(context.Context, extension.ContainerRef) error {
	m.removing = true
	if m.going--; m.going < 0 {
		m.gone = true
	}
	return nil
}

func (m *oneRunMachine) ID() string { return "pool/m1" }

func (m *oneRunMachine) Run(ctx context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	m.looks++
	switch {
	case m.gone:
		return extension.SiteResult{}, extension.ErrSiteGone
	case m.removing:
		return extension.SiteResult{}, errors.Join(extension.ErrSiteUnavailable, errors.New("the machine is stopping"))
	case m.refusals > 0:
		m.refusals--
		return extension.SiteResult{}, errors.Join(extension.ErrSiteUnavailable, errors.New("no session could be opened"))
	}
	c := exec.CommandContext(ctx, cmd.Argv[0], cmd.Argv[1:]...)
	c.Dir, c.Env = cmd.Dir, append(gitEnv(), cmd.Env...)
	var stdout, stderr bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(cmd.Stdin), &stdout, &stderr
	var exit *exec.ExitError
	if err := c.Run(); err != nil && !errors.As(err, &exit) {
		return extension.SiteResult{}, errors.Join(extension.ErrSiteUnavailable, err)
	}
	return extension.SiteResult{ExitCode: c.ProcessState.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

func gitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
}

// leavingRun is a daemon with one run ended on a machine of its own, where
// it had a clone made by the git provider.
type leavingRun struct {
	*daemon
	f         conformance.RuntimeFixture
	c         *components
	machine   *oneRunMachine
	execution domain.ID
	logged    *bytes.Buffer
}

// gitConfig is a git resource's config for a repository with one commit.
func gitConfig(t *testing.T) domain.Payload {
	t.Helper()
	origin := filepath.Join(t.TempDir(), "origin")
	for _, args := range [][]string{{"init", "-q", "-b", "main", origin}, {"-C", origin, "commit", "-q", "--allow-empty", "-m", "first"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = gitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	config, _ := json.Marshal(map[string]string{"repository": "file://" + origin})
	return domain.Payload{Schema: "core.config.resource.v1", Data: config}
}

// serve makes r's daemon, with the scheduler, the container provider and a
// git provider that reaches the machine.
func (r *leavingRun) serve(t *testing.T, s *runtime.Scheduler, containers extension.ContainerProvider) *git.Provider {
	t.Helper()
	ctx, f := context.Background(), r.f
	r.logged = &bytes.Buffer{}
	r.daemon = &daemon{o: Options{StateDir: t.TempDir(), ResourceInterval: time.Second}, coord: f.Store, now: f.Clock.Now, log: slog.New(slog.NewTextHandler(r.logged, nil)),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}, ctx: ctx}
	r.sites.dir = filepath.Join(r.o.StateDir, "sites")
	control, err := runtime.NewControl(f.Store, f.Clock.Now, f.Driver.(*runtimetest.SchedulerDriver).Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	r.c = &components{scheduler: s, control: control}
	r.current.Store(r.c)
	r.containers.providers.set(map[string]extension.ContainerProvider{"pool": containers})
	if err := r.openContainers(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := git.New(git.Options{StateDir: filepath.Join(r.o.StateDir, "git"), Now: f.Clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	p.UseSites(func(context.Context, string) (extension.Site, error) { return r.machine, nil })
	r.resources.providers.set(map[string]extension.ResourceProvider{"git": p})
	return p
}

// served records the git provider as the run's at its machine.
func (r *leavingRun) served(t *testing.T) {
	t.Helper()
	if err := r.f.Store.Transact(r.ctx, storage.Guard{Now: r.f.Clock.Now()}, func(tx storage.Tx) error {
		return runtime.ServedAtSiteInTx(tx, r.execution, runtime.SiteProvider{Provider: "git", Site: "pool/m1"})
	}); err != nil {
		t.Fatal(err)
	}
}

// labels are those of the container of the run's first segment.
func (r *leavingRun) labels() map[string]string {
	return map[string]string{extension.ContainerLabelHost: r.containerHost(), extension.ContainerLabelExecution: string(r.execution), extension.ContainerLabelSegment: "1"}
}

func newLeavingRun(t *testing.T, outcome domain.OutcomeKind) *leavingRun {
	t.Helper()
	ctx := context.Background()
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "remote"}
	runtimetest.RequireAccept(t, f, "trigger/remote", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/remote")
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Minute, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor},
		Container: func(_ context.Context, _ runtime.AttemptState, r extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
			return runtime.ContainerBinding{Resources: r}, pin(extension.ContainerPin{Digest: "sha256:plan", Image: "img@sha256:1", Daemon: "m1", ID: "c1", Site: "pool/m1", Workspace: "/ws"})
		}})
	a, err := s.Start(ctx, "work/remote")
	if err != nil {
		t.Fatal(err)
	}
	r := &leavingRun{f: f, machine: &oneRunMachine{}, execution: a.Lease.ExecutionID}
	p := r.serve(t, s, r.machine)
	r.machine.labels = r.labels()
	state, err := s.InspectAttempt(ctx, r.execution)
	if err != nil {
		t.Fatal(err)
	}
	r.served(t)
	owner := extension.ResourceOwner{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: r.execution}
	if _, err := extension.BindResourcesAt(p, owner, gitConfig(t), nil, r.machine).Acquire(ctx, extension.ResourceRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: outcome}}); err != nil {
		t.Fatal(err)
	}
	r.machine.looks = 0
	return r
}

// pass is a container pass and the resource pass beside it, an interval on.
func (r *leavingRun) pass() {
	r.reconcileContainersPass(r.ctx)
	r.reconcileProviders(r.ctx, r.c, nil)
	r.f.Clock.Advance(5 * time.Second)
}

func (r *leavingRun) losses(t *testing.T) []runtime.WorkspaceLoss {
	t.Helper()
	var run runtime.Run
	if err := storage.View(r.ctx, r.f.Store, r.f.Clock.Now(), func(tx storage.Tx) (err error) {
		run, err = runtime.RunInTx(tx, r.execution)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return run.Losses
}

func (r *leavingRun) owes() bool {
	return slices.ContainsFunc(r.passesInProgress(), func(q runtime.QuiescenceReason) bool { return q.Code == "container_removal_owed" })
}

// A look at a leaving clone that fails is logged with its run, machine and
// cause, and tried again before the machine is removed: the second succeeds,
// so the run's history doesn't say that work was lost (#1613).
func TestLeavingCloneIsCheckedAgain(t *testing.T) {
	r := newLeavingRun(t, domain.OutcomeCompleted)
	r.machine.refusals = 1
	r.reconcileContainersPass(r.ctx)
	if r.machine.removing || !r.owes() {
		t.Fatalf("after a failed look: removed %v, daemon kept awake %v; want the machine kept", r.machine.removing, r.owes())
	}
	for _, want := range []string{"level=WARN", "keeping the machine to try again", "execution=" + string(r.execution), "site=pool/m1", "no session could be opened"} {
		if !strings.Contains(r.logged.String(), want) {
			t.Errorf("the log doesn't say %q:\n%s", want, r.logged)
		}
	}
	r.f.Clock.Advance(5 * time.Second)
	r.pass()
	r.pass()
	if !r.machine.gone || r.owes() {
		t.Fatalf("after a look that worked: gone %v, daemon kept awake %v; want it removed", r.machine.gone, r.owes())
	}
	if lost := r.losses(t); len(lost) != 0 {
		t.Fatalf("the run's history says work was lost: %+v", lost)
	}
	if strings.Contains(r.logged.String(), "work was lost") {
		t.Fatalf("the log says work was lost:\n%s", r.logged)
	}
}

// A machine can take several passes to go, and stops answering as it does.
// What the first look saw stands, whether or not the Work goes on.
func TestSlowMachineLosesNothingItWasSeenToHold(t *testing.T) {
	for _, outcome := range []domain.OutcomeKind{domain.OutcomeCompleted, domain.OutcomeFailed} {
		r := newLeavingRun(t, outcome)
		r.machine.going = 5
		for range 8 {
			r.pass()
		}
		if !r.machine.gone {
			t.Fatalf("%s: the machine was never removed", outcome)
		}
		if lost := r.losses(t); len(lost) != 0 {
			t.Errorf("%s: a clone seen to hold nothing is reported lost: %+v", outcome, lost)
		}
		if strings.Contains(r.logged.String(), "couldn't check a workspace") {
			t.Errorf("%s: a clone already checked was waited for:\n%s", outcome, r.logged)
		}
	}
}

// A machine that never answers is still removed, once: the wait has a limit,
// isn't started again while the machine goes, and what is said to be lost
// says why it couldn't be checked.
func TestMachineThatNeverAnswersIsRemoved(t *testing.T) {
	r := newLeavingRun(t, domain.OutcomeCompleted)
	r.machine.refusals, r.machine.going = 1<<30, 3
	began := r.f.Clock.Now()
	for !r.machine.removing {
		if r.f.Clock.Now().Sub(began) > 2*siteHoldLimit {
			t.Fatal("the machine is kept past the limit")
		}
		r.pass()
	}
	if waited := r.f.Clock.Now().Sub(began); waited < siteHoldLimit || r.machine.looks < 5 {
		t.Fatalf("removed after %s and %d looks, want it tried for %s", waited, r.machine.looks, siteHoldLimit)
	}
	if r.owes() {
		t.Fatal("the daemon is kept awake for a machine it has let go")
	}
	for range 6 {
		r.pass()
	}
	if !r.machine.gone {
		t.Fatal("the machine was kept again while it went")
	}
	lost := r.losses(t)
	if len(lost) != 1 || lost[0].Reason != extension.LossUnchecked || !strings.Contains(lost[0].Summary, "no session could be opened") && !strings.Contains(lost[0].Summary, "the machine is stopping") {
		t.Fatalf("losses %+v, want one that says why nothing could check it", lost)
	}
	if n := strings.Count(r.logged.String(), "couldn't check a workspace in time"); n != 1 {
		t.Fatalf("said %d times that the wait was over:\n%s", n, r.logged)
	}
}

// brokenPackage is a resource provider whose package doesn't answer.
type brokenPackage struct{ extension.ResourceProvider }

func (brokenPackage) Reconcile(context.Context, extension.ResourceStatusFunc) (extension.ResourceReport, error) {
	return extension.ResourceReport{}, errors.New("the package isn't running")
}

// The machine waits for a provider whose package isn't running, within the
// same limit, and not for one that never had anything there.
func TestMachineWaitsForAPackageThatIsDown(t *testing.T) {
	r := newLeavingRun(t, domain.OutcomeCompleted)
	up := r.resources.providers.all()
	r.resources.providers.set(map[string]extension.ResourceProvider{"git": brokenPackage{}})
	r.pass()
	if r.machine.removing || !strings.Contains(r.logged.String(), "the package isn't running") {
		t.Fatalf("removed %v with the workspace's package down:\n%s", r.machine.removing, r.logged)
	}
	r.resources.providers.set(up)
	r.pass()
	r.pass()
	if lost := r.losses(t); !r.machine.gone || len(lost) != 0 {
		t.Fatalf("once it is back: gone %v, losses %+v", r.machine.gone, lost)
	}

	r = newLeavingRun(t, domain.OutcomeCompleted)
	r.resources.providers.set(map[string]extension.ResourceProvider{"git": r.resources.providers.all()["git"], "scratch": brokenPackage{}})
	r.reconcileContainersPass(r.ctx)
	if !r.machine.gone {
		t.Fatalf("a provider the run never had kept its machine:\n%s", r.logged)
	}
}

// A provider speaks only for the runs it served, at the site it had.
func TestUnsettledIsTakenOnlyFromTheRunsProvider(t *testing.T) {
	owner := extension.ResourceOwner{ScopeID: "eng", WorkID: "w1", ExecutionID: "x1"}
	leaving := map[domain.ID]runtime.AttemptState{"x1": {ScopeID: "eng", WorkID: "w1", ExecutionID: "x1", Served: []runtime.SiteProvider{{Provider: "git", Site: "pool/m1"}}}}
	other := owner
	other.WorkID = "w2"
	for name, c := range map[string]struct {
		provider string
		said     extension.ResourceUnsettled
		want     int
	}{
		"its own":          {"git", extension.ResourceUnsettled{Owner: owner, Site: "pool/m1"}, 1},
		"another provider": {"rogue", extension.ResourceUnsettled{Owner: owner, Site: "pool/m1"}, 0},
		"another site":     {"git", extension.ResourceUnsettled{Owner: owner, Site: "pool/m2"}, 0},
		"another Work":     {"git", extension.ResourceUnsettled{Owner: other, Site: "pool/m1"}, 0},
	} {
		asked := leavingAsked{provider: c.provider, leaving: leaving}
		if got := asked.unsettled([]extension.ResourceUnsettled{c.said}, nil); len(got) != c.want {
			t.Errorf("%s: %+v, want %d", name, got, c.want)
		}
	}
}
