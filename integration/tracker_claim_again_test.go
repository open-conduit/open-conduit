package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	bb "github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// eachTracker runs a case for Linear and for Jira.
func eachTracker(t *testing.T, withBitbucket bool, run func(t *testing.T, e *trEnv)) {
	for name, fake := range trackerKinds() {
		t.Run(name, func(t *testing.T) { run(t, newTrackerEnv(t, fake, withBitbucket)) })
	}
}

// scope is the entry's scope as it is stored.
func (e *trEnv) scope() (s domain.Scope) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error { var err error; s, err = tx.Scope(domain.ID(e.f.scope)); return err })
	return s
}

// claim invokes the claim action on issue as the operator does, and routes
// what it accepts.
func (e *trEnv) claim(issue string) (string, error) {
	e.t.Helper()
	e.clock.Add(time.Minute)
	_, _, message, err := e.control().Act(context.Background(), e.f.typ, e.actions(),
		extension.ActionCall{Target: extension.ActionTarget{Scope: e.scope()}, Action: tracker.ActionClaim, Input: issue, Caller: extension.LocalOperator}, "claim-"+strconv.FormatInt(e.clock.Now().Unix(), 10))
	e.route()
	return message, err
}

// claims counts the claims accepted.
func (e *trEnv) claims() (n int) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		events, err := tx.Events(0, 0)
		n = 0
		for _, a := range events {
			if a.Event.Type == e.f.typ+tracker.SuffixClaimRequested {
				n++
			}
		}
		return err
	})
	return n
}

// refused claims issue by hand while w has it: the operator is told w's name
// and state, and nothing is accepted or changed.
func (e *trEnv) refused(issue string, w domain.Work) {
	e.t.Helper()
	state, works, claims, queued := e.state(w.ID), e.works(), e.claims(), e.queued(w.ID)
	_, err := e.claim(issue)
	var oe *extension.OperationError
	if !errors.As(err, &oe) || oe.Code != "already_claimed" || !strings.Contains(oe.Message, string(w.ID)) || !strings.Contains(oe.Message, "("+string(state)+")") {
		e.t.Fatalf("a claim of %s while Work %s is %s: %v", issue, w.ID, state, err)
	}
	if e.state(w.ID) != state || e.works() != works || e.claims() != claims || !slices.Equal(e.queued(w.ID), queued) {
		e.t.Fatalf("a refused claim of %s changed something: Work is %s with %v, %d Works, %d claims", issue, e.state(w.ID), e.queued(w.ID), e.works(), e.claims())
	}
}

// claimAgain claims issue by hand and returns the Work that owns key, which
// must be new and start with nothing but the claim.
func (e *trEnv) claimAgain(issue, key string) domain.Work {
	e.t.Helper()
	if _, ok := e.workFor(key); ok {
		e.t.Fatalf("%s has Work before the claim", key)
	}
	if said, err := e.claim(issue); err != nil || said != "claimed "+strings.ToUpper(issue) {
		e.t.Fatalf("the claim of %s: %q %v", issue, said, err)
	}
	w, ok := e.workFor(key)
	if !ok || w.State != domain.WorkReady || w.Kind != tracker.WorkKind(e.f.typ) {
		e.t.Fatalf("the claim of %s started no Work on %s: %+v", issue, key, w)
	}
	if got := e.queued(w.ID); !slices.Equal(got, []string{e.f.typ + tracker.SuffixClaimRequested}) {
		e.t.Fatalf("the new Work starts with %v", got)
	}
	return w
}

// control is what serves an operator.
func (e *trEnv) control() *runtime.Control {
	e.t.Helper()
	scheduler, err := runtime.NewScheduler(e.store, e.clock.Now, e.router, runtime.SchedulerOptions{Owner: "test", LeaseDuration: time.Hour, Generation: "1",
		Executors: map[string]extension.Executor{"fixture": &schedulerExecutor{Caps: domain.Capabilities{Resume: true}}}})
	if err != nil {
		e.t.Fatal(err)
	}
	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, scheduler, runtime.CausalLimits{})
	if err != nil {
		e.t.Fatal(err)
	}
	return control
}

// cancelWork cancels Work as an operator does.
func (e *trEnv) cancelWork(id domain.ID) domain.Work {
	e.t.Helper()
	if _, err := e.control().CancelWork(context.Background(), id, e.byID(id).Revision, "went the wrong way", "cancel/"+string(id)); err != nil {
		e.t.Fatal(err)
	}
	w := e.byID(id)
	if w.State != domain.WorkCancelled {
		e.t.Fatalf("cancelled Work is %s", w.State)
	}
	return w
}

