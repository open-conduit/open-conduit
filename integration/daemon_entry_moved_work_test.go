package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensions/pagerduty"
	"github.com/open-conduit/open-conduit/extensions/pagerduty/pagerdutytest"
)

// TestDaemonMovedEntryWithWorkedItems moves a GitHub entry to another scope
// after its old one has worked an issue. That issue is the old scope's Work's
// for good, so the new scope's reconcile leaves it out and still takes a new
// issue, and doctor says so without calling the reconcile failed. Reopening
// the old issue starts a new generation, which is the new scope's (#1289).
func TestDaemonMovedEntryWithWorkedItems(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	alice := githubtest.User{Login: "alice", Type: "User"}
	worked := fake.OpenIssue("Before the move", "", alice, "agent-ready")
	d := newDrill(t)
	if err := os.WriteFile(d.config, scopeRemovedConfig(fake.URL, "old"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	completed := func(scope string) int {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {scope}, "limit": {"200"}})
		if err != nil {
			return -1
		}
		n := 0
		for _, w := range page.Items {
			if w.State == "completed" {
				n++
			}
		}
		return n
	}
	var lag client.Check
	reconciled := func() string {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return ""
		}
		lag = check(r, "reconcile_lag")
		return strings.Join(lag.Items, "\n")
	}
	scans := 0
	reconcile := func(scope string) {
		t.Helper()
		s, err := d.c.Scope(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		scans++
		if _, err := d.c.ReconcileScope(ctx, scope, s.Revision, fmt.Sprint("scan-", scans)); err != nil {
			t.Fatal(err)
		}
	}
	d.until("the old scope's Work on the issue", 30*time.Second, func() bool { return completed("old") == 1 })

	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := scopeRemovedConfig(fake.URL, "new=old")
	v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "move"); err != nil {
		t.Fatal(err)
	}

	fake.AddComment(worked, alice, "Thanks, that did it")
	fake.OpenIssue("After the move", "", alice, "agent-ready")
	reconcile("new")
	d.until("the new issue's Work in the new scope", 30*time.Second, func() bool { return completed("new") == 1 })
	d.until("doctor to say what was left out", 30*time.Second, func() bool {
		return strings.Contains(reconciled(), "left to Work in scope old (0 unfinished)")
	})
	if lag.Status != "ok" || lag.Code != "current" {
		t.Fatalf("doctor's reconcile_lag after the move: %+v", lag)
	}
	if got := completed("old"); got != 1 {
		t.Fatalf("the old scope has %d completed Work after the move, want 1", got)
	}

	fake.CloseIssue(worked, "completed")
	fake.ReopenIssue(worked)
	reconcile("new")
	d.until("the reopened issue's Work in the new scope", 30*time.Second, func() bool { return completed("new") == 2 })
}

