package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// A registered entry's client follows its connection's applied config
// (here git "bot") without a restart; an unchanged connection leaves it
// alone, and a move to another api_url can't be applied in place.
func TestFollowConnection(t *testing.T) {
	conn := func(cfg string) *protocol.ConnectionEntry {
		return &protocol.ConnectionEntry{ID: "gh", Type: Type, Config: json.RawMessage(cfg), Secrets: []string{"token"}}
	}
	none := func(context.Context, string) (string, error) { return "", ErrCredential }
	client, err := NewClient(ConnectionConfig{APIURL: "https://api.github.com"}, none, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	x := New()
	first := conn(`{"api_url":"https://api.github.com"}`)
	e := &entry{name: "github/work/gh", connection: "gh", conn: connectionKey(first), client: client}

	if !x.follow(e, first) || client.GitBot() {
		t.Fatalf("unchanged connection: bot %v", client.GitBot())
	}
	bot := conn(`{"api_url":"https://api.github.com","bot_app_id":"7","git":"bot"}`)
	if !x.follow(e, bot) || !client.GitBot() || e.conn != connectionKey(bot) {
		t.Fatal("the applied bot connection was not taken up")
	}
	if x.follow(e, conn(`{"api_url":"https://ghe.example/api/v3"}`)) {
		t.Fatal("another api_url was applied in place")
	}
	if !client.GitBot() {
		t.Fatal("a refused change altered the client")
	}
}

// A projection pass its deadline cuts short starts the next pass after the
// entry it reached, so later entries are never starved, and an entry the
// deadline interrupted keeps its last code.
func TestProjectionPassRotates(t *testing.T) {
	x := New()
	for _, name := range []string{"a", "b", "c"} {
		x.own.entries[name] = &entry{name: "github/eng/" + name, projection: "old"}
	}
	var calls []string
	var cancel context.CancelFunc
	x.own.converge = func(ctx context.Context, e *entry, _ int) (ProjectionResult, error) {
		calls = append(calls, e.name)
		cancel() // the pass's deadline passes during this entry
		return ProjectionResult{}, ctx.Err()
	}
	pass := func() {
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		_ = x.project(ctx)
	}
	pass()
	pass()
	pass()
	if got := strings.Join(calls, ","); got != "github/eng/a,github/eng/b,github/eng/c" {
		t.Fatalf("passes converged %s, want each entry in turn", got)
	}
	for _, e := range x.own.entries {
		if e.projection != "old" {
			t.Fatalf("%s: an interrupted pass replaced the code with %q", e.name, e.projection)
		}
	}
}

// A projection pass that fails outside any GitHub write says where: a store
// error is store_failed, not hook_update_failed, which names a webhook the
// projection never touches (#1090).
func TestProjectionFailureNamesItsCause(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{errors.New("kv: unavailable"), "store_failed"},
		{&StatusError{Status: 502}, "http_502"},
		{ErrCredential, "credential_unavailable"},
	} {
		x := New()
		x.own.entries["a"] = &entry{name: "github/eng/a"}
		x.own.converge = func(context.Context, *entry, int) (ProjectionResult, error) { return ProjectionResult{}, c.err }
		_ = x.project(context.Background())
		if got := x.own.entries["a"].projection; got != c.want {
			t.Errorf("%v: projection %q, want %q", c.err, got, c.want)
		}
	}
}

