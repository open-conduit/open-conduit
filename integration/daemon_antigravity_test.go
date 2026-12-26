package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// TestDaemonAntigravityExecution runs the composed daemon with the
// Antigravity executor installed as a package, served by open-conduit
// extension-run antigravity, against a fake agy. The agent reads its context
// through the real `os mcp` server; an Event arriving mid-turn is injected and
// taken in by a follow-up turn on the same conversation, so it starts no
// attempt of its own; the next Event resumes the conversation as attempt 2,
// which finishes the Work.
func TestDaemonAntigravityExecution(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with an installed package")
	}
	root := t.TempDir()
	barrier := filepath.Join(root, "barrier")
	fake, err := extensiontest.FakeAntigravity(filepath.Join(root, "agy"),
		extensiontest.Turn{Calls: []extensiontest.Call{{Operation: "read_context", RequestID: "ctx-1"}}, Barrier: barrier, State: "review", Summary: "read it"},
		extensiontest.Turn{State: "review", Summary: "took the interjection in"},
		extensiontest.Turn{State: "finished", Summary: "all done"})
	if err != nil {
		t.Fatal(err)
	}
	ops := []string{"read_context", "declare_outcome", "wait"}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "antigravity", "requires": map[string]any{"toolbelt": "mcp", "inject": true, "resume": true}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"binary": fake.Path, "playbook": "-"}}},
			"routes":      []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "agent", "active_policy": "inject", "config": map[string]any{}}},
			"secret_refs": map[string]any{},
		}},
	})
	pkg, _ := hostPackage(t, t.TempDir(), "antigravity")
	d := extensiontest.Daemon(t, extensiontest.Package(pkg), extensiontest.Options{Config: cfg})
	c := d.Client()
	submit := func(typ, delivery string) {
		t.Helper()
		if _, err := c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: typ, DeliveryID: delivery, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-"+delivery); err != nil {
			t.Fatal(err)
		}
	}
	turn := func(n int) extensiontest.TurnRecord {
		t.Helper()
		var r extensiontest.TurnRecord
		d.Until("agy turn", extensiontest.Deadline, func() bool {
			var ok bool
			r, ok = fake.Turn(n)
			return ok
		})
		return r
	}
	// resumed is the conversation a launch resumed, "" for a new one.
	resumed := func(r extensiontest.TurnRecord) string {
		if i := slices.Index(r.Args, "--conversation"); i >= 0 && i+1 < len(r.Args) {
			return r.Args[i+1]
		}
		return ""
	}
	work := func() client.Work {
		t.Helper()
		page, err := c.Works(context.Background(), url.Values{"scope_id": {"drill"}})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("work: %+v %v", page.Items, err)
		}
		return page.Items[0]
	}

	submit("drill.start", "d1")
	first := turn(1)
	if first.Token == "" || first.Endpoint == "" || len(first.Results) != 1 || first.Results[0].IsError {
		t.Fatalf("turn 1: %+v", first)
	}
	if !strings.Contains(first.Input, "## Already waiting") || resumed(first) != "" {
		t.Fatalf("turn 1 launch: %+v", first)
	}

	// Mid-turn: the log shows what the agent has done so far, and the transcript
	// what the CLI wrote.
	const called = `  tool mcp__open-conduit__call {"operation":"read_context","request_id":"ctx-1"}` + "\n  result {"
	var run string
	d.Until("the call in the live log", extensiontest.Deadline, func() bool {
		execs, err := c.Executions(context.Background(), url.Values{"work_id": {work().ID}})
		if err != nil || len(execs.Items) != 1 {
			return false
		}
		run = execs.Items[0].ID
		live, err := c.RunLive(context.Background(), run, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		log, _ := runview.LiveLog(live.Outputs)
		raw, _ := runview.LiveTranscript(live.Outputs)
		return strings.HasPrefix(live.Outputs[log].Content, "session started\n"+called) && strings.HasPrefix(live.Outputs[raw].Content, `{"event":"init"`)
	})

	// The Event is injected into the running segment's inbox.
	submit("drill.more", "d2")
	d.Until("the injected event in the segment's inbox", extensiontest.Deadline, func() bool { return inboxHasEvent(d.StateDir()) })
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second := turn(2)
	if resumed(second) != "fake-conversation" {
		t.Fatalf("follow-up launch: %q", second.Args)
	}
	if !strings.Contains(second.Input, "## Arrived during this turn") || !strings.Contains(second.Input, "drill.more") {
		t.Fatalf("follow-up input: %s", second.Input)
	}
	d.Until("the Work handed back", extensiontest.Deadline, func() bool { return work().State == "ready" })

	// Once it has ended, the log is the readable one and the transcript the raw.
	d.Until("the ended turn's output", extensiontest.Deadline, func() bool {
		r, err := c.Run(context.Background(), run)
		if err != nil {
			t.Fatal(err)
		}
		log, _ := runview.LogArtifact(r)
		raw, ok := runview.TranscriptArtifact(r)
		if !ok {
			return false
		}
		read := func(id string) string {
			var b strings.Builder
			if err := c.ArtifactContent(context.Background(), id, "", &b); err != nil {
				t.Fatal(err)
			}
			return b.String()
		}
		if got := read(log.ID); !strings.Contains(got, called) || !strings.HasSuffix(got, "turn ended (success)\n") {
			t.Fatalf("the ended turn's log:\n%s", got)
		}
		if got := read(raw.ID); !strings.HasPrefix(got, `{"event":"init"`) {
			t.Fatalf("the ended turn's transcript:\n%s", got)
		}
		return true
	})

	// The next Event is attempt 2, resuming the conversation; it finishes.
	submit("drill.final", "d3")
	third := turn(3)
	if resumed(third) != "fake-conversation" || !strings.Contains(third.Input, "## Since your last turn") || !strings.Contains(third.Input, "drill.final") || strings.Contains(third.Input, "drill.more") {
		t.Fatalf("turn 3: %q\n%s", third.Args, third.Input)
	}
	w := d.WaitWork(work().ID, "completed")
	execs, err := c.Executions(context.Background(), url.Values{"work_id": {w.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(execs.Items) != 2 {
		t.Fatalf("executions: %d, want 2 (the injected event started none)", len(execs.Items))
	}
	if _, ok := fake.Turn(4); ok {
		t.Fatal("a fourth turn ran")
	}
}

// TestAntigravityRefusalsSayWhy: what `config check` prints for a setting or a
// rule the CLI can't honour, from the installed package: the field, and a
// sentence on what isn't supported and what to do instead.
func TestAntigravityRefusalsSayWhy(t *testing.T) {
	releaseLayout(t)
	for config, want := range map[string][2]string{
		`{"provider":{"id":"router"}}`:          {"/provider", "speaks only the Gemini API"},
		`{"sandbox":"workspace-write"}`:         {"/sandbox", "own sandbox isn't supported"},
		`{"extra_args":["-v","--sandbox"]}`:     {"/extra_args/1", "own sandbox isn't supported"},
		`{"deny":["Bash(git push:*)"]}`:         {"/deny/0", "command(git push), because the CLI ignores any other"},
		`{"builtin_tools":["Read"]}`:            {"/builtin_tools", "Use permission_mode, allow and deny"},
		`{"models":["gemini-4-neon-low"]}`:      {"/models", "Give each model a binding of its own"},
		`{"secret_env":{"k":"GEMINI_API_KEY"}}`: {"/secret_env/k", "add it to the binding's secret_names"},
	} {
		doc, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{},
			"scopes": []any{map[string]any{"id": "s", "name": "S",
				"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}},
				"bindings":      []any{map[string]any{"name": "agent", "executor": "antigravity", "requires": map[string]any{}, "operations": []any{}, "secret_names": []any{}, "config": json.RawMessage(config)}},
				"routes":        []any{}, "secret_refs": map[string]any{}}}})
		diags, err := bootstrap.ValidateConfig(doc)
		if err != nil || len(diags) != 1 || diags[0].Path != "scopes/0/bindings/0/config"+want[0] || !strings.Contains(diags[0].Message, want[1]) {
			t.Errorf("%s: %+v %v, want %q at %s", config, diags, err, want[1], want[0])
		}
	}
}
