package github_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// clientShows is the longest tool result that every client shows an agent
// whole: Codex (0.164.0) cuts one past 10,000 tokens, at four bytes a token,
// and Claude Code (2.1.358) one past 50,000 characters.
const clientShows = 40_000

// shown fails the test when an agent isn't shown the whole of a reply, which
// it gets as indented JSON with <, > and & as themselves.
func shown(t *testing.T, out map[string]any) {
	t.Helper()
	text, err := json.MarshalIndent(map[string]any{"schema": gh.SchemaTool, "data": out}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(client.PlainJSON(text)); n > clientShows {
		t.Fatalf("a reply of %d bytes, of which an agent is shown %d", n, clientShows)
	}
}

// markup is a line of code that JSON escapes much of.
func markup(i int) string {
	return fmt.Sprintf("\t\tout += \"<li class=\\\"row\\\">\" + a[%d] + \"</li>\" // &\t<%d>", i, i)
}

// addedFile is a new file of lines, as GitHub lists it and as
// github.pr.diff numbers its patch.
func addedFile(path string, lines ...string) (githubtest.File, []string) {
	header := fmt.Sprintf("@@ -0,0 +1,%d @@", len(lines))
	patch, numbered := []string{header}, []string{header}
	for i, l := range lines {
		patch = append(patch, "+"+l)
		numbered = append(numbered, fmt.Sprintf("%6s +%s", fmt.Sprintf("R%d", i+1), l))
	}
	return githubtest.File{Path: path, Status: "added", Additions: len(lines), Patch: strings.Join(patch, "\n")}, numbered
}

// Every page of every paged read is short enough to be shown to an agent,
// however much of its text JSON escapes, and together the pages have every
// line once and in order.
func TestPagesFitWhatAnAgentIsShown(t *testing.T) {
	l := newReadLab(t)
	var long []string
	for i := range 2000 {
		long = append(long, markup(i))
	}
	var changes []githubtest.File
	want := map[string][]string{}
	add := func(path string, lines ...string) {
		f, numbered := addedFile(path, lines...)
		changes, want[path] = append(changes, f), numbered
	}
	for i := range 150 {
		add(fmt.Sprintf("web/<app>/a&b/%03d.tsx", i), long[i:i+1+i%40]...)
	}
	add("web/page.tsx", long...)
	// As long as a line is shown, and each byte of it escaped to six.
	colours := strings.Repeat("\x1b", 1999)
	add("web/colours.txt", colours, colours, colours, colours, colours)
	for i := range 300 {
		changes = append(changes, githubtest.File{Path: fmt.Sprintf("web/img/%03d.png", i), Status: "added"})
	}
	names := map[string]*string{"web/page.tsx": text(strings.Join(long, "\n") + "\n")}
	for i := range 1000 {
		names[fmt.Sprintf("web/<gen>/\"q&a\"/%04d.txt", i)] = text("nothing\n")
	}
	message := "feat: write the page\n\n" + strings.Repeat("Turns <b> into \"&lt;b&gt;\".\n", 2000)
	l.fake.AddCommit("feature", githubtest.Commit{SHA: third, Parent: second, Message: message, Author: "bob", At: l.fake.Now(), Files: names, Changes: changes})
	pr := l.fake.OpenPull("Write the page", "", "feature", third, githubtest.User{Login: "bob", Type: "User"})
	l.fake.SetFiles(pr, changes...)
	// One fewer than GitHub lists of a comparison, past which it is never
	// known to be complete.
	compared := changes[:299]
	l.fake.SetCompare(second, third, second, compared...)

	var nowhere []string
	for i := range 600 {
		nowhere = append(nowhere, fmt.Sprintf("no/<such>/file/%04d", i))
	}

	// pages reads to the end, passing each reply to take.
	pages := func(t *testing.T, op string, in map[string]any, take func(out map[string]any)) (first map[string]any, n int) {
		t.Helper()
		in = maps.Clone(in)
		for {
			out := l.read(t, op, in)
			shown(t, out)
			take(out)
			if n++; n == 1 {
				first = out
			}
			switch {
			case out["complete"] == true && out["next"] == nil:
				return first, n
			case n > 200:
				t.Fatal("the pages don't end")
			case op == gh.OpFileView:
				in["start"] = int(out["end"].(float64)) + 1
			case out["next"] == nil:
				t.Fatalf("page %d is neither the last nor says how to read on: %v", n, out["note"])
			default:
				in["next"] = out["next"]
			}
		}
	}

	for _, tc := range []struct {
		name, op string
		in       map[string]any
		files    []githubtest.File
	}{
		{"a PR", gh.OpPRDiff, map[string]any{"number": pr}, changes},
		{"a PR since a commit", gh.OpPRDiff, map[string]any{"number": pr, "since": second}, compared},
		{"a commit", gh.OpCommitView, map[string]any{"commit": third}, changes},
		{"a comparison", gh.OpCommitCompare, map[string]any{"base": second, "head": third}, compared},
		{"paths that are mostly nowhere", gh.OpPRDiff, map[string]any{"number": pr, "paths": append([]string{"web"}, nowhere...)}, changes},
		{"a commit's paths that are mostly nowhere", gh.OpCommitView, map[string]any{"commit": third, "paths": append([]string{"web"}, nowhere...)}, changes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, order := map[string][]string{}, []string{}
			first, n := pages(t, tc.op, tc.in, func(out map[string]any) {
				for _, x := range out["files"].([]any) {
					f := x.(map[string]any)
					path := f["path"].(string)
					if len(order) == 0 || order[len(order)-1] != path {
						order = append(order, path)
					}
					if patch, ok := f["patch"].(string); ok {
						got[path] = append(got[path], strings.Split(patch, "\n")...)
					}
				}
			})
			if n < 3 {
				t.Fatalf("read in %d pages, too few to test paging", n)
			}
			var paths []string
			for _, f := range tc.files {
				paths = append(paths, f.Path)
				if !slices.Equal(got[f.Path], want[f.Path]) {
					t.Fatalf("%s: read %d lines, want %d", f.Path, len(got[f.Path]), len(want[f.Path]))
				}
			}
			if !slices.Equal(order, paths) {
				t.Fatalf("read %d files, want %d, each once and in order", len(order), len(paths))
			}
			if tc.in["paths"] != nil {
				listed := len(first["unmatched_paths"].([]any))
				if more := fmt.Sprintf("unmatched_paths and %d more match no", len(nowhere)-listed); listed == 0 || !strings.Contains(fmt.Sprint(first["note"]), more) {
					t.Fatalf("%d paths listed, note %v", listed, first["note"])
				}
			}
			if tc.op == gh.OpCommitView && !strings.Contains(fmt.Sprint(first["message"]), "more bytes]") {
				t.Fatalf("the message isn't said to be cut: %.100q", first["message"])
			}
		})
	}

	t.Run("a file", func(t *testing.T) {
		var got strings.Builder
		_, n := pages(t, gh.OpFileView, map[string]any{"path": "web/page.tsx", "commit": third}, func(out map[string]any) { got.WriteString(out["text"].(string)) })
		var all strings.Builder
		for i, line := range long {
			fmt.Fprintf(&all, "%6d %s\n", i+1, line)
		}
		if got.String() != all.String() || n < 3 {
			t.Fatalf("read %d of %d bytes in %d pages", got.Len(), all.Len(), n)
		}
	})
	t.Run("a listing", func(t *testing.T) {
		var got []string
		_, n := pages(t, gh.OpFileList, map[string]any{"path": "web", "recursive": true, "commit": third}, func(out map[string]any) { got = append(got, column(out, "entries", "")...) })
		if all := slices.Sorted(maps.Keys(names)); !slices.Equal(got, all) || n < 2 {
			t.Fatalf("listed %d of %d files in %d pages", len(got), len(all), n)
		}
	})
	t.Run("a search", func(t *testing.T) {
		got := 0
		_, n := pages(t, gh.OpFileSearch, map[string]any{"text": "<li", "commit": third}, func(out map[string]any) {
			for _, matches := range column(out, "files", "text") {
				got += strings.Count(matches, "\n")
			}
		})
		if got != len(long) || n < 3 {
			t.Fatalf("found %d of %d lines in %d pages", got, len(long), n)
		}
	})
}

