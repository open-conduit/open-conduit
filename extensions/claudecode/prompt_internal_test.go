package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// A project's additions to a playbook are read without frontmatter and only
// ever added to a turn; nothing else in the checkout is read for them.
func TestProjectAdditions(t *testing.T) {
	root := t.TempDir()
	if projectAdditions(root, "work-issue") != "" {
		t.Fatal("additions without a file")
	}
	other := filepath.Join(root, ".other/playbooks")
	_ = os.MkdirAll(other, 0o755)
	_ = os.WriteFile(filepath.Join(other, "work-issue.md"), []byte("- Elsewhere.\n"), 0o644)
	if got := projectAdditions(root, "work-issue"); got != "" {
		t.Fatalf("additions read from outside %s: %q", AdditionsDir, got)
	}
	dir := filepath.Join(root, AdditionsDir)
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "work-issue.md"), []byte("---\nreplace: true\n---\n\n- Take screenshots at 1280px.\n"), 0o644)
	if got := projectAdditions(root, "work-issue"); got != "- Take screenshots at 1280px." {
		t.Fatalf("additions %q", got)
	}
	if projectAdditions(root, "-") != "" {
		t.Fatal("additions without a playbook")
	}
	body := withAdditions("## Since your last turn\n\nx", "- Take screenshots at 1280px.")
	if !strings.HasPrefix(body, "## Since your last turn") || !strings.Contains(body, "## This project's additions to the playbook\n\nFollow these as well as the playbook.") {
		t.Fatalf("turn body:\n%s", body)
	}
	if withAdditions("", "- a") == "" || withAdditions("b", "") != "b" {
		t.Fatal("empty parts")
	}
}

// A turn cut off at its time limit is told so in the next turn's prompt, with
// the limit, rather than shown as a raw core Event (#564). The control: any
// other Event renders as before.
func TestRenderTurnLimit(t *testing.T) {
	e := domain.Event{Type: "core.execution.timeout", Data: domain.Payload{Schema: "core.execution.timeout.v1", Data: []byte(`{"ExecutionID":"x","TimeoutSeconds":3600}`)}}
	got := RenderEvents([]domain.Event{e})
	if !strings.HasPrefix(got, "### Your last turn ended at its time limit") || !strings.Contains(got, "time limit of 1 hour") || !strings.Contains(got, "If your toolbelt lists `"+OpTaskStart+"`") {
		t.Fatalf("turn limit rendered as %q", got)
	}
	if other := RenderEvents([]domain.Event{{Type: "chat.message"}}); strings.Contains(other, "time limit") {
		t.Fatalf("another Event rendered as a turn limit: %q", other)
	}
}

// Additions read at a site are the playbook's file, without frontmatter.
func TestSiteAdditions(t *testing.T) {
	files := map[string]string{".open-conduit/playbooks/work-issue.md": "---\nreplace: true\n---\n\n- At the site.\n", "other.md": "- no"}
	if got := siteAdditions(files, "work-issue"); got != "- At the site." {
		t.Fatalf("additions %q", got)
	}
	if siteAdditions(files, "triage") != "" || siteAdditions(files, "-") != "" || siteAdditions(nil, "work-issue") != "" {
		t.Fatal("additions without a file or a playbook")
	}
}

// Additions are read only from the workspace itself, whatever a link there
// says, and only up to a limit, past which the turn is told.
func TestProjectAdditionsStayInTheWorkspace(t *testing.T) {
	root, host := t.TempDir(), filepath.Join(t.TempDir(), "secret")
	dir := filepath.Join(root, AdditionsDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(host, []byte("host only"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(host, filepath.Join(dir, "work-issue.md")); err != nil {
		t.Fatal(err)
	}
	if got := projectAdditions(root, "work-issue"); got != "" {
		t.Fatalf("read through a link: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "long.md"), []byte(strings.Repeat("x", maxAdditions+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := projectAdditions(root, "long"); !strings.HasPrefix(got, "(Not loaded: ") {
		t.Fatalf("over the limit: %d bytes", len(got))
	}
}

// What an agent asked to have made is told in words, not as its payload.
func TestRenderResourceSettled(t *testing.T) {
	got := RenderEvents([]domain.Event{{Type: domain.TypeResourceSettled, Data: domain.Payload{Schema: domain.SchemaResourceSettled, Data: []byte(`{"resource":"db","access":"connect","state":"ready"}`)}}})
	if !strings.Contains(got, "Your resource `db` is ready") || strings.Contains(got, "{") {
		t.Errorf("rendered as %q", got)
	}
}

// An agent is told in words that an event for its Work never reached it.
func TestRenderInputFailed(t *testing.T) {
	got := RenderEvents([]domain.Event{{Type: domain.TypeInputFailed, Source: domain.LineageSource, Data: domain.Payload{Schema: domain.SchemaInputFailed, Data: []byte(`{"type":"core.work.child.ended","sequence":12,"reason":"handler_failed"}`)}}})
	if !strings.Contains(got, "An event didn't reach you: `core.work.child.ended`") || strings.Contains(got, "{") {
		t.Errorf("rendered as %q", got)
	}
}

// The renderer the daemon runs with, which asks the extension that owns an
// Event first, tells retries in words too (#1725, #1757).
func TestRenderViaTellsRetriesInWords(t *testing.T) {
	own := func(_ context.Context, e domain.Event) (string, bool) { return "owned", e.Type == "github.comment" }
	again := domain.Event{Type: extension.TypeManualRetry, Source: extension.ManualSource, Data: domain.Payload{Data: []byte(`{"reason":"","expected_revision":7}`)}}
	if got := renderVia(own, []domain.Event{again, again}); got != extension.RanAgain {
		t.Errorf("retries alone rendered as %q", got)
	}
	due := domain.Event{Type: extension.TypeRetryDue, Source: extension.RetrySource, Data: domain.Payload{Data: []byte(`{"WorkID":"w","FailedExecutionID":"x"}`)}}
	if got := renderVia(own, []domain.Event{due}); got != extension.TriedAgain {
		t.Errorf("an automatic retry alone rendered as %q", got)
	}
	if got := renderVia(own, []domain.Event{{Type: "github.comment"}, again, due, {Type: "chat.message"}}); got != "owned\n\n### chat.message" {
		t.Errorf("a retry beside news rendered as %q", got)
	}
}
