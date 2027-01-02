package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
)

// humanDaemonConfig binds GitHub issues to an agent stand-in that asks a
// private question through human.ask on its first run and completes on the
// next, keeping what it was resumed with.
func humanDaemonConfig(apiURL, root string) []byte {
	script := `if [ -f ` + root + `/asked ]; then cp "$OS_INPUT_FILE" ` + root + `/resumed.json && ` +
		`os outcome completed --summary decided --schema core.turn.v1 --data '{"status":"done"}' --request-id done >/dev/null; ` +
		`else touch ` + root + `/asked && os call human.ask --data '{"question":"Private: ship the migration tonight?","options":["yes","no"]}' --request-id ask >/dev/null; fi`
	ops := []string{"read_context", "declare_outcome", "human.ask"}
	cfg := map[string]any{
		"version": 1, "settings": map[string]any{},
		"connections": []any{map[string]any{"id": "github", "type": "github", "config": map[string]any{"api_url": apiURL},
			"secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}}},
		"scopes": []any{map[string]any{
			"id": "eng", "name": "Engineering",
			"authorization": map[string]any{"connections": []string{"github"}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops,
				"secret_names": []any{}, "config": map[string]any{"command": script}}},
			"routes": []any{map[string]any{"name": "issues", "handler": "github", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{
				map[string]any{"name": "widgets", "type": "github", "connection": "github", "secret_names": []any{},
					"config": map[string]any{"namespace": "github/github.com/octo/widgets", "scope": "eng", "repo": "octo/widgets"}},
				map[string]any{"name": "decisions", "type": "human", "secret_names": []any{}, "config": map[string]any{}},
			},
			"secret_refs": map[string]any{},
		}},
	}
	b, _ := json.Marshal(cfg)
	return b
}

// TestDaemonHumanAskFromGitHubWork drives the composed daemon: a GitHub
// Work asks a private question and parks; across a restart the operator
// sees it on the Work, a wrong answer is refused, the right one wakes the
// Work exactly once, and nothing about the ask reaches the issue.
func TestDaemonHumanAskFromGitHubWork(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	n := fake.OpenIssue("Migrate the orders table", "", githubtest.User{Login: "alice", Type: "User"}, "bug")
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d := newDrill(t)
	if err := os.WriteFile(d.config, humanDaemonConfig(fake.URL, d.root), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	work := func() client.Work {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"eng"}})
		if err != nil || len(page.Items) != 1 {
			return client.Work{}
		}
		return page.Items[0]
	}
	answer := func() []client.Action {
		acts, _ := d.c.Actions(ctx, client.ActionTarget{WorkID: work().ID})
		var out []client.Action
		for _, a := range acts {
			if a.Provider == "decisions" {
				out = append(out, a)
			}
		}
		return out
	}
	d.until("asker parked with an answer action", 30*time.Second, func() bool { return work().State == "waiting" && len(answer()) == 1 })

	d.kill()
	d.start("")
	w := work()
	if w.State != "waiting" || len(answer()) != 1 || !strings.Contains(answer()[0].Prompt, "1. yes, 2. no") {
		t.Fatalf("after restart: %+v %+v", w, answer())
	}
	target := client.ActionTarget{WorkID: w.ID}
	if _, err := d.c.InvokeAction(ctx, target, "decisions", "answer", "maybe", "bad"); err == nil || !strings.Contains(err.Error(), "invalid_input") {
		t.Fatalf("invalid answer: %v", err)
	}
	res, err := d.c.InvokeAction(ctx, target, "decisions", "answer", "1", "first")
	if err != nil || res.Event.Type != "human.answer" || res.Event.RoutedWorkID != "" {
		t.Fatalf("answer: %+v %v", res, err)
	}
	d.until("asker resumed and completed", 30*time.Second, func() bool { return work().State == "completed" })
	if _, err = d.c.InvokeAction(ctx, target, "decisions", "answer", "2", "second"); err == nil || !strings.Contains(err.Error(), "not_outstanding") {
		t.Fatalf("answer to a closed ask: %v", err)
	}
	if xs := d.executions(w.ID); len(xs) != 2 {
		t.Fatalf("executions: %d", len(xs))
	}
	resumed, err := os.ReadFile(filepath.Join(d.root, "resumed.json"))
	var in struct {
		Trigger struct{ Type string }
		Inputs  []struct{ Type string }
	}
	if err != nil || json.Unmarshal(resumed, &in) != nil || in.Trigger.Type != "human.answered" || len(in.Inputs) != 1 || strings.Contains(string(resumed), "migration tonight") {
		t.Fatalf("resumed with: %s %v", resumed, err)
	}
	page, err := d.c.Events(ctx, url.Values{"type": {"human.answered"}})
	if err != nil || len(page.Items) != 1 || page.Items[0].CausationID != res.Event.ID {
		t.Fatalf("aliases: %+v %v", page, err)
	}
	d.settle()
	for _, c := range fake.Comments(n) {
		if strings.Contains(c.Body, "migration tonight") || strings.Contains(c.Body, "yes") {
			t.Fatalf("the ask reached the issue: %q", c.Body)
		}
	}
}

// TestDaemonHumanRequestReachesADeploymentsBinding drives the composed
// daemon with the human package: a `human` route gives the asker's request
// its own Work on a binding of the deployment's (here a script that keeps
// what it is told), which hears the request open and, after the answer, how
// it settled. The asker is not woken by either Event.
func TestDaemonHumanRequestReachesADeploymentsBinding(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	fake.OpenIssue("Migrate the orders table", "", githubtest.User{Login: "alice", Type: "User"}, "bug")
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d := newDrill(t)
	var cfg map[string]any
	if err := json.Unmarshal(humanDaemonConfig(fake.URL, d.root), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	notify := `cat "$OS_INPUT_FILE" >> ` + d.root + `/told.jsonl && echo >> ` + d.root + `/told.jsonl && os outcome handoff --summary told --request-id "$OS_EXECUTION_ID" >/dev/null`
	scope["bindings"] = append(scope["bindings"].([]any), map[string]any{"name": "notify", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"},
		"operations": []string{"read_context", "declare_outcome"}, "secret_names": []any{}, "config": map[string]any{"command": notify}})
	scope["routes"] = append(scope["routes"].([]any), map[string]any{"name": "requests", "handler": "human", "binding": "notify", "active_policy": "queue", "config": map[string]any{}})
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	works := func(kind string) []client.Work {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"eng"}})
		if err != nil {
			return nil
		}
		var out []client.Work
		for _, w := range page.Items {
			if w.Kind == kind {
				out = append(out, w)
			}
		}
		return out
	}
	told := func() string { b, _ := os.ReadFile(filepath.Join(d.root, "told.jsonl")); return string(b) }
	d.until("the request's Work heard it open", 60*time.Second, func() bool {
		return len(works("human.request")) == 1 && strings.Contains(told(), "human.request.opened")
	})
	asker := works("github.issue")
	if len(asker) != 1 || asker[0].State != "waiting" {
		t.Fatalf("asker: %+v", asker)
	}
	if _, err := d.c.InvokeAction(ctx, client.ActionTarget{WorkID: asker[0].ID}, "decisions", "answer", "1", "first"); err != nil {
		t.Fatal(err)
	}
	d.until("the request's Work heard it settle", 60*time.Second, func() bool { return strings.Contains(told(), "human.request.settled") })
	if !strings.Contains(told(), "operator:local") {
		t.Fatalf("told: %s", told())
	}
	d.until("asker resumed and completed", 30*time.Second, func() bool {
		ws := works("github.issue")
		return len(ws) == 1 && ws[0].State == "completed"
	})
	if xs := d.executions(asker[0].ID); len(xs) != 2 {
		t.Fatalf("the asker ran %d times", len(xs))
	}
	if ws := works("human.request"); len(ws) != 1 || len(d.executions(ws[0].ID)) != 2 {
		t.Fatalf("request Work: %+v", ws)
	}
}

