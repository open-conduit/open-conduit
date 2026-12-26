package github

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/storage"
)

// keptStore is a store of extension state alone.
type keptStore map[string][]byte

type keptTx struct {
	storage.Tx
	kv keptStore
}

func (s keptStore) Transact(ctx context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(keptTx{kv: s})
}

func (t keptTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.kv[ns+"/"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}

func (t keptTx) Put(ns, key string, value []byte) error {
	t.kv[ns+"/"+key] = value
	return nil
}

func (t keptTx) Delete(ns, key string) error {
	delete(t.kv, ns+"/"+key)
	return nil
}

// lossy is one entry whose own webhook reaches a listener that notes the GUID
// of each delivery it is given and answers code.
type lossy struct {
	t     *testing.T
	fake  *githubtest.Server
	clock *clock
	store keptStore
	url   string
	mu    sync.Mutex // of got: tries sent again together arrive in any order
	got   []string
	code  int
	s     Settings
	x     *Extension
	log   bytes.Buffer // of every daemon
}

func newLossy(t *testing.T, manage bool) *lossy {
	t.Helper()
	l := &lossy{t: t, fake: githubtest.New("octo/widgets", "tok"), code: http.StatusAccepted, store: keptStore{},
		s: Settings{Namespace: "github/eng/widgets", Repo: "octo/widgets", WebhookSecret: "hook", ManageWebhook: manage}}
	t.Cleanup(l.fake.Close)
	l.clock = &clock{t: l.fake.Now()}
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if r.Header.Get("X-GitHub-Event") != "ping" {
			l.got = append(l.got, r.Header.Get("X-GitHub-Delivery"))
		}
		w.WriteHeader(l.code)
	}))
	t.Cleanup(listener.Close)
	l.url = listener.URL
	l.fake.SendHooks(listener.Client())
	l.start()
	return l
}

// start begins a daemon on the same store, with no memory of the last one.
func (l *lossy) start() {
	client := tokenClient(l.t, l.fake, l.clock, "tok")
	l.x = New()
	l.x.host = inproc.Host{Now: l.clock.now, Store: l.store, Log: slog.New(slog.NewTextHandler(&l.log, nil)), Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{"hook": "hook-secret"}, nil
	}}
	l.x.own.entries[l.s.Namespace] = &entry{name: "github/eng/widgets", scope: "eng", client: client, ingress: NewIngress(l.s, client, l.clock.now, IngressOptions{})}
	l.x.own.public = l.url
	l.pass(0)
	l.pass(hookPingWait)
}

