package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/jira/jiratest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// toDoOnly is a Jira entry that picks up what is in To Do and moves what it
// claimed out of it.
func toDoOnly(projects string) func(*testing.T, *ghClock) *trackerFake {
	return func(t *testing.T, clock *ghClock) *trackerFake {
		return jiraFakeOf(t, clock, false, `{"namespace":"jira/acme/proj","scope":"proj","projects":`+projects+`,"jql":"status = \"To Do\"","transitions":{"claimed":"In Progress"}}`)
	}
}

func (e *trEnv) works() int {
	n := 0
	e.read(func(tx storage.Tx) error {
		works, err := tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(e.f.scope)})
		n = len(works)
		return err
	})
	return n
}

// An entry's jql chooses the issues to pick up, and one picked up is read by
// every scan until its Work finishes: here the claim itself moves it out of
// the jql, and it may then be moved to another project too. That is one read
// a scan, and none of an issue nobody works on.
func TestTrackerJiraFollowsAnIssueThatLeavesTheJQL(t *testing.T) {
	const moved = "OPS-70"
	for name, c := range map[string]struct{ projects, to string }{
		"where it was":            {`["PROJ"]`, ""},
		"to a project of its own": {`["PROJ","OPS"]`, moved},
		"to a project outside it": {`["PROJ"]`, moved},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, toDoOnly(c.projects), false)
			f := e.f
			key := f.key1
			f.addIssue(f.key1, "Header wobbles", f.open)
			// None of these is claimed: one never matched, one stopped matching
			// before a scan, and one a scan saw but its label kept back.
			f.addIssue(f.key2, "Somebody's own", "In Progress")
			f.addIssue(f.key3, "Taken by hand", f.open)
			f.move(f.key3, "In Progress")
			f.addIssue(f.other, "Later", f.open, "backlog")
			e.sync()
			f.move(f.other, "In Progress")
			w, ok := e.workFor("issue/" + key)
			if !ok {
				t.Fatal("no Work")
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, nil)
			e.converge()
			if _, status, _ := f.snapshot(key); status != "In Progress" {
				t.Fatalf("claimed, the issue is in %s", status)
			}
			if c.to != "" {
				e.sync()
				f.relocate(key, c.to)
				key = c.to
			}

			f.comment(key, "Ada", "Blue, please.")
			e.sync()
			if q := e.queued(w.ID); len(q) != 1 || q[0] != f.typ+".comment.human" {
				t.Fatalf("the answer: %v", q)
			}
			before := f.reads(key)
			if again := e.reconcile(e.source); again != 0 || f.reads(key) != before+1 {
				t.Fatalf("an unchanged scan accepted %d with %d reads, want 0 with 1", again, f.reads(key)-before)
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, nil)

			f.move(key, f.done)
			e.sync()
			if q := e.queued(w.ID); len(q) != 1 || q[0] != f.typ+".issue.closed" {
				t.Fatalf("the close: %v", q)
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkCompleted, nil)

			// Its Work finished, it is no longer read, reopened or not.
			before = f.reads(key)
			e.sync()
			f.move(key, "In Progress")
			e.sync()
			if n := f.reads(key) - before; n != 0 {
				t.Fatalf("read %d times after its Work finished", n)
			}
			for _, other := range []string{f.key2, f.key3, f.other} {
				if n := f.reads(other); n != 0 {
					t.Errorf("%s, which nobody works on, was read %d times", other, n)
				}
			}
			if n := e.works(); n != 1 {
				t.Fatalf("%d Works, want the one whose issue matched", n)
			}
			// It is claimed again once it matches, where the entry reads it.
			f.move(key, f.open)
			e.sync()
			if n, want := e.works(), map[bool]int{true: 2, false: 1}[e.service.Owns(key)]; n != want {
				t.Fatalf("back in the jql: %d Works, want %d", n, want)
			}
		})
	}
}

// An issue closed and reopened outside the jql while its Work is unfinished
// is a new generation, which the jql doesn't select: following the Work
// doesn't claim it.
func TestTrackerJiraReopenedOutsideTheJQLStartsNoWork(t *testing.T) {
	e := newTrackerEnv(t, toDoOnly(`["PROJ"]`), false)
	f := e.f
	f.addIssue(f.key1, "Header wobbles", f.open)
	e.sync()
	f.move(f.key1, f.done)
	e.clock.Add(time.Minute)
	f.move(f.key1, "In Progress")
	f.comment(f.key1, "Ada", "I'll take it from here.")
	e.sync()
	if n := e.works(); n != 1 {
		t.Fatalf("%d Works, want 1", n)
	}
	f.move(f.key1, f.open)
	e.sync()
	if n := e.works(); n != 2 {
		t.Fatalf("once it matches: %d Works, want 2", n)
	}
}

