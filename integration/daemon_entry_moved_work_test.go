package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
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