// pass runs the webhooks task d later and returns when it asks to run next.
func (l *lossy) pass(d time.Duration) inproc.TaskPlan {
	l.t.Helper()
	l.clock.add(d)
	l.fake.Advance(d)
	plan, err := l.x.planHooks(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	l.fake.HooksSent()
	return plan
}

func (l *lossy) deliver(guid string) {
	l.fake.Deliver("issues", guid, []byte(`{"action":"opened"}`))
}

// after moves both clocks on, with no pass.
func (l *lossy) after(d time.Duration) {
	l.fake.Advance(d)
	l.clock.add(d)
}

// lose makes n deliveries a second apart that don't get through, and returns
// their GUIDs.
func (l *lossy) lose(name string, n int) (guids []string) {
	l.fake.LoseHooks(http.StatusBadGateway)
	defer l.fake.LoseHooks(0)
	for i := range n {
		guids = append(guids, fmt.Sprintf("%s-%04d", name, i))
		l.after(time.Second)
		l.deliver(guids[i])
	}
	return guids
}

// arrive makes n deliveries a second apart that get through, and forgets them.
func (l *lossy) arrive(n int) {
	for i := range n {
		l.after(time.Second)
		l.deliver(fmt.Sprintf("arrived-%d-%d", l.clock.now().Unix(), i))
	}
	l.mu.Lock()
	l.got = nil
	l.mu.Unlock()
}

// reads counts the pages of the hook's deliveries asked for, but for the looks
// at the newest alone.
func (l *lossy) reads() (n int) {
	for _, r := range l.fake.Requests() {
		if strings.HasPrefix(r, "GET ") && strings.Contains(r, "/deliveries?per_page=100") {
			n++
		}
	}
	return n
}

func (l *lossy) item() string { return l.x.hookItems(func(_, _ string) {})[l.s.Namespace] }

// tries counts the tries GitHub made to deliver guid.
func (l *lossy) tries(guid string) (n int) {
	for _, t := range l.fake.Hooks()[0].Tries {
		if t.GUID == guid {
			n++
		}
	}
	return n
}

func (l *lossy) want(guids ...string) {
	l.t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if got := slices.Sorted(slices.Values(l.got)); !slices.Equal(got, slices.Sorted(slices.Values(guids))) {
		l.t.Fatalf("the daemon was given %v, want %v", got, guids)
	}
}

// What didn't get through is sent again once, whatever became of it then, and
// what did is left alone.
func TestLostDeliveriesAreSentAgainOnce(t *testing.T) {
	l := newLossy(t, true)
	l.deliver("arrived")
	l.fake.LoseHooks(http.StatusBadGateway)
	l.deliver("lost-1")
	l.fake.LoseHooks(http.StatusGatewayTimeout)
	l.deliver("lost-2")
	l.fake.LoseHooks(0)
	l.deliver("after")
	l.want("arrived", "after")
	l.pass(hookCheckEvery)
	l.want("arrived", "after", "lost-1", "lost-2")
	if item := l.item(); !strings.Contains(item, "; 2 failed deliveries sent again, the last at 2026-10-01T") {
		t.Fatalf("doctor: %q", item)
	}

	// One lost again isn't tried a third time, by this daemon or the next.
	l.fake.LoseHooks(http.StatusBadGateway)
	l.deliver("cursed")
	l.fake.LoseHooks(0)
	l.deliver("fine")
	l.code = http.StatusServiceUnavailable
	l.pass(hookCheckEvery)
	l.code = http.StatusAccepted
	if l.tries("cursed") != 2 {
		t.Fatalf("a lost delivery was tried %d times, want 2", l.tries("cursed"))
	}
	for range 3 {
		l.pass(hookCheckEvery)
	}
	l.start()
	l.pass(hookCheckEvery)
	if l.tries("cursed") != 2 || l.tries("lost-1") != 2 || l.tries("arrived") != 1 {
		t.Fatalf("tries: cursed %d, lost-1 %d, arrived %d, want 2, 2 and 1", l.tries("cursed"), l.tries("lost-1"), l.tries("arrived"))
	}
}

// Deliveries that found the daemon stopped are sent again by the next one,
// which reads on from where the last had got to, however long ago that was.
func TestDeliveriesLostWhileStoppedAreSentAgain(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	l.fake.LoseHooks(http.StatusBadGateway)
	l.deliver("while-down")
	l.fake.LoseHooks(0)
	l.fake.Advance(5 * time.Hour)
	l.clock.add(5 * time.Hour)
	l.want()
	l.start()
	l.want("while-down")
}

// The one time a delivery is sent again isn't spent on a URL that reaches
// nobody: while the newest try failed, a ping says whether it does yet.
func TestLostDeliveriesWaitForTheURLToAnswer(t *testing.T) {
	l := newLossy(t, true)
	l.fake.LoseHooks(http.StatusBadGateway)
	l.deliver("lost")
	for range 3 {
		l.pass(hookCheckEvery)
		l.pass(hookPingWait)
	}
	if l.tries("lost") != 1 {
		t.Fatalf("sent again %d times while the URL reached nobody", l.tries("lost")-1)
	}
	l.fake.LoseHooks(0)
	l.pass(hookCheckEvery) // a ping
	l.want()
	l.pass(hookPingWait)
	l.want("lost")
}

// A delivery the daemon answered for good is not sent again: another try would
// be answered the same.
func TestRefusedDeliveriesAreNotSentAgain(t *testing.T) {
	l := newLossy(t, true)
	l.code = http.StatusMisdirectedRequest
	l.deliver("misrouted")
	l.code = http.StatusAccepted
	l.pass(hookCheckEvery)
	l.want("misrouted")
}

// A long outage is made up for a batch a minute, oldest first, and a daemon
// that stops part way leaves the rest to the next.
func TestALongOutageIsMadeUpForInBatches(t *testing.T) {
	const lost = 2*redeliverBatch + 50
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	l.fake.LoseHooks(http.StatusBadGateway)
	var want []string
	for i := range lost {
		want = append(want, fmt.Sprintf("lost-%03d", i))
		l.fake.Advance(time.Second)
		l.clock.add(time.Second)
		l.deliver(want[i])
	}
	l.fake.LoseHooks(0)
	l.deliver("after")
	l.got = nil
	plan := l.pass(hookCheckEvery)
	l.want(want[:redeliverBatch]...)
	if wait := plan.Next.Sub(l.clock.now()); wait != redeliverPace {
		t.Fatalf("the rest in %s, want %s", wait, redeliverPace)
	}
	if item := l.item(); !strings.Contains(item, fmt.Sprintf("%d failed deliveries still to send again", lost-redeliverBatch)) {
		t.Fatalf("doctor: %q", item)
	}
	l.pass(redeliverPace / 2)
	l.want(want[:redeliverBatch]...)
	l.start()
	for range lost / redeliverBatch {
		l.pass(redeliverPace)
	}
	l.want(want...)
}

// perPass is how many tries one pass reads of a hook.
const perPass = 100 * deliveryPages

// Deliveries that failed before the latest a pass reads are found by the next
// ones, and sent again once, oldest first. The log speaks of no loss, as there
// is none.
func TestLostDeliveriesBeyondOnePassAreSentAgain(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	oldest := l.lose("oldest", redeliverBatch)
	l.arrive(2 * perPass)
	newest := l.lose("newest", 2)
	l.arrive(1)

	plan := l.pass(hookCheckEvery)
	l.want()
	if wait := plan.Next.Sub(l.clock.now()); wait != redeliverPace {
		t.Fatalf("reads on in %s, want %s", wait, redeliverPace)
	}
	if item := l.item(); !strings.Contains(item, "still looking for failed deliveries from before 2026-10-01T") || !strings.Contains(item, "2 failed deliveries still to send again") {
		t.Fatalf("doctor: %q", item)
	}
	l.pass(redeliverPace)
	l.want()
	l.pass(redeliverPace)
	l.want(oldest...)
	l.pass(redeliverPace)
	l.want(append(oldest, newest...)...)
	for range 3 {
		l.pass(hookCheckEvery)
	}
	l.want(append(oldest, newest...)...)
	if item := l.item(); strings.Contains(item, "still") {
		t.Fatalf("doctor: %q", item)
	}
	if log := l.log.String(); strings.Contains(log, "level=WARN") {
		t.Fatalf("the log warns with nothing lost:\n%s", log)
	}
}

// A daemon that stops after any pass, as an idle one may, leaves the next to
// carry on: it reads no page twice and sends nothing twice.
func TestReadingBackCarriesOnAfterARestart(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	lost := l.lose("oldest", 2*redeliverBatch+1)
	l.arrive(2 * perPass)
	lost = append(lost, l.lose("newest", 2)...)
	l.arrive(1)
	before := l.reads()
	l.pass(hookCheckEvery)
	for range 4 { // two more to read, the second and two more to send
		l.start()
	}
	l.want(lost...)
	if n, want := l.reads()-before, (2*perPass+len(lost)+1+99)/100; n != want {
		t.Fatalf("%d pages read, want %d", n, want)
	}
	l.start()
	l.start()
	for _, guid := range lost {
		if n := l.tries(guid); n != 2 {
			t.Fatalf("%s was tried %d times, want 2", guid, n)
		}
	}
	for key := range l.store {
		if strings.HasPrefix(key, recoveryNamespace) && strings.Count(key, "/") > 1 {
			t.Errorf("%s is left in the store", key)
		}
	}
}

// A daemon stopped part way through a batch leaves the next only what it hadn't
// asked for.
func TestABatchCutShortIsNotAskedForAgain(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	lost := l.lose("lost", 10)
	l.arrive(1)
	client := l.x.own.entries[l.s.Namespace].client
	ctx, stop := context.WithCancel(context.Background())
	client.http.Transport = stopAfter{client.http.Transport, new(int), 8, stop}
	l.after(hookCheckEvery)
	_, _ = l.x.planHooks(ctx)
	l.fake.HooksSent()
	l.mu.Lock()
	n := len(l.got)
	l.mu.Unlock()
	if n == 0 || n == len(lost) {
		t.Fatalf("%d were sent again before the stop, want some", n)
	}
	l.start()
	l.want(lost...)
}

// An event somebody had sent again isn't sent once more, though the repeat is
// among tries an earlier pass read, and an earlier daemon.
func TestARepeatSeenInAnEarlierPassCounts(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	lost := l.lose("lost", 2)
	l.arrive(perPass)
	hook := l.fake.Hooks()[0]
	by := tokenClient(t, l.fake, l.clock, "tok")
	if err := by.redeliver(context.Background(), "octo/widgets", fmt.Sprint(hook.ID), hook.Tries[len(hook.Tries)-perPass-1].ID); err != nil {
		t.Fatal(err)
	}
	l.fake.HooksSent()
	l.want(lost[1])
	l.pass(hookCheckEvery)
	l.start()
	l.pass(redeliverPace)
	l.want(lost...)
}

// The log warns of a loss when GitHub no longer keeps a delivery that failed,
// and only then.
func TestOnlyDeliveriesGitHubForgetsAreLost(t *testing.T) {
	const says = "github deliveries that failed are lost"
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	l.lose("gone", 2)
	l.after(2 * time.Hour)
	kept := l.lose("kept", 2)
	l.fake.LoseHooks(http.StatusBadGateway) // the pings: the URL reaches nobody yet
	l.pass(hookCheckEvery)
	l.after(deliveriesKept - 2*time.Hour)
	if log := l.log.String(); strings.Contains(log, says) {
		t.Fatalf("warned before anything was lost:\n%s", log)
	}
	l.fake.LoseHooks(0)
	l.pass(hookCheckEvery)
	l.pass(hookCheckEvery) // a ping
	l.pass(hookPingWait)
	l.want(kept...)
	if log := l.log.String(); strings.Count(log, says) != 1 || !strings.Contains(log, "count=2 ") {
		t.Fatalf("log:\n%s", log)
	}
}

// A place GitHub no longer has ends the read there: what was found is sent
// again, and the next read goes over it all, so nothing before the place is
// passed over.
func TestAPlaceGitHubRefusesIsReadOverAgain(t *testing.T) {
	// The log says how far the read had got, and speaks of no loss.
	says := func(t *testing.T, l *lossy, reached time.Time) {
		t.Helper()
		log := l.log.String()
		if strings.Count(log, "github refused the place reached") != 1 || !strings.Contains(log, "reached="+reached.Format("2006-01-02T15:04:05.")) || strings.Contains(log, "are lost") {
			t.Fatalf("want the place refused at %s, log:\n%s", reached.Format(time.RFC3339), log)
		}
	}
	t.Run("as it forgot the delivery there", func(t *testing.T) {
		l := newLossy(t, true)
		l.pass(hookCheckEvery)
		l.arrive(perPass)
		l.after(time.Hour)
		lost := l.lose("lost", 1)
		l.arrive(perPass / 2)
		l.pass(hookCheckEvery)
		reached := l.x.own.recoveries[l.s.Namespace].back.Reached
		l.after(deliveriesKept - time.Hour)
		l.start()
		l.want(lost...)
		says(t, l, reached)
		l.lose("later", 1)
		l.arrive(1)
		l.pass(hookCheckEvery)
		l.want("later-0000")
		if n := l.tries(lost[0]); n != 2 {
			t.Fatalf("sent again %d times", n-1)
		}
	})
	t.Run("for any other reason", func(t *testing.T) {
		l := newLossy(t, true)
		l.pass(hookCheckEvery)
		older := l.lose("older", 1)
		l.arrive(perPass)
		newer := l.lose("newer", 1)
		l.arrive(1)
		l.pass(hookCheckEvery)
		reached := l.x.own.recoveries[l.s.Namespace].back.Reached
		list := fmt.Sprintf("/repos/octo/widgets/hooks/%d/deliveries", l.fake.Hooks()[0].ID)
		l.fake.Answer(list, http.StatusUnprocessableEntity)
		l.pass(redeliverPace)
		l.fake.Answer(list, 0)
		l.pass(hookCheckEvery)
		l.want(newer...)
		l.pass(hookCheckEvery)
		l.pass(redeliverPace)
		l.want(older[0], newer[0])
		says(t, l, reached)
	})
}

// A page GitHub doesn't give costs only that page.
func TestReadingBackGoesOnFromAPageThatFailed(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	lost := l.lose("lost", 1)
	l.arrive(300)
	client, hook := tokenClient(t, l.fake, l.clock, "tok"), fmt.Sprint(l.fake.Hooks()[0].ID)
	ctx, stop := context.WithCancel(context.Background())
	client.http.Transport = stopAfter{client.http.Transport, new(int), 2, stop}
	since := l.clock.now().Add(-time.Hour)
	tries, next, err := client.hookTries(ctx, "octo/widgets", hook, "", since)
	if err != nil || len(tries) != 200 || next == "" {
		t.Fatalf("%d tries, next %q, %v; want two pages and a place to go on from", len(tries), next, err)
	}
	if _, _, err = client.hookTries(ctx, "octo/widgets", hook, next, since); err == nil {
		t.Fatal("a read whose first page fails has no error")
	}
	client = tokenClient(t, l.fake, l.clock, "tok")
	if tries, next, err = client.hookTries(context.Background(), "octo/widgets", hook, next, since); err != nil || next != "" || tries[100].GUID != lost[0] {
		t.Fatalf("the rest: %d tries, next %q, %v", len(tries), next, err)
	}
}

// stopAfter ends the context once n requests have been answered.
type stopAfter struct {
	http.RoundTripper
	made *int
	n    int
	stop func()
}

func (s stopAfter) RoundTrip(r *http.Request) (*http.Response, error) {
	if *s.made == s.n {
		s.stop()
	}
	*s.made++
	return s.RoundTripper.RoundTrip(r)
}

// What an earlier daemon found isn't spent on a URL that no longer reaches
// this one.
func TestTheRestWaitsForTheURLAfterARestart(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	lost := l.lose("lost", redeliverBatch+5)
	l.arrive(1)
	l.pass(hookCheckEvery)
	l.want(lost[:redeliverBatch]...)
	l.fake.LoseHooks(http.StatusBadGateway)
	l.start()
	for range 3 {
		l.pass(hookCheckEvery)
	}
	if n := l.tries(lost[redeliverBatch]); n != 1 {
		t.Fatalf("sent again %d times while the URL reached nobody", n-1)
	}
	l.fake.LoseHooks(0)
	l.pass(hookCheckEvery)
	l.pass(hookPingWait)
	l.want(lost...)
}

// Sending again waits, as reading does, while little of the allowance is left.
func TestSendingAgainWaitsForTheAllowance(t *testing.T) {
	l := newLossy(t, true)
	l.pass(hookCheckEvery)
	lost := l.lose("lost", redeliverBatch+5)
	l.arrive(1)
	counter := &githubtest.Counter{Limit: 5000, Used: 5, Reset: l.clock.now().Add(time.Hour)}
	l.fake.CountRequests(counter)
	l.pass(hookCheckEvery)
	l.want(lost[:redeliverBatch]...)
	counter.Used = 4950
	if _, err := l.x.own.entries[l.s.Namespace].client.Pull(context.Background(), "octo/widgets", 1); err == nil { // tells how little is left
		t.Fatal("read a pull request that isn't there")
	}
	l.pass(redeliverPace)
	l.want(lost[:redeliverBatch]...)
	counter.Used, counter.Reset = 0, counter.Reset.Add(time.Hour)
	l.pass(time.Hour)
	l.want(lost...)
}

// A hook the operator set up is found by its URL and made up for too, but it
// gives a stopped daemon no reason to be started.
func TestAnOwnHooksLostDeliveriesAreSentAgain(t *testing.T) {
	l := newLossy(t, false)
	if item := l.item(); !strings.Contains(item, "no active webhook of the repository has the URL "+l.url+"/github/eng/widgets") {
		t.Fatalf("doctor with no hook: %q", item)
	}
	if _, _, err := tokenClient(t, l.fake, l.clock, "tok").EnsureWebhook(context.Background(), "octo/widgets", l.url+"/github/eng/widgets", "", "hook-secret", ManagedHook{}, false); err != nil {
		t.Fatal(err)
	}
	l.fake.LoseHooks(http.StatusBadGateway)
	l.deliver("lost")
	l.fake.LoseHooks(0)
	l.deliver("after")
	l.want("after")
	plan := l.pass(ownHookEvery)
	l.want("after", "lost")
	if plan = l.pass(redeliverPace); !plan.Idle || !plan.Next.IsZero() {
		t.Fatalf("plan %+v, want idle", plan)
	}
	if h := l.fake.Hooks()[0]; h.Pings != 0 {
		t.Fatalf("the operator's hook was pinged %d times with its URL answering", h.Pings)
	}
}

// Without the permission nothing is sent again and doctor says so. It is no
// warning: a daemon that can't works as it always has.
func TestLostDeliveriesNeedHookPermission(t *testing.T) {
	const says = "failed deliveries aren't sent again: the connection may not read the repository's webhooks and repeat their deliveries"
	quiet := func(l *lossy) string {
		return l.x.hookItems(func(_, code string) { t.Errorf("raised %s", code) })[l.s.Namespace]
	}
	t.Run("to read the hooks", func(t *testing.T) {
		l := newLossy(t, false)
		l.fake.Answer("/repos/octo/widgets/hooks", http.StatusNotFound)
		plan := l.pass(ownHookEvery)
		if item := quiet(l); !strings.Contains(item, says) || !plan.Idle {
			t.Fatalf("doctor: %q, plan %+v", item, plan)
		}
	})
	t.Run("to repeat a delivery", func(t *testing.T) {
		l := newLossy(t, true)
		l.fake.RefuseRepeats(true)
		l.fake.LoseHooks(http.StatusBadGateway)
		for i := range 5 {
			l.deliver(fmt.Sprint("lost-", i))
		}
		l.fake.LoseHooks(0)
		l.deliver("after")
		l.pass(hookCheckEvery)
		if item := quiet(l); !strings.Contains(item, says) {
			t.Fatalf("doctor: %q", item)
		}
		l.want("after")
	})
}

// A dry run asks GitHub for nothing.
func TestADryRunSendsNothingAgain(t *testing.T) {
	l := newLossy(t, true)
	l.fake.LoseHooks(http.StatusBadGateway)
	l.deliver("lost")
	l.fake.LoseHooks(0)
	l.deliver("after")
	l.s.Projection.DryRun = true
	for _, manage := range []bool{true, false} {
		l.s.ManageWebhook = manage
		l.start()
		l.pass(ownHookEvery)
		l.want("after")
	}
}