// TestDaemonMovedEntryEndsWorkThatWaits moves a GitHub entry to another scope
// while its old one has an agent waiting on a PR. The checked config says the
// apply will end that Work, and the apply does, with the reason on the Work
// and on the issue. What then happens to the PR, pushed or scanned, reaches
// nobody in the old scope; a new issue is the new scope's, and so is the old
// one once it is reopened (#1408).
func TestDaemonMovedEntryEndsWorkThatWaits(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	alice := githubtest.User{Login: "alice", Type: "User"}
	issue := fake.OpenIssue("Fix the header", "", alice, "agent-ready")
	// The agent hands back and waits, as one that opened a PR does.
	waits := func(ids ...string) []byte {
		out := bytes.ReplaceAll(scopeRemovedConfig(fake.URL, ids...), []byte("os outcome completed"), []byte("os outcome handoff"))
		return bytes.ReplaceAll(out, []byte(`\"done\"`), []byte(`\"building\"`))
	}
	d := newDrill(t)
	if err := os.WriteFile(d.config, waits("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0"}
	d.start("")
	ctx := context.Background()
	works := func(scope string) []client.Work {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {scope}, "limit": {"200"}})
		if err != nil {
			return nil
		}
		return page.Items
	}
	var addr string
	d.until("webhooks listening", 30*time.Second, func() bool {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return false
		}
		m := listenerAddr.FindStringSubmatch(check(r, "webhooks").Detail)
		if m != nil {
			addr = m[1]
		}
		return m != nil
	})
	deliveries := 0
	post := func(event string, body []byte) {
		t.Helper()
		deliveries++
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/github/github", bytes.NewReader(body))
		req.Header = githubtest.Sign("hook-secret", event, fmt.Sprint("moved-", deliveries), body)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusAccepted {
			t.Fatalf("%s delivery: %d", event, res.StatusCode)
		}
	}
	scans := 0
	reconcile := func() {
		t.Helper()
		s, err := d.c.Scope(ctx, "new")
		if err != nil {
			t.Fatal(err)
		}
		scans++
		if _, err := d.c.ReconcileScope(ctx, "new", s.Revision, fmt.Sprint("moved-scan-", scans)); err != nil {
			t.Fatal(err)
		}
	}
	labelled := func(want ...string) bool { return equal(fake.Labels(issue), want...) }
	d.until("the agent to hand back and wait", 30*time.Second, func() bool {
		w := works("old")
		return len(w) == 1 && w[0].State == "ready" && labelled("agent-in-progress", "agent-ready")
	})
	waiting := works("old")[0]
	const sha = "abc1234def"
	pr := fake.OpenPull("Fix the header", fmt.Sprintf("Closes #%d", issue), "agent/issue-1", sha, alice)
	post("pull_request", fake.PullHook("opened", pr))

	next := waits("old=", "new=old")
	for text, want := range map[string]int{string(waits("old")): 0, string(next): 1} {
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(text))
		if err != nil {
			t.Fatal(err)
		}
		if len(v.EndsWork) != want || want == 1 && v.EndsWork[0] != (client.EndedWork{WorkID: waiting.ID, ScopeID: "old", Source: "github/old/widgets"}) {
			t.Fatalf("a checked config that ends %d Work says %+v", want, v.EndsWork)
		}
	}
	if w := works("old"); len(w) != 1 || w[0].State != "ready" {
		t.Fatalf("checking a config changed the Work: %+v", w)
	}
	file := filepath.Join(d.root, "next.json")
	if err := os.WriteFile(file, next, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "config", "apply", file).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "This apply ends 1 unfinished Work") || !strings.Contains(string(out), waiting.ID+" in scope old (from github/old/widgets)") {
		t.Fatalf("config apply: %v\n%s", err, out)
	}
	d.until("the old scope's Work to end", 30*time.Second, func() bool {
		w := works("old")
		return len(w) == 1 && w[0].State == "cancelled"
	})
	told := func() (notices int) {
		for _, c := range fake.Comments(issue) {
			if strings.Contains(c.Body, gh.MovedNotice) {
				notices++
			}
		}
		return notices
	}
	d.until("the issue to say so and lose the agent's label", 30*time.Second, func() bool { return told() == 1 && labelled("agent-ready") })
	var why string
	for _, e := range gateEvents(d.c, url.Values{"scope_id": {"old"}}) {
		if e.Type == domain.TypeSourceMoved && e.WorkID == waiting.ID {
			why = string(e.Data.Data)
		}
	}
	if !strings.Contains(why, "moved to another scope") {
		t.Fatalf("the ended Work's history says %q", why)
	}

	// The news the Work was waiting for: a review comment, a failed check and
	// the merge, each delivered and then scanned.
	before := len(gateEvents(d.c, url.Values{"scope_id": {"old"}}))
	comment := fake.AddComment(pr, alice, "Use the new colour")
	post("issue_comment", fake.CommentHook("created", comment))
	fake.SetCheck(sha, "ci", "completed", "failure")
	post("check_run", fake.CheckRunHook(sha, pr))
	fake.MergePull(pr)
	post("pull_request", fake.PullHook("closed", pr))
	fresh := fake.OpenIssue("After the move", "", alice, "agent-ready")
	reconcile()
	d.until("the new issue's Work in the new scope", 30*time.Second, func() bool {
		w := works("new")
		return len(w) == 1 && w[0].State == "ready" && equal(fake.Labels(fresh), "agent-in-progress", "agent-ready")
	})
	fake.CloseIssue(issue, "completed")
	fake.ReopenIssue(issue)
	reconcile()
	d.until("the reopened issue's Work in the new scope", 30*time.Second, func() bool {
		return len(works("new")) == 2 && labelled("agent-in-progress", "agent-ready")
	})
	if got := gateEvents(d.c, url.Values{"scope_id": {"old"}}); len(got) != before {
		t.Fatalf("the old scope got %d Events after the move: %+v", len(got)-before, got)
	}
	if w := works("old"); len(w) != 1 || w[0].State != "cancelled" {
		t.Fatalf("the old scope's Work after the move: %+v", w)
	}
	if n := told(); n != 1 {
		t.Fatalf("the issue was told %d times", n)
	}
	r, err := d.c.Doctor(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := check(r, "reconcile_lag"); c.Status != "ok" || strings.Contains(strings.Join(c.Items, " "), "(1 unfinished)") {
		t.Fatalf("doctor after the move: %+v", c)
	}
}

// TestDaemonForeseesAMovedEntrysDefaultNamespace moves an entry whose config
// names no namespace: PagerDuty fills one in, so only its package can say
// which source the entry reads. The checked config names each Work the apply
// then ends, and no other.
func TestDaemonForeseesAMovedEntrysDefaultNamespace(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(map[bool]string{false: "applied through the daemon", true: "applied with no daemon"}[offline], func(t *testing.T) {
			foreseesDefaultNamespace(t, offline)
		})
	}
}

