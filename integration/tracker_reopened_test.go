package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// reopenIssue closes an issue and opens it again a minute later, and returns
// the external ID of the generation that starts.
func (e *trEnv) reopenIssue(key string) string { return e.reopenIssueTo(key, e.f.open) }

// reopenIssueTo is reopenIssue with the status the issue is opened in.
func (e *trEnv) reopenIssueTo(key, status string) string {
	e.clock.Add(time.Minute)
	e.f.move(key, e.f.done)
	e.clock.Add(time.Minute)
	e.f.move(key, status)
	return tracker.IssueKey(key, "reopen-"+strconv.FormatInt(e.clock.Now().Unix(), 10))
}

// handBack has a Work's agent take a turn on what is queued.
func (e *trEnv) handBack(w domain.Work, state domain.WorkState) {
	e.t.Helper()
	e.finishAttempt(e.startAttempt(w.ID), state, nil)
}

// closes are the closes accepted for an issue generation.
func (e *trEnv) closes(external string) (out []tracker.IssuePayload) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		out = nil
		events, err := tx.CorrelationEvents(domain.CorrelationKey{Source: e.f.ns, ExternalID: external}, 0, 0)
		if err != nil {
			return err
		}
		for _, a := range events {
			if a.Event.Type == e.f.typ+".issue.closed" {
				var p tracker.IssuePayload
				if err := json.Unmarshal(a.Event.Data.Data, &p); err != nil {
					return err
				}
				out = append(out, p)
			}
		}
		return nil
	})
	return out
}

// An issue closed and reopened between two scans, with no webhook, is over for
// the Work that had it: that Work hears one close, whatever happens to the
// issue afterwards, and the reopened issue has Work of its own.
func TestTrackerReopenedBetweenScansClosesItsFirstWork(t *testing.T) {
	for name, fake := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, fake, false)
			f := e.f
			closed := []string{f.typ + ".issue.closed"}
			f.addIssue(f.key1, "Header wobbles", f.open)
			// Others, so the scan takes several pages.
			f.addIssue(f.key2, "Another", f.open)
			f.addIssue(f.key3, "A third", f.open)
			e.sync()
			first, ok := e.workFor("issue/" + f.key1)
			if !ok {
				t.Fatal("no Work")
			}
			e.handBack(first, domain.WorkReady)

			second := e.reopenIssue(f.key1)
			reopened := e.clock.Now()
			e.sync()
			if q := e.queued(first.ID); !slices.Equal(q, closed) {
				t.Fatalf("the first Work has %v queued, want its close", q)
			}
			if got := e.closes("issue/" + f.key1); len(got) != 1 || got[0].State != "closed" || got[0].ReopenedAt == nil || !got[0].ReopenedAt.Equal(reopened) {
				t.Fatalf("the close says %+v, want one that says it was reopened at %s", got, reopened)
			}
			w2, ok := e.workFor(second)
			if q := e.queued(w2.ID); !ok || w2.ID == first.ID || !slices.Equal(q, []string{f.typ + ".issue.open"}) {
				t.Fatalf("the reopened issue's Work has %v queued", q)
			}
			if w, _ := e.workFor("issue/" + f.key1); w.Display == nil || w.Display.Title != "Header wobbles" {
				t.Fatalf("the first Work is now shown as %+v", w.Display)
			}

			// Told once, however the issue changes and whatever restarts.
			e.handBack(first, domain.WorkReady)
			e.sync()
			f.comment(f.key1, "Ada", "still wobbling")
			e.reopen()
			e.sync()
			if q := e.queued(first.ID); len(q) != 0 {
				t.Fatalf("the first Work was told again: %v", q)
			}
			if again := e.reconcile(e.source); again != 0 {
				t.Fatalf("an unchanged scan accepted %d", again)
			}

			// It happens again before either has finished: only the generation
			// that ended since is news.
			e.handBack(w2, domain.WorkReady)
			third := e.reopenIssue(f.key1)
			e.sync()
			if q := e.queued(first.ID); len(q) != 0 {
				t.Fatalf("the first Work was told of a later close: %v", q)
			}
			if q := e.queued(w2.ID); !slices.Equal(q, closed) {
				t.Fatalf("the second Work has %v queued, want its close", q)
			}
			if _, ok := e.workFor(third); !ok || e.works() != 5 {
				t.Fatalf("%d Works, want one for each of the three generations and the two other issues", e.works())
			}
		})
	}
}

// An issue closed and reopened more than once between two scans ended for the
// Work that had it the first time, though the scan never saw what followed.
func TestTrackerReopenedTwiceBetweenScans(t *testing.T) {
	for name, fake := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, fake, false)
			f := e.f
			f.addIssue(f.key1, "Header wobbles", f.open)
			e.sync()
			first, _ := e.workFor("issue/" + f.key1)
			e.handBack(first, domain.WorkReady)
			between := e.reopenIssue(f.key1)
			last := e.reopenIssue(f.key1)
			e.sync()
			if q := e.queued(first.ID); !slices.Equal(q, []string{f.typ + ".issue.closed"}) {
				t.Fatalf("the first Work has %v queued, want its close", q)
			}
			if _, ok := e.workFor(last); !ok || e.works() != 2 || len(e.closes(between)) != 0 {
				t.Fatalf("%d Works and %d closes of the generation nobody worked on", e.works(), len(e.closes(between)))
			}
		})
	}
}

