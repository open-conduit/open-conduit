package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// leaked is what a failed run says of its cause, which no issue may repeat.
const leaked = "dial tcp build-7.corp.internal:443: refused (/Users/ada/.ssh/id)"

func failedRun(permanent bool) *extension.Result {
	return &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: leaked}, Permanent: permanent}
}

// declaring is r with the turn the agent declared before it failed.
func declaring(r *extension.Result, d domain.TurnDeclaration) *extension.Result {
	data, _ := json.Marshal(d)
	r.Outcome.Data = domain.Payload{Schema: domain.TurnSchema, Data: data}
	return r
}

// shows is what an issue or PR must carry: these labels, and these comments of
// agents', none of which says why a run failed.
func (e *toolsEnv) shows(when string, n int, labels []string, comments ...string) {
	e.t.Helper()
	if got := e.fake.Labels(n); !equal(got, labels...) {
		e.t.Fatalf("%s: labels %v, want %v", when, got, labels)
	}
	var got []string
	for _, c := range e.agentComments(n) {
		text, signed := strings.CutSuffix(strings.Split(c.Body, "\n\n<!--")[0], byConduit)
		if !signed {
			e.t.Fatalf("%s: the daemon's comment isn't signed as its own: %q", when, c.Body)
		}
		got = append(got, text)
	}
	if !slices.Equal(got, comments) {
		e.t.Fatalf("%s: comments %q, want %q", when, got, comments)
	}
}

// due moves on to when the Work's retry is due and starts it.
func (e *toolsEnv) due(work domain.ID, after time.Duration) runtime.Attempt {
	e.t.Helper()
	e.clock.Add(after)
	if _, err := e.scheduler.Poll(context.Background(), e.timers, 20); err != nil {
		e.t.Fatal(err)
	}
	return e.start(work)
}

func (e *toolsEnv) says(n int, id string, text string) {
	e.t.Helper()
	if code := e.deliver("issue_comment", id, e.fake.CommentHook("created", e.fake.AddComment(n, ghAlice, text))); code != http.StatusAccepted {
		e.t.Fatalf("delivery: %d", code)
	}
	e.route()
}

var (
	atWork    = []string{"agent-in-progress"}
	needsHelp = []string{"agent-in-progress", "agent-needs-help"}
)

// An issue whose agent fails on every try says so once the last has failed,
// and not while another is due. A comment by someone admitted has it start
// again, which takes the help label off, and stopping again, this time on a
// failure trying again can't cure, says so again.
func TestGitHubIssueSaysItsAgentStoppedForGood(t *testing.T) {
	e := newToolsEnv(t)
	e.converge()
	n, w := e.claim("Header wobbles", "On mobile.")
	const stopped = gh.StoppedNotice + gh.RetryNotice
	e.finish(e.start(w.ID), failedRun(false))
	e.converge()
	e.shows("after the first failure", n, atWork)
	e.finish(e.due(w.ID, 5*time.Minute), failedRun(false))
	e.converge()
	e.shows("after the second failure", n, atWork)
	last := e.due(w.ID, 10*time.Minute)
	e.converge()
	e.shows("during the last try", n, atWork)
	e.finish(last, failedRun(false))
	e.converge()
	e.shows("after the last try", n, needsHelp, stopped)

	// Its own comment is no news, and nothing says it again.
	e.sync()
	e.reopen()
	e.compose()
	e.clock.Add(time.Hour)
	e.converge()
	e.shows("after a restart", n, needsHelp, stopped)

	e.says(n, "c-1", "I fixed the network, try again")
	e.converge()
	e.shows("once someone asked", n, atWork, stopped)
	again := e.start(w.ID)
	e.converge()
	e.shows("while it runs again", n, atWork, stopped)
	e.finish(again, failedRun(true))
	e.converge()
	e.shows("after it stopped again", n, needsHelp, stopped, stopped)
}

// The comment is posted once when its answer is lost, and when the daemon
// stops after posting it and before recording that.
func TestGitHubStoppedNoticeIsPostedOnce(t *testing.T) {
	for name, lose := range map[string]func(e *toolsEnv, n int){
		"answer lost": func(e *toolsEnv, n int) {
			e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues/"+itoa(n)+"/comments", 1)
		},
		"daemon stops": func(e *toolsEnv, _ int) {
			e.afterPost = func(string) { _ = e.store.Close() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			lose(e, 1)
			e.reopen()
			e.compose()
			e.converge()
			n, w := e.claim("Header wobbles", "On mobile.")
			e.finish(e.start(w.ID), failedRun(true))
			_, _ = e.projector.Converge(context.Background(), 50)
			if got := len(e.agentComments(n)); got != 1 {
				t.Fatalf("%d comments before the restart", got)
			}
			e.afterPost = nil
			e.reopen()
			e.compose()
			e.clock.Add(31 * time.Second)
			if res := e.converge(); res.Recovered != 1 || res.Posted != 0 {
				t.Fatalf("recovery: %+v", res)
			}
			e.shows("after the restart", n, needsHelp, gh.StoppedNotice+gh.RetryNotice)
		})
	}
}

