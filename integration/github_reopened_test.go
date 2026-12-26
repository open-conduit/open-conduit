package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/storage"
)

var issueClosed = []string{gh.TypeIssueClosed}

// reopenIssue closes an issue and opens it again, and returns the external ID
// of the generation that starts.
func (e *ghEnv) reopenIssue(n int) string {
	e.fake.CloseIssue(n, "completed")
	return gh.IssueKey(n, "reopen-"+strconv.FormatInt(e.fake.ReopenIssue(n), 10))
}

// handBack has a Work's agent take a turn on what is queued.
func (e *toolsEnv) handBack(w domain.Work, state domain.WorkState) {
	e.t.Helper()
	e.finishAttempt(e.startAttempt(w.ID), state, nil)
}

// pass moves on both the daemon's clock and GitHub's.
func (e *ghEnv) pass(d time.Duration) {
	e.clock.Add(d)
	e.fake.Advance(d)
}

// closes are the closes accepted for an issue generation.
func (e *toolsEnv) closes(external string) (out []gh.IssuePayload) {
	e.t.Helper()
	for _, a := range e.events() {
		if k := a.Event.CorrelationKey; a.Event.Type != gh.TypeIssueClosed || k == nil || k.ExternalID != external {
			continue
		}
		var p gh.IssuePayload
		if err := json.Unmarshal(a.Event.Data.Data, &p); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// issueWorks is how many Works the issue n has had, in all its generations.
func (e *toolsEnv) issueWorks(n int) (count int) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		count = 0
		works, err := tx.ListWorks()
		for _, w := range works {
			if slices.ContainsFunc(w.CorrelationKeys, func(k domain.CorrelationKey) bool {
				number, _, ok := gh.ParseIssueKey(k.ExternalID)
				return ok && number == n
			}) {
				count++
			}
		}
		return err
	})
	return count
}

// An issue closed and reopened between two scans, with no webhook, is over for
// the Work that had it: that Work hears one close, whatever happens to the
// issue afterwards, and the reopened issue has Work of its own.
func TestGitHubReopenedBetweenScansClosesItsFirstWork(t *testing.T) {
	e := newToolsEnv(t)
	n, first := e.claim("Header wobbles", "", "bug")
	e.handBack(first, domain.WorkReady)

	second := e.reopenIssue(n)
	reopened := e.fake.Now()
	e.sync()
	if q := e.queued(first.ID); !slices.Equal(q, issueClosed) {
		t.Fatalf("the first Work has %v queued, want its close", q)
	}
	if got := e.closes(gh.IssueKey(n, "")); len(got) != 1 || got[0].State != "closed" || got[0].Number != n || got[0].ReopenedAt == nil || !got[0].ReopenedAt.Equal(reopened) {
		t.Fatalf("the close says %+v, want one that says it was reopened at %s", got, reopened)
	}
	w2, ok := e.workFor(second)
	if !ok || w2.ID == first.ID {
		t.Fatal("the reopened issue has no Work of its own")
	}
	if q := e.queued(w2.ID); !slices.Equal(q, []string{gh.TypeIssueOpen}) {
		t.Fatalf("the reopened issue's Work has %v queued", q)
	}
	if w := e.work(first.ID); w.Display == nil || w.Display.Title != "Header wobbles" {
		t.Fatalf("the first Work is now shown as %+v", w.Display)
	}

	// Told once, however the issue changes and whatever restarts.
	e.handBack(first, domain.WorkReady)
	e.sync()
	e.fake.AddComment(n, ghAlice, "still wobbling")
	e.fake.SetLabels(n, "bug", "urgent")
	e.ghEnv.reopen()
	e.compose()
	e.sync()
	if q := e.queued(first.ID); len(q) != 0 {
		t.Fatalf("the first Work was told again: %v", q)
	}
	if again := e.reconcile(); len(again.Accepted) != 0 || e.countType("core.ingress.absent") != 0 {
		t.Fatalf("an unchanged scan accepted %d, and %d items read as gone", len(again.Accepted), e.countType("core.ingress.absent"))
	}

	// It happens again before either has finished: only the generation that
	// ended since is news.
	e.handBack(w2, domain.WorkReady)
	third := e.reopenIssue(n)
	e.sync()
	if q := e.queued(first.ID); len(q) != 0 {
		t.Fatalf("the first Work was told of a later close: %v", q)
	}
	if q := e.queued(w2.ID); !slices.Equal(q, issueClosed) {
		t.Fatalf("the second Work has %v queued, want its close", q)
	}
	if _, ok := e.workFor(third); !ok || e.issueWorks(n) != 3 {
		t.Fatalf("%d Works, want one for each of the three generations", e.issueWorks(n))
	}
}

