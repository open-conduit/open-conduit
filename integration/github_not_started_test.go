package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// unstarted is what github.issue.view says of an issue whose agent hasn't
// started (#1707).
type unstarted struct {
	State       string `json:"state"`
	WaitingFor  string `json:"waiting_for"`
	WaitEndedAt string `json:"wait_ended_at"`
	Why         string `json:"why"`
	Note        string `json:"note"`
}

// notStarted has a's agent read an issue, and returns what it is told of the
// issue's own agent, nil when the reply doesn't say it hasn't started.
func (e *toolsEnv) notStarted(a runtime.Attempt, in map[string]any) *unstarted {
	e.t.Helper()
	said, ok := e.must(a, gh.OpIssueView, "", in)["not_started"]
	if !ok {
		return nil
	}
	var out unstarted
	if err := json.Unmarshal(mustJSON(said), &out); err != nil {
		e.t.Fatal(err)
	}
	return &out
}

func (e *toolsEnv) wantNotStarted(when string, a runtime.Attempt, n int, want unstarted) {
	e.t.Helper()
	got := e.notStarted(a, map[string]any{"number": n})
	if got == nil || got.State != want.State || got.WaitingFor != want.WaitingFor || got.WaitEndedAt != want.WaitEndedAt || got.Why != want.Why || !strings.Contains(got.Note, want.Note) {
		e.t.Fatalf("%s: %+v\nwant %+v", when, got, want)
	}
}

// Another agent reading a held issue is told that it is still held and for
// what, then that its wait is over and it only waits for a slot, from the
// moment what it waited for happens: the hold's own last attempt waits for a
// slot too. Once its agent starts there is nothing to say.
func TestGitHubIssueViewSaysAHeldIssueIsOnlyQueued(t *testing.T) {
	e := newToolsEnv(t)
	_, other := e.claim("Waits for wave 2", "")
	reader := e.start(other.ID)
	dep := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
	full := false
	e.delay = func(domain.ID) (inproc.StartDelay, bool) {
		return inproc.StartDelay{Code: "capacity_scope", Queued: true}, full
	}
	n, w := e.heldClaim("Wave 2", "<!-- waitFor: issue:"+itoa(dep)+":closed -->")
	e.wantNotStarted("before the hold is set", reader, n, unstarted{State: "queued", Note: "what it waits for hasn't been looked at yet"})
	if why := e.runHold(w.ID); why != "" {
		t.Fatalf("released before what it waits for: %q", why)
	}
	e.wantNotStarted("held", reader, n, unstarted{State: "held", WaitingFor: "#" + itoa(dep) + " to close", Note: "starts by itself once what it waits for happens"})

	e.fake.CloseIssue(dep, "completed")
	e.sync()
	full = true
	ended := e.clock.Now().UTC().Format(time.RFC3339)
	queued := unstarted{State: "queued", WaitEndedAt: ended, Why: "This issue was held, waiting for #" + itoa(dep) + " to close. That has happened: #" + itoa(dep) + " was closed.",
		Note: "Its wait is over, but its agent hasn't started yet: other Work is ahead of it for a slot. It starts by itself"}
	e.wantNotStarted("its wait over, before the hold's last attempt", reader, n, queued)
	e.clock.Add(time.Minute)
	if why := e.runHold(w.ID); why != queued.Why {
		t.Fatalf("release: %q", why)
	}
	e.converge()
	if labels := e.fake.Labels(n); !equal(labels, "scheduled") {
		t.Fatalf("control: the labels tell a released issue from a held one: %v", labels)
	}
	e.wantNotStarted("released, before its agent's first turn", reader, n, queued)

	agent := e.start(w.ID)
	if got := e.notStarted(reader, map[string]any{"number": n}); got != nil {
		t.Fatalf("its agent has started, yet the view says %+v", got)
	}
	e.finish(agent, nil)
	if got := e.notStarted(reader, map[string]any{"number": n}); got != nil {
		t.Fatalf("its agent has had a turn, yet the view says %+v", got)
	}
	// Nor is there anything to say of an issue no Work here has.
	if got := e.notStarted(reader, map[string]any{"number": e.fake.OpenIssue("Later", "", ghAlice, "backlog")}); got != nil {
		t.Fatalf("an issue nobody has claimed: %+v", got)
	}
}