// A pass the host's store refused leaves the store's own answer in doctor,
// since the log of the extension's process may be out of the operator's reach;
// the next good pass clears it (#1284). An error that isn't the store's own is
// never quoted: nothing says it carries no secret.
func TestDoctorSaysWhyTheStoreFailed(t *testing.T) {
	settings, err := ParseExtension([]byte(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(ConnectionConfig{APIURL: "https://api.github.com"}, func(context.Context, string) (string, error) { return "", ErrCredential }, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	x := New()
	x.own.entries["github/w"] = &entry{name: "github/eng/a", client: client, ingress: NewIngress(settings, client, x.now, IngressOptions{})}
	refusal := protocol.Errorf(protocol.CodeUnauthorized, "scope is not configured for this extension")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{refusal, "projection store_failed (protocol: unauthorized: scope is not configured for this extension);"},
		{fmt.Errorf("reading Work for s3cret: %w", refusal), "projection store_failed (protocol: unauthorized: scope is not configured for this extension);"},
		{fmt.Errorf("%w: s3cret changed", storage.ErrTransient), "projection store_failed (" + storage.ErrTransient.Error() + ");"},
		{errors.New("GET https://u:s3cret@host/: transport failure"), "projection store_failed (the error is in this extension's own log);"},
		{&StatusError{Status: 502}, "projection http_502;"},
	} {
		x.own.converge = func(context.Context, *entry, int) (ProjectionResult, error) { return ProjectionResult{}, tc.err }
		_ = x.project(context.Background())
		c := x.check(context.Background(), protocol.CheckConfig{})
		items := strings.Join(c.Items, "\n")
		if c.Code != "projection_failing" || !strings.Contains(items, tc.want) || strings.Contains(items, "s3cret") {
			t.Errorf("%v: doctor %s %s, want %q", tc.err, c.Code, items, tc.want)
		}
	}
	x.own.converge = func(context.Context, *entry, int) (ProjectionResult, error) { return ProjectionResult{}, nil }
	_ = x.project(context.Background())
	if c := x.check(context.Background(), protocol.CheckConfig{}); c.Code != "ok" || strings.Contains(strings.Join(c.Items, "\n"), "projection") {
		t.Fatalf("doctor after a good pass: %+v", c)
	}
}

// emptyStore holds nothing.
type emptyStore struct{ storage.Store }

type emptyTx struct{ storage.Tx }

func (emptyStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	return fn(emptyTx{})
}
func (emptyTx) Get(string, string) ([]byte, error)           { return nil, storage.ErrNotFound }
func (emptyTx) List(string, string) ([]storage.Entry, error) { return nil, nil }
func (emptyTx) Put(string, string, []byte) error             { return nil }
func (emptyTx) LatestSequence() (uint64, error)              { return 0, nil }

// Each configure leaves registered the entries it names, and no other: one
// removed, moved to another scope or pointed at another namespace is let go,
// and one named as before is the same registration (#1284). Doctor names an
// entry changed in a way that waits for a restart, until it is changed back
// (#1663).
func TestRegisteredEntriesFollowTheConfig(t *testing.T) {
	x := New()
	if err := x.Start(context.Background(), inproc.Host{Store: emptyStore{}}); err != nil {
		t.Fatal(err)
	}
	conn := &protocol.ConnectionEntry{ID: "gh", Type: Type, Config: json.RawMessage(`{"api_url":"https://api.github.com"}`), Secrets: []string{"token"}}
	at := func(scope, name, namespace string) protocol.ConfigEntry {
		return protocol.ConfigEntry{ScopeID: scope, Type: Type, Name: name, Connection: conn,
			Config: json.RawMessage(`{"namespace":"` + namespace + `","scope":"` + scope + `","repo":"octo/widgets"}`)}
	}
	unconnected := at("eng", "broken", "github/broken")
	unconnected.Connection = nil
	a, c := at("eng", "a", "github/a"), at("web", "b", "github/c")
	with := func(settings string) protocol.ConfigEntry {
		e := a
		e.Config = json.RawMessage(strings.Replace(string(a.Config), `}`, `,`+settings+`}`, 1))
		return e
	}
	const follows = `"reconcile_seconds":60,"track_pull_requests":true,"labels":{"done":"shipped"}`
	moved, elsewhere := a, a
	moved.Connection = &protocol.ConnectionEntry{ID: "other", Type: Type, Config: conn.Config, Secrets: conn.Secrets}
	elsewhere.Connection = &protocol.ConnectionEntry{ID: "gh", Type: Type, Config: json.RawMessage(`{"api_url":"https://ghe.example/api/v3"}`), Secrets: conn.Secrets}
	const both = "github/eng/a=github/a github/web/b=github/c"
	var kept *entry
	for _, step := range []struct {
		name    string
		entries []protocol.ConfigEntry
		want    string
		failed  int
		restart bool // entry a waits for a restart
	}{
		{"two entries and one that can't register", []protocol.ConfigEntry{a, at("workspace", "b", "github/b"), unconnected}, "github/eng/a=github/a github/workspace/b=github/b", 1, false},
		{"one removed, and the refused one with it", []protocol.ConfigEntry{a}, "github/eng/a=github/a", 0, false},
		{"added back", []protocol.ConfigEntry{a, at("workspace", "b", "github/b")}, "github/eng/a=github/a github/workspace/b=github/b", 0, false},
		{"moved to another scope", []protocol.ConfigEntry{a, at("web", "b", "github/b")}, "github/eng/a=github/a github/web/b=github/b", 0, false},
		{"another namespace", []protocol.ConfigEntry{a, c}, both, 0, false},
		{"changed in place", []protocol.ConfigEntry{with(`"base_branch":"trunk"`), c}, both, 0, true},
		{"changed back, and in what it follows", []protocol.ConfigEntry{with(follows), c}, both, 0, false},
		{"changed in both", []protocol.ConfigEntry{with(follows + `,"base_branch":"trunk"`), c}, both, 0, true},
		{"changed back", []protocol.ConfigEntry{a, c}, both, 0, false},
		{"given another connection", []protocol.ConfigEntry{moved, c}, both, 0, true},
		{"its connection on another GitHub", []protocol.ConfigEntry{elsewhere, c}, both, 0, true},
		{"its connection back", []protocol.ConfigEntry{a, c}, both, 0, false},
	} {
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: step.entries})
		var got []string
		for _, s := range x.Sources() {
			got = append(got, s.Name+"="+s.Source.Namespace)
		}
		if strings.Join(got, " ") != step.want || len(x.own.failed) != step.failed {
			t.Fatalf("%s: registered %v (failed %v), want %s", step.name, got, x.own.failed, step.want)
		}
		if kept == nil {
			kept = x.own.entries["github/a"]
		}
		if x.own.entries["github/a"] != kept {
			t.Fatalf("%s: an entry named as before was registered again", step.name)
		}
		// What it follows reaches the source, the ingress and the projector.
		want := strings.Contains(string(step.entries[0].Config), "shipped")
		interval, done := time.Duration(0), DefaultLabels().Done
		if want {
			interval, done = time.Minute, "shipped"
		}
		s := kept.ingress.Settings()
		if x.Sources()[0].Interval != interval || s.TrackPulls != want || s.Labels.Done != done || kept.projector.s.get().Labels.Done != done || s.BaseBranch != "" {
			t.Fatalf("%s: every %s, runs with %+v", step.name, x.Sources()[0].Interval, s)
		}
		check := x.check(context.Background(), protocol.CheckConfig{})
		items := strings.Join(check.Items, "\n")
		if step.restart != (check.Status == inproc.CheckWarn && check.Code == "restart_required") || step.restart != strings.Contains(items, "github/a: restart_required: the running entry github/eng/a ") ||
			step.restart != (strings.Count(items, "restart the daemon") == 1) {
			t.Fatalf("%s: doctor %+v, want a restart asked for: %v", step.name, check, step.restart)
		}
	}
}

// TestOwnsWorkflows: CODEOWNERS patterns as GitHub reads them, the last
// match deciding, and a match without owners leaving the files unowned.
func TestOwnsWorkflows(t *testing.T) {
	for text, want := range map[string]bool{
		"* @team":                             true,
		"/.github/workflows/ @ci":             true,
		".github/ @ci":                        true,
		"/.github/** @ci":                     true,
		"**/workflows/*.yml @ci":              true,
		"workflows/ @ci":                      true,
		"*.yml @ci":                           true,
		"":                                    false,
		"# /.github/ @ci":                     false,
		"/docs/ @docs":                        false,
		"/workflows/ @ci":                     false,
		"* @team\n/.github/workflows/":        false,
		"/.github/workflows/ @ci\n/src/ @dev": true,
		".github/workflows/*.json @ci":        false,
		"/.github/workflows/ci.yml @ci # the one": true,
	} {
		if got := ownsWorkflows(text); got != want {
			t.Errorf("%q: owned %t, want %t", text, got, want)
		}
	}
}
