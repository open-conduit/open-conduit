package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// hookService is a Service that records each webhook it is asked to make or
// point elsewhere, as "<existing>><url>".
type hookService struct {
	Service
	ensured *[]string
}

func (hookService) Verify(context.Context) (string, error) { return "signed in as Ada", nil }

func (s hookService) EnsureWebhook(_ context.Context, url, _, existing string) (string, error) {
	*s.ensured = append(*s.ensured, existing+">"+url)
	if existing == "" {
		existing = fmt.Sprintf("hook-%d", len(*s.ensured))
	}
	return existing, nil
}

// failingStore fails every transaction with err.
type failingStore struct {
	storage.Store
	err error
}

func (s failingStore) Transact(context.Context, storage.Guard, func(storage.Tx) error) error {
	return s.err
}

// acme is a started extension of one tracker type over hookService.
func acme(t *testing.T, store storage.Store) (*Extension, *[]string) {
	t.Helper()
	ensured := &[]string{}
	x := NewExtension(Kind{Type: "acme", Authors: AuthorKinds{Own: "member", Outside: []string{"guest", "app"}},
		ValidateExtension: func(json.RawMessage, []string) error { return nil },
		Open: func(_, entry json.RawMessage, _ []string, _ SecretFunc, _ func() time.Time, _ bool) (Settings, Service, error) {
			var s struct {
				Namespace, Scope string
				Admit            Admit
			}
			if err := json.Unmarshal(entry, &s); err != nil {
				return Settings{}, nil, err
			}
			return Settings{Type: "acme", Namespace: s.Namespace, Scope: s.Scope, Authors: s.Admit.Authors, WebhookSecret: "hook", ManageWebhook: true}, hookService{ensured: ensured}, nil
		}})
	if err := x.Start(context.Background(), inproc.Host{Store: store, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{"hook": "s3cret"}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	return x, ensured
}

func acmeEntry(scope, name, namespace, more string) protocol.ConfigEntry {
	return protocol.ConfigEntry{ScopeID: scope, Type: "acme", Name: name, Connection: &protocol.ConnectionEntry{ID: "acme", Type: "acme"},
		Config: json.RawMessage(`{"namespace":"` + namespace + `","scope":"` + scope + `"` + more + `}`)}
}

// Each configure leaves registered the entries it names, and no other: one
// removed, moved to another scope or pointed at another namespace is let go,
// and one named as before is the same registration. A managed webhook is no
// longer checked for an entry that is gone, follows a moved entry to its new
// URL, and is made sure of again for one that is added back (#1286).
func TestRegisteredEntriesFollowTheConfig(t *testing.T) {
	x, ensured := acme(t, failingStore{})
	unconnected := acmeEntry("eng", "broken", "acme/broken", "")
	unconnected.Connection = nil
	a := acmeEntry("eng", "a", "acme/a", "")
	moved := a
	moved.Connection = &protocol.ConnectionEntry{ID: "other", Type: "acme"}
	var kept *source
	for _, step := range []struct {
		name    string
		entries []protocol.ConfigEntry
		want    string
		failed  int
		hooks   string // what the service was asked for since the last step
		code    string
	}{
		{"two entries and one that can't register", []protocol.ConfigEntry{a, acmeEntry("web", "b", "acme/b", ""), unconnected}, "acme/eng/a=acme/a acme/web/b=acme/b", 1, ">/acme/eng/a >/acme/web/b", "acme_connection_required"},
		{"one removed, and the refused one with it", []protocol.ConfigEntry{a}, "acme/eng/a=acme/a", 0, "", ""},
		{"added back", []protocol.ConfigEntry{a, acmeEntry("web", "b", "acme/b", "")}, "acme/eng/a=acme/a acme/web/b=acme/b", 0, ">/acme/web/b", ""},
		{"moved to another scope", []protocol.ConfigEntry{a, acmeEntry("ops", "b", "acme/b", "")}, "acme/eng/a=acme/a acme/ops/b=acme/b", 0, "hook-1>/acme/ops/b", ""},
		{"renamed", []protocol.ConfigEntry{a, acmeEntry("ops", "c", "acme/b", "")}, "acme/eng/a=acme/a acme/ops/c=acme/b", 0, "hook-1>/acme/ops/c", ""},
		{"another namespace", []protocol.ConfigEntry{a, acmeEntry("ops", "c", "acme/c", "")}, "acme/eng/a=acme/a acme/ops/c=acme/c", 0, ">/acme/ops/c", ""},
		{"changed in place", []protocol.ConfigEntry{acmeEntry("eng", "a", "acme/a", `,"labels":{}`)}, "acme/eng/a=acme/a", 0, "", "restart_required"},
		{"changed back", []protocol.ConfigEntry{a}, "acme/eng/a=acme/a", 0, "", ""},
		{"given another connection", []protocol.ConfigEntry{moved}, "acme/eng/a=acme/a", 0, "", "restart_required"},
		{"given its own back", []protocol.ConfigEntry{a}, "acme/eng/a=acme/a", 0, "", ""},
	} {
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: step.entries, PublicURL: "https://hooks.example.test"})
		var got []string
		for _, s := range x.Sources() {
			got = append(got, s.Name+"="+s.Source.Namespace)
		}
		if strings.Join(got, " ") != step.want || len(x.failed) != step.failed || x.codes["register"] != step.code {
			t.Fatalf("%s: registered %v (failed %v, code %q), want %s", step.name, got, x.failed, x.codes["register"], step.want)
		}
		if kept == nil {
			kept = x.sources["acme/a"]
		}
		if x.sources["acme/a"] != kept {
			t.Fatalf("%s: an entry named as before was registered again", step.name)
		}
		// Doctor names the entry that waits for a restart (#1663).
		c := x.check(context.Background(), protocol.CheckConfig{})
		restart, items := step.code == inproc.CodeRestartRequired, strings.Join(c.Items, "\n")
		if restart != (c.Status == inproc.CheckWarn && c.Code == "restart_required") || restart != strings.Contains(items, "acme/a: restart_required: the running entry acme/eng/a ") {
			t.Fatalf("%s: doctor %+v, want a restart asked for: %v", step.name, c, restart)
		}
		*ensured = nil
		if err := x.manageHooks(context.Background()); err != nil {
			t.Fatal(err)
		}
		if hooks := strings.ReplaceAll(strings.Join(*ensured, " "), "https://hooks.example.test", ""); hooks != step.hooks {
			t.Fatalf("%s: webhooks %q, want %q", step.name, hooks, step.hooks)
		}
	}
}