// A comment that couldn't be posted isn't once its Work has started again.
func TestGitHubStoppedNoticeIsDroppedOnceWorkGoesOn(t *testing.T) {
	e := newToolsEnv(t)
	e.converge()
	n, w := e.claim("Header wobbles", "On mobile.")
	e.finish(e.start(w.ID), failedRun(true))
	e.fake.RefuseNext("/repos/"+ghRepo+"/issues/"+itoa(n)+"/comments", http.StatusForbidden, "Resource not accessible by integration")
	if res := e.converge(); !slices.Contains(res.Codes, "comment:http_403") {
		t.Fatalf("the refusal went unreported: %+v", res)
	}
	e.says(n, "c-1", "try again")
	a := e.start(w.ID)
	e.clock.Add(30 * time.Minute) // the refused comment is due again
	e.converge()
	e.shows("while it runs again", n, atWork)
	e.finish(a, nil)
	e.clock.Add(48 * time.Hour)
	if res := e.converge(); len(res.Codes) != 0 {
		t.Fatalf("the dropped comment is still tried: %+v", res)
	}
	e.shows("after it ran", n, atWork)
}

// limitedAgent is an executor whose account the host can tell, so its usage
// limit holds the Work.
type limitedAgent struct{ *schedulerExecutor }

func (limitedAgent) Account(_ context.Context, r extension.AccountRequest) (extension.Account, error) {
	return extension.Account{ID: r.ID("plan"), Name: "plan", Agent: "Fixture"}, nil
}

// Held Work's issue is left as it is, whatever holds it, even one that had
// stopped: it is told once the hold is off.
func TestGitHubHeldWorkChangesNothing(t *testing.T) {
	e := newToolsEnv(t)
	e.limits = func(o *runtime.SchedulerOptions) { o.Executors["fixture"] = limitedAgent{e.agent} }
	e.compose()
	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	e.converge()
	m, x := e.claim("Footer wobbles", "On mobile.")
	a := e.start(x.ID)
	e.converge()
	e.finish(a, failedRun(true))
	if _, err := control.HoldWork(context.Background(), x.ID, e.work(x.ID).Revision, "not now", "hold-1"); err != nil {
		t.Fatal(err)
	}
	e.converge()
	e.shows("stopped and held", m, atWork)
	if _, err := control.ReleaseWork(context.Background(), x.ID, e.work(x.ID).Revision, "go on", "release-1"); err != nil {
		t.Fatal(err)
	}
	e.converge()
	e.shows("once released", m, needsHelp, gh.StoppedNotice+gh.RetryNotice)
	if _, err := control.HoldWork(context.Background(), x.ID, e.work(x.ID).Revision, "not now", "hold-2"); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(time.Hour)
	e.converge()
	e.shows("held again", m, needsHelp, gh.StoppedNotice+gh.RetryNotice)

	n, w := e.claim("Header wobbles", "On mobile.")
	r := failedRun(false)
	r.Limit, r.RetryHint = &extension.UsageLimit{}, &extension.RetryHint{}
	e.finish(e.start(w.ID), r)
	if _, held, err := hostHold(e.store, e.clock.Now)(context.Background(), w.ID); err != nil || !held {
		t.Fatalf("the usage limit held nothing: %v", err)
	}
	e.converge()
	e.shows("at a usage limit", n, atWork)
}

// pool is where runs get their containers. While it is full a launch is refused
// for want of room, which the agent's executor reports as a failed run, as the
// bundled ones do.
type pool struct {
	extension.ContainerBroker
	full bool
}

func (p *pool) refusal() *extension.NoCapacityError {
	if !p.full {
		return nil
	}
	return &extension.NoCapacityError{Reason: leaked}
}

func (p *pool) Launch(context.Context, extension.SandboxNeeds, extension.SandboxLaunch) (extension.SandboxPlan, error) {
	if r := p.refusal(); r != nil {
		return extension.SandboxPlan{}, r
	}
	return extension.SandboxPlan{Argv: []string{"agent"}, Signals: extension.SandboxTerm}, nil
}