// Work parked on something else is woken by the close it missed, as it is by
// one that is seen.
func TestGitHubReopenedBetweenScansWakesParkedWork(t *testing.T) {
	e := newToolsEnv(t)
	n, first := e.claim("Header wobbles", "", "bug")
	a := e.start(first.ID)
	e.must(a, gh.OpWait, "park", map[string]any{"until": e.later(), "reason": "Paused."})
	e.finish(a, handoff("review"))
	e.sync()
	if got := e.work(first.ID); got.State != domain.WorkWaiting {
		t.Fatalf("not parked: %v", got.State)
	}
	e.reopenIssue(n)
	e.sync()
	if got, q := e.work(first.ID), e.queued(first.ID); got.State != domain.WorkReady || !slices.Equal(q, issueClosed) {
		t.Fatalf("the parked Work is %s with %v queued, want it woken by its close", got.State, q)
	}
}

// An issue closed and reopened more than once between two scans ended for the
// Work that had it the first time, though the scan never saw what followed. So
// did one that is closed again by the time of the scan.
func TestGitHubReopenedMoreThanOnceBetweenScans(t *testing.T) {
	for name, closedAgain := range map[string]bool{"open": false, "closed again": true} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n, first := e.claim("Header wobbles", "", "bug")
			e.handBack(first, domain.WorkReady)
			between := e.reopenIssue(n)
			last, works := e.reopenIssue(n), 2
			if closedAgain {
				e.fake.CloseIssue(n, "completed")
				works = 1
			}
			for range 2 {
				e.sync()
				if q := e.queued(first.ID); !slices.Equal(q, issueClosed) {
					t.Fatalf("the first Work has %v queued, want its close", q)
				}
			}
			if _, ok := e.workFor(last); ok == closedAgain || e.issueWorks(n) != works || len(e.closes(between)) != 0 {
				t.Fatalf("%d Works, want %d, and %d closes of the generation nobody worked on", e.issueWorks(n), works, len(e.closes(between)))
			}
		})
	}
}

// Work a scan or a webhook has told of the close isn't told again once the
// issue is reopened, and finished Work gets nothing, whether or not it was.
func TestGitHubReopenedIssueTellsOnlyWorkThatMissedTheClose(t *testing.T) {
	for name, c := range map[string]struct {
		told  func(e *toolsEnv, n int)
		state domain.WorkState
	}{
		"told by a scan":    {func(e *toolsEnv, _ int) { e.sync() }, domain.WorkReady},
		"told by a webhook": {func(e *toolsEnv, n int) { e.hook("issues", "d-close", e.fake.IssuesHook("closed", n)) }, domain.WorkReady},
		"finished":          {nil, domain.WorkCompleted},
		"failed":            {nil, domain.WorkFailed},
		"cancelled":         {nil, domain.WorkCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n, first := e.claim("Header wobbles", "", "bug")
			e.handBack(first, c.state)
			want := 0
			e.fake.CloseIssue(n, "completed")
			if c.told != nil {
				want = 1
				c.told(e, n)
				if q := e.queued(first.ID); !slices.Equal(q, issueClosed) {
					t.Fatalf("queued %v, want the close", q)
				}
				e.handBack(first, c.state)
			}
			e.fake.ReopenIssue(n)
			for range 2 {
				e.sync()
				if q := e.queued(first.ID); len(q) != 0 {
					t.Fatalf("the first Work has %v queued", q)
				}
			}
			if got := e.closes(gh.IssueKey(n, "")); len(got) != want {
				t.Fatalf("%d closes accepted, want %d", len(got), want)
			}
			if got := e.issueWorks(n); got != 2 {
				t.Fatalf("%d Works, want the reopened issue to have its own", got)
			}
		})
	}
}