// A pass the host refused leaves the host's own answer in doctor, since the
// log of the extension's process may be out of the operator's reach. An
// error that isn't the host's is never quoted: nothing says it carries no
// secret. The code goes with the entry.
func TestDoctorSaysWhyTheHostRefused(t *testing.T) {
	refusal := protocol.Errorf(protocol.CodeUnauthorized, "scope is not configured for this extension")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{refusal, "projection failed (protocol: unauthorized: scope is not configured for this extension);"},
		{fmt.Errorf("reading Work for s3cret: %w", refusal), "projection failed (protocol: unauthorized: scope is not configured for this extension);"},
		{fmt.Errorf("%w: s3cret changed", storage.ErrTransient), "projection failed (" + storage.ErrTransient.Error() + ");"},
		{errors.New("GET https://u:s3cret@host/: transport failure"), "projection failed (" + inproc.InLog + ");"},
		{&StatusError{Status: 502}, "projection http_502;"},
	} {
		x, _ := acme(t, failingStore{err: tc.err})
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{acmeEntry("eng", "a", "acme/a", "")}})
		_ = x.project(context.Background())
		c := x.check(context.Background(), protocol.CheckConfig{})
		items := strings.Join(c.Items, "\n")
		if c.Code != "projection_failing" || !strings.Contains(items, tc.want) || strings.Contains(items, "s3cret") {
			t.Errorf("%v: doctor %s %s, want %q", tc.err, c.Code, items, tc.want)
		}
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{acmeEntry("ops", "a", "acme/a", "")}})
		if c := x.check(context.Background(), protocol.CheckConfig{}); c.Code != "ok" || slices.ContainsFunc(c.Items, func(i string) bool { return strings.Contains(i, "projection") }) {
			t.Errorf("%v: doctor on the moved entry before its first pass: %+v", tc.err, c)
		}
	}
}