// serve has the agent's runs launch in p.
func (p *pool) serve(o *runtime.SchedulerOptions) {
	agent := o.Executors["fixture"].(*schedulerExecutor)
	run := agent.OnRun
	agent.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		h, err := run(ctx, r)
		if err != nil {
			return nil, err
		}
		if _, err := r.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"agent"}}); err != nil {
			return &schedulerHandle{Result: *failedRun(false)}, nil
		}
		return h, nil
	}
	o.Container = func(_ context.Context, _ runtime.AttemptState, resources extension.ResourceBroker, _ map[string]string, _ func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
		return runtime.ContainerBinding{Broker: p, Resources: resources, Refusal: p.refusal, Settle: func(r extension.Result) extension.Result { return r }}, nil
	}
}

// waitsForRoom fails the test unless work is held for want of a container.
func waitsForRoom(t *testing.T, store storage.Store, now func() time.Time, work domain.ID) {
	t.Helper()
	h, held, err := hostHold(store, now)(context.Background(), work)
	if err != nil || !held || h.Kind != runtime.HoldKindCapacity {
		t.Fatalf("not held for want of room: %+v %v", h, err)
	}
}

// An issue whose agent waits for room for a container is left as it is, even
// when what found no room was the last try: a refused launch is not a failure.
// The last try is still to come, and only its own failure says it stopped.
func TestGitHubWaitingForRoomChangesNothing(t *testing.T) {
	e := newToolsEnv(t)
	p := &pool{}
	e.limits = p.serve
	e.compose()
	e.converge()
	n, w := e.claim("Header wobbles", "On mobile.")
	e.finish(e.start(w.ID), failedRun(false))
	e.finish(e.due(w.ID, 5*time.Minute), failedRun(false))
	e.converge()
	e.shows("with the last try due", n, atWork)

	p.full = true
	for _, after := range []time.Duration{10 * time.Minute, 5 * time.Minute} {
		e.finish(e.due(w.ID, after), nil)
		waitsForRoom(t, e.store, e.clock.Now, w.ID)
		e.converge()
		e.shows("with no room", n, atWork)
	}

	p.full = false
	last := e.due(w.ID, 5*time.Minute)
	e.converge()
	e.shows("once there is room", n, atWork)
	e.finish(last, failedRun(false))
	e.converge()
	e.shows("after the last try", n, needsHelp, gh.StoppedNotice+gh.RetryNotice)

	// Someone has it try again, and there is no room then.
	e.says(n, "c-1", "try again")
	p.full = true
	e.finish(e.start(w.ID), nil)
	waitsForRoom(t, e.store, e.clock.Now, w.ID)
	e.converge()
	e.shows("asked again, with no room", n, atWork, gh.StoppedNotice+gh.RetryNotice)
}

// What an agent declared before it failed stands: its status, with nothing
// added, and its comment, with the help label it didn't rule out.
func TestGitHubStoppedAgentIsNotSpokenOver(t *testing.T) {
	for name, c := range map[string]struct {
		said     domain.TurnDeclaration
		labels   []string
		comments []string
	}{
		"status":             {domain.TurnDeclaration{Status: "review"}, []string{"agent-in-progress", "ready-for-review"}, nil},
		"status without one": {domain.TurnDeclaration{Status: "building"}, atWork, nil},
		"comment":            {domain.TurnDeclaration{Comment: "The key is refused."}, needsHelp, []string{"The key is refused."}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			e.converge()
			n, w := e.claim("Header wobbles", "On mobile.")
			e.finish(e.start(w.ID), declaring(failedRun(true), c.said))
			e.converge()
			e.converge()
			e.shows(name, n, c.labels, c.comments...)
		})
	}
}

// configured is the environment with failure_comment set to c, over the same
// database: a restart on a changed config.
func (e *toolsEnv) configured(c gh.FailureComment) {
	e.t.Helper()
	data, _ := json.Marshal(c)
	e.extConfig = strings.TrimSuffix(ghExtensionConfig(), "}") + `,"failure_comment":` + string(data) + `}`
	e.reopen()
	e.compose()
}

// Work that had stopped before the version that says so gets the label and no
// comment, and so does what stopped while the comment was turned off.
func TestGitHubWorkThatStoppedEarlierGetsNoComment(t *testing.T) {
	e := newToolsEnv(t)
	old, w := e.claim("Header wobbles", "On mobile.")
	e.finish(e.start(w.ID), failedRun(true))
	e.clock.Add(time.Minute)
	e.converge()
	e.converge()
	e.shows("stopped before the upgrade", old, needsHelp)

	e.configured(gh.FailureComment{Disabled: true})
	e.converge()
	off, x := e.claim("Footer wobbles", "On mobile.")
	e.finish(e.start(x.ID), failedRun(true))
	e.converge()
	e.shows("stopped with the comment off", off, needsHelp)
	e.clock.Add(time.Minute)
	e.configured(gh.FailureComment{Text: "Ask in #web."})
	e.converge()
	e.shows("the comment turned on", off, needsHelp)

	e.says(old, "c-1", "try again")
	e.finish(e.start(w.ID), failedRun(true))
	e.converge()
	e.shows("stopped again, in the entry's words", old, needsHelp, "Ask in #web.")
	e.shows("the other", off, needsHelp)
}

