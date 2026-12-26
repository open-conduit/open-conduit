package integration_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

const (
	diffHead1 = "1111111111111111111111111111111111111111"
	diffHead2 = "2222222222222222222222222222222222222222"
	diffFork  = "3333333333333333333333333333333333333333"
)

// reviewerConfig grants the one binding, and its scope, ops.
func reviewerConfig(ops []string) string {
	b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{},
		"scopes": []any{map[string]any{"id": ghScope, "name": ghRepo,
			"authorization": map[string]any{"connections": []string{}, "operations": ops, "read_scopes": []string{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "fixture", "requires": map[string]any{"toolbelt": "cli"},
				"operations": ops, "secret_names": []string{}, "config": map[string]any{}}},
			"routes":      []any{map[string]any{"name": "issues", "handler": "github", "binding": "agent", "active_policy": "queue", "config": map[string]any{}}},
			"secret_refs": map[string]any{}}}})
	return string(b)
}

func diffFiles(out map[string]any) map[string]map[string]any {
	files := map[string]map[string]any{}
	for _, f := range out["files"].([]any) {
		m := f.(map[string]any)
		files[m["path"].(string)] = m
	}
	return files
}

const headerPatch = "@@ -10,4 +10,5 @@ func header() {\n \tx := 1\n-\ty := 2\n+\ty := 3\n+\tz := 4\n \treturn\n }"

