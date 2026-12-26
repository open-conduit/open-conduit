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
