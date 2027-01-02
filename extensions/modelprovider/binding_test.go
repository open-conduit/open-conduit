package modelprovider

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestWorkspaceReview(t *testing.T) {
	git := protocol.CheckBinding{Resource: &protocol.CheckResource{Provider: "git"}}
	for _, c := range []struct {
		w    Workspace
		b    protocol.CheckBinding
		want string
	}{
		{Workspace{Branch: "agent/{key}"}, protocol.CheckBinding{}, "config.branch does nothing"},
		{Workspace{Mode: "work"}, protocol.CheckBinding{}, "config.workspace_mode does nothing"},
		{Workspace{Branch: "agent/{key}", Mode: "work"}, protocol.CheckBinding{}, "config.branch and config.workspace_mode do nothing"},
		{Workspace{Branch: "agent/{key}", Mode: "work"}, git, ""},
		{Workspace{Mode: "worktree"}, git, "config.workspace_mode names a mode the git provider doesn't have"},
		{Workspace{Mode: "clone"}, git, ""},
		{Workspace{Mode: "volume"}, protocol.CheckBinding{Resource: &protocol.CheckResource{Provider: "acme"}}, ""},
		{Workspace{Dir: "/srv"}, protocol.CheckBinding{}, ""},
		{Workspace{}, protocol.CheckBinding{}, ""},
	} {
		got := strings.Join(c.w.Review(c.b), "\n")
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%+v: got %q, want %q", c.w, got, c.want)
		}
	}
}

func TestWorkspaceValidateBranch(t *testing.T) {
	check := func(branch string, resource bool) string {
		ce := &extension.ConfigError{}
		Workspace{Branch: branch}.Validate(ce, resource)
		var codes []string
		for _, d := range ce.Diagnostics {
			codes = append(codes, d.Path+": "+d.Code)
		}
		return strings.Join(codes, ", ")
	}
	for _, good := range []string{"", "agent/issue-{number}", "{key}", "{work}", "fix/{key}.{work}", "a@b", "añadir/{key}"} {
		if got := check(good, true); got != "" {
			t.Errorf("%q: %s", good, got)
		}
	}
	for _, bad := range []string{"agent/{issue}", "agent/{scope}", "agent/{number", "{{key}}"} {
		if got := check(bad, true); got != "/branch: unknown_placeholder" {
			t.Errorf("%q: %q", bad, got)
		}
	}
	for _, bad := range []string{"my branch", "a..b", "/a", "a/", "-a", "a//b", "a/.b", "a.lock", "a.lock/b", "a.", "a:b", "a~1", "a^", "a?", "a*", "a[b", `a\b`, "@", "{key}.lock"} {
		if got := check(bad, true); got != "/branch: invalid_branch" {
			t.Errorf("%q: %q", bad, got)
		}
	}
	// Nothing reads it there.
	if got := check("my branch", false); got != "" {
		t.Errorf("without a resource: %s", got)
	}
}

// Only a limit the host's always comes before is never reached. The host's is 0
// from a host that doesn't say.
func TestReviewTimeout(t *testing.T) {
	for _, c := range []struct {
		own  int64
		host int
		want int
	}{{7200, 3600, 1}, {3600, 3600, 0}, {600, 3600, 0}, {0, 3600, 0}, {7200, 0, 0}} {
		if got := ReviewTimeout(c.own, protocol.CheckBinding{TimeoutSeconds: c.host}); len(got) != c.want {
			t.Errorf("%d against %d: %v", c.own, c.host, got)
		}
	}
}

// A binding is reviewed in the scope that writes it, and only if it is the
// executor's.
func TestConfigCheckReviewsEachBindingOnce(t *testing.T) {
	check := ConfigCheck("mine", noPlaybook, func(b protocol.CheckBinding) []string { return []string{"is odd"} })
	res := check.Run(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{
		{ID: "top", Bindings: []protocol.CheckBinding{{Name: "agent", Executor: "mine"}, {Name: "other", Executor: "theirs"}}},
		{ID: "below", Bindings: []protocol.CheckBinding{{Name: "agent", Executor: "mine", Inherited: true}}},
	}})
	if want := []string{"scope top binding agent: is odd"}; !check.Config || !slices.Equal(res.Items, want) {
		t.Fatalf("config %v: got %v, want %v", check.Config, res.Items, want)
	}
}

func TestPlaybookCheck(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "skills", "triage"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", "triage", "SKILL.md"), []byte("Triage."), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir, playbook string
		want          int
	}{{dir, "triage", 0}, {dir, "traige", 1}, {dir, "-", 0}, {dir, "", 0}, {"", "traige", 0}} {
		check := PlaybookCheck("mine", func(protocol.CheckBinding) (string, string) { return c.dir, c.playbook }, SkillFile)
		if check.Config || !check.Offline {
			t.Fatal("it reads the machine, so config check must not run it")
		}
		res := RunCheck(context.Background(), check, protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{{Name: "agent", Executor: "mine"}}}}})
		if len(res.Items) != c.want || res.OK != (c.want == 0) {
			t.Errorf("%q in %q: %+v", c.playbook, c.dir, res)
		}
	}
}

func noPlaybook(protocol.CheckBinding) (string, string) { return "", "" }

// A binding without a plugin_dir starts its turns on one of the host's playbooks,
// so a name that isn't one of them is said. A host that names none, as an older
// one, says nothing of them.
func TestConfigCheckNamesAPlaybookNobodyHas(t *testing.T) {
	check := ConfigCheck("mine", func(b protocol.CheckBinding) (string, string) {
		dir, name, _ := strings.Cut(string(b.Config), ":")
		return dir, name
	}, func(protocol.CheckBinding) []string { return nil })
	binding := func(name, config string) protocol.CheckBinding {
		return protocol.CheckBinding{Name: name, Executor: "mine", Config: []byte(config)}
	}
	scopes := []protocol.CheckScope{{ID: "s", Bindings: []protocol.CheckBinding{
		binding("good", ":work-issue"), binding("misspelt", ":wrok-issue"), binding("own", "/plugin:mine"), binding("none", ":"), binding("off", ":-")}}}
	got := check.Run(t.Context(), protocol.CheckConfig{Scopes: scopes, Playbooks: []string{"review-pr", "work-issue"}})
	if len(got.Items) != 1 || !strings.HasPrefix(got.Items[0], "scope s binding misspelt: config.playbook names wrok-issue") || !strings.Contains(got.Items[0], "review-pr, work-issue") {
		t.Errorf("%+v", got)
	}
	if got = check.Run(t.Context(), protocol.CheckConfig{Scopes: scopes}); len(got.Items) != 0 {
		t.Errorf("a host that names no playbooks: %+v", got)
	}
}