// A binding granted only @github.reviewer, and no checkout, reads a PR's
// diff, comments on the line it means, and after a second push reads only
// what that push added. Negative control: a binding listing the toolset's
// operations as of the version before has no such operation.
func TestGitHubReviewerReadsTheDiffWithoutACheckout(t *testing.T) {
	e := newToolsEnvWith(t, reviewerConfig([]string{"@github.reviewer"}))
	pr := e.fake.OpenPull("Steady the header", "", "feature", diffHead1, ghAlice)
	logo := githubtest.File{Path: "logo.png", Status: "modified"}
	e.fake.SetFiles(pr, githubtest.File{Path: "header.go", Status: "modified", Additions: 2, Deletions: 1, Patch: headerPatch}, logo)
	w := e.request("review")
	a := e.start(w.ID)

	view := e.must(a, gh.OpPRView, "", map[string]any{"number": pr})
	changes := view["changes"].(map[string]any)
	if changes["total"] != float64(2) || !strings.Contains(fmt.Sprint(changes["read"]), gh.OpPRDiff) || strings.Contains(string(mustJSON(changes)), "y := 3") ||
		diffFiles(changes)["header.go"]["additions"] != float64(2) {
		t.Fatalf("view's changes: %v", changes)
	}

	out := e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr})
	if out["head"] != diffHead1 || out["base"] != githubtest.BaseSHA("main") || out["merge_base"] != githubtest.BaseSHA("main") || out["complete"] != true || out["next"] != nil {
		t.Fatalf("diff: %v", out)
	}
	files := diffFiles(out)
	want := "@@ -10,4 +10,5 @@ func header() {\n   R10  \tx := 1\n   L11 -\ty := 2\n   R11 +\ty := 3\n   R12 +\tz := 4\n   R13  \treturn\n   R14  }"
	if got := files["header.go"]["patch"]; got != want {
		t.Fatalf("patch:\n%v\nwant:\n%s", got, want)
	}
	if f := files["logo.png"]; f["patch"] != nil || !strings.Contains(fmt.Sprint(f["no_patch"]), "binary") {
		t.Fatalf("binary file: %v", f)
	}

	// The lines it read are the lines GitHub takes; one off the diff isn't.
	comment := func(line int, side string) map[string]any {
		return map[string]any{"number": pr, "event": "comment", "body": "One point.", "comments": []map[string]any{{"path": "header.go", "line": line, "side": side, "body": "Name this."}}}
	}
	_, err := e.call(a, gh.OpPRReview, "off", comment(15, "RIGHT"))
	refused(t, err, "github_unprocessable")
	e.must(a, gh.OpPRReview, "new", comment(12, "RIGHT"))
	e.must(a, gh.OpPRReview, "old", comment(11, "LEFT"))
	if c := e.fake.InlineComments(pr); len(c) != 2 || c[0].Line != 12 || c[0].Side != "RIGHT" || c[1].Line != 11 || c[1].Side != "LEFT" {
		t.Fatalf("inline comments: %+v", c)
	}

	// A second push changes line 12, and merges main, which changed go.mod.
	e.fake.PushPull(pr, diffHead2)
	e.fake.SetFiles(pr, githubtest.File{Path: "header.go", Status: "modified", Additions: 2, Deletions: 1, Patch: strings.Replace(headerPatch, "z := 4", "zoom := 4", 1)}, logo)
	e.fake.SetCompare(diffHead1, diffHead2, diffHead1,
		githubtest.File{Path: "go.mod", Status: "modified", Additions: 1, Patch: "@@ -1 +1,2 @@\n module x\n+go 1.25"},
		githubtest.File{Path: "header.go", Status: "modified", Additions: 2, Deletions: 1, Patch: "@@ -12 +12 @@\n-\tz := 4\n+\tzoom := 4\n@@ -40,0 +41 @@\n+// from main"})
	out = e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "since": diffHead1})
	files = diffFiles(out)
	want = "@@ -12 +12 @@\n       -\tz := 4\n   R12 +\tzoom := 4\n@@ -40,0 +41 @@\n    41 +// from main"
	if got := files["header.go"]["patch"]; out["head"] != diffHead2 || got != want {
		t.Fatalf("since the first review:\n%v\nwant:\n%s", got, want)
	}
	if f := files["go.mod"]; len(files) != 2 || f["patch"] != nil || !strings.Contains(fmt.Sprint(f["no_patch"]), "PR's own diff doesn't change") {
		t.Fatalf("a file only main changed: %v", files)
	}
	if f := diffFiles(e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "since": diffHead1, "paths": []string{"go.mod"}}))["go.mod"]; !strings.Contains(fmt.Sprint(f["patch"]), "     2 +go 1.25") {
		t.Fatalf("go.mod by name: %v", f)
	}
	e.must(a, gh.OpPRReview, "again", comment(12, ""))

	// Nothing since the head; a rebase is said; an unknown commit, a branch
	// and a range are refused.
	e.fake.SetCompare(diffHead2, diffHead2, diffHead2)
	if out := e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "since": diffHead2}); out["complete"] != true || out["total_files"] != float64(0) || !strings.Contains(fmt.Sprint(out["note"]), "nothing changed") {
		t.Fatalf("no changes: %v", out)
	}
	e.fake.SetCompare(diffHead1, diffHead2, diffFork)
	if out := e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "since": diffHead1}); out["since_base"] != diffFork || !strings.Contains(fmt.Sprint(out["note"]), "force-pushed") {
		t.Fatalf("rebased: %v", out)
	}
	_, err = e.call(a, gh.OpPRDiff, "", map[string]any{"number": pr, "since": diffFork})
	refused(t, err, "unknown_commit")
	for _, since := range []string{"main", "other:main", diffHead1 + "..." + diffHead2} {
		_, err = e.call(a, gh.OpPRDiff, "", map[string]any{"number": pr, "since": since})
		refused(t, err, "invalid_input")
	}
	e.finish(a, nil)

	var reviewer extension.Toolset
	for _, ts := range gh.Toolsets() {
		if ts.Name == gh.ToolsetReviewer {
			reviewer = ts
		}
	}
	e = newToolsEnvWith(t, reviewerConfig(reviewer.At(2)))
	pr = e.fake.OpenPull("Steady the header", "", "feature", diffHead1, ghAlice)
	a = e.start(e.request("review").ID)
	e.must(a, gh.OpPRView, "", map[string]any{"number": pr})
	if _, err := e.call(a, gh.OpPRDiff, "", map[string]any{"number": pr}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("an ungranted github.pr.diff: %v", err)
	}
	e.finish(a, nil)
}

