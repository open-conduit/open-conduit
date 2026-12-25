package github

import (
	"context"
	"fmt"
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

func (s keptStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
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
	l.x.host = inproc.Host{Now: l.clock.now, Store: l.store, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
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