// An issue held until a time says when that came. Whether anything else holds
// it is checked by the hold's next attempt, so the view doesn't say it is over.
func TestGitHubIssueViewOfAnIssueWhoseTimeCame(t *testing.T) {
	e := newToolsEnv(t)
	_, other := e.claim("Reader", "")
	reader := e.start(other.ID)
	at := e.clock.Now().Add(20 * time.Minute).UTC().Truncate(time.Minute)
	n, w := e.heldClaim("Match day", "<!-- runAt: "+at.Format("2006-01-02T15:04Z")+" -->")
	e.runHold(w.ID)
	e.wantNotStarted("before its time", reader, n, unstarted{State: "held", WaitingFor: "until " + at.Format(extension.DueLayout), Note: "held"})
	if e.tick(21*time.Minute, w.ID) != domain.WorkReady {
		t.Fatal("control: its time didn't come")
	}
	e.wantNotStarted("once its time came", reader, n, unstarted{State: "queued", WaitEndedAt: e.clock.Now().UTC().Format(time.RFC3339), Note: "Its wait ended, and it is checked once more before its agent starts: it is about to."})
}

// Work that won't start by itself isn't passed off as queued: the agent is
// told to go to the owner, and what kind of thing keeps it back.
func TestGitHubIssueViewTellsQueuedFromBlocked(t *testing.T) {
	e := newToolsEnv(t)
	_, other := e.claim("Reader", "")
	reader := e.start(other.ID)
	n, w := e.claim("Never held", "")
	var delay *inproc.StartDelay
	e.delay = func(work domain.ID) (inproc.StartDelay, bool) {
		if delay == nil || work != w.ID {
			return inproc.StartDelay{}, false
		}
		return *delay, true
	}
	e.wantNotStarted("about to start", reader, n, unstarted{State: "queued", Note: "Its agent hasn't started yet: it is about to."})
	delay = &inproc.StartDelay{Code: "finish_first", Queued: true}
	e.wantNotStarted("behind started Work", reader, n, unstarted{State: "queued", Note: "other Work is ahead of it for a slot"})
	delay = &inproc.StartDelay{Code: "scope_inactive"}
	e.wantNotStarted("in a disabled scope", reader, n, unstarted{State: "blocked", Note: "something other than a busy slot keeps it back (scope_inactive). Tell the owner"})
	delay = nil

	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = control.HoldWork(context.Background(), w.ID, e.work(w.ID).Revision, "waiting for legal", "hold-1"); err != nil {
		t.Fatal(err)
	}
	e.wantNotStarted("held by a person", reader, n, unstarted{State: "blocked", Note: "a person put it on hold. The owner can see why"})
	if got := e.notStarted(reader, map[string]any{"number": n}); strings.Contains(got.Note, "legal") {
		t.Fatalf("the owner's own words for the hold are shown to an agent: %q", got.Note)
	}

	// One that still waits for something else says both.
	m, v := e.heldClaim("Wave 2", "<!-- waitFor: issue:"+itoa(e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog"))+":closed -->")
	e.runHold(v.ID)
	if _, err = control.HoldWork(context.Background(), v.ID, e.work(v.ID).Revision, "waiting for legal", "hold-2"); err != nil {
		t.Fatal(err)
	}
	if got := e.notStarted(reader, map[string]any{"number": m}); got.State != "blocked" || !strings.HasSuffix(got.WaitingFor, " to close") || !strings.HasPrefix(got.Note, "It won't start even once what it waits for happens: a person put it on hold.") {
		t.Fatalf("held by a person and still waiting: %+v", got)
	}
}

// Another project's issue says so only to a project that may read that
// project's events, as waiting on its agent needs. Being allowed to file issues
// there lets it read the issue and no more.
func TestGitHubIssueViewOfAnotherProjectsWorkNeedsReadScope(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	n := ops.OpenIssue("Deploys are slow", "", ghAlice)
	for range 50 {
		res, err := e.ingress.Reconcile(context.Background(), "github/ops")
		if err != nil {
			t.Fatal(err)
		}
		if res.Complete {
			break
		}
	}
	e.route()
	if err := storage.View(context.Background(), e.store, e.clock.Now(), func(tx storage.Tx) error {
		w, err := tx.WorkByCorrelation(domain.CorrelationKey{Source: "github/github.com/octo/ops", ExternalID: gh.IssueKey(n, "")})
		if err == nil && w.ScopeID != "ops" {
			err = errors.New("claimed in " + string(w.ScopeID))
		}
		return err
	}); err != nil {
		t.Fatalf("control: the other project has no Work on its issue: %v", err)
	}
	_, w := e.claim("Needs faster deploys", "")
	reader := e.start(w.ID)
	view := map[string]any{"project": "ops", "number": n}
	allow := func(read, file bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.aliasOK, e.fileOK = read, file
	}
	allow(false, true)
	if got := e.notStarted(reader, view); got != nil {
		t.Fatalf("a project that may only file there is told of its Work: %+v", got)
	}
	allow(true, false)
	if got := e.notStarted(reader, view); got == nil || got.State != "queued" {
		t.Fatalf("a project that may read there: %+v", got)
	}
}

// TestDaemonGitHubIssueViewWhileNoSlotIsFree is the report behind #1707 on the
// composed daemon: with the project's one slot taken by the agent that asks, a
// held issue whose wait is over reads as queued, and starts once the slot is
// free.
func TestDaemonGitHubIssueViewWhileNoSlotIsFree(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	fake.Advance(time.Since(fake.Now())) // a scan reads what closed lately
	dir := t.TempDir()
	alice := githubtest.User{Login: "alice", Type: "User"}
	dep := fake.OpenIssue("Wave 1", "", alice, "backlog")
	held := fake.OpenIssue("Wave 2", "<!-- waitFor: issue:"+itoa(dep)+":closed -->", alice, "scheduled")

	// The reader keeps the slot until the held issue reads as queued for it;
	// any other issue's agent finishes at once.
	script := `cd '` + dir + `' && if os call github.issue.view | grep -q 'Reads the other'; then ` +
		`i=0; while [ $i -lt 300 ]; do os call github.issue.view --output data --data '{"number":` + itoa(held) + `}' > view.json; ` +
		`if grep -q wait_ended_at view.json && grep -q 'for a slot' view.json; then cp view.json queued.json; break; fi; cp view.json held.json; i=$((i+1)); sleep 0.2; done; fi; ` +
		`os outcome completed --summary fixed --schema core.turn.v1 --data '{"status":"done"}' --request-id done >/dev/null`
	var cfg map[string]any
	if err := json.Unmarshal(githubToolsDaemonConfig(fake.URL), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["limits"] = map[string]any{"concurrency": 1}
	auth, run := scope["authorization"].(map[string]any), scope["bindings"].([]any)[0].(map[string]any)
	auth["operations"], run["operations"] = append(auth["operations"].([]any), "github.issue.view"), append(run["operations"].([]any), "github.issue.view")
	run["config"] = map[string]any{"command": script}
	d := newDrill(t)
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, b, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	state := func(title string) string {
		page, err := d.c.Works(context.Background(), nil)
		if err != nil {
			return ""
		}
		for _, w := range page.Items {
			if w.Display != nil && strings.Contains(w.Display.Title, title) {
				return w.State
			}
		}
		return ""
	}
	d.until("the issue held", 60*time.Second, func() bool { return state("Wave 2") == "waiting" })
	fake.OpenIssue("Reads the other", "", alice, "bug")
	read := func(name string) *unstarted {
		var out struct {
			NotStarted *unstarted `json:"not_started"`
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || json.Unmarshal(b, &out) != nil {
			return nil
		}
		return out.NotStarted
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the reader last saw %+v", read("view.json"))
		}
	})
	d.until("the reader sees it held", 60*time.Second, func() bool { return read("held.json") != nil })
	if got := read("held.json"); got.State != "held" || got.WaitingFor != "#"+itoa(dep)+" to close" {
		t.Fatalf("while held: %+v", got)
	}
	fake.Advance(time.Since(fake.Now()))
	fake.CloseIssue(dep, "completed")
	d.until("the reader sees it queued", 60*time.Second, func() bool { return read("queued.json") != nil })
	if got := read("queued.json"); got.State != "queued" || !strings.Contains(got.Why, "That has happened: #"+itoa(dep)+" was closed.") || !strings.Contains(got.Note, "It starts by itself when its turn comes") {
		t.Fatalf("while no slot is free: %+v", got)
	}
	d.until("it is worked once the slot is free", 60*time.Second, func() bool { return state("Wave 2") == "completed" })
}