func (e *trEnv) byID(id domain.ID) (w domain.Work) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error { var err error; w, err = tx.Work(id); return err })
	return w
}

// An issue whose Work was cancelled is claimed again by hand, and again each
// time that Work ends: cancelled, failed or completed. While any Work on it is
// alive a claim is refused, naming it. The new Work has the issue to itself: its news, its
// labels and its branch, and nothing the cancelled Work was waiting for.
func TestTrackerIssueClaimedAgainAfterItsWorkEnds(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f := e.f
		key, human := "issue/"+f.key1, f.typ+".comment.human"
		f.addIssue(f.key1, "Header wobbles", f.open)
		e.sync()
		first, ok := e.workFor(key)
		if !ok {
			t.Fatal("no Work")
		}
		e.refused(f.key1, first)
		parkTurn(t, e.store, e.router, e.clock.Now, first, human)
		if got := e.state(first.ID); got != domain.WorkWaiting {
			t.Fatalf("not parked: %s", got)
		}
		e.refused(f.key1, first)

		ended := e.cancelWork(first.ID)
		second := e.claimAgain(strings.ToLower(f.key1), key+"/claim/2")
		if second.ID == first.ID || second.Route != "issues" || second.Display == nil || second.Display.Title != "Header wobbles" {
			t.Fatalf("the new Work: %+v", second)
		}
		e.refused(f.key1, second)
		x := parkTurn(t, e.store, e.router, e.clock.Now, second, human)
		if ctx := e.tool(second, x, ".context", nil); ctx["issue"] != f.key1 || ctx["branch"] != "agent/issue/"+f.key1 {
			t.Fatalf("context: %v", ctx)
		}
		e.sync()
		if got := e.queued(second.ID); e.state(second.ID) != domain.WorkWaiting || len(got) != 0 {
			t.Fatalf("not parked: %s with %v", e.state(second.ID), got)
		}

		// The issue's news is the new Work's, and wakes it from its own wait.
		f.comment(f.key1, "Ada", "Any news?")
		e.sync()
		if got := e.queued(second.ID); e.state(second.ID) != domain.WorkReady || !slices.Equal(got, []string{human}) {
			t.Fatalf("after a comment the new Work is %s with %v queued", e.state(second.ID), got)
		}
		e.converge()
		if labels, _, _ := f.snapshot(f.key1); !slices.Contains(labels, "agent-in-progress") {
			t.Fatalf("labels: %v", labels)
		}
		// The cancelled Work heard none of it and is as it was.
		if got := e.byID(first.ID); !reflect.DeepEqual(got, ended) {
			t.Fatalf("the cancelled Work changed: %+v, was %+v", got, ended)
		}

		e.cancelWork(second.ID)
		third := e.claimAgain(f.key1, key+"/claim/3")
		x = e.startAttempt(third.ID)
		e.refused(f.key1, third)
		e.finishAttempt(x, domain.WorkFailed, nil)
		e.handBack(e.claimAgain(f.key1, key+"/claim/4"), domain.WorkCompleted)
		last := e.claimAgain(f.key1, key+"/claim/5")
		e.handBack(last, domain.WorkReady)
		e.clock.Add(time.Minute)
		f.move(f.key1, f.done)
		e.sync()
		if got := e.queued(last.ID); !slices.Equal(got, []string{f.typ + ".issue.closed"}) || e.works() != 5 {
			t.Fatalf("the last of %d Works has %v queued, want the close", e.works(), got)
		}
	})
}