// doctor --check-secrets warns about an entry that admits people outside the
// team on a binding with no sandbox or container, and about no other.
func TestDoctorWarnsOfOutsidersOnAnUnconfinedBinding(t *testing.T) {
	bindings := []protocol.CheckBinding{{Name: "host"}, {Name: "boxed", Isolation: "sandbox"}}
	for _, tc := range []struct {
		name, more, binding, handler string
		want                         string
	}{
		{"the default", "", "host", "acme", ""},
		{"the team's own, named", `,"admit":{"authors":["member"]}`, "host", "acme", ""},
		{"a guest on the host", `,"admit":{"authors":["member","guest"]}`, "host", "acme", "(guest) and binding host run"},
		{"anyone on the host", `,"admit":{"authors":["*"]}`, "host", "acme", "(guest, app) and binding host run"},
		{"anyone in a sandbox", `,"admit":{"authors":["*"]}`, "boxed", "acme", ""},
		{"a route that is another extension's", `,"admit":{"authors":["*"]}`, "host", "other", ""},
	} {
		x, _ := acme(t, failingStore{})
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{acmeEntry("eng", "a", "acme/a", tc.more)}})
		c := x.authCheck(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{
			{ID: "eng", Bindings: bindings, Routes: []protocol.CheckRoute{{Handler: tc.handler, Binding: tc.binding}}},
			{ID: "ops", Bindings: bindings, Routes: []protocol.CheckRoute{{Handler: "acme", Binding: "host"}}},
		}})
		items := strings.Join(c.Items, "\n")
		if warned := c.Code == inproc.CodeOutsideUnconfined && c.Status == inproc.CheckWarn; warned != (tc.want != "") || !strings.Contains(items, tc.want) || !strings.Contains(items, "signed in as Ada") {
			t.Errorf("%s: %s %s %q, want %q", tc.name, c.Status, c.Code, items, tc.want)
		}
	}
}

// An entry with a webhook_secret says where its service sends, and, when its
// webhook is managed, whether the hook is there.
func TestAddresses(t *testing.T) {
	ctx := context.Background()
	x, _ := acme(t, failingStore{})
	x.Configure(ctx, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{acmeEntry("eng", "a", "acme/a", "")}, PublicURL: "https://hooks.example.test"})
	address := func() extension.DeliveryAddress {
		t.Helper()
		as, err := x.DeliveryAddresses(ctx)
		if err != nil || len(as) != 1 || as[0].Source != "acme/eng/a" || as[0].Path != "/acme/eng/a" || as[0].Validate() != nil || x.Webhook("eng/a") == nil {
			t.Fatalf("addresses: %+v %v", as, err)
		}
		return as[0]
	}
	if a := address(); a.Senders == nil || len(a.Senders) != 0 {
		t.Fatalf("before the hook is made: %+v", a.Senders)
	}
	if err := x.manageHooks(ctx); err != nil {
		t.Fatal(err)
	}
	if a := address(); len(a.Senders) != 1 || a.Senders[0].ID != "hook-1" {
		t.Fatalf("once it is: %+v", a.Senders)
	}
	if got := x.hooks.Senders("acme/a", false); got != nil {
		t.Fatalf("an unmanaged webhook claims to know: %+v", got)
	}
}

// givenService is a hookService that also records the secret each webhook was
// given, and fails with err while it has one.
type givenService struct {
	hookService
	given []string
	err   error
}

func (s *givenService) EnsureWebhook(ctx context.Context, url, secret, existing string) (string, error) {
	s.given = append(s.given, secret)
	if s.err != nil {
		return "", s.err
	}
	return s.hookService.EnsureWebhook(ctx, url, secret, existing)
}

