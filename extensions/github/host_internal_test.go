package github

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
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