// An entry can have other words for a reason a run fails for, and for what Work
// waits for, which its text never replaces.
func TestGitHubFailureCommentByReason(t *testing.T) {
	e := newToolsEnv(t)
	m := &missing{}
	e.limits = m.serve
	e.configured(gh.FailureComment{Text: "Ask in #web.", Reasons: map[string]string{"auth": "The model key was refused.", "secret_unavailable": "No model is connected yet."}})
	e.converge()
	failed := func(reason string) *extension.Result {
		return &extension.Result{Outcome: domain.FailedOutcome(reason, "it broke"), Permanent: true}
	}
	n, w := e.claim("Header wobbles", "On mobile.")
	e.finish(e.start(w.ID), failed("auth"))
	e.converge()
	e.shows("its reason's words", n, needsHelp, "The model key was refused.")
	n, w = e.claim("Footer wobbles", "On mobile.")
	e.finish(e.start(w.ID), failed("no_credit"))
	e.converge()
	e.shows("another reason", n, needsHelp, "Ask in #web.")
	m.name = "model-key"
	n, w = e.claim("Body wobbles", "On mobile.")
	refusedFor(t, e.scheduler, w.ID)
	e.converge()
	e.shows("waits for a secret", n, atWork, "No model is connected yet.")
}

// The comment asks for one only where that has the agent try again: not
// without a route that would hear it.
func TestGitHubStoppedNoticeAsksOnlyWhereACommentHelps(t *testing.T) {
	e := newToolsEnv(t)
	e.converge()
	n, w := e.claim("Header wobbles", "On mobile.")
	e.finish(e.start(w.ID), failedRun(true))
	e.read(func(tx storage.Tx) error {
		scope, err := tx.Scope(ghScope)
		if err != nil {
			return err
		}
		scope.Routes = slices.DeleteFunc(scope.Routes, func(r domain.Route) bool { return r.Handler == gh.Type })
		return tx.PutScope(scope, scope.Revision)
	})
	e.converge()
	e.shows("with no github route", n, needsHelp, gh.StoppedNotice)
}

// noToolbelt refuses every call the hold executor makes.
type noToolbelt struct{}

func (noToolbelt) ToolbeltCall(context.Context, client.ToolCall) (client.ToolResult, error) {
	return client.ToolResult{}, errors.New(leaked)
}

// A held issue whose hold can't be kept stops too, and still says that it was
// waiting.
func TestGitHubHeldIssueSaysItsHoldStopped(t *testing.T) {
	e := newToolsEnv(t)
	e.converge()
	e.hold.Dial = func(string, string) (gh.ToolbeltClient, error) { return noToolbelt{}, nil }
	n, w := e.heldClaim("Later", "<!-- waitFor: pr:9:merged -->")
	fail := func(a runtime.Attempt, permanent bool) {
		t.Helper()
		if err := e.scheduler.Complete(context.Background(), a.Lease, *failedRun(permanent)); err != nil {
			t.Fatal(err)
		}
		e.converge()
	}
	fail(e.start(w.ID), false)
	e.shows("while a retry is due", n, []string{"scheduled"})
	fail(e.due(w.ID, 5*time.Minute), true)
	e.shows("held", n, []string{"agent-needs-help", "scheduled"}, gh.StoppedNotice+gh.RetryNotice)
}

// A PR's own Work says it on the PR, which nothing labels, and starts again
// for a comment there.
func TestGitHubPullSaysItsAgentStoppedForGood(t *testing.T) {
	e := newPullEnv(t)
	e.converge()
	n := e.fake.OpenPull("Fix", "", "fix", "s1", ghAlice)
	e.sync()
	w, ok := e.workFor(gh.PullRequestKey(n))
	if !ok {
		t.Fatal("the PR has no Work")
	}
	const stopped = gh.StoppedNotice + gh.RetryNotice
	e.finish(e.start(w.ID), failedRun(false))
	e.converge()
	e.shows("while a retry is due", n, nil)
	e.finish(e.due(w.ID, 5*time.Minute), failedRun(true))
	e.converge()
	e.converge()
	e.shows("stopped", n, nil, stopped)
	e.says(n, "c-1", "again")
	e.finish(e.start(w.ID), failedRun(true))
	e.converge()
	e.shows("stopped again", n, nil, stopped, stopped)
}