// TestHumanGateBindingsValidateAtLoad: the documented one-agent gate
// validates offline in a scope with those bindings, and config check
// refuses a gate naming a binding the scope doesn't have, as for_bindings
// or bindings, at the entry's config.
func TestHumanGateBindingsValidateAtLoad(t *testing.T) {
	releaseLayout(t)
	var entry string
	for _, block := range fencedBlocks(t, "../site/src/content/docs/workflows/human-decisions.md", "json") {
		if strings.Contains(block, `"for_bindings": ["newbie", "newbie--job"]`) {
			entry = block
		}
	}
	if entry == "" {
		t.Fatal("the human docs lost the one-agent gate example")
	}
	doc := func(entry string, bindings ...string) []byte {
		var x any
		if err := json.Unmarshal([]byte(entry), &x); err != nil {
			t.Fatal(err)
		}
		var bs []any
		for _, name := range bindings {
			bs = append(bs, map[string]any{"name": name, "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": []string{"read_context"},
				"secret_names": []any{}, "config": map[string]any{"command": "true"}})
		}
		b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{},
			"scopes": []any{map[string]any{"id": "eng", "name": "Engineering",
				"authorization": map[string]any{"connections": []any{}, "operations": []string{"read_context"}, "read_scopes": []any{}},
				"bindings":      bs, "routes": []any{}, "extensions": []any{x}, "secret_refs": map[string]any{}}}})
		return b
	}
	if diags, err := bootstrap.ValidateConfig(doc(entry, "newbie", "newbie--job", "trusted")); err != nil || len(diags) != 0 {
		t.Fatalf("documented config: %v %v", diags, err)
	}
	for name, bad := range map[string][]byte{
		"for_bindings": doc(entry, "newbie", "trusted"),
		"bindings":     doc(`{"name": "decisions", "type": "human", "secret_names": [], "config": {"gates": [{"bindings": ["release"]}]}}`, "newbie"),
	} {
		diags, err := bootstrap.ValidateConfig(bad)
		if err != nil || len(diags) != 1 || diags[0].Path != "scopes/0/extensions/0/config" || diags[0].Code != "missing_binding" {
			t.Fatalf("%s naming a missing binding: %+v %v", name, diags, err)
		}
	}
}