// A delivery about an issue that left the jql makes the observation a scan
// does while its Work is unfinished, so neither undoes the other.
func TestTrackerJiraPushOfAFollowedIssueIsTheScans(t *testing.T) {
	e := newTrackerEnv(t, toDoOnly(`["PROJ"]`), false)
	f := e.f
	f.addIssue(f.key1, "Header wobbles", f.open)
	e.sync()
	f.move(f.key1, "In Progress")
	e.sync()
	versions := func() (n int) {
		e.read(func(tx storage.Tx) error {
			all, err := tx.Events(0, 0)
			n = 0
			for _, a := range all {
				if a.Event.Type == f.typ+".issue.open" {
					n++
				}
			}
			return err
		})
		return n
	}
	scanned := versions()
	hook, _ := json.Marshal(tracker.Hook{ID: "d1", Event: "issue", Issues: []string{f.key1}})
	if _, _, err := e.ingress.Deliver(context.Background(), e.source, extension.Delivery{ID: "d1", ReceivedAt: e.clock.Now(), ContentType: tracker.DeliveryContentType(f.typ), Body: hook}); err != nil {
		t.Fatal(err)
	}
	e.route()
	if n := versions(); n != scanned {
		t.Fatalf("a delivery about an unchanged issue made version %d of it, after a scan's %d", n, scanned)
	}
	if again := e.reconcile(e.source); again != 0 {
		t.Fatalf("a scan after the delivery accepted %d", again)
	}
}

// A close reaches unfinished Work however long the daemon was away, past the
// horizon a scan's listing looks back to.
func TestTrackerCloseBeforeTheHorizonReachesItsWork(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, make, false)
			f := e.f
			f.addIssue(f.key1, "Header wobbles", f.open)
			e.sync()
			w, _ := e.workFor("issue/" + f.key1)
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, nil)
			f.comment(f.key1, "Ada", "Not needed after all.")
			f.move(f.key1, f.done)
			e.clock.Add(2 * e.f.settings.ClosedHorizon)
			e.sync()
			q := e.queued(w.ID)
			slices.Sort(q)
			if !slices.Equal(q, []string{f.typ + ".comment.human", f.typ + ".issue.closed"}) {
				t.Fatalf("queued %v", q)
			}
		})
	}
}

// followedScript asks on the issue and waits, says it heard each answer and
// waits again, and finishes once the issue closes.
const followedScript = `set -e
case "$OS_TRIGGER_TYPE" in
jira.issue.closed) os outcome completed --summary closed --schema core.turn.v1 --data '{"status":"finished"}' --request-id done >/dev/null; exit ;;
jira.comment.human) os call jira.issue.comment --data '{"body":"Blue it is."}' --request-id heard >/dev/null ;;
*) os call jira.issue.comment --data '{"body":"Which colour?"}' --request-id ask >/dev/null ;;
esac
os wait --type jira.comment.human,jira.issue.closed --timeout 3600 --request-id wait >/dev/null
`

// TestDaemonJiraFollowsAnIssueOutOfItsJQL drives the daemon with no webhook:
// the claim moves the issue out of the entry's jql, and still the answer to
// the agent's question starts a turn and the close finishes the Work.
func TestDaemonJiraFollowsAnIssueOutOfItsJQL(t *testing.T) {
	f := jiratest.New("me@example.com", "jt")
	defer f.Close()
	f.AddIssue("WEB-7", "Header wobbles", "To Do")
	t.Setenv("OC_TEST_JIRA_TOKEN", "jt")
	ops := []string{"read_context", "declare_outcome", "wait", "jira.issue.comment"}
	config, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"reconcile_seconds": 1},
		"connections": []any{map[string]any{"id": "jira", "type": "jira", "config": map[string]any{"base_url": f.Server.URL, "email": "me@example.com"},
			"secret_refs": map[string]any{"token": "env:OC_TEST_JIRA_TOKEN"}}},
		"scopes": []any{map[string]any{"id": "web", "name": "Web",
			"authorization": map[string]any{"connections": []string{"jira"}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops,
				"secret_names": []any{}, "config": map[string]any{"command": followedScript}}},
			"routes": []any{map[string]any{"name": "issues", "handler": "jira", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{map[string]any{"name": "web", "type": "jira", "connection": "jira", "secret_names": []any{},
				"config": map[string]any{"namespace": "jira/acme/web", "scope": "web", "projects": []string{"WEB"},
					"jql": `status = "To Do"`, "transitions": map[string]any{"claimed": "In Progress"}}}},
			"secret_refs": map[string]any{}}}})
	d := newDrill(t)
	if err := os.WriteFile(d.config, config, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	state := func() string {
		page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"web"}})
		if err != nil || len(page.Items) != 1 {
			return strconv.Itoa(len(page.Items)) + " Works"
		}
		return page.Items[0].State
	}
	comments := func() int { _, _, cs := f.Snapshot("WEB-7"); return len(cs) }
	d.until("the agent asks and the issue is in progress", 30*time.Second, func() bool {
		_, status, _ := f.Snapshot("WEB-7")
		return state() == "waiting" && comments() == 1 && status == "In Progress"
	})
	f.AddComment("WEB-7", "Ada", "Blue, please.")
	d.until("the answer starts a turn", 30*time.Second, func() bool { return state() == "waiting" && comments() == 3 })
	f.Move("WEB-7", "Done")
	d.until("the close finishes the Work", 30*time.Second, func() bool { return state() == "completed" })
}
