package bitbucket_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/extensions/bitbucket/bitbuckettest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// idleStore is a store the test never reads.
type idleStore struct{ storage.Store }

// Each configure leaves registered the entries it names, and no other. A
// managed webhook follows an entry moved to another scope, rather than a
// second one being made, and isn't checked for one that is gone (#1286).
func TestRegisteredEntriesFollowTheConfig(t *testing.T) {
	fake := bitbuckettest.New("acme/app", "me@example.com", "bt")
	defer fake.Close()
	x := bitbucket.New()
	var code string
	secret, woken := "s3cret", 0
	if err := x.Start(context.Background(), inproc.Host{Store: idleStore{}, Report: func(c string) { code = c }, WakeTask: func(string) { woken++ }, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{"token": "bt", "hook": secret}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	conn := &protocol.ConnectionEntry{ID: "bb", Type: bitbucket.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL() + `","username":"me@example.com"}`), Secrets: []string{"token"}}
	at := func(scope, name, namespace, more string) protocol.ConfigEntry {
		return protocol.ConfigEntry{ScopeID: scope, Type: bitbucket.Type, Name: name, Connection: conn, Secrets: []string{"hook"},
			Config: json.RawMessage(`{"namespace":"` + namespace + `","scope":"` + scope + `","repo":"acme/app","webhook_secret":"hook","manage_webhook":true` + more + `}`)}
	}
	unconnected := at("eng", "broken", "bitbucket/broken", "")
	unconnected.Connection = nil
	moved := at("eng", "a", "bitbucket/a", "")
	moved.Connection = &protocol.ConnectionEntry{ID: "other", Type: bitbucket.Type, Config: conn.Config, Secrets: conn.Secrets}
	const public = "https://hooks.example.test"
	// pass runs the webhooks task, which then sleeps until it is woken, and
	// says how many webhooks it wrote.
	pass := func() int {
		t.Helper()
		before := fake.Calls["hook"]
		if plan, err := x.Tasks()[0].Plan(context.Background()); err != nil || !plan.Idle {
			t.Fatalf("the webhooks task planned %+v %v", plan, err)
		}
		return fake.Calls["hook"] - before
	}
	for _, step := range []struct {
		name    string
		entries []protocol.ConfigEntry
		want    string // the sources, and the webhooks the repository then has
		hooks   string
		code    string
	}{
		{"two entries and one that can't register", []protocol.ConfigEntry{at("eng", "a", "bitbucket/a", ""), at("web", "b", "bitbucket/b", ""), unconnected}, "bitbucket/eng/a=bitbucket/a bitbucket/web/b=bitbucket/b", "/bitbucket/eng/a /bitbucket/web/b", "bitbucket_connection_required"},
		{"moved to another scope", []protocol.ConfigEntry{at("eng", "a", "bitbucket/a", ""), at("ops", "b", "bitbucket/b", "")}, "bitbucket/eng/a=bitbucket/a bitbucket/ops/b=bitbucket/b", "/bitbucket/eng/a /bitbucket/ops/b", ""},
		{"changed in place", []protocol.ConfigEntry{at("eng", "a", "bitbucket/a", `,"reconcile_seconds":60`), at("ops", "b", "bitbucket/b", "")}, "bitbucket/eng/a=bitbucket/a bitbucket/ops/b=bitbucket/b", "/bitbucket/eng/a /bitbucket/ops/b", "restart_required"},
		{"changed back", []protocol.ConfigEntry{at("eng", "a", "bitbucket/a", ""), at("ops", "b", "bitbucket/b", "")}, "bitbucket/eng/a=bitbucket/a bitbucket/ops/b=bitbucket/b", "/bitbucket/eng/a /bitbucket/ops/b", ""},
		{"given another connection", []protocol.ConfigEntry{moved, at("ops", "b", "bitbucket/b", "")}, "bitbucket/eng/a=bitbucket/a bitbucket/ops/b=bitbucket/b", "/bitbucket/eng/a /bitbucket/ops/b", "restart_required"},
		{"one removed", []protocol.ConfigEntry{at("ops", "b", "bitbucket/b", "")}, "bitbucket/ops/b=bitbucket/b", "/bitbucket/eng/a /bitbucket/ops/b", ""},
		{"every one removed", nil, "", "/bitbucket/eng/a /bitbucket/ops/b", ""},
	} {
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: step.entries, PublicURL: public})
		if code != step.code {
			t.Fatalf("%s: reported %q, want %q", step.name, code, step.code)
		}
		// Doctor names the entry that waits for a restart (#1663).
		c := x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
		restart, items := step.code == inproc.CodeRestartRequired, strings.Join(c.Items, "\n")
		if restart != (c.Status == inproc.CheckWarn && c.Code == "restart_required") || restart != strings.Contains(items, "bitbucket/a: restart_required: the running entry bitbucket/eng/a ") {
			t.Fatalf("%s: doctor %+v, want a restart asked for: %v", step.name, c, restart)
		}
		var got []string
		for _, s := range x.Sources() {
			got = append(got, s.Name+"="+s.Source.Namespace)
		}
		if strings.Join(got, " ") != step.want {
			t.Fatalf("%s: registered %v, want %s", step.name, got, step.want)
		}
		pass()
		// Each entry's address is its hook's, once that is made.
		as, err := x.DeliveryAddresses(context.Background())
		if err != nil || len(as) != len(got) {
			t.Fatalf("%s: addresses %+v %v", step.name, as, err)
		}
		for _, a := range as {
			if a.Validate() != nil || a.Path != "/"+a.Source || x.Webhook(strings.TrimPrefix(a.Path, "/bitbucket/")) == nil || len(a.Senders) != 1 {
				t.Fatalf("%s: address %+v", step.name, a)
			}
		}
		if hooks := strings.ReplaceAll(strings.Join(fake.HookURLs(), " "), public, ""); hooks != step.hooks {
			t.Fatalf("%s: webhooks %q, want %q", step.name, hooks, step.hooks)
		}
	}
	// A changed secret reaches the webhook on the next pass, and only then is
	// it written again (#1495).
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{at("ops", "b", "bitbucket/b", "")}, PublicURL: public})
	if pass(); woken != 8 {
		t.Fatalf("the webhooks task was woken %d times by 8 configures", woken)
	}
	if n := pass(); n != 0 {
		t.Fatalf("a standing webhook was written %d times", n)
	}
	secret = "rotated"
	if n := pass(); n != 1 {
		t.Fatalf("a changed secret made %d writes, want 1", n)
	}
	given := 0
	for _, h := range fake.Hooks {
		if h["secret"] == "rotated" {
			given++
		}
	}
	if n := pass(); n != 0 || given != 1 {
		t.Fatalf("%d webhooks have the new secret, want 1, then %d writes", given, n)
	}
	x.Configure(context.Background(), protocol.ConfigureParams{PublicURL: public})
	if c := x.Checks()[0].Run(context.Background(), protocol.CheckConfig{}); c.Code != "not_configured" {
		t.Fatalf("doctor once every entry is removed: %+v", c)
	}
}