// TestDaemonHumanGatesOfInheritedAndOwnEntries drives the composed daemon with
// a parent scope whose `human` entry gates github.pr.create and a child that
// adds one gating github.pr.comment: in the child both calls wait for
// approval, and both are answered under the inherited entry's name, the one
// provider the host gives the scope.
func TestDaemonHumanGatesOfInheritedAndOwnEntries(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	fake.OpenIssue("Migrate the orders table", "", githubtest.User{Login: "alice", Type: "User"}, "bug")
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d := newDrill(t)
	var cfg map[string]any
	if err := json.Unmarshal(humanDaemonConfig(fake.URL, d.root), &cfg); err != nil {
		t.Fatal(err)
	}
	// The first run opens a PR; the next makes that call again, which fails
	// (there is no branch) once let through, and comments on one.
	create := `os call github.pr.create --data '{"title":"t","body":"b"}' --request-id create`
	script := `if [ ! -f ` + d.root + `/one ]; then touch ` + d.root + `/one; ` + create + ` >/dev/null; ` +
		`elif [ ! -f ` + d.root + `/two ]; then touch ` + d.root + `/two; ` + create + `-again >/dev/null 2>&1 || true; ` +
		`os call github.pr.comment --data '{"number":1,"body":"b"}' --request-id comment >/dev/null; ` +
		`else os outcome completed --summary done --schema core.turn.v1 --data '{"status":"done"}' --request-id done >/dev/null; fi`
	ops := []string{"read_context", "declare_outcome", "github.pr.create", "github.pr.comment"}
	entry := func(name, op string) map[string]any {
		return map[string]any{"name": name, "type": "human", "secret_names": []any{}, "config": map[string]any{"gates": []any{map[string]any{"operations": []string{op}}}}}
	}
	child := cfg["scopes"].([]any)[0].(map[string]any)
	parent := map[string]any{"id": "org", "name": "Org", "authorization": child["authorization"], "bindings": []any{}, "routes": []any{},
		"extensions": []any{entry("decisions", "github.pr.create")}, "secret_refs": map[string]any{}}
	parent["authorization"].(map[string]any)["operations"] = ops
	delete(child, "authorization")
	child["parent"] = "org"
	child["extensions"].([]any)[1] = entry("team", "github.pr.comment")
	run := child["bindings"].([]any)[0].(map[string]any)
	run["operations"], run["config"] = ops, map[string]any{"command": script}
	cfg["scopes"] = []any{parent, child}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(d.config, b, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	work := func() client.Work {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"eng"}})
		if err != nil || len(page.Items) != 1 {
			return client.Work{}
		}
		return page.Items[0]
	}
	for _, op := range []string{"github.pr.create", "github.pr.comment"} {
		d.until(op+" waiting for approval", 30*time.Second, func() bool {
			acts, _ := d.c.Actions(ctx, client.ActionTarget{WorkID: work().ID})
			for _, a := range acts {
				if a.Provider == "decisions" && a.Label == "Approve or refuse "+op {
					return true
				}
			}
			return false
		})
		if _, err := d.c.InvokeAction(ctx, client.ActionTarget{WorkID: work().ID}, "decisions", "answer", "approve", op); err != nil {
			t.Fatalf("approve %s: %v", op, err)
		}
	}
	d.until("completed once both were approved", 30*time.Second, func() bool { return work().State == "completed" })
}

