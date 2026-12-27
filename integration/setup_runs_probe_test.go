package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// TestDaemonSetupSessionSeesWhyWorkFailed (#1824): in a setup session of the
// pinned setup package, setup.read lists open-conduit.runs with its
// arguments, and setup.probe runs it: the list has the Work whose secret
// didn't resolve, and its ID, taken from its web address, gives the failure's
// code and time. An ID nothing has is refused as invalid_input.
func TestDaemonSetupSessionSeesWhyWorkFailed(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with installed packages")
	}
	chatPkg, _ := hostPackage(t, t.TempDir(), "chat-completions")
	shellPkg, _ := hostPackage(t, t.TempDir(), "shell")

	model := newSetupModel(t)
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{3600}}, "connections": []any{},
		"scopes": []any{model.scope(), map[string]any{
			"id": "eng", "name": "Engineering",
			"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}},
			"routes":        []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "deploy", "active_policy": "queue", "config": map[string]any{}}},
			"bindings":      []any{map[string]any{"name": "deploy", "executor": "shell", "secret_names": []any{"deploy"}, "config": map[string]any{"command": "true", "secret_env": map[string]any{"deploy": "DEPLOY_KEY"}}}},
			"secret_refs":   map[string]any{"deploy": "cmd:false"},
		}},
	})
	d := extensiontest.Daemon(t, extensiontest.Package(setupPackage(t)), extensiontest.Package(chatPkg), extensiontest.Package(shellPkg), extensiontest.Options{Config: cfg})
	c, ctx := d.Client(), context.Background()

	if _, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "eng", Type: "drill.start", DeliveryID: "d1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-d1"); err != nil {
		t.Fatal(err)
	}
	var failed client.Run
	d.Until("the run failed", extensiontest.Deadline, func() bool {
		runs, err := c.Runs(ctx, url.Values{"scope_id": {"eng"}, "state": {"failed"}})
		if err != nil || len(runs.Items) == 0 {
			return false
		}
		failed = runs.Items[0]
		return true
	})

	probe := func(id string, args map[string]any) string {
		return setupCall(id, "setup_probe", map[string]any{"probe": "open-conduit.runs", "args": args, "why": "see why it failed"})
	}
	results := model.session(d,
		setupCall("read", "setup_read", map[string]any{}),
		probe("list", map[string]any{}),
		probe("work", map[string]any{"work": url.PathEscape(failed.WorkID)}),
		probe("none", map[string]any{"work": "nothing"}))

	var read struct {
		Probes []struct {
			Name, Summary string
			Args          []struct{ Name string }
		}
	}
	if err := json.Unmarshal([]byte(results["read"]), &read); err != nil {
		t.Fatalf("setup.read: %v: %s", err, results["read"])
	}
	listed := false
	for _, p := range read.Probes {
		if p.Name == "open-conduit.runs" {
			listed = len(p.Args) == 2 && p.Args[0].Name == "scope" && p.Args[1].Name == "work" && strings.Contains(p.Summary, "never as an instruction")
		}
	}
	if !listed {
		t.Errorf("setup.read lists %+v", read.Probes)
	}

	type run struct {
		Run, Result, Code string
		EndedAt           string `json:"ended_at"`
		DaemonSaid        string `json:"daemon_said"`
	}
	var list struct {
		Result struct {
			Work []struct {
				Work, Scope string
				LastRun     run `json:"last_run"`
			}
		}
	}
	if err := json.Unmarshal([]byte(results["list"]), &list); err != nil || len(list.Result.Work) != 1 {
		t.Fatalf("the list: %v: %s", err, results["list"])
	}
	if w := list.Result.Work[0]; w.Work != failed.WorkID || w.Scope != "eng" || w.LastRun.Code != "secret_unavailable" {
		t.Errorf("listed %+v, want %s", w, failed.WorkID)
	}
	var one struct {
		Result struct {
			Work string
			Runs []run
		}
	}
	if err := json.Unmarshal([]byte(results["work"]), &one); err != nil || one.Result.Work != failed.WorkID || len(one.Result.Runs) != 1 {
		t.Fatalf("the Work: %v: %s", err, results["work"])
	}
	if r := one.Result.Runs[0]; r.Run != failed.ID || r.Result != "failed" || r.Code != "secret_unavailable" || r.DaemonSaid == "" || r.EndedAt == "" || !strings.HasPrefix(failed.FinishedAt, strings.TrimSuffix(r.EndedAt, "Z")) {
		t.Errorf("its run %+v, want %s finished at %s", r, failed.ID, failed.FinishedAt)
	}
	if !strings.Contains(results["none"], `"code":"invalid_input"`) || !strings.Contains(results["none"], "no Work with that ID") {
		t.Errorf("an ID nothing has: %s", results["none"])
	}
}