func foreseesDefaultNamespace(t *testing.T, offline bool) {
	fake := pagerdutytest.New()
	defer fake.Close()
	pagerduty.SeedFixture(fake)
	t.Setenv("OC_TEST_PAGERDUTY_TOKEN", pagerduty.FixtureToken)
	ops := []string{"read_context", "declare_outcome"}
	// The entry is in scope in, and the other scope has none.
	conf := func(in string) []byte {
		scopes := []any{}
		for _, id := range []string{"old", "new"} {
			scope := map[string]any{"id": id, "name": id,
				"authorization": map[string]any{"connections": []string{"pagerduty"}, "operations": ops, "read_scopes": []any{}},
				"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
					"config": map[string]any{"command": `os outcome handoff --summary looking --schema core.turn.v1 --data '{"status":"building"}' --request-id done >/dev/null`}}},
				"routes": []any{map[string]any{"name": "incidents", "handler": "pagerduty", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			}
			if id == in {
				scope["extensions"] = []any{map[string]any{"name": "oncall", "type": "pagerduty", "connection": "pagerduty", "secret_names": []any{}, "config": map[string]any{"scope": id}}}
			}
			scopes = append(scopes, scope)
		}
		b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"reconcile_seconds": 3600},
			"connections": []any{map[string]any{"id": "pagerduty", "type": "pagerduty", "config": map[string]any{"api_url": fake.URL}, "secret_refs": map[string]any{pagerduty.SecretToken: "env:OC_TEST_PAGERDUTY_TOKEN"}}},
			"scopes":      scopes})
		return b
	}
	d := newDrill(t)
	// Installed as an operator installs it: this one isn't bundled.
	hostPackageDir(t, filepath.Join(d.root, "extensions"), pagerduty.Name)
	if err := os.WriteFile(d.config, conf("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	states := func() map[string]string {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"old"}, "limit": {"200"}})
		if err != nil {
			return nil
		}
		out := map[string]string{}
		for _, w := range page.Items {
			out[w.ID] = w.State
		}
		return out
	}
	all := func(state string) bool {
		got := states()
		for _, s := range got {
			if s != state {
				return false
			}
		}
		return len(got) == 3 // the fixture's triggered incidents
	}
	d.until("each incident's agent to hand back and wait", 30*time.Second, func() bool { return all("ready") })

	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := d.c.ValidateConfig(ctx, json.RawMessage(conf("old"))); err != nil || len(v.EndsWork) != 0 {
		t.Fatalf("a config that moves nothing: %+v, %v", v.EndsWork, err)
	}
	next := conf("new")
	v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
	if err != nil {
		t.Fatal(err)
	}
	var foreseen []string
	for _, w := range v.EndsWork {
		if w.ScopeID != "old" || w.Source != "pagerduty" {
			t.Fatalf("foreseen %+v", w)
		}
		foreseen = append(foreseen, w.WorkID)
	}
	// By ID: an incident's agent may have started another turn since.
	slices.Sort(foreseen)
	if before := slices.Sorted(maps.Keys(states())); !slices.Equal(foreseen, before) {
		t.Fatalf("the checked config foresees %v, want %v", foreseen, before)
	}
	// config check says the same of a file, with the daemon running or not.
	checked := func(config []byte) string {
		t.Helper()
		// Beside the config file, where the daemon's packages are found.
		file := filepath.Join(filepath.Dir(d.config), "checked.json")
		if err := os.WriteFile(file, config, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "config", "check", "--file", file).CombinedOutput()
		if err != nil || !strings.HasSuffix(string(out), "valid\n") {
			t.Fatalf("config check: %v\n%s", err, out)
		}
		return string(out)
	}
	lists := func(out, lead string) {
		t.Helper()
		if !strings.Contains(out, fmt.Sprintf("%s ends %d unfinished Work", lead, len(foreseen))) {
			t.Fatalf("not told that it ends %d Work:\n%s", len(foreseen), out)
		}
		for _, id := range foreseen {
			if !strings.Contains(out, id+" in scope old (from pagerduty)") {
				t.Fatalf("%s is left out:\n%s", id, out)
			}
		}
	}
	if offline {
		d.stop()
	}
	if out := checked(conf("old")); out != "valid\n" {
		t.Fatalf("checking a config that moves nothing: %s", out)
	}
	lists(checked(next), "Applying this config")
	if offline {
		file := filepath.Join(d.root, "next.json")
		if err := os.WriteFile(file, next, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "config", "apply", "--offline", file, "--generation", current.Generation, "--config", d.config).CombinedOutput()
		if err != nil {
			t.Fatalf("config apply --offline: %v\n%s", err, out)
		}
		lists(string(out), "This apply")
		d.start("")
	} else if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "move"); err != nil {
		t.Fatal(err)
	}
	d.until("the old scope's Work to end", 30*time.Second, func() bool { return all("cancelled") })
}