// TestHumanGateNamesValidateAtLoad: through the bundled packages, config check
// refuses a gate on an operation nobody registers, naming it where it is,
// accepts one on an operation a package registers, and warns about a prefix
// or a kind that matches nothing.
func TestHumanGateNamesValidateAtLoad(t *testing.T) {
	releaseLayout(t)
	check := func(gate string) ([]string, []string) {
		t.Helper()
		diags, warnings, err := bootstrap.CheckConfigAt("", []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"eng","name":"Engineering",
			"authorization":{"connections":[],"operations":["read_context"],"read_scopes":[]},
			"extensions":[{"name":"decisions","type":"human","secret_names":[],"config":{"gates":[`+gate+`]}}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		var refused []string
		for _, d := range diags {
			refused = append(refused, d.Path+" "+d.Code+" "+d.Message)
		}
		return refused, warnings
	}
	refused, _ := check(`{"operations":["github.pr.create","github.pr.crate"]}`)
	if len(refused) != 1 || !strings.HasPrefix(refused[0], "scopes/0/extensions/0/config/gates/0/operations/1 unknown_reference ") ||
		!strings.Contains(refused[0], "github.pr.crate") || !strings.Contains(refused[0], `did you mean "github.pr.create"?`) {
		t.Fatalf("a misspelt operation: %q", refused)
	}
	if refused, warnings := check(`{"operations":["github.pr.create","slack.*"],"kinds":["github.issue","github.issue.ack","manual.work","manual.task","slack.*"]}`); len(refused) != 0 || len(warnings) != 0 {
		t.Fatalf("names that exist: %q %q", refused, warnings)
	}
	refused, warnings := check(`{"operations":["deploy.*"],"kinds":["github.isue"]}`)
	if len(refused) != 0 || len(warnings) != 2 || !strings.Contains(warnings[0], "deploy.*") || !strings.Contains(warnings[1], "github.isue") {
		t.Fatalf("names that match nothing: %q %q", refused, warnings)
	}
}
