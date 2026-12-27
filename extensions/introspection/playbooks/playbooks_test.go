package playbooks_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	is "github.com/open-conduit/open-conduit/extensions/introspection"
	"github.com/open-conduit/open-conduit/extensions/introspection/playbooks"
)

// Every introspection operation a playbook names is registered.
func TestPlaybooksNameRegisteredOperations(t *testing.T) {
	for _, name := range []string{"sweep", "triage-reports", "fix-report"} {
		text, ok := playbooks.All()[name]
		if !ok || !strings.HasPrefix(text, "---\nname: "+name+"\n") {
			t.Fatalf("no %s playbook", name)
		}
		found := 0
		for _, m := range regexp.MustCompile("`(introspection\\.[a-z.-]+)`").FindAllStringSubmatch(text, -1) {
			found++
			if !slices.Contains(is.Operations(), m[1]) {
				t.Errorf("%s names %s, which is not registered", name, m[1])
			}
		}
		if found == 0 {
			t.Fatalf("%s names no operation", name)
		}
	}
	if len(playbooks.All()) != 4 {
		t.Fatalf("playbooks: %d", len(playbooks.All()))
	}
}

// The sweep and triage start from the evidence; only the triage requests
// fixes, and only the fix resolves the reports a fix covers.
func TestPlaybookRoles(t *testing.T) {
	books := playbooks.All()
	for _, name := range []string{"sweep", "triage-reports"} {
		if !strings.Contains(books[name], "`"+is.OpEvidence+"`") || !strings.Contains(books[name], "`"+is.OpNotesResolve+"`") {
			t.Errorf("%s does not start from the evidence and resolve notes", name)
		}
	}
	if !strings.Contains(books["triage-reports"], "`"+is.OpFix+"`") || strings.Contains(books["sweep"], "`"+is.OpFix+"`") {
		t.Error("only the triage requests fixes")
	}
	if !strings.Contains(books["fix-report"], "`"+is.OpResolve+"`") || strings.Contains(books["fix-report"], "`"+is.OpFix+"`") {
		t.Error("the fix resolves its reports and requests no fix")
	}
}

// The review of what cost the most declares the operations it reads with, and
// names no other: it files nothing and changes nothing.
func TestReviewSpendOnlyReads(t *testing.T) {
	text := playbooks.All()["review-spend"]
	declared := extension.PlaybookOperations(text)
	if !slices.Equal(declared, []string{extension.ReadContext, extension.ReadUsageReport, extension.ReadWorkUsage}) {
		t.Fatalf("it declares %q", declared)
	}
	for _, m := range regexp.MustCompile("`([a-z]+(?:\\.[a-z-]+)+)`").FindAllStringSubmatch(text, -1) {
		if !slices.Contains(declared, m[1]) && m[1] != "attribution.billing" {
			t.Errorf("it names %s, which it doesn't declare", m[1])
		}
	}
}