// A webhook that can't be set is reported until it is, also by the passes
// between its tries, so the daemon logs the failure once (#1723).
func TestAFailingHookIsReportedUntilItIsSet(t *testing.T) {
	ctx := context.Background()
	fake := bitbuckettest.New("acme/app", "me@example.com", "bt")
	defer fake.Close()
	x := bitbucket.New()
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	var reported string
	token := "revoked"
	if err := x.Start(ctx, inproc.Host{Store: idleStore{}, Now: func() time.Time { return now }, Report: func(c string) { reported = c }, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{"token": token, "hook": "s3cret"}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	x.Configure(ctx, protocol.ConfigureParams{PublicURL: "https://hooks.example.test", Entries: []protocol.ConfigEntry{{
		ScopeID: "eng", Type: bitbucket.Type, Name: "a", Secrets: []string{"hook"},
		Connection: &protocol.ConnectionEntry{ID: "bb", Type: bitbucket.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL() + `","username":"me@example.com"}`), Secrets: []string{"token"}},
		Config:     json.RawMessage(`{"namespace":"bitbucket/a","scope":"eng","repo":"acme/app","webhook_secret":"hook","manage_webhook":true}`),
	}}})
	for _, step := range []struct {
		name  string
		after time.Duration
		token string
		want  string
	}{
		{"refused", 0, "revoked", "hook_permission_denied"},
		{"between tries", time.Second, "revoked", "hook_permission_denied"},
		{"refused again", time.Minute, "revoked", "hook_permission_denied"},
		{"the token replaced, before the next try", time.Second, "bt", "hook_permission_denied"},
		{"set", time.Minute, "bt", ""},
		{"standing", time.Second, "bt", ""},
	} {
		now, token = now.Add(step.after), step.token
		if _, err := x.Tasks()[0].Plan(ctx); err != nil {
			t.Fatal(err)
		}
		if reported != step.want {
			t.Fatalf("%s: reported %q, want %q", step.name, reported, step.want)
		}
	}
	if n := len(fake.HookURLs()); n != 1 {
		t.Fatalf("%d webhooks were made, want 1", n)
	}
}