// Negative control: a small diff comes whole in one page, however much of it
// JSON escapes, and says nothing of pages.
func TestSmallDiffComesWhole(t *testing.T) {
	l := newReadLab(t)
	page, pageLines := addedFile("web/page.tsx", markup(0), markup(1), markup(2))
	style, styleLines := addedFile("web/page.css", "a > b { content: \"<\" }")
	l.fake.AddCommit("feature", githubtest.Commit{SHA: third, Parent: second, Message: "feat: write the page", Changes: []githubtest.File{page, style}})
	pr := l.fake.OpenPull("Write the page", "", "feature", third, githubtest.User{Login: "bob", Type: "User"})
	l.fake.SetFiles(pr, page, style)
	l.fake.SetCompare(second, third, second, page, style)
	for op, in := range map[string]map[string]any{
		gh.OpPRDiff:        {"number": pr},
		gh.OpCommitView:    {"commit": third},
		gh.OpCommitCompare: {"base": second, "head": third},
	} {
		out := l.read(t, op, in)
		if out["complete"] != true || out["next"] != nil || out["note"] != nil {
			t.Fatalf("%s: complete %v, next %v, note %v", op, out["complete"], out["next"], out["note"])
		}
		same(t, op, column(out, "files", "patch"), strings.Join(pageLines, "\n"), strings.Join(styleLines, "\n"))
		same(t, op, column(out, "files", "patch_lines"), "<nil>", "<nil>")
	}
}
