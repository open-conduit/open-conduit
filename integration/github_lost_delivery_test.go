package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// TestAWebhookLostInARestartIsStored: a webhook GitHub sends while the daemon
// is down finds nobody, and GitHub never sends it again by itself. The raw
// github.delivery Event it carries is one no scan can bring, and it was lost
// for good (#1500). The next daemon has GitHub send it again.
func TestAWebhookLostInARestartIsStored(t *testing.T) {
	ctx := context.Background()
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	clock := conformance.NewClock()
	fake.Advance(clock.Now().Sub(fake.Now()))
	advance := func(d time.Duration) { clock.Advance(d); fake.Advance(d) }
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: "eng", Name: "eng"}, 0)
	}); err != nil {
		t.Fatal(err)
	}

	// The public URL stays up while the daemon is down, as a tunnel's does.
	var up atomic.Pointer[gh.Extension]
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if x := up.Load(); x == nil || r.URL.Path != "/github/eng/widgets" {
			http.Error(w, "nobody is listening", http.StatusBadGateway)
		} else {
			x.Webhook("eng/widgets").ServeHTTP(w, r)
		}
	}))
	defer public.Close()
	fake.SendHooks(public.Client())

	// start is a daemon's start: the extension and the ingress are new, and
	// only the database is as the last one left it.
	start := func() (pass func()) {
		t.Helper()
		ingress, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{})
		if err != nil {
			t.Fatal(err)
		}
		x := gh.New()
		if err := x.Start(ctx, inproc.Host{Store: db, Now: clock.Now, DeliverAdded: ingress.Deliver,
			Secrets: func(_ context.Context, _ domain.ID, _ string, names []string) (map[string]string, error) {
				return map[string]string{names[0]: map[string]string{"token": "tok", "hook": "hook-secret"}[names[0]]}, nil
			}}); err != nil {
			t.Fatal(err)
		}
		x.Configure(ctx, protocol.ConfigureParams{PublicURL: public.URL, Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "widgets", Secrets: []string{"hook"},
			Config:     json.RawMessage(`{"namespace":"github/octo/widgets","scope":"eng","repo":"octo/widgets","webhook_secret":"hook","manage_webhook":true}`),
			Connection: &protocol.ConnectionEntry{ID: "github", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `"}`), Secrets: []string{"token"}}}}})
		for _, s := range x.Sources() {
			if err := ingress.Register(ctx, s.Name, s.Source, s.Ingress, 15*time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		up.Store(x)
		return func() {
			t.Helper()
			for _, task := range x.Tasks() {
				if task.Name != "webhooks" {
					continue
				}
				if _, err := task.Plan(ctx); err != nil && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			}
			fake.HooksSent()
		}
	}
	stored := func(guid string) bool {
		t.Helper()
		e, ok := eventByDelivery(t, db, clock.Now(), "delivery/"+guid)
		if ok && (e.Event.Type != gh.TypeDelivery || e.Event.Source != "github/octo/widgets") {
			t.Fatalf("stored for %s: %+v", guid, e.Event)
		}
		return ok
	}
	n := fake.OpenIssue("Header wobbles", "", githubtest.User{Login: "alice", Type: "User"})
	deliver := func(guid string) { t.Helper(); fake.Deliver("issues", guid, fake.IssuesHook("edited", n)) }

	pass := start()
	pass()
	deliver("before")
	if !stored("before") {
		t.Fatal("a webhook the daemon was here for has no Event")
	}
	up.Store(nil)
	deliver("during")
	advance(20 * time.Second)
	pass = start()
	pass()
	if stored("during") {
		t.Fatal("the webhook reached a stopped daemon, so this shows nothing")
	}
	for range 2 {
		advance(30 * time.Second)
		pass()
	}
	if !stored("during") {
		t.Fatalf("no Event for the webhook sent while the daemon was down; GitHub's tries: %+v", fake.Hooks()[0].Tries)
	}
}
