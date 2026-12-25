package claudecode

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

func TestImports(t *testing.T) {
	text := strings.Join([]string{
		"@AGENTS.md", "See @docs/style.md and @../README.md#setup.", "@with\\ space.md @AGENTS.md",
		"mail me@example.com, `@in/code.md`, @~/mine.md, @/etc/passwd, @../../out.md, @dir/",
		"```sh", "@in/fence.md", "```", "~~~", "@in/tilde.md", "```", "~~~", "@last.md",
	}, "\n")
	want := []string{"docs/AGENTS.md", "docs/docs/style.md", "README.md", "docs/with space.md", "docs/last.md"}
	if got := imports("docs/CLAUDE.md", text); !slices.Equal(got, want) {
		t.Errorf("imports = %q, want %q", got, want)
	}
}

// aProject is a broker of a run with no workspace: the files its provider can
// read, and those it was asked for. It can't read once it has answered
// failAfter times, when that isn't 0.
type aProject struct {
	extension.ResourceBroker
	files     map[string]string
	asked     [][]string
	failAfter int
}

func (p *aProject) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	p.asked = append(p.asked, r.Files)
	if p.failAfter > 0 && len(p.asked) >= p.failAfter {
		return extension.Resource{Unmade: true, Unread: true}, nil
	}
	got := map[string]string{}
	for name, text := range p.files {
		if slices.ContainsFunc(r.Files, func(f string) bool { return f == name || strings.HasSuffix(f, "/") && strings.HasPrefix(name, f) }) {
			got[name] = text
		}
	}
	return extension.Resource{Unmade: true, Files: got}, nil
}

func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		text, err := os.ReadFile(path)
		name, _ := filepath.Rel(dir, path)
		got[filepath.ToSlash(name)] = string(text)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

// A run with no workspace starts among the project's instructions, with all
// that they import as far as claude follows it, and nothing else of the
// project. The next run has what the project says then, and keeps what is there
// when that can't be read.
func TestBringInstructions(t *testing.T) {
	dir := t.TempDir()
	project := &aProject{files: map[string]string{
		"CLAUDE.md": "@AGENTS.md\n@docs/1.md\n@nobody", "AGENTS.md": "the rules", "docs/1.md": "@2.md", "docs/2.md": "@3.md", "docs/3.md": "@4.md @1.md", "docs/4.md": "@5.md", "docs/5.md": "too far",
		".claude/rules/go/style.md": "tabs", ".claude/rules/logo.svg": "<svg/>", "main.go": "package main", ".claude/settings.json": "{}",
	}}
	want := map[string]string{}
	for _, name := range []string{"CLAUDE.md", "AGENTS.md", "docs/1.md", "docs/2.md", "docs/3.md", "docs/4.md", ".claude/rules/go/style.md"} {
		want[name] = project.files[name]
	}
	files, unread, err := bringInstructions(context.Background(), project, dir)
	if err != nil || unread || !maps.Equal(files, want) {
		t.Fatalf("brought %q, unread %v, %v, want %q", files, unread, err, want)
	}
	if got := filesIn(t, dir); !maps.Equal(got, want) {
		t.Errorf("the run starts among %q", got)
	}
	if len(project.asked) != importHops+1 || slices.Contains(slices.Concat(project.asked[1:]...), "AGENTS.md") {
		t.Errorf("it asked for %q", project.asked)
	}

	project.files, project.asked, project.failAfter = nil, nil, 1
	if files, unread, err = bringInstructions(context.Background(), project, dir); err != nil || !unread || len(files) != 0 {
		t.Fatalf("unread, it brought %q, %v, %v", files, unread, err)
	}
	if got := filesIn(t, dir); !maps.Equal(got, want) {
		t.Errorf("what couldn't be read took away %q", got)
	}

	project.files, project.asked, project.failAfter = map[string]string{"CLAUDE.md": "new @more.md"}, nil, 2
	if files, unread, err = bringInstructions(context.Background(), project, dir); err != nil || !unread || files["CLAUDE.md"] != "new @more.md" {
		t.Fatalf("with an import unread, it brought %q, %v, %v", files, unread, err)
	}
	if got := filesIn(t, dir); got["CLAUDE.md"] != "new @more.md" || got["AGENTS.md"] != "" || got[".claude/rules/go/style.md"] != "" {
		t.Errorf("the run still has what the project dropped: %q", got)
	}
}
