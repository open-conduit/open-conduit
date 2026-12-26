package antigravity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// The lineage key the host adds when Work waits or asks for child Work is
// not its subject, so the arguments a template fills don't change.
func TestExpandSkipsTheLineageKey(t *testing.T) {
	issue := domain.CorrelationKey{Source: "github/x", ExternalID: "issue/12"}
	for _, c := range []struct {
		keys []domain.CorrelationKey
		want string
	}{
		{[]domain.CorrelationKey{issue}, "12 issue/12"},
		{[]domain.CorrelationKey{issue, domain.LineageKey("work/d5bc")}, "12 issue/12"},
		{[]domain.CorrelationKey{domain.LineageKey("work/d5bc"), issue}, "12 issue/12"},
		{[]domain.CorrelationKey{domain.LineageKey("work/d5bc")}, " "},
		{nil, " "},
	} {
		if got := expand("{number} {key}", domain.Work{ID: "work/d5bc", CorrelationKeys: c.keys}); got != c.want {
			t.Fatalf("%+v: %q, want %q", c.keys, got, c.want)
		}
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
