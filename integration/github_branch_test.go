package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// An issue's Work works on the branch its workspace was made on, whatever its
// binding's config calls it: the PR from there is linked to the issue, whether
// or not the agent names the branch, and is the Work's own to edit. Until it has
// a workspace, and for one with no branch of its own, it is the usual name.
func TestGitHubToolsUseTheWorkspacesBranch(t *testing.T) {
	e := newToolsEnv(t)
	e.resource = &extension.BindingResource{Provider: "git", Config: json.RawMessage(`{"checkout":"/srv/app"}`)}
	_, w := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
	a := e.start(w.ID)
	branch := func() any { return e.must(a, gh.OpContext, "", map[string]any{})["branch"] }
	made := func(line string) {
		t.Helper()
		if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			_, err := runtime.AcquiredResourceInTx(tx, w.ID, runtime.AcquiredResource{Of: *e.resource, Ref: "work-1", Line: line})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := branch(); got != "agent/issue-1" {
		t.Fatalf("with no workspace: %v", got)
	}
	made("")
	if got := branch(); got != "agent/issue-1" {
		t.Fatalf("with a workspace on no branch of its own: %v", got)
	}
	made("bot/1")
	if got := branch(); got != "bot/1" {
		t.Fatalf("with a workspace: %v", got)
	}
	pr := e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Fix the wobble", "body": "Steadies the header.", "head": "bot/1"})
	number := int(pr["number"].(float64))
	if body := e.fake.Issue(number).Body; !strings.HasPrefix(body, "Closes #1\n\n") {
		t.Fatalf("PR body: %q", body)
	}
	if got := e.must(a, gh.OpPREdit, "edit", map[string]any{"number": number, "title": "Steady the header"}); got["number"] != float64(number) {
		t.Fatalf("edit: %v", got)
	}
	if list := e.must(a, gh.OpPRList, "", map[string]any{}); !strings.Contains(string(mustJSON(list["prs"])), `"branch":"bot/1"`) {
		t.Fatalf("pr list: %v", list)
	}
}