// A webhook of the close that comes only once the issue is open again, as one
// GitHub sends again after an outage does, is of the generation that ended. The
// reopened issue's Work isn't told its issue closed, and the first Work is told
// once, whichever of the webhook and the scan comes first.
func TestGitHubCloseDeliveredAfterTheReopening(t *testing.T) {
	for name, scanFirst := range map[string]bool{"before the scan": false, "after the scan": true} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n, first := e.claim("Header wobbles", "", "bug")
			e.handBack(first, domain.WorkReady)
			e.fake.CloseIssue(n, "completed")
			late := e.fake.IssuesHook("closed", n)
			second := gh.IssueKey(n, "reopen-"+strconv.FormatInt(e.fake.ReopenIssue(n), 10))
			e.hook("issues", "d-reopened", e.fake.IssuesHook("reopened", n))
			w2, ok := e.workFor(second)
			if !ok {
				t.Fatal("the reopened issue has no Work")
			}
			if scanFirst {
				e.sync()
			}
			e.hook("issues", "d-closed", late)
			e.sync()
			if q := e.queued(w2.ID); !slices.Equal(q, []string{gh.TypeIssueOpen}) {
				t.Fatalf("the reopened issue's Work has %v queued", q)
			}
			if q := e.queued(first.ID); !slices.Equal(q, issueClosed) {
				t.Fatalf("the first Work has %v queued, want one close", q)
			}
		})
	}
}

