package integration_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// TestOnlyWorkStartedByHandIsAskedForAnAnswer (#1766): on a real daemon, an
// agent given Work by a person is asked for the answer they are to read, and
// one a route gave Work is not, since it answers where the Event came from.
func TestOnlyWorkStartedByHandIsAskedForAnAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with an installed package")
	}
	root := t.TempDir()
	ops := []string{"read_context"}
	fakes := map[string]*extensiontest.Claude{}
	var bindings []any
	for _, name := range []string{"routed", "asked"} {
		fake, err := extensiontest.FakeClaude(filepath.Join(root, name), extensiontest.Turn{State: "finished", Summary: "looked", Result: "Two bees."})
		if err != nil {
			t.Fatal(err)
		}
		fakes[name] = fake
		bindings = append(bindings, map[string]any{"name": name, "executor": "claude-code", "requires": map[string]any{"toolbelt": "mcp", "inject": true, "resume": true}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"binary": fake.Path, "playbook": "-", "env": map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(root, name, "login")}}})
	}
	cfg, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{},
		"scopes": []any{map[string]any{"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings":      bindings,
			"routes":        []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "routed", "active_policy": "queue", "config": map[string]any{}}},
			"secret_refs":   map[string]any{}}}})
	pkg, _ := hostPackage(t, t.TempDir(), "claude-code")
	d := extensiontest.Daemon(t, extensiontest.Package(pkg), extensiontest.Options{Config: cfg})
	c, ctx := d.Client(), context.Background()

	if _, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "drill.start", DeliveryID: "d1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "d1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWork(ctx, client.WorkRequest{ScopeID: "drill", Kind: extension.KindOperatorTask, Binding: "asked",
		Context: &client.Payload{Schema: extension.SchemaOperatorTask, Data: []byte(`{"title":"Count the bees"}`)}}, "w1"); err != nil {
		t.Fatal(err)
	}
	wording, _ := json.Marshal(modelprovider.PersonResult)
	for name, want := range map[string]bool{"routed": false, "asked": true} {
		var turn extensiontest.TurnRecord
		d.Until("the "+name+" turn", extensiontest.Deadline, func() (ok bool) {
			turn, ok = fakes[name].Turn(1)
			return ok
		})
		args := strings.Join(turn.Args, "\n")
		if !strings.Contains(args, "--json-schema") || strings.Contains(args, string(wording)) != want {
			t.Errorf("the %s turn asks for a person's answer: want %v in\n%s", name, want, args)
		}
	}
}