// A PR too large for one answer is read a page at a time, each file once
// and none silently missing: many files, one GitHub gives no patch for, and
// one whose patch alone is more than a page.
func TestGitHubDiffPagesALargePR(t *testing.T) {
	e := newToolsEnv(t)
	pr := e.fake.OpenPull("Rename everything", "", "feature", diffHead1, ghAlice)
	var files []githubtest.File
	for i := range 250 {
		files = append(files, githubtest.File{Path: fmt.Sprintf("pkg/f%03d.go", i), Status: "modified", Additions: 1, Patch: "@@ -1 +1,2 @@\n package pkg\n+// " + strings.Repeat("x", 300)})
	}
	var big strings.Builder
	big.WriteString("@@ -0,0 +1,3000 @@")
	for i := range 3000 {
		fmt.Fprintf(&big, "\n+line %d of a long generated file", i+1)
	}
	files[120] = githubtest.File{Path: "gen/big.go", Status: "added", Additions: 3000, Patch: big.String()}
	files[121] = githubtest.File{Path: "gen/huge.go", Status: "modified", Additions: 90000, Deletions: 7}
	files[122] = githubtest.File{Path: "gen/min.js", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+" + strings.Repeat("é", 100000)}
	files[123] = githubtest.File{Path: "new.go", Previous: "old.go", Status: "renamed"}
	e.fake.SetFiles(pr, files...)
	a := e.start(e.request("review").ID)

	seen, bigLines, pages := map[string]bool{}, 0, 0
	in := map[string]any{"number": pr}
	for {
		before := len(e.fake.Requests())
		out := e.must(a, gh.OpPRDiff, "", in)
		// Only the first page lists the files; the rest ask where the PR is.
		if asked := e.fake.Requests()[before:]; pages > 0 && (len(asked) != 1 || !strings.HasSuffix(asked[0], "/pulls/"+itoa(pr))) {
			t.Fatalf("page %d asked GitHub %v", pages, asked)
		}
		shown, err := json.MarshalIndent(map[string]any{"schema": gh.SchemaTool, "data": out}, "", "  ")
		if n := len(client.PlainJSON(shown)); err != nil || n > clientResultLimit {
			t.Fatalf("page %d has %d characters, %v", pages, n, err)
		}
		if out["total_files"] != float64(250) {
			t.Fatalf("total: %v", out["total_files"])
		}
		for path, f := range diffFiles(out) {
			if seen[path] && path != "gen/big.go" {
				t.Fatalf("%s twice", path)
			}
			seen[path] = true
			patch := fmt.Sprint(f["patch"])
			if f["patch"] == nil && f["no_patch"] == nil {
				t.Fatalf("%s has neither a patch nor a reason", path)
			}
			switch path {
			case "gen/big.go":
				if f["patch_lines"] == nil {
					t.Fatal("a part of a patch isn't said to be one")
				}
				bigLines += strings.Count(patch, " of a long generated file")
			case "gen/huge.go":
				if !strings.Contains(fmt.Sprint(f["no_patch"]), "too large") {
					t.Fatalf("no patch from GitHub: %v", f)
				}
			case "gen/min.js":
				if !strings.Contains(patch, "line cut") {
					t.Fatalf("a long line: %d bytes", len(patch))
				}
			case "new.go":
				if f["previous_path"] != "old.go" || !strings.Contains(fmt.Sprint(f["no_patch"]), "renamed") {
					t.Fatalf("rename: %v", f)
				}
			}
		}
		if pages++; pages > 20 {
			t.Fatal("the pages don't end")
		}
		if out["complete"] == true {
			break
		}
		if !strings.Contains(fmt.Sprint(out["note"]), "not everything is shown") {
			t.Fatalf("an unfinished page doesn't say so: %v", out["note"])
		}
		in = map[string]any{"number": pr, "next": out["next"]}
	}
	if len(seen) != 250 || bigLines != 3000 || pages < 3 {
		t.Fatalf("%d files, %d lines of the big one, %d pages", len(seen), bigLines, pages)
	}

	// The view lists the first hundred and says there are more.
	changes := e.must(a, gh.OpPRView, "", map[string]any{"number": pr})["changes"].(map[string]any)
	if len(changes["files"].([]any)) != 100 || changes["total"] != float64(250) || !strings.Contains(fmt.Sprint(changes["note"]), "first 100") {
		t.Fatalf("view: %v", changes["note"])
	}
	// By path or directory, saying which matched nothing.
	out := e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "paths": []string{"gen/huge.go", "old.go", "ge", "README.md"}})
	if out["matched_files"] != float64(2) || out["complete"] != true || !slices.Equal(out["unmatched_paths"].([]any), []any{"ge", "README.md"}) {
		t.Fatalf("by path: %v", out)
	}
	if out := e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "paths": []string{"gen/"}}); out["matched_files"] != float64(3) {
		t.Fatalf("by directory: %v", out["matched_files"])
	}
	// A page is of the diff it came from.
	first := e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr})
	_, err := e.call(a, gh.OpPRDiff, "", map[string]any{"number": pr, "next": first["next"], "paths": []string{"gen"}})
	refused(t, err, "diff_moved")
	e.fake.PushPull(pr, diffHead2)
	_, err = e.call(a, gh.OpPRDiff, "", map[string]any{"number": pr, "next": first["next"]})
	refused(t, err, "diff_moved")
	_, err = e.call(a, gh.OpPRDiff, "", map[string]any{"number": pr, "next": "2"})
	refused(t, err, "invalid_input")

	// More files than GitHub lists: never complete.
	many := make([]githubtest.File, 3001)
	for i := range many {
		many[i] = githubtest.File{Path: fmt.Sprintf("m/%04d", i), Status: "modified"}
	}
	e.fake.PushPull(pr, diffFork)
	e.fake.SetFiles(pr, many...)
	out = e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "paths": []string{"m/0001", "m/3000"}})
	if out["complete"] != false || !strings.Contains(fmt.Sprint(out["note"]), "lists only 3000 of this PR's 3001") || !strings.Contains(fmt.Sprint(out["note"]), "may be among those") {
		t.Fatalf("past GitHub's bound: %v", out)
	}
	e.fake.SetCompare(diffHead1, diffFork, diffHead1, many...)
	out = e.must(a, gh.OpPRDiff, "", map[string]any{"number": pr, "since": diffHead1, "paths": []string{"m/0001"}})
	if out["complete"] != false || !strings.Contains(fmt.Sprint(out["note"]), "at most 300") {
		t.Fatalf("past the comparison's bound: %v", out)
	}
	e.finish(a, nil)
}