// An issue that is reopened just after a scan has listed it as closed gives one
// close, of the generation that ended.
func TestGitHubReopenedWhileAScanReadsIt(t *testing.T) {
	e := newToolsEnv(t)
	n, first := e.claim("Header wobbles", "", "bug")
	e.handBack(first, domain.WorkReady)
	e.fake.CloseIssue(n, "completed")
	cfg, err := gh.ParseConnection([]byte(`{"api_url":"` + e.fake.URL + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	reopened := false
	transport := beforeRequest(func(r *http.Request) {
		if !reopened && strings.HasSuffix(r.URL.Path, "/issues/"+itoa(n)+"/events") {
			reopened = true
			e.fake.ReopenIssue(n)
		}
	})
	client, err := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: e.clock.Now, HTTP: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	in := gh.NewIngress(e.settings, client, e.clock.Now, gh.IngressOptions{Store: e.store})
	scan := extension.Scan{Source: extension.Source{Namespace: ghNS, ScopeID: ghScope}}
	var closes []string
	for complete := false; !complete; {
		page, err := in.Reconcile(context.Background(), scan)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range page.Observations {
			if o.Event.Type == gh.TypeIssueClosed {
				closes = append(closes, o.Event.CorrelationKey.ExternalID)
			}
		}
		if complete = page.Complete; !complete && page.NextCursor == "" {
			t.Fatalf("partial scan: %+v", page)
		}
		scan.ScanID, scan.Cursor, scan.Checkpoint = page.ScanID, page.NextCursor, page.Checkpoint
	}
	if !reopened || !slices.Equal(closes, []string{gh.IssueKey(n, "")}) {
		t.Fatalf("reopened %v, closes %v, want one of the first generation", reopened, closes)
	}
}

// beforeRequest is a transport that calls itself before each request.
type beforeRequest func(*http.Request)

func (f beforeRequest) RoundTrip(r *http.Request) (*http.Response, error) {
	f(r)
	return http.DefaultTransport.RoundTrip(r)
}

// Work that an old webhook starts on a generation that is already over has the
// issue no longer than the Work before it did, so it hears the close too.
func TestGitHubOpeningDeliveredAfterTheReopening(t *testing.T) {
	e := newToolsEnv(t)
	n := e.fake.OpenIssue("Header wobbles", "", ghAlice, "bug")
	late := e.fake.IssuesHook("opened", n)
	second := e.reopenIssue(n)
	e.pass(time.Hour)
	e.hook("issues", "d-opened", late)
	first, ok := e.workFor(gh.IssueKey(n, ""))
	if !ok {
		t.Fatal("the late webhook started no Work")
	}
	e.handBack(first, domain.WorkReady)
	e.sync()
	if q := e.queued(first.ID); !slices.Equal(q, issueClosed) {
		t.Fatalf("the first Work has %v queued, want its close", q)
	}
	if _, ok := e.workFor(second); !ok {
		t.Fatal("the reopened issue has no Work")
	}
}

// The Work hears that its issue closed though the reopened issue isn't claimed.
func TestGitHubReopenedIssueNobodyClaimsClosesItsFirstWork(t *testing.T) {
	e := newToolsEnv(t)
	n, first := e.claim("Header wobbles", "", "bug")
	e.handBack(first, domain.WorkReady)
	e.fake.SetLabels(n, "bug", "backlog")
	e.reopenIssue(n)
	e.sync()
	if q := e.queued(first.ID); !slices.Equal(q, issueClosed) {
		t.Fatalf("the first Work has %v queued, want its close", q)
	}
	e.handBack(first, domain.WorkReady)
	e.sync()
	if q, works := e.queued(first.ID), e.issueWorks(n); len(q) != 0 || works != 1 {
		t.Fatalf("%v queued and %d Works, want nothing more", q, works)
	}
}

// Work claimed by hand once the issue was reopened didn't miss the close, on
// the key a claim gives it now or on the first generation's, which every claim
// had before claims were of the current generation.
func TestGitHubClaimOfAReopenedIssueIsNotToldItClosed(t *testing.T) {
	for name, claim := range map[string]func(e *toolsEnv, n int, generation string) string{
		"now": func(e *toolsEnv, n int, generation string) string {
			if _, err := e.claimAction(n, "claim"); err != nil {
				e.t.Fatal(err)
			}
			return generation
		},
		"by an earlier version": func(e *toolsEnv, n int, _ string) string {
			key := gh.IssueKey(n, "")
			if _, _, err := e.ingress.Accept(context.Background(), ghScope, domain.Event{ID: "claim", DeliveryID: "claim", Source: extension.ActionSource,
				Type: gh.TypeClaimRequested, OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now(),
				CorrelationKey: &domain.CorrelationKey{Source: ghNS, ExternalID: key}}); err != nil {
				e.t.Fatal(err)
			}
			e.route()
			return key
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n := e.fake.OpenIssue("Header wobbles", "", ghAlice, "bug", "backlog")
			generation := e.reopenIssue(n)
			e.sync()
			e.pass(time.Hour)
			w, ok := e.workFor(claim(e, n, generation))
			if !ok {
				t.Fatal("not claimed")
			}
			e.handBack(w, domain.WorkReady)
			e.sync()
			if q := e.queued(w.ID); len(q) != 0 {
				t.Fatalf("queued %v", q)
			}

			// It does hear the next close, which is its own.
			if w.CorrelationKeys[0].ExternalID == generation {
				e.reopenIssue(n)
				e.sync()
				if q := e.queued(w.ID); !slices.Equal(q, issueClosed) {
					t.Fatalf("queued %v, want its close", q)
				}
			}
		})
	}
}

// Work claimed by hand after the first had ended has the issue as the first
// did, under a key of its own, so it is the one that hears the close.
func TestGitHubReopenedIssueClosesTheWorkThatClaimedItAgain(t *testing.T) {
	e := newToolsEnv(t)
	n, first := e.claim("Header wobbles", "", "bug")
	e.cancelWork(first.ID)
	again := e.claimAgain(n, gh.IssueKey(n, "")+"/claim/2")
	e.handBack(again, domain.WorkReady)
	e.reopenIssue(n)
	for range 2 {
		e.sync()
		if q := e.queued(again.ID); !slices.Equal(q, issueClosed) {
			t.Fatalf("the Work that claimed the issue again has %v queued, want its close", q)
		}
	}
	if q := e.queued(first.ID); len(q) != 0 {
		t.Fatalf("the cancelled Work has %v queued", q)
	}
}
