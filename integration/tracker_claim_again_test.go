package integration_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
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

// claim sends an operator's claim of the issue whose news carries external.
func (e *trEnv) claim(id, external string) {
	e.t.Helper()
	e.clock.Add(time.Minute)
	if _, _, err := e.ingress.Accept(context.Background(), domain.ID(e.f.scope), domain.Event{ID: domain.ID(id), DeliveryID: id, Source: tracker.ManualSource,
		Type: e.f.typ + tracker.SuffixClaimRequested, OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now(),
		CorrelationKey: &domain.CorrelationKey{Source: e.f.ns, ExternalID: external}}); err != nil {
		e.t.Fatal(err)
	}
	e.route()
}

// claimAgain claims external by hand and returns the Work that owns key, which
// must be new and start with nothing but the claim.
func (e *trEnv) claimAgain(external, key string) domain.Work {
	e.t.Helper()
	if _, ok := e.workFor(key); ok {
		e.t.Fatalf("%s has Work before the claim", key)
	}
	e.claim("claim/"+key, external)
	w, ok := e.workFor(key)
	if !ok || w.State != domain.WorkReady || w.Kind != tracker.WorkKind(e.f.typ) {
		e.t.Fatalf("the claim of %s started no Work on %s: %+v", external, key, w)
	}
	if got := e.queued(w.ID); !slices.Equal(got, []string{e.f.typ + tracker.SuffixClaimRequested}) {
		e.t.Fatalf("the new Work starts with %v", got)
	}
	return w
}

// cancelWork cancels Work as an operator does.
func (e *trEnv) cancelWork(id domain.ID) domain.Work {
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
	if _, err := control.CancelWork(context.Background(), id, e.byID(id).Revision, "went the wrong way", "cancel/"+string(id)); err != nil {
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
// time that Work ends: cancelled, failed or completed. While any Work on it is alive
// a claim starts nothing. The new Work has the issue to itself: its news, its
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
		refusedFor := func(w domain.Work, id string) {
			t.Helper()
			state, before, queued := e.state(w.ID), e.works(), e.queued(w.ID)
			e.claim(id, key)
			if got := e.state(w.ID); got != state || e.works() != before || !slices.Equal(e.queued(w.ID), queued) {
				t.Fatalf("a claim while Work was %s: it is %s, with %v, and there are %d Works", state, got, e.queued(w.ID), e.works())
			}
		}
		refusedFor(first, "ready")
		parkTurn(t, e.store, e.router, e.clock.Now, first, human)
		if got := e.state(first.ID); got != domain.WorkWaiting {
			t.Fatalf("not parked: %s", got)
		}
		refusedFor(first, "waiting")

		ended := e.cancelWork(first.ID)
		second := e.claimAgain(key, key+"/claim/2")
		if second.ID == first.ID || second.Route != "issues" || second.Display == nil || second.Display.Title != "Header wobbles" {
			t.Fatalf("the new Work: %+v", second)
		}
		refusedFor(second, "second")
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
		third := e.claimAgain(key, key+"/claim/3")
		x = e.startAttempt(third.ID)
		refusedFor(third, "running")
		e.finishAttempt(x, domain.WorkFailed, nil)
		e.handBack(e.claimAgain(key, key+"/claim/4"), domain.WorkCompleted)
		last := e.claimAgain(key, key+"/claim/5")
		e.handBack(last, domain.WorkReady)
		e.clock.Add(time.Minute)
		f.move(f.key1, f.done)
		e.sync()
		if got := e.queued(last.ID); !slices.Equal(got, []string{f.typ + ".issue.closed"}) || e.works() != 5 {
			t.Fatalf("the last of %d Works has %v queued, want the close", e.works(), got)
		}
	})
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
		if got := tracker.Branch(reopened); got != "agent/issue/"+f.key1 {
			t.Fatalf("the reopened issue's Work has the branch %s", got)
		}
		e.cancelWork(reopened.ID)
		for _, w := range []domain.Work{e.claimAgain(generation, generation+"/claim/2"), e.claimAgain(unowned, unowned)} {
			e.handBack(w, domain.WorkReady)
			key, _, _ := tracker.ParseIssueKey(w.CorrelationKeys[0].ExternalID)
			if got := tracker.Branch(w); got != "agent/issue/"+key {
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
			w := e.claimAgain("issue/"+key, "issue/"+key+"/claim/2")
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

		// Claimed by its new key and then by its first again, it is the last
		// Work's under whichever key that has.
		e.cancelWork(w.ID)
		e.cancelWork(e.claimAgain("issue/"+moved, "issue/"+moved).ID)
		w = e.claimAgain("issue/"+f.key2, "issue/"+f.key2+"/claim/3")
		e.handBack(w, domain.WorkReady)
		f.comment(moved, "Ada", "Once more.")
		e.sync()
		if got := e.queued(w.ID); !slices.Equal(got, []string{human}) {
			t.Fatalf("queued %v, want the comment on the issue claimed under two keys", got)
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
		w := e.claimAgain(key, key+"/claim/2")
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