// A file is read at the commit named, by line range, a page at a time, and
// only in a repository the Work may read.
func TestGitHubFileViewReadsACommit(t *testing.T) {
	e := newToolsEnv(t)
	e.fake.SetFileAt(diffHead1, "src/a.go", "one\ntwo\nthree\n")
	e.fake.SetFileAt(diffHead2, "src/a.go", "one\n2\nthree\n")
	e.fake.SetFileAt(diffHead1, "logo.png", "\x89PNG\x00")
	e.fake.SetFileAt(diffHead1, "empty", "")
	e.fake.SetFileAt(diffHead1, "big.txt", strings.Repeat("a line of a big file\n", 60000))
	a := e.start(e.request("review").ID)
	read := func(in map[string]any) map[string]any { return e.must(a, gh.OpFileView, "", in) }

	if out := read(map[string]any{"path": "src/a.go", "commit": diffHead1}); out["text"] != "     1 one\n     2 two\n     3 three\n" || out["complete"] != true || out["total_lines"] != float64(3) {
		t.Fatalf("whole file: %v", out)
	}
	if out := read(map[string]any{"path": "src/a.go", "commit": diffHead2, "start": 2, "end": 2}); out["text"] != "     2 2\n" || out["end"] != float64(2) {
		t.Fatalf("a line at the second commit: %v", out)
	}
	if out := read(map[string]any{"path": "empty", "commit": diffHead1}); out["note"] != "the file is empty" {
		t.Fatalf("empty: %v", out)
	}
	big := read(map[string]any{"path": "big.txt", "commit": diffHead1})
	end := int(big["end"].(float64))
	if big["complete"] != false || end < 100 || !strings.Contains(fmt.Sprint(big["note"]), fmt.Sprintf("start %d", end+1)) {
		t.Fatalf("big file: end %d, %v", end, big["note"])
	}
	if out := read(map[string]any{"path": "big.txt", "commit": diffHead1, "start": 59999}); out["end"] != float64(60000) || out["complete"] != true {
		t.Fatalf("its end: %v", out)
	}

	for _, c := range []struct {
		code string
		in   map[string]any
	}{
		{"binary_file", map[string]any{"path": "logo.png", "commit": diffHead1}},
		{"past_end", map[string]any{"path": "src/a.go", "commit": diffHead1, "start": 9}},
		{"not_found", map[string]any{"path": "src/b.go", "commit": diffHead1}},
		{"invalid_input", map[string]any{"path": "../../../other/repo/contents/a", "commit": diffHead1}},
		{"invalid_input", map[string]any{"path": "src/a.go", "commit": "main"}},
		{"invalid_input", map[string]any{"path": "src/a.go", "commit": diffHead1, "start": 3, "end": 2}},
		{"missing_field", map[string]any{"commit": diffHead1}},
		{"unregistered_repo", map[string]any{"path": "src/a.go", "commit": diffHead1, "repo": "octo/elsewhere"}},
	} {
		_, err := e.call(a, gh.OpFileView, "", c.in)
		refused(t, err, c.code)
	}
	e.finish(a, nil)
}