// Work a scan or a webhook has told of the close isn't told again once the
// issue is reopened, and finished Work gets nothing, whether or not it was.
func TestTrackerReopenedIssueTellsOnlyWorkThatMissedTheClose(t *testing.T) {
	for name, fake := range trackerKinds() {
		for how, c := range map[string]struct {
			told  func(e *trEnv)
			state domain.WorkState
		}{
			"told by a scan": {func(e *trEnv) { e.sync() }, domain.WorkReady},
			"told by a webhook": {func(e *trEnv) {
				hook, _ := json.Marshal(tracker.Hook{ID: "d1", Event: "issue", Issues: []string{e.f.key1}})
				if _, err := e.ingress.Push(context.Background(), e.source, extension.Delivery{ID: "d1", ReceivedAt: e.clock.Now(),
					ContentType: tracker.DeliveryContentType(e.f.typ), Body: hook}); err != nil {
					e.t.Fatal(err)
				}
				e.route()
			}, domain.WorkReady},
			"finished": {nil, domain.WorkCompleted},
			"failed":   {nil, domain.WorkFailed},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				e := newTrackerEnv(t, fake, false)
				f := e.f
				f.addIssue(f.key1, "Header wobbles", f.open)
				e.sync()
				first, _ := e.workFor("issue/" + f.key1)
				e.handBack(first, c.state)
				want := 0
				e.clock.Add(time.Minute)
				f.move(f.key1, f.done)
				if c.told != nil {
					want = 1
					c.told(e)
					if q := e.queued(first.ID); !slices.Equal(q, []string{f.typ + ".issue.closed"}) {
						t.Fatalf("queued %v, want the close", q)
					}
					e.handBack(first, c.state)
				}
				e.clock.Add(time.Minute)
				f.move(f.key1, f.open)
				for range 2 {
					e.sync()
					if q := e.queued(first.ID); len(q) != 0 {
						t.Fatalf("the first Work has %v queued", q)
					}
				}
				if got := e.closes("issue/" + f.key1); len(got) != want {
					t.Fatalf("%d closes accepted, want %d", len(got), want)
				}
				if n := e.works(); n != 2 {
					t.Fatalf("%d Works, want the reopened issue to have its own", n)
				}
			})
		}
	}
}

// The Work hears that its issue closed though the reopened issue isn't the
// entry's to claim: it carries a skip label, or it was moved out of the
// entry's teams or projects first.
func TestTrackerReopenedIssueNobodyClaimsClosesItsFirstWork(t *testing.T) {
	for name, fake := range trackerKinds() {
		for _, moved := range []bool{false, true} {
			t.Run(name+"/moved="+strconv.FormatBool(moved), func(t *testing.T) {
				e := newTrackerEnv(t, fake, false)
				f := e.f
				f.addIssue(f.key1, "Header wobbles", f.open)
				e.sync()
				first, _ := e.workFor("issue/" + f.key1)
				e.handBack(first, domain.WorkReady)
				key := f.key1
				if moved {
					key = "OPS-70"
					e.clock.Add(time.Minute)
					f.relocate(f.key1, key)
				} else if err := e.service.EditLabels(context.Background(), key, []string{"backlog"}, nil); err != nil {
					t.Fatal(err)
				}
				e.reopenIssue(key)
				e.sync()
				if q := e.queued(first.ID); !slices.Equal(q, []string{f.typ + ".issue.closed"}) {
					t.Fatalf("the first Work has %v queued, want its close", q)
				}
				e.handBack(first, domain.WorkReady)
				e.sync()
				if q, n := e.queued(first.ID), e.works(); len(q) != 0 || n != 1 {
					t.Fatalf("%v queued and %d Works, want nothing more", q, n)
				}
			})
		}
	}
}

// Work claimed by hand once the issue was reopened didn't miss the close, on
// the key a claim gives it now or on the first generation's, which a claim could
// name when it was an Event the operator sent.
func TestTrackerClaimOfAReopenedIssueIsNotToldItClosed(t *testing.T) {
	for name, claim := range map[string]func(e *trEnv, generation string) string{
		"now": func(e *trEnv, generation string) string {
			e.claimAgain(e.f.key1, generation)
			return generation
		},
		"by an earlier version": func(e *trEnv, _ string) string {
			f, key := e.f, "issue/"+e.f.key1
			if _, _, err := e.ingress.Accept(context.Background(), domain.ID(f.scope), domain.Event{ID: "claim", DeliveryID: "claim", Source: extension.ActionSource,
				Type: f.typ + tracker.SuffixClaimRequested, OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now(), CorrelationKey: &domain.CorrelationKey{Source: f.ns, ExternalID: key},
				Data: domain.Payload{Schema: f.typ + ".issue.v1", Data: json.RawMessage(`{}`)}}); err != nil {
				e.t.Fatal(err)
			}
			e.route()
			return key
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachTracker(t, false, func(t *testing.T, e *trEnv) {
				f := e.f
				f.addIssue(f.key1, "Header wobbles", f.open, "backlog")
				generation := e.reopenIssue(f.key1)
				e.sync()
				e.clock.Add(time.Minute)
				w, ok := e.workFor(claim(e, generation))
				if !ok {
					t.Fatal("not claimed")
				}
				e.handBack(w, domain.WorkReady)
				e.sync()
				if q := e.queued(w.ID); len(q) != 0 {
					t.Fatalf("queued %v", q)
				}
			})
		})
	}
}
