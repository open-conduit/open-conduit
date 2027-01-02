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

// The ways a config that moves an entry becomes the daemon's.
const (
	throughDaemon = "applied through the daemon"
	withNoDaemon  = "applied with no daemon"
	asFragment    = "applied as an include's fragment"
	intoFragment  = "taken into an include from the config file"
	asStartConfig = "started on by a restore"
	asAdopted     = "adopted over a stored config that doesn't validate"
)

// TestDaemonForeseesAMovedEntrysDefaultNamespace moves an entry whose config
// names no namespace: PagerDuty fills one in, so only its package can say
// which source the entry reads. Whichever way the config becomes the daemon's,
// the operator is told first of each Work it then ends, and no other.
func TestDaemonForeseesAMovedEntrysDefaultNamespace(t *testing.T) {
	for _, how := range []string{throughDaemon, withNoDaemon, asFragment, intoFragment, asStartConfig, asAdopted} {
		t.Run(how, func(t *testing.T) { foreseesDefaultNamespace(t, how) })
	}
}

func foreseesDefaultNamespace(t *testing.T, how string) {
	fake := pagerdutytest.New()
	defer fake.Close()
	pagerduty.SeedFixture(fake)
	t.Setenv("OC_TEST_PAGERDUTY_TOKEN", pagerduty.FixtureToken)
	d := newDrill(t)
	ops := []string{"read_context", "declare_outcome"}
	scope := func(id string, entry bool) map[string]any {
		out := map[string]any{"id": id, "name": id,
			"authorization": map[string]any{"connections": []string{"pagerduty"}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"command": `os outcome handoff --summary looking --schema core.turn.v1 --data '{"status":"building"}' --request-id done >/dev/null`}}},
			"routes": []any{map[string]any{"name": "incidents", "handler": "pagerduty", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
		}
		if entry {
			out["extensions"] = []any{map[string]any{"name": "oncall", "type": "pagerduty", "connection": "pagerduty", "secret_names": []any{}, "config": map[string]any{"scope": id}}}
		}
		return out
	}
	document := func(includes []any, scopes ...any) []byte {
		b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"reconcile_seconds": 3600}, "includes": includes,
			"connections": []any{map[string]any{"id": "pagerduty", "type": "pagerduty", "config": map[string]any{"api_url": fake.URL}, "secret_refs": map[string]any{pagerduty.SecretToken: "env:OC_TEST_PAGERDUTY_TOKEN"}}},
			"scopes":      scopes})
		return b
	}
	// The entry is in scope in, and the other scope has none.
	conf := func(in string) []byte { return document([]any{}, scope("old", in == "old"), scope("new", in == "new")) }
	// A config file that gives the scopes beneath teams to the include web.
	including := func(scopes ...any) []byte {
		teams := map[string]any{"id": "teams", "name": "teams", "authorization": map[string]any{"connections": []string{"pagerduty"}, "operations": ops, "read_scopes": []any{}}}
		return document([]any{map[string]any{"name": "web", "parent": "teams", "executors": []string{"shell"}, "extension_types": []string{"pagerduty"}}}, append([]any{teams}, scopes...)...)
	}
	write := func(path string, data []byte) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(daemonBinary(t), append([]string{"--data-dir", d.state}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	fragment := func(scopes ...any) string {
		b, _ := json.Marshal(map[string]any{"version": 1, "scopes": scopes})
		return write(filepath.Join(d.root, "fragment.json"), b)
	}

	first := conf("old")
	switch how {
	case asFragment:
		first = including()
	case intoFragment:
		first = including(scope("old", true))
	case asAdopted:
		// An entry of a package the daemon won't have when it starts again,
		// on shared state, where a config is adopted only when asked for.
		dir, _ := assemble(t, t.TempDir(), packageBinaries(t)["notes-extension"])
		run("extension", "install", dir, "--config", d.config)
		service := write(filepath.Join(d.root, "service.json"), []byte(`{"notes":[]}`))
		first = document([]any{}, scope("old", true), scope("new", false), map[string]any{"id": "noted", "name": "noted",
			"extensions": []any{map[string]any{"name": "notes", "type": "notes", "secret_names": []any{}, "config": map[string]any{"service": service, "scope": "noted"}}}})
		choice, _ := json.Marshal(map[string]any{"backend": "faultinject-shared", "location": filepath.Join(d.root, "shared.db")})
		write(filepath.Join(d.state, "storage.json"), choice)
	}
	// Installed as an operator installs it: this one isn't bundled.
	hostPackageDir(t, filepath.Join(d.root, "extensions"), pagerduty.Name)
	write(d.config, first)
	d.start("")
	if how == asFragment {
		if out := run("config", "include", "apply", "web", fragment(scope("old", true), scope("new", false))); strings.Contains(out, "unfinished Work") {
			t.Fatalf("applying a fragment that moves nothing: %s", out)
		}
	}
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
	waiting := slices.Sorted(maps.Keys(states()))
	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}

	foresees := func(ends []client.EndedWork) {
		t.Helper()
		var got []string
		for _, w := range ends {
			if w.ScopeID != "old" || w.Source != "pagerduty" {
				t.Fatalf("foreseen %+v", w)
			}
			got = append(got, w.WorkID)
		}
		// By ID: an incident's agent may have started another turn since.
		if slices.Sort(got); !slices.Equal(got, waiting) {
			t.Fatalf("foreseen %v, want %v", got, waiting)
		}
	}
	lists := func(out, lead string) {
		t.Helper()
		if !strings.Contains(out, fmt.Sprintf("%s ends %d unfinished Work", lead, len(waiting))) || strings.Count(out, " in scope old (from pagerduty)") != len(waiting) {
			t.Fatalf("not told that it ends %d Work:\n%s", len(waiting), out)
		}
		for _, id := range waiting {
			if !strings.Contains(out, id+" in scope old (from pagerduty)") {
				t.Fatalf("%s is left out:\n%s", id, out)
			}
		}
	}
	// What the daemon, and config check with the daemon running or not, say of
	// a config file before it is applied.
	checked := func(stop bool) {
		t.Helper()
		if v, err := d.c.ValidateConfig(ctx, json.RawMessage(conf("old"))); err != nil || len(v.EndsWork) != 0 {
			t.Fatalf("a config that moves nothing: %+v, %v", v.EndsWork, err)
		}
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(conf("new")))
		if err != nil {
			t.Fatal(err)
		}
		foresees(v.EndsWork)
		if stop {
			d.stop()
		}
		// Beside the config file, where the daemon's packages are found.
		file := filepath.Join(filepath.Dir(d.config), "checked.json")
		if out := run("config", "check", "--file", write(file, conf("old"))); out != "valid\n" {
			t.Fatalf("checking a config that moves nothing: %s", out)
		}
		out := run("config", "check", "--file", write(file, conf("new")))
		if !strings.HasSuffix(out, "valid\n") {
			t.Fatalf("config check: %s", out)
		}
		lists(out, "Applying this config")
	}

	switch how {
	case throughDaemon:
		checked(false)
		lists(run("config", "apply", write(filepath.Join(d.root, "next.json"), conf("new"))), "This apply")
	case withNoDaemon:
		checked(true)
		lists(run("config", "apply", "--offline", write(filepath.Join(d.root, "next.json"), conf("new")), "--generation", current.Generation, "--config", d.config), "This apply")
		d.start("")
	case asFragment:
		lists(run("config", "include", "apply", "web", fragment(scope("old", false), scope("new", true))), "This apply")
	case intoFragment:
		// Dropping an entry ends nothing: its Work waits for one that reads
		// the same source, which the fragment then brings to its own scope.
		if out := run("config", "apply", write(filepath.Join(d.root, "next.json"), including(scope("old", false)))); strings.Contains(out, "unfinished Work") {
			t.Fatalf("applying a config that drops the entry: %s", out)
		}
		file := fragment(scope("new", true))
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		// A team is told of the Work only where it may read it.
		ends := func(name, grants string) []client.EndedWork {
			t.Helper()
			path := filepath.Join(d.root, name+".token")
			run("auth", "add", name, "--out", path, "--grants", grants)
			f, err := client.ReadTokenFile(path)
			if err != nil {
				t.Fatal(err)
			}
			c, err := client.New("unix://"+filepath.Join(d.state, "management.sock"), f.Token)
			if err != nil {
				t.Fatal(err)
			}
			v, err := c.ValidateFragmentText(ctx, "web", text)
			if err != nil {
				t.Fatal(err)
			}
			return v.EndsWork
		}
		if got := ends("blind", "teams=configure"); len(got) != 0 {
			t.Fatalf("an operator who may not read the old scope is told of %+v", got)
		}
		foresees(ends("reader", "teams=configure,old=view"))
		if !all("ready") {
			t.Fatalf("checking a fragment changed the Work: %v", states())
		}
		lists(run("config", "include", "apply", "web", file), "This apply")
	case asStartConfig:
		d.stop()
		bundle := filepath.Join(d.root, "bundle")
		run("backup", "create", bundle, "--unsigned", "--config", d.config)
		write(d.config, conf("new"))
		d.state = filepath.Join(d.root, "restored")
		lists(run("backup", "restore", bundle, "--to", d.state, "--start-config", d.config, "--config", d.config), "Starting on this config")
		d.c = nil // the restore wrote a new credential
		d.start("")
	case asAdopted:
		d.stop()
		if err := os.RemoveAll(filepath.Join(d.root, "extensions", "notes")); err != nil {
			t.Fatal(err)
		}
		write(d.config, document([]any{}, scope("old", false), scope("new", true), map[string]any{"id": "noted", "name": "noted"}))
		d.extra = []string{"--adopt-config", current.Generation}
		d.start("")
		log := string(d.sinceStart())
		for _, id := range waiting {
			told, ended := strings.Index(log, "adopting the config file ends unfinished work"), strings.Index(log, "adopted the config file")
			if told < 0 || told > ended || !strings.Contains(log[:max(ended, 0)], "work="+id+" scope=old namespace=pagerduty") {
				t.Fatalf("the log doesn't say first that adopting ends %s:\n%s", id, log)
			}
		}
	}
	d.until("the old scope's Work to end", 30*time.Second, func() bool { return all("cancelled") })
	if got := slices.Sorted(maps.Keys(states())); !slices.Equal(got, waiting) {
		t.Fatalf("ended %v, want %v", got, waiting)
	}
}