// A binding granted only @github.author, and no resource, finds a function
// and reads it at the commit it was found at. Negative control: a binding
// listing the toolset's operations as of the version before can't search.
func TestGitHubAgentReadsARepositoryWithoutACheckout(t *testing.T) {
	const at = "4444444444444444444444444444444444444444"
	source := "package order\n\nfunc Total(o Order) int { return o.Net + o.Tax }\n"
	repository := func(e *toolsEnv) {
		e.fake.AddCommit("main", githubtest.Commit{SHA: at, Message: "feat: total an order", Author: ghAlice.Login, At: e.clock.Now(), Files: map[string]*string{"src/total.go": &source}})
	}
	e := newToolsEnvWith(t, reviewerConfig([]string{"@github.author"}))
	repository(e)
	a := e.start(e.request("explain Total").ID)
	found := e.must(a, gh.OpFileSearch, "", map[string]any{"text": "func Total("})
	file := found["files"].([]any)[0].(map[string]any)
	if found["commit"] != at || file["path"] != "src/total.go" {
		t.Fatalf("found: %v", found)
	}
	if out := e.must(a, gh.OpFileView, "", map[string]any{"path": file["path"], "commit": found["commit"]}); out["commit"] != at || !strings.Contains(fmt.Sprint(out["text"]), "o.Net + o.Tax") {
		t.Fatalf("read: %v", out)
	}
	e.finish(a, nil)

	var author extension.Toolset
	for _, ts := range gh.Toolsets() {
		if ts.Name == gh.ToolsetAuthor {
			author = ts
		}
	}
	e = newToolsEnvWith(t, reviewerConfig(author.At(7)))
	repository(e)
	a = e.start(e.request("explain Total").ID)
	if _, err := e.call(a, gh.OpFileSearch, "", map[string]any{"text": "func Total("}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("an ungranted github.file.search: %v", err)
	}
	e.finish(a, nil)
}
