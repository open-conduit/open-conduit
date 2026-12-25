package github_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// watched is a pull request whose head h1 three entries watch, each with a
// webhook and a client of its own, all on one token.
type watched struct {
	t       *testing.T
	fake    *githubtest.Server
	pr      int
	entries []*gh.Ingress
	sources []extension.Source

	mu    sync.Mutex
	now   time.Time
	sent  int
	seen  [][]string // the check Events each entry observed, by type
	going []string   // the progress shown
}

func newWatched(t *testing.T) *watched {
	t.Helper()
	w := &watched{t: t, fake: githubtest.New(repo, "tok"), now: time.Date(2026, 10, 1, 9, 30, 0, 0, time.UTC)}
	t.Cleanup(w.fake.Close)
	w.pr = w.fake.OpenPull("Change", "", "feature", "h1", alice)
	cfg, err := gh.ParseConnection([]byte(`{"api_url":"` + w.fake.URL + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	budgets := gh.NewBudgets()
	for _, name := range []string{"builder", "reviewer", "merger"} {
		client, err := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: w.clock, Budgets: budgets})
		if err != nil {
			t.Fatal(err)
		}
		s, err := gh.ParseExtension([]byte(`{"namespace":"github/`+name+`","scope":"`+name+`","repo":"`+repo+`"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		w.entries = append(w.entries, gh.NewIngress(s, client, w.clock, gh.IngressOptions{Going: func(_ context.Context, checks []gh.ChecksPayload) {
			w.mu.Lock()
			defer w.mu.Unlock()
			for _, c := range checks {
				w.going = append(w.going, gh.ChecksProgress(c))
			}
		}}))
		w.sources = append(w.sources, extension.Source{Namespace: "github/" + name, ScopeID: domain.ID(name)})
		w.seen = append(w.seen, nil)
	}
	return w
}

// clock moves on a little each time it is read, as a real one does.
func (w *watched) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(time.Millisecond)
	return w.now
}

func (w *watched) wait(d time.Duration) { w.mu.Lock(); w.now = w.now.Add(d); w.mu.Unlock() }

// push gives entry i one webhook that came at.
func (w *watched) push(i int, event string, body []byte, at time.Time) {
	w.mu.Lock()
	w.sent++
	id := "d-" + strconv.Itoa(w.sent)
	w.mu.Unlock()
	d, err := gh.VerifyDelivery(secret, githubtest.Sign(secret, event, id, body), body, at)
	if err != nil {
		w.t.Error(err)
		return
	}
	res, err := w.entries[i].Push(context.Background(), w.sources[i], d)
	if err != nil {
		w.t.Errorf("push %s: %v", event, err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, o := range res.Observations {
		w.seen[i] = append(w.seen[i], strings.TrimPrefix(o.Event.Type, "github.checks."))
	}
}

// hook sends every entry its own webhook, a second after the last.
func (w *watched) hook(event string, body []byte) {
	w.wait(time.Second)
	for i := range w.entries {
		w.push(i, event, body, w.clock())
	}
}

// finish ends a job of a workflow run and sends its webhooks.
func (w *watched) finish(run int64, name, conclusion string) {
	w.fake.SetJob(run, name, "completed", conclusion)
	w.hook("check_run", w.fake.FinishedCheckHook("h1", name, w.pr))
}

// end ends a workflow run and sends its suite's webhooks.
func (w *watched) end(run int64, conclusion string) {
	w.fake.FinishRun(run, conclusion)
	w.hook("check_suite", w.fake.FinishedSuiteHook("h1", run, conclusion, w.pr))
}

// start starts a workflow run with these jobs going.
func (w *watched) start(workflow string, jobs ...string) int64 {
	run := w.fake.StartRun("h1", workflow, "pull_request")
	for _, name := range jobs {
		w.fake.SetJob(run, name, "in_progress", "")
	}
	return run
}

// counted is the requests made so far that GitHub counts: all but the 304s.
func (w *watched) counted() int { return len(w.fake.Requests()) - w.fake.NotModified() }

// results is each entry's last observed state, or "" while it has none.
func (w *watched) results() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, s := range w.seen {
		last := ""
		if len(s) > 0 {
			last = s[len(s)-1]
		}
		out = append(out, last)
	}
	return strings.Join(out, " ")
}

func (w *watched) want(result string) {
	w.t.Helper()
	if got := w.results(); got != strings.Join([]string{result, result, result}, " ") {
		w.t.Fatalf("the entries' last results: %q, want %q each", got, result)
	}
}

// How many checks a pull request has doesn't change what its CI costs, and
// nor do more entries on the token cost more than the reads one of them makes
// (#1598): three entries once spent a request and more on each check.
func TestFinishingChecksCostsAFewRequests(t *testing.T) {
	cost := func(checks int) int {
		w := newWatched(t)
		names := make([]string, checks)
		for i := range names {
			names[i] = "test-" + strconv.Itoa(i)
		}
		run := w.start("ci", names...)
		for _, name := range names {
			w.finish(run, name, "success")
		}
		w.end(run, "success")
		w.want("passed")
		t.Logf("%d checks, %d webhooks: %d requests, %d counted", checks, w.sent, len(w.fake.Requests()), w.counted())
		return w.counted()
	}
	few, many := cost(5), cost(50)
	if few != many || many > 8 {
		t.Fatalf("5 checks cost %d requests and 50 cost %d, want the same and no more than 8", few, many)
	}
}

// Running a suite's checks again costs no more than the first time.
func TestRunningChecksAgainCostsAFewRequests(t *testing.T) {
	w := newWatched(t)
	var names []string
	for i := range 20 {
		names = append(names, "test-"+strconv.Itoa(i))
	}
	run := w.start("ci", names...)
	again := func() int {
		before := w.counted()
		for _, name := range names {
			w.finish(run, name, "success")
		}
		w.end(run, "success")
		w.want("passed")
		return w.counted() - before
	}
	first := again()
	w.wait(5 * time.Minute)
	for _, name := range names {
		w.fake.SetJob(run, name, "in_progress", "")
	}
	if second := again(); second > first {
		t.Fatalf("20 checks cost %d requests, and %d when run again", first, second)
	}
}

// Whichever check finishes last, and whatever webhook says so, the result is
// observed at once by every entry.
func TestLastCheckIsNoticedHoweverItEnds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ci     func(w *watched)
		result string
	}{
		{"a check of no named PR, after the suite", func(w *watched) {
			w.fake.SetCheck("h1", "Analyze (go)", "in_progress", "")
			run := w.start("ci", "build", "test")
			w.finish(run, "build", "success")
			w.finish(run, "test", "success")
			w.end(run, "success")
			w.fake.SetCheck("h1", "Analyze (go)", "completed", "success")
			w.hook("check_run", w.fake.FinishedCheckHook("h1", "Analyze (go)"))
		}, "passed"},
		{"a commit status", func(w *watched) {
			w.fake.SetStatus("h1", "deploy", "pending", "")
			run := w.start("ci", "build")
			w.finish(run, "build", "success")
			w.end(run, "success")
			w.fake.SetStatus("h1", "deploy", "failure", "")
			w.hook("status", w.fake.StatusHook("h1", "deploy", "failure"))
		}, "failed"},
		{"an early failure", func(w *watched) {
			run := w.start("ci", "lint", "build", "test")
			w.finish(run, "lint", "failure")
			w.finish(run, "build", "success")
			w.finish(run, "test", "success")
		}, "failed"},
		{"jobs that start once others finish", func(w *watched) {
			run := w.start("ci", "build")
			w.finish(run, "build", "success")
			w.fake.SetJob(run, "test", "in_progress", "")
			w.fake.SetJob(run, "e2e", "in_progress", "")
			w.finish(run, "test", "success")
			w.finish(run, "e2e", "failure")
		}, "failed"},
		{"a newer run in place of one still going", func(w *watched) {
			w.finish(w.start("ci", "build", "lint"), "lint", "success")
			run := w.start("ci", "build", "lint")
			w.finish(run, "lint", "success")
			w.finish(run, "build", "success")
			w.end(run, "success")
		}, "passed"},
		// The older run's failure stands once the newer one has ended.
		{"a newer run that ends without the check", func(w *watched) {
			old := w.start("ci", "test (18)")
			next := w.start("ci")
			w.finish(old, "test (18)", "failure")
			w.finish(next, "test (20)", "success")
			w.end(next, "success")
		}, "failed"},
		{"a check run again under the same suite", func(w *watched) {
			run := w.start("ci", "build", "test")
			w.finish(run, "build", "success")
			w.finish(run, "test", "failure")
			w.end(run, "failure")
			w.wait(5 * time.Minute)
			w.fake.SetJob(run, "build", "in_progress", "")
			w.fake.SetJob(run, "test", "in_progress", "")
			w.finish(run, "build", "success")
			w.finish(run, "test", "success")
		}, "passed"},
		{"a suite, where one check's webhook was lost", func(w *watched) {
			run, other := w.start("ci", "build", "test"), w.start("docs", "links")
			w.finish(run, "build", "success")
			w.fake.SetJob(run, "test", "completed", "success")
			w.end(run, "success")
			w.finish(other, "links", "success")
		}, "passed"},
		{"a check, a minute after a webhook was lost", func(w *watched) {
			w.fake.SetCheck("h1", "coverage", "in_progress", "")
			run := w.start("ci", "build", "test")
			w.finish(run, "build", "success")
			w.fake.SetCheck("h1", "coverage", "completed", "success")
			w.wait(time.Minute)
			w.finish(run, "test", "success")
		}, "passed"},
		{"a webhook that doesn't say which check", func(w *watched) {
			w.finish(w.start("ci", "build", "test"), "build", "success")
			w.fake.SetCheck("h1", "test", "completed", "success")
			w.hook("check_run", w.fake.CheckRunHook("h1", w.pr))
		}, "passed"},
		{"a suite, with check runs refused", func(w *watched) {
			w.fake.RefuseCheckRuns(true)
			ci, docs := w.start("ci", "build", "test"), w.start("docs", "links")
			w.finish(ci, "build", "success")
			w.finish(docs, "links", "success")
			w.end(docs, "success")
			w.finish(ci, "test", "success")
			w.end(ci, "success")
		}, "passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWatched(t)
			tc.ci(w)
			w.want(tc.result)
		})
	}
}

// Entries hear of the same checks in different orders, and one that hears
// first of the last to finish still hears the result.
func TestEachEntryHearsTheResultInItsOwnOrder(t *testing.T) {
	w := newWatched(t)
	run := w.start("ci", "lint", "build", "test")
	w.finish(run, "lint", "success")
	hooks := map[string][]byte{}
	for _, name := range []string{"build", "test"} {
		w.fake.SetJob(run, name, "completed", "success")
		hooks[name] = w.fake.FinishedCheckHook("h1", name, w.pr)
	}
	w.push(0, "check_run", hooks["build"], w.clock())
	w.push(1, "check_run", hooks["test"], w.clock())
	w.push(2, "check_run", hooks["build"], w.clock())
	w.push(2, "check_run", hooks["test"], w.clock())
	w.push(1, "check_run", hooks["build"], w.clock())
	w.push(0, "check_run", hooks["test"], w.clock())
	w.want("passed")
}

// One webhook handed to every entry, as an App's is, is read for once.
func TestEntriesShareTheReadOfOneWebhook(t *testing.T) {
	w := newWatched(t)
	run := w.start("ci", "build")
	w.fake.SetJob(run, "build", "completed", "success")
	body, at := w.fake.FinishedCheckHook("h1", "build", w.pr), w.clock()
	w.push(0, "check_run", body, at)
	reads := func() (n int) {
		for _, r := range w.fake.Requests() {
			if strings.Contains(r, "/check-runs") {
				n++
			}
		}
		return n
	}
	first := reads()
	w.push(1, "check_run", body, at)
	w.push(2, "check_run", body, at)
	w.want("passed")
	if first != 1 || reads() != 1 {
		t.Fatalf("check runs were read %d times, then %d", first, reads())
	}
}

// A webhook that names one of a commit's two pull requests is read for that
// one alone, which doesn't answer another webhook that names neither. A read
// for both answers either.
func TestAReadOfOnePullDoesNotAnswerForAnother(t *testing.T) {
	w := newWatched(t)
	w.fake.OpenPull("Backport", "", "feature", "h1", alice)
	w.fake.SetCheck("h1", "build", "completed", "success")
	at := w.clock()
	w.push(0, "check_run", w.fake.FinishedCheckHook("h1", "build", w.pr), at)
	w.push(1, "check_run", w.fake.FinishedCheckHook("h1", "build"), at)
	w.push(2, "check_run", w.fake.FinishedCheckHook("h1", "build", w.pr), at)
	if len(w.seen[0]) != 1 || len(w.seen[1]) != 2 || len(w.seen[2]) != 2 {
		t.Fatalf("results observed: %v", w.seen)
	}
}

// Many webhooks at once, as a matrix of jobs ends, cost no more than one
// after another.
func TestABurstOfChecksCostsAFewRequests(t *testing.T) {
	w := newWatched(t)
	var names []string
	for i := range 30 {
		names = append(names, "test-"+strconv.Itoa(i))
	}
	run := w.start("ci", names...)
	var hooks [][]byte
	for _, name := range names {
		w.fake.SetJob(run, name, "completed", "success")
		hooks = append(hooks, w.fake.FinishedCheckHook("h1", name, w.pr))
	}
	at := w.clock()
	var wg sync.WaitGroup
	for _, body := range hooks {
		for i := range w.entries {
			wg.Add(1)
			go func() { defer wg.Done(); w.push(i, "check_run", body, at) }()
		}
	}
	wg.Wait()
	w.want("passed")
	t.Logf("%d webhooks: %d requests, %d counted", w.sent, len(w.fake.Requests()), w.counted())
	if w.counted() > 8 {
		t.Fatalf("%d webhooks cost %d requests", w.sent, w.counted())
	}
}

// A check that finishes while others go on shows in the progress of a wait,
// though nothing is read for it.
func TestProgressCountsChecksThatWereNotReadFor(t *testing.T) {
	w := newWatched(t)
	w.fake.SetStatus("h1", "deploy", "pending", "")
	run := w.start("ci", "lint", "build", "test")
	w.finish(run, "lint", "success")
	if got := w.results(); got != "pending  " {
		t.Fatalf("one of four checks finished: %q", got)
	}
	made := len(w.fake.Requests())
	w.going = nil
	w.finish(run, "build", "failure")
	w.fake.SetStatus("h1", "deploy", "success", "")
	w.hook("status", w.fake.StatusHook("h1", "deploy", "success"))
	if n := len(w.fake.Requests()) - made; n != 0 {
		t.Fatalf("%d requests while a check was still going", n)
	}
	if got := strings.Join(w.going, "; "); !strings.HasPrefix(got, "2 of 4 checks finished, 1 failed;") || !strings.HasSuffix(got, "; 3 of 4 checks finished, 1 failed") {
		t.Fatalf("progress: %s", got)
	}
	w.finish(run, "test", "success")
	w.want("failed")
}

// scan asks entry i for one page of a scan.
func (w *watched) scan(i int, scan extension.Scan) extension.Snapshot {
	w.t.Helper()
	scan.Source = w.sources[i]
	page, err := w.entries[i].Reconcile(context.Background(), scan)
	if err != nil {
		w.t.Fatal(err)
	}
	return page
}

// When little of the allowance is left the scans wait, and what is left goes
// to webhooks (#1598).
func TestScansLeaveTheLastOfTheAllowanceToWebhooks(t *testing.T) {
	w := newWatched(t)
	reset := w.clock().Add(30 * time.Minute).Truncate(time.Second)
	counter := &githubtest.Counter{Limit: 5000, Used: 1000, Reset: reset}
	w.fake.CountRequests(counter)
	first := w.scan(0, extension.Scan{})
	if !first.NotBefore.IsZero() {
		t.Fatalf("a scan waited with 4,000 requests left: %+v", first)
	}
	counter.Used = 4750 // 250 left, which is what 15 minutes are left alone for
	run := w.start("ci", "build")
	w.finish(run, "build", "success")
	w.want("passed")

	made := len(w.fake.Requests())
	next := extension.Scan{ScanID: first.ScanID, Cursor: first.NextCursor}
	put := w.scan(0, next)
	if wait := reset.Sub(put.NotBefore); wait < 14*time.Minute || wait > 15*time.Minute {
		t.Fatalf("the scan waits until %s before the counter starts again", wait)
	}
	if put.ScanID != next.ScanID || put.NextCursor != next.Cursor || put.Complete || len(put.Observations) != 0 {
		t.Fatalf("a page put off: %+v", put)
	}
	if fresh := w.scan(1, extension.Scan{}); fresh.NotBefore.IsZero() || fresh.ScanID == "" {
		t.Fatalf("another entry on the token didn't wait: %+v", fresh)
	}
	if n := len(w.fake.Requests()) - made; n != 0 {
		t.Fatalf("%d requests for scans that wait", n)
	}
	w.wait(put.NotBefore.Sub(w.clock()))
	if page := w.scan(0, next); !page.NotBefore.IsZero() || page.NextCursor == next.Cursor {
		t.Fatalf("the scan didn't go on when it said: %+v", page)
	}
}

// With none of the allowance left, a webhook that needs no read is accepted.
func TestWebhooksThatNeedNoReadAreAcceptedWithNoAllowance(t *testing.T) {
	w := newWatched(t)
	reset := w.clock().Add(30 * time.Minute).Truncate(time.Second)
	counter := &githubtest.Counter{Limit: 5000, Used: 4000, Reset: reset}
	w.fake.CountRequests(counter)
	run := w.start("ci", "lint", "build", "test")
	w.finish(run, "lint", "success")

	counter.Used = 5000
	_, _ = w.entries[0].Reconcile(context.Background(), extension.Scan{Source: w.sources[0]}) // meets the limit
	made := len(w.fake.Requests())
	w.hook("push", w.fake.PushHook("refs/heads/main", "a", "b", "README.md"))
	w.wait(2 * goingFor)
	w.finish(run, "build", "success") // while test is still going
	if n := len(w.fake.Requests()) - made; n != 0 {
		t.Fatalf("%d requests", n)
	}
	if got := w.going[len(w.going)-1]; got != "2 of 3 checks finished" {
		t.Fatalf("progress %q", got)
	}

	// The last check's result needs a read, so its webhook is refused, and
	// the host has the scan look for it.
	w.fake.SetJob(run, "test", "completed", "success")
	body := w.fake.FinishedCheckHook("h1", "test", w.pr)
	d, err := gh.VerifyDelivery(secret, githubtest.Sign(secret, "check_run", "d-last", body), body, w.clock())
	if err != nil {
		t.Fatal(err)
	}
	var limit *gh.RateLimitError
	if _, err := w.entries[0].Push(context.Background(), w.sources[0], d); !errors.As(err, &limit) || !limit.Until.Equal(reset) {
		t.Fatalf("the last check, with nothing to read it with: %v", err)
	}
}

// goingFor is longer than a commit goes without being read again.
const goingFor = time.Minute
