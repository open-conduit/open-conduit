package claudecode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// A playbook goes in the system prompt unless claude has to load it as a skill,
// or the binding's own arguments set the system prompt.
func TestSystemPlaybook(t *testing.T) {
	const plain = "---\nname: review-pr\ndescription: Review a PR.\noperations: [github.pr.view]\n---\n\nRead the PR.\n"
	for _, c := range []struct {
		name, skill string
		extra       []string
		system      bool
	}{
		{"plain", plain, nil, true},
		{"no frontmatter", "Read the PR.\n", nil, true},
		{"another argument", plain, []string{"--effort", "high"}, true},
		{"substituted arguments", plain + "Read $ARGUMENTS.\n", nil, false},
		{"a substituted argument", plain + "Read $1.\n", nil, false},
		{"a substituted path", plain + "See ${CLAUDE_SKILL_DIR}/guide.md.\n", nil, false},
		{"a command", plain + "!`git log`\n", nil, false},
		{"a setting", "---\nname: review-pr\nallowed-tools: Read\n---\n\nRead the PR.\n", nil, false},
		{"an appended prompt", plain, []string{"--append-system-prompt", "Be brief."}, false},
		{"a prompt of its own", plain, []string{"--system-prompt-file=/etc/prompt"}, false},
		{"empty", "---\nname: review-pr\n---\n", nil, false},
		{"missing", "", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "skills", "review-pr")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if c.skill != "" {
				if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(c.skill), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got := systemPlaybook(Config{Playbook: "review-pr", PluginDir: filepath.Dir(filepath.Dir(dir)), ExtraArgs: c.extra})
			if (got != "") != c.system {
				t.Fatalf("system prompt %q", got)
			}
			if c.system && (!strings.Contains(got, "\n\nRead the PR.") || !strings.Contains(got, dir) || strings.Contains(got, "description:")) {
				t.Fatalf("system prompt %q", got)
			}
		})
	}
}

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
	got := extension.RenderEvent(t.Context(), withTasks(nil), e)
	if !strings.HasPrefix(got, "### Your last turn ended at its time limit") || !strings.Contains(got, "time limit of 1 hour") || !strings.Contains(got, "If your toolbelt lists `"+OpTaskStart+"`") {
		t.Fatalf("turn limit rendered as %q", got)
	}
	if other := extension.RenderEvent(t.Context(), withTasks(nil), domain.Event{Type: "chat.message"}); strings.Contains(other, "time limit") {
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