// Work from before an issue was reopened has it all the same while it is alive,
// whether or not the reopened issue started Work of its own: a claim is refused,
// naming that Work, until it has ended. So it is once the issue has moved to a
// new key, by either key while the entry reads both.
func TestTrackerClaimRefusedWhileWorkFromBeforeAReopeningIsAlive(t *testing.T) {
	linearBoth := func(t *testing.T, clock *ghClock) *trackerFake { return linearFakeWith(t, clock, `["ENG","OPS"]`) }
	jiraBoth := func(t *testing.T, clock *ghClock) *trackerFake {
		return jiraFakeWith(t, clock, `{"claimed":"In Progress"}`, false, `["PROJ","OPS"]`)
	}
	for name, fake := range map[string]func(*testing.T, *ghClock) *trackerFake{"linear": linearBoth, "jira": jiraBoth} {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, fake, false)
			f := e.f
			f.addIssue(f.key1, "Header wobbles", f.open)
			e.sync()
			first, ok := e.workFor("issue/" + f.key1)
			if !ok {
				t.Fatal("no Work")
			}
			e.handBack(first, domain.WorkReady)
			generation := e.reopenIssue(f.key1)
			e.refused(f.key1, first) // before any scan has seen the reopening
			if err := e.service.EditLabels(context.Background(), f.key1, []string{"backlog"}, nil); err != nil {
				t.Fatal(err)
			}
			e.sync()
			if _, ok := e.workFor(generation); ok || e.works() != 1 {
				t.Fatalf("the reopened issue has Work: %v, of %d", ok, e.works())
			}
			e.refused(f.key1, first)
			e.handBack(first, domain.WorkWaiting)
			e.refused(f.key1, first)

			const moved = "OPS-70"
			e.clock.Add(time.Minute)
			f.relocate(f.key1, moved)
			e.refused(f.key1, first)
			e.refused(moved, first)

			e.cancelWork(first.ID)
			key := tracker.IssueKey(moved, generation[strings.LastIndex(generation, "/")+1:])
			w := e.claimAgain(moved, key)
			e.refused(f.key1, w)
			e.handBack(w, domain.WorkReady)
			f.comment(moved, "Ada", "Still broken.")
			e.sync()
			if got := e.queued(w.ID); !slices.Equal(got, []string{f.typ + ".comment.human"}) {
				t.Fatalf("the claimed Work has %v queued, want the comment", got)
			}
		})
	}
}

// A reopened issue is claimed on the key its news carries: once its Work has
// ended, and when it never had any.
func TestTrackerReopenedIssueClaimedInItsGeneration(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f := e.f
		f.addIssue(f.key1, "Header wobbles", f.open)
		f.addIssue(f.key2, "Nobody's yet", f.open, "backlog")
		e.sync()
		first, _ := e.workFor("issue/" + f.key1)
		e.handBack(first, domain.WorkCompleted)
		generation, unowned := e.reopenIssue(f.key1), e.reopenIssue(f.key2)
		e.sync()
		reopened, ok := e.workFor(generation)
		if _, claimed := e.workFor(unowned); !ok || claimed {
			t.Fatalf("the reopened issue has Work: %v; the one on the backlog: %v", ok, claimed)
		}
		if got := tracker.Branch(extension.Authority{}, reopened); got != "agent/issue/"+f.key1 {
			t.Fatalf("the reopened issue's Work has the branch %s", got)
		}
		e.cancelWork(reopened.ID)
		for _, w := range []domain.Work{e.claimAgain(f.key1, generation+"/claim/2"), e.claimAgain(f.key2, unowned)} {
			e.handBack(w, domain.WorkReady)
			key, _, _ := tracker.ParseIssueKey(w.CorrelationKeys[0].ExternalID)
			if got := tracker.Branch(extension.Authority{}, w); got != "agent/issue/"+key {
				t.Fatalf("the Work on %s has the branch %s", w.CorrelationKeys[0].ExternalID, got)
			}
			f.comment(key, "Ada", "Still broken.")
			e.sync()
			if got := e.queued(w.ID); !slices.Equal(got, []string{f.typ + ".comment.human"}) {
				t.Fatalf("the Work on %s has %v queued, want the comment", w.CorrelationKeys[0].ExternalID, got)
			}
		}
	})
}