// A managed webhook is given a changed secret on the task's next pass, which
// the host brings on, and isn't written again while its secret stands. Between
// passes the task sleeps, asking nothing of a stopped daemon; it keeps its
// pace only while a webhook couldn't be set (#1495).
func TestAManagedHookIsGivenAChangedSecret(t *testing.T) {
	ctx := context.Background()
	x, ensured := acme(t, failingStore{})
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	// held is the value the host checks deliveries with, and lookups counts
	// those it can't answer from there.
	secret, held, lookups := "old", "old", 0
	x.h.Now = func() time.Time { return now }
	x.h.Secrets = func(ctx context.Context, _ domain.ID, _ string, _ []string) (map[string]string, error) {
		if extension.DeliveryCheck(ctx) {
			return map[string]string{"hook": held}, nil
		}
		lookups++
		return map[string]string{"hook": secret}, nil
	}
	var woken []string
	x.h.WakeTask = func(task string) { woken = append(woken, task) }
	x.Configure(ctx, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{acmeEntry("eng", "a", "acme/a", "")}, PublicURL: "https://hooks.example.test"})
	if !slices.Equal(woken, []string{"webhooks"}) {
		t.Fatalf("configure woke %q", woken)
	}
	svc := &givenService{hookService: hookService{ensured: ensured}}
	x.sources["acme/a"].service = svc
	settled, trying := inproc.TaskPlan{Idle: true}, inproc.TaskPlan{}
	for _, step := range []struct {
		name         string
		after        time.Duration
		secret, held string
		err          error
		given        []string // what the pass gives the webhook
		plan         inproc.TaskPlan
	}{
		{"made", 0, "old", "old", nil, []string{"old"}, settled},
		{"unchanged", time.Hour, "old", "old", nil, nil, settled},
		{"changed", time.Second, "new", "new", nil, []string{"new"}, settled},
		{"unchanged again", time.Second, "new", "new", nil, nil, settled},
		{"changed elsewhere, not seen yet", time.Second, "elsewhere", "new", nil, nil, settled},
		{"and then seen", time.Minute, "elsewhere", "elsewhere", nil, []string{"elsewhere"}, settled},
		{"an older value still held", time.Second, "elsewhere", "new", nil, nil, settled},
		{"no longer resolving", time.Second, "", "", nil, nil, settled},
		{"refused", time.Second, "third", "third", ErrCredential, []string{"third"}, trying},
		{"before the retry", time.Second, "third", "third", ErrCredential, nil, trying},
		{"changed before the retry", time.Second, "fourth", "fourth", nil, []string{"fourth"}, settled},
	} {
		now = now.Add(step.after)
		secret, held, svc.err, svc.given, lookups = step.secret, step.held, step.err, nil, 0
		plan, err := x.planHooks(ctx)
		if err != nil || !slices.Equal(svc.given, step.given) || plan.Idle != step.plan.Idle || !plan.Next.IsZero() {
			t.Fatalf("%s: gave %q and planned %+v (%v), want %q and %+v", step.name, svc.given, plan, err, step.given, step.plan)
		}
		if step.secret == step.held && step.given == nil && lookups != 0 {
			t.Fatalf("%s: %d lookups the host couldn't answer from what it holds", step.name, lookups)
		}
	}
	for _, e := range (*ensured)[1:] {
		if !strings.HasPrefix(e, "hook-1>") {
			t.Fatalf("a second webhook was made: %q", *ensured)
		}
	}
}

// A webhook that can't be set is reported until it is, also by the passes
// between its tries, so the daemon logs the failure once (#1723).
func TestAFailingHookIsReportedUntilItIsSet(t *testing.T) {
	ctx := context.Background()
	x, ensured := acme(t, failingStore{})
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	x.h.Now = func() time.Time { return now }
	var reported string
	x.h.Report = func(code string) { reported = code }
	configure := func(public string) {
		x.Configure(ctx, protocol.ConfigureParams{PublicURL: public, Entries: []protocol.ConfigEntry{
			acmeEntry("eng", "a", "acme/a", ""), acmeEntry("eng", "b", "acme/b", "")}})
	}
	configure("https://hooks.example.test")
	svc := &givenService{hookService: hookService{ensured: ensured}}
	x.sources["acme/a"].service = svc
	for _, step := range []struct {
		name  string
		after time.Duration
		err   error
		tries int
		want  string
	}{
		{"refused", 0, ErrCredential, 1, "hook_permission_denied"},
		{"between tries", time.Second, ErrCredential, 0, "hook_permission_denied"},
		{"refused again", time.Minute, ErrCredential, 1, "hook_permission_denied"},
		{"between tries again", time.Second, ErrCredential, 0, "hook_permission_denied"},
		{"failing another way", time.Minute, &StatusError{Status: 502}, 1, "hook_update_failed"},
		{"set", time.Minute, nil, 1, ""},
		{"standing", time.Second, nil, 0, ""},
	} {
		now = now.Add(step.after)
		svc.err, svc.given = step.err, nil
		if _, err := x.planHooks(ctx); err != nil {
			t.Fatal(err)
		}
		if reported != step.want || len(svc.given) != step.tries {
			t.Fatalf("%s: reported %q after %d tries, want %q after %d", step.name, reported, len(svc.given), step.want, step.tries)
		}
	}
	// Without a public URL no webhook is managed, so none is failing.
	configure("https://moved.example.test")
	svc.err = ErrCredential
	if _, err := x.planHooks(ctx); err != nil || reported != "hook_permission_denied" {
		t.Fatalf("a refused move: reported %q (%v)", reported, err)
	}
	configure("")
	if _, err := x.planHooks(ctx); err != nil || reported != "" {
		t.Fatalf("without a public URL: reported %q (%v)", reported, err)
	}
}
