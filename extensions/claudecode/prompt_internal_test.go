package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if other := RenderEvents([]domain.Event{{Type: "core.retry.due"}}); strings.Contains(other, "time limit") {
		t.Fatalf("another Event rendered as a turn limit: %q", other)
	}
	for d, want := range map[time.Duration]string{time.Hour: "1 hour", 2 * time.Hour: "2 hours", 90 * time.Minute: "90 minutes", 45 * time.Second: "45s"} {
		if got := spell(d); got != want {
			t.Errorf("spell(%s) = %q, want %q", d, got, want)
		}
	}
}

// An Event whose payload has no body or text, such as an operator's
// chat.message sent to a Work, shows the rest of its data under its heading
// rather than the heading alone (#574). The controls: the common fields the
// heading shows are not repeated, those it can't show are kept, a body still stands in for the payload, and a long payload
// says it was clipped.
func TestRenderUnknownPayload(t *testing.T) {
	at := time.Date(2026, 11, 13, 16, 26, 34, 0, time.UTC)
	ev := func(data string) domain.Event {
		return domain.Event{Type: "chat.message", Source: "core.manual", OccurredAt: at, Data: domain.Payload{Schema: "chat.v1", Data: []byte(data)}}
	}
	got := RenderEvents([]domain.Event{ev(`{"message": "ship it & tell <me>", "author": "sam", "id": 12345678901234567890}`)})
	want := "### chat.message by sam (2026-11-13T16:26:34Z)\n\n{\"id\":12345678901234567890,\"message\":\"ship it & tell <me>\"}"
	if got != want {
		t.Fatalf("rendered\n%s\nwant\n%s", got, want)
	}
	if got := RenderEvents([]domain.Event{ev(`{"body": "hello", "extra": 1}`)}); strings.Contains(got, "extra") || !strings.HasSuffix(got, "\n\nhello") {
		t.Fatalf("a body rendered as %q", got)
	}
	if got := RenderEvents([]domain.Event{ev(`{"author": "sam"}`)}); strings.Contains(got, "{") {
		t.Fatalf("only common fields rendered as %q", got)
	}
	// A common field the heading can't word is kept, not dropped.
	for data, want := range map[string]string{
		`{"body": {"md": "hi"}}`:                       `{"body":{"md":"hi"}}`,
		`{"author": {"login": "sam"}, "message": "x"}`: `{"author":{"login":"sam"},"message":"x"}`,
		`{"line": 12, "message": "x"}`:                 `{"line":12,"message":"x"}`,
		`{"number": 0, "note": "x"}`:                   `{"note":"x","number":0}`,
	} {
		if got := RenderEvents([]domain.Event{ev(data)}); !strings.HasSuffix(got, "\n\n"+want) {
			t.Errorf("%s rendered as %q", data, got)
		}
	}
	if got := RenderEvents([]domain.Event{ev(`"plain"`)}); !strings.HasSuffix(got, "\n\n\"plain\"") {
		t.Fatalf("a non-object payload rendered as %q", got)
	}
	long := RenderEvents([]domain.Event{ev(`{"message": "` + strings.Repeat("x", 3000) + `"}`)})
	if !strings.Contains(long, "(clipped: the payload has 3014 bytes)") || len(long) > 2200 {
		t.Fatalf("a long payload rendered with %d bytes: %q", len(long), long[len(long)-80:])
	}
	if got := RenderEvents([]domain.Event{{Type: "core.retry.due"}}); got != "### core.retry.due" {
		t.Fatalf("an empty payload rendered as %q", got)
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
// Event first, tells a person's retries in words too (#1725).
func TestRenderViaTellsRetriesInWords(t *testing.T) {
	own := func(_ context.Context, e domain.Event) (string, bool) { return "owned", e.Type == "github.comment" }
	again := domain.Event{Type: extension.TypeManualRetry, Source: extension.ManualSource, Data: domain.Payload{Data: []byte(`{"reason":"","expected_revision":7}`)}}
	if got := renderVia(own, []domain.Event{again, again}); got != extension.RanAgain {
		t.Errorf("retries alone rendered as %q", got)
	}
	if got := renderVia(own, []domain.Event{{Type: "github.comment"}, again, {Type: "core.retry.due"}}); got != "owned\n\n### core.retry.due" {
		t.Errorf("a retry beside news rendered as %q", got)
	}
}