// Work that a claim by hand started after another is followed as the first
// was: it hears a close no scan saw, once, and the news of an issue that has
// left the entry's teams or projects, from a scan and from a webhook.
func TestTrackerFollowsAnIssueClaimedAgain(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		const moved = "OPS-70"
		f := e.f
		closed, human := f.typ+".issue.closed", f.typ+".comment.human"
		again := func(key string) domain.Work {
			t.Helper()
			first, ok := e.workFor("issue/" + key)
			if !ok {
				t.Fatalf("%s has no Work", key)
			}
			e.cancelWork(first.ID)
			w := e.claimAgain(key, "issue/"+key+"/claim/2")
			e.handBack(w, domain.WorkReady)
			return w
		}
		f.addIssue(f.key1, "Header wobbles", f.open)
		f.addIssue(f.key2, "Footer too", f.open)
		e.sync()

		w := again(f.key1)
		e.reopenIssue(f.key1)
		e.sync()
		if got := e.queued(w.ID); !slices.Equal(got, []string{closed}) {
			t.Fatalf("queued %v, want the close between two scans", got)
		}
		e.handBack(w, domain.WorkCompleted)
		e.sync()
		if got := e.closes("issue/" + f.key1); len(got) != 1 {
			t.Fatalf("told of %d closes", len(got))
		}

		w = again(f.key2)
		e.clock.Add(time.Minute)
		f.relocate(f.key2, moved)
		f.comment(moved, "Ada", "Moved it.")
		e.sync()
		if got := e.queued(w.ID); !slices.Equal(got, []string{human}) {
			t.Fatalf("queued %v, want the comment on the moved issue", got)
		}
		e.handBack(w, domain.WorkReady)
		e.clock.Add(time.Minute)
		hook, _ := json.Marshal(tracker.Hook{ID: "d1", Event: "comment", Comments: []tracker.CommentRef{{Issue: moved, ID: f.comment(moved, "Ada", "And this?")}}})
		if _, err := e.ingress.Push(context.Background(), e.source, extension.Delivery{ID: "d1", ReceivedAt: e.clock.Now(),
			ContentType: tracker.DeliveryContentType(f.typ), Body: hook}); err != nil {
			t.Fatal(err)
		}
		e.route()
		if got := e.queued(w.ID); !slices.Equal(got, []string{human}) {
			t.Fatalf("queued %v, want the comment the webhook told of", got)
		}

		// It is this Work's until that ends, and then nobody's here.
		e.refused(f.key2, w)
		e.cancelWork(w.ID)
		for _, key := range []string{f.key2, moved} {
			var oe *extension.OperationError
			if _, err := e.claim(key); !errors.As(err, &oe) || oe.Code != "not_claimable" || !strings.Contains(oe.Message, moved) {
				t.Fatalf("a claim of %s, which the entry no longer reads: %v", key, err)
			}
		}
	})
}

// The PR the ended Work opened is the new Work's: it finds it, opens no
// second one, and hears its news.
func TestTrackerIssueClaimedAgainKeepsItsPullRequest(t *testing.T) {
	eachTracker(t, true, func(t *testing.T, e *trEnv) {
		f := e.f
		key := "issue/" + f.key1
		f.addIssue(f.key1, "Header wobbles", f.open)
		e.sync()
		first, _ := e.workFor(key)
		tools, err := bb.NewTools(bb.ToolsOptions{Store: e.store, Now: e.clock.Now, Sources: func() []bb.Source { return []bb.Source{e.bbSource} }})
		if err != nil {
			t.Fatal(err)
		}
		call := func(w domain.Work, op string, input map[string]any) (out map[string]any) {
			t.Helper()
			data, _ := json.Marshal(input)
			for _, o := range tools.Registration().Operations {
				if o.Name != op {
					continue
				}
				got, err := o.Handler(context.Background(), extension.Authority{ScopeID: w.ScopeID, WorkID: w.ID, ExecutionID: "x"}, domain.Payload{Data: data})
				if err != nil {
					t.Fatalf("%s: %v", op, err)
				}
				_ = json.Unmarshal(got.Data, &out)
			}
			return out
		}
		if out := call(first, bb.OpPRCreate, map[string]any{"title": "Steady the header"}); out["state"] != "created" {
			t.Fatalf("pr create: %v", out)
		}
		e.cancelWork(first.ID)
		w := e.claimAgain(f.key1, key+"/claim/2")
		if out := call(w, bb.OpContext, map[string]any{}); out["issue"] != f.key1 || out["branch"] != "agent/issue/"+f.key1 {
			t.Fatalf("context: %v", out)
		}
		if out := call(w, bb.OpPRCreate, map[string]any{"title": "Steady it again"}); out["state"] != "exists" || out["pull"].(map[string]any)["number"] != float64(1) {
			t.Fatalf("the new Work was not given the open PR: %v", out)
		}
		e.handBack(w, domain.WorkReady)
		e.bb.SetState(1, "MERGED")
		e.clock.Add(time.Minute)
		e.reconcile("bitbucket/" + f.scope + "/app")
		e.route()
		if got := e.queued(w.ID); !slices.Contains(got, bb.TypePullMerged) {
			t.Fatalf("the new Work has %v queued, want the merge", got)
		}
	})
}
