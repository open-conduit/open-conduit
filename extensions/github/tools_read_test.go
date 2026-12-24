package github_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// The repository the reads are of: first, then second on main, and side
// from first.
const (
	first  = "f111111111111111111111111111111111111111"
	second = "e222222222222222222222222222222222222222"
	third  = "d333333333333333333333333333333333333333"
	side   = "c444444444444444444444444444444444444444"
)

func text(s string) *string { return &s }

// readLab is a grantLab whose repository has history. Its Work is a Slack
// thread's, and its binding has no resource.
type readLab struct {
	*grantLab
	resource *extension.BindingResource
}

func newReadLab(t *testing.T) *readLab {
	t.Helper()
	l := &readLab{grantLab: newGrantLab(t, repo)}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	l.fake.AddCommit("main", githubtest.Commit{SHA: first, Message: "feat: total an order\n\nThe basket needs it.", Author: "alice", At: at,
		Files: map[string]*string{
			"README.md":           text("# Widgets\n"),
			"src/order/total.go":  text("package order\n\n// Total is what an order costs.\nfunc Total(o Order) int {\n\treturn o.Net + o.Tax\n}\n"),
			"src/order/order.go":  text("package order\n\ntype Order struct{ Net, Tax int }\n"),
			"src/basket/view.go":  text("package basket\r\n\r\nvar shown = order.Total(current)\r\n"),
			"src/basket/logo.png": text("\x89PNG\x00Total("),
		},
		Links: map[string]string{"docs": "README.md"}, Submodules: []string{"vendor/ui"},
		Changes: []githubtest.File{{Path: "src/order/total.go", Status: "added", Additions: 2, Patch: "@@ -0,0 +1,2 @@\n+package order\n+"}}})
	l.fake.AddCommit("main", githubtest.Commit{SHA: second, Parent: first, Message: "fix: round the tax", Author: "bob", At: at.Add(time.Hour),
		Files:   map[string]*string{"src/order/total.go": text("package order\n\nfunc Total(o Order) int { return o.Net + round(o.Tax) }\n")},
		Changes: []githubtest.File{{Path: "src/order/total.go", Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -4 +3 @@\n-func Total(o Order) int {\n+func Total(o Order) int { return o.Net + round(o.Tax) }"}}})
	l.fake.AddCommit("agent/side", githubtest.Commit{SHA: side, Parent: first, Message: "docs: say more", Author: "carol", At: at.Add(2 * time.Hour),
		Files:   map[string]*string{"README.md": text("# Widgets\n\nMore.\n")},
		Changes: []githubtest.File{{Path: "README.md", Status: "modified", Additions: 2, Patch: "@@ -1 +1,3 @@\n # Widgets\n+\n+More."}}})
	return l
}

// at gives the binding a git resource with config, at a version.
func (l *readLab) at(config, version string) *readLab {
	return &readLab{l.grantLab, &extension.BindingResource{Provider: "git", Config: json.RawMessage(config), Snapshot: version}}
}

func (l *readLab) try(t *testing.T, op string, in map[string]any) (map[string]any, error) {
	t.Helper()
	data, _ := json.Marshal(in)
	return l.callAs(t, extension.Authority{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1", Resource: l.resource}, op, string(data))
}

func (l *readLab) read(t *testing.T, op string, in map[string]any) map[string]any {
	t.Helper()
	out, err := l.try(t, op, in)
	if err != nil {
		t.Fatalf("%s %v: %v", op, in, err)
	}
	return out
}

func column(out map[string]any, list, field string) []string {
	var got []string
	for _, x := range out[list].([]any) {
		if field == "" {
			got = append(got, x.(string))
			continue
		}
		got = append(got, fmt.Sprint(x.(map[string]any)[field]))
	}
	return got
}

func same(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: %q, want %q", what, got, want)
	}
}

// An agent whose binding has no resource answers what it would clone the
// repository for, each answer naming its commit, and explains a function it
// has to find first.
func TestReadsWithoutACheckout(t *testing.T) {
	l := newReadLab(t)

	out := l.read(t, gh.OpCommitList, map[string]any{"limit": 1})
	latest := out["commits"].([]any)[0].(map[string]any)
	if latest["commit"] != second || latest["title"] != "fix: round the tax" || latest["author"] != "bob" || latest["at"] != "2026-12-01T10:00:00Z" ||
		out["branch"] != "main" || out["from"] != second || out["complete"] != false {
		t.Fatalf("the latest commit: %v", out)
	}
	same(t, "commits touching a directory", column(l.read(t, gh.OpCommitList, map[string]any{"path": "src/order/"}), "commits", "commit"), second, first)
	same(t, "commits on a branch touching a file", column(l.read(t, gh.OpCommitList, map[string]any{"branch": "agent/side", "path": "README.md"}), "commits", "commit"), side)
	if out := l.read(t, gh.OpCommitList, map[string]any{"path": "src/nowhere"}); !strings.Contains(fmt.Sprint(out["note"]), "check the path") || len(out["commits"].([]any)) != 0 {
		t.Fatalf("commits touching nothing: %v", out)
	}

	out = l.read(t, gh.OpCommitView, map[string]any{"commit": first[:8]})
	change := out["files"].([]any)[0].(map[string]any)
	if out["commit"] != first || out["message"] != "feat: total an order\n\nThe basket needs it." || out["complete"] != true ||
		change["patch"] != "@@ -0,0 +1,2 @@\n    R1 +package order\n    R2 +" {
		t.Fatalf("what a commit changed: %v", out)
	}

	out = l.read(t, gh.OpBranchList, nil)
	same(t, "branches", column(out, "branches", "name"), "agent/side", "main")
	same(t, "their commits", column(out, "branches", "commit"), side, second)
	if out["default_branch"] != "main" || out["total"] != float64(2) || out["complete"] != true {
		t.Fatalf("branches: %v", out)
	}
	same(t, "branches by name", column(l.read(t, gh.OpBranchList, map[string]any{"match": "side"}), "branches", "name"), "agent/side")

	out = l.read(t, gh.OpFileList, nil)
	same(t, "the root", column(out, "entries", ""), "README.md", "docs", "src/", "vendor/")
	same(t, "its links", column(out, "symlinks", ""), "docs")
	if out["commit"] != second || out["commit_is"] != "the head of main when this was read" || out["complete"] != true {
		t.Fatalf("the root: %v", out)
	}
	same(t, "a directory", column(l.read(t, gh.OpFileList, map[string]any{"path": "/src/order/", "commit": first}), "entries", ""), "src/order/order.go", "src/order/total.go")
	out = l.read(t, gh.OpFileList, map[string]any{"recursive": true})
	same(t, "every file", column(out, "entries", ""), "README.md", "docs", "src/basket/logo.png", "src/basket/view.go", "src/order/order.go", "src/order/total.go", "vendor/ui")
	same(t, "its submodules", column(out, "submodules", ""), "vendor/ui")

	l.fake.SetCompare(second, side, first, githubtest.File{Path: "README.md", Status: "modified", Additions: 2, Patch: "@@ -1 +1,3 @@\n # Widgets\n+\n+More."})
	out = l.read(t, gh.OpCommitCompare, map[string]any{"head": "agent/side"})
	if out["base"] != second || out["head"] != side || out["merge_base"] != first || !strings.Contains(fmt.Sprint(out["note"]), "base has 1 commits that head doesn't") {
		t.Fatalf("a branch without a PR: %v", out)
	}
	same(t, "its files", column(out, "files", "path"), "README.md")

	// The function: found, then read at the commit it was found at.
	out = l.read(t, gh.OpFileSearch, map[string]any{"text": "func Total("})
	same(t, "where the function is", column(out, "files", "path"), "src/order/total.go")
	same(t, "its line", column(out, "files", "text"), "     3 func Total(o Order) int { return o.Net + round(o.Tax) }\n")
	out = l.read(t, gh.OpFileView, map[string]any{"path": "src/order/total.go", "commit": out["commit"]})
	if out["commit"] != second || out["commit_is"] != nil || !strings.Contains(fmt.Sprint(out["text"]), "round(o.Tax)") {
		t.Fatalf("the function: %v", out)
	}
}

// A read that names no commit is of the Work's version, only in the
// repository that version is of, and else of the base branch's head. What
// is latest is never answered from it.
func TestReadsAreOfTheWorksVersion(t *testing.T) {
	const checkout = `{"checkout":"/src/widgets","mode":"work"}`
	issue := domain.Work{ID: "work/issue", Kind: "github.issue", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: "github/github.com/" + repo, ExternalID: "issue/7"}}}
	pull := pullWork(1)
	for _, tc := range []struct {
		name, config, version, want, code string
		work                              *domain.Work
	}{
		{name: "a clone", config: `{"repository":"https://github.com/octo/widgets.git"}`, version: first, want: first},
		{name: "a clone with no version yet", config: `{"repository":"https://github.com/octo/widgets.git"}`, want: second},
		{name: "a clone of another repository", config: `{"repository":"https://github.com/octo/gadgets.git"}`, version: first, want: second},
		{name: "a clone from another host", config: `{"repository":"https://ghe.example/octo/widgets.git"}`, version: first, want: second},
		{name: "a checkout", config: checkout, version: first, want: first},
		{name: "a checkout of something else", config: checkout, version: third, want: second},
		{name: "an issue's checkout", config: checkout, version: first, want: first, work: &issue},
		{name: "an issue's checkout GitHub lacks", config: checkout, version: third, code: "unknown_version", work: &issue},
		{name: "a PR's checkout", config: checkout, version: first, want: first, work: &pull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newReadLab(t).at(tc.config, tc.version)
			if tc.work != nil {
				l.grantLab = l.as(t, *tc.work)
			}
			for op, in := range map[string]map[string]any{
				gh.OpFileView:   {"path": "src/order/total.go"},
				gh.OpFileList:   {"path": "src"},
				gh.OpFileSearch: {"text": "Total"},
			} {
				out, err := l.try(t, op, in)
				if tc.code != "" {
					if !refusedWith(err, tc.code) {
						t.Fatalf("%s: %v %v, want %s", op, out, err, tc.code)
					}
					// It can still name the commit.
					in["commit"] = first
					if out, err = l.try(t, op, in); err != nil || out["commit"] != first || out["commit_is"] != nil {
						t.Fatalf("%s at a commit: %v %v", op, out, err)
					}
					continue
				}
				if err != nil || out["commit"] != tc.want || strings.Contains(fmt.Sprint(out["commit_is"]), "Work's version") != (tc.want == first) {
					t.Fatalf("%s: %v %v, want it at %s", op, out, err, tc.want)
				}
			}
			if out := l.read(t, gh.OpCommitList, nil); out["from"] != second {
				t.Fatalf("the latest commits are from %v", out["from"])
			}
		})
	}
}

// pullWork is a PR's own Work.
func pullWork(n int) domain.Work {
	return domain.Work{ID: "work/pull", Kind: "github.pull_request", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: "github/github.com/" + repo, ExternalID: gh.PullRequestKey(n)}}}
}

// A PR's own Work with no version of its repository, such as a reviewer's,
// reads the PR as it is now, and never the code before its change. The
// repository's latest commits are still the base branch's.
func TestReadsForAPullRequestAreOfItsHead(t *testing.T) {
	l := newReadLab(t)
	n := l.fake.OpenPull("Say more", "", "agent/side", side, githubtest.User{Login: "carol", Type: "User"})
	l.grantLab = l.as(t, pullWork(n))
	reads := map[string]map[string]any{gh.OpFileView: {"path": "README.md"}, gh.OpFileList: nil, gh.OpFileSearch: {"text": "More."}}
	for _, head := range []string{side, third} {
		if head == third {
			more := "# Widgets\n\nMore. And more.\n"
			l.fake.AddCommit("agent/side", githubtest.Commit{SHA: third, Parent: side, Message: "docs: say yet more", Files: map[string]*string{"README.md": &more}})
			l.fake.PushPull(n, third)
		}
		for op, in := range reads {
			if out := l.read(t, op, in); out["commit"] != head || out["commit_is"] != fmt.Sprintf("the head of PR #%d when this was read", n) {
				t.Fatalf("%s: %v, want it at %s", op, out, head)
			}
		}
	}
	if out := l.read(t, gh.OpFileSearch, reads[gh.OpFileSearch]); out["total_matches"] != float64(1) {
		t.Fatalf("what the PR adds: %v", out)
	}
	if out := l.read(t, gh.OpCommitList, nil); out["from"] != second {
		t.Fatalf("the latest commits are from %v", out["from"])
	}
}

// Pages carry on at the commits the first was of, though the branch has
// moved, and only in the read they came from.
func TestReadPagesStayAtTheirCommit(t *testing.T) {
	l := newReadLab(t)
	files, lines := map[string]*string{}, strings.Repeat("a needle in line after line of a long file\n", 40)
	for i := range 1500 {
		files[fmt.Sprintf("generated/some/long/directory/name/file-%04d.txt", i)] = text("nothing\n")
	}
	for i := range 60 {
		files[fmt.Sprintf("hay/%02d.txt", i)] = text(lines)
	}
	var changes []githubtest.File
	for i := range 250 {
		changes = append(changes, githubtest.File{Path: fmt.Sprintf("hay/%03d", i), Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+" + strings.Repeat("x", 300)})
	}
	l.fake.AddCommit("main", githubtest.Commit{SHA: third, Parent: second, Message: "chore: generate", Author: "bob", At: l.fake.Now(), Files: files, Changes: changes})
	l.fake.SetCompare(first, third, first, changes...)

	for _, tc := range []struct {
		op    string
		in    map[string]any
		at    string
		count func(out map[string]any) int
		want  int
	}{
		{gh.OpFileList, map[string]any{"recursive": true}, "commit", func(out map[string]any) int { return len(out["entries"].([]any)) }, 1567},
		{gh.OpFileSearch, map[string]any{"text": "needle"}, "commit", func(out map[string]any) int {
			return strings.Count(strings.Join(column(out, "files", "text"), ""), "\n")
		}, 2400},
		{gh.OpCommitList, map[string]any{"limit": 1}, "from", func(out map[string]any) int { return len(out["commits"].([]any)) }, 3},
		{gh.OpCommitView, map[string]any{"commit": third}, "commit", func(out map[string]any) int { return len(out["files"].([]any)) }, 250},
		{gh.OpCommitCompare, map[string]any{"base": first, "head": "main"}, "head", func(out map[string]any) int { return len(out["files"].([]any)) }, 250},
	} {
		t.Run(tc.op, func(t *testing.T) {
			l.fake.AddCommit("main", githubtest.Commit{SHA: third, Parent: second, Message: "chore: generate", Author: "bob", At: l.fake.Now(), Files: files, Changes: changes})
			got, pages := 0, 0
			in := maps.Clone(tc.in)
			for {
				out := l.read(t, tc.op, in)
				if data, _ := json.Marshal(out); len(data) > 80<<10 {
					t.Fatalf("page %d is %d bytes", pages, len(data))
				}
				if out[tc.at] != third {
					t.Fatalf("page %d is at %v", pages, out[tc.at])
				}
				got += tc.count(out)
				if pages++; pages > 20 {
					t.Fatal("the pages don't end")
				}
				if out["complete"] == true {
					if out["next"] != nil {
						t.Fatalf("a complete read has a next: %v", out["next"])
					}
					break
				}
				in["next"] = out["next"]
				if pages == 1 {
					l.fake.AddCommit("main", githubtest.Commit{SHA: strings.Repeat("ab", 20), Parent: third, Message: "chore: move on", Files: map[string]*string{"hay/00.txt": nil}})
				}
			}
			if got != tc.want || pages < 2 {
				t.Fatalf("%d in %d pages, want %d", got, pages, tc.want)
			}
			// The same next, asked something else, or malformed.
			other := maps.Clone(in)
			other["repo"] = "octo/widgets"
			if _, err := l.try(t, tc.op, other); err != nil {
				t.Fatalf("its own repository by name: %v", err)
			}
			switch tc.op {
			case gh.OpCommitList, gh.OpFileList:
				other["path"] = "src"
			case gh.OpFileSearch:
				other["ignore_case"] = true
			default:
				other["paths"] = []string{"src"}
			}
			for _, bad := range []map[string]any{other, {"next": "1"}, {"next": "x:main:0:0"}} {
				for k, v := range tc.in {
					if _, ok := bad[k]; !ok {
						bad[k] = v
					}
				}
				if out, err := l.try(t, tc.op, bad); !refusedWith(err, "invalid_input") {
					t.Fatalf("%v: %v %v, want it refused", bad, out, err)
				}
			}
		})
	}

	// Later pages of a commit of many files don't list them again.
	before := len(l.fake.Requests())
	page := l.read(t, gh.OpCommitView, map[string]any{"commit": third})
	if n := len(l.fake.Requests()) - before; n != 1 || page["next"] == nil {
		t.Fatalf("a kept commit took %d requests", n)
	}
}

// A search matches lines of the text files at the commit, and says what it
// left out rather than let a name seem to be nowhere.
func TestFileSearch(t *testing.T) {
	l := newReadLab(t)
	long := strings.Repeat("é", 4000) + "needle" + strings.Repeat("z", 4000)
	l.fake.AddCommit("main", githubtest.Commit{SHA: third, Parent: second, Message: "test: add tests", ExportIgnore: []string{"tests/total_test.go", ".gitattributes"},
		Files: map[string]*string{
			"tests/total_test.go": text("func TestTotal() {}\n"), ".gitattributes": text("tests export-ignore\n"),
			"big.txt": text(strings.Repeat("Total\n", 2<<20)), "min.js": text(long),
		}})
	search := func(in map[string]any) map[string]any { t.Helper(); return l.read(t, gh.OpFileSearch, in) }

	out := search(map[string]any{"text": "Total("})
	same(t, "files with exact text", column(out, "files", "path"), "src/basket/view.go", "src/order/total.go")
	same(t, "a line without its carriage return", column(out, "files", "text")[:1], "     3 var shown = order.Total(current)\n")
	same(t, "files it couldn't search", column(out, "unsearched", ""), ".gitattributes", "big.txt", "tests/total_test.go")
	if out["complete"] != false || !strings.Contains(fmt.Sprint(out["note"]), "3 files weren't searched") || out["total_matches"] != float64(2) {
		t.Fatalf("a search with files left out: %v", out)
	}
	// Narrowed to where nothing is left out, it is complete.
	if out = search(map[string]any{"text": `^FUNC\s+total\b`, "regexp": true, "ignore_case": true, "paths": []string{"src"}}); out["complete"] != true || out["matched_files"] != float64(1) || out["searched_files"] != float64(3) {
		t.Fatalf("a regular expression in a directory: %v", out)
	}
	if out = search(map[string]any{"text": "total("}); out["total_matches"] != float64(0) {
		t.Fatalf("another case: %v", out)
	}
	if out = search(map[string]any{"text": "Total", "paths": []string{"nowhere"}}); !strings.Contains(fmt.Sprint(out["note"]), "paths match no text file") {
		t.Fatalf("no such path: %v", out)
	}
	if line := column(search(map[string]any{"text": "needle"}), "files", "text")[0]; len(line) > 400 || !strings.Contains(line, "éneedlez") || !strings.HasPrefix(line, "     1 …") {
		t.Fatalf("a long line: %d bytes, %.80q", len(line), line)
	}
	for _, bad := range []map[string]any{{"text": "("}, {"text": "a\nb"}, {"text": "x", "commit": "main"}} {
		bad["regexp"] = true
		if out, err := l.try(t, gh.OpFileSearch, bad); !refusedWith(err, "invalid_input") {
			t.Fatalf("%v: %v %v", bad, out, err)
		}
	}
	if _, err := l.try(t, gh.OpFileSearch, map[string]any{"text": ""}); !refusedWith(err, "missing_field") {
		t.Fatalf("nothing to find: %v", err)
	}

	// The commit is downloaded once, with a token for this repository that
	// can only read it and is revoked.
	var tokens []string
	for _, r := range l.fake.FileReads() {
		if strings.Contains(r.Path, "/tarball/") {
			tokens = append(tokens, r.Token)
		}
	}
	if len(tokens) != 1 {
		t.Fatalf("%d downloads of one commit", len(tokens))
	}
	if _, live := l.fake.Scope(tokens[0]); live {
		t.Fatal("the download's token is still live")
	}
	// What was kept isn't read once GitHub no longer gives the commit.
	l.fake.ForgetCommit(third)
	for op, in := range map[string]map[string]any{gh.OpFileSearch: {"text": "Total", "commit": third}, gh.OpFileList: {"commit": third}} {
		if out, err := l.try(t, op, in); !refusedWith(err, "unknown_commit") {
			t.Fatalf("%s of a commit that is gone: %v %v", op, out, err)
		}
	}
}

// A repository too large for one listing is listed a directory at a time,
// and a listing GitHub cut is never called complete.
func TestFileListOfALargeRepository(t *testing.T) {
	l := newReadLab(t)
	l.fake.SetTreeLimit(4)
	out := l.read(t, gh.OpFileList, map[string]any{"path": "src/order"})
	same(t, "a directory", column(out, "entries", ""), "src/order/order.go", "src/order/total.go")
	if out["complete"] != true {
		t.Fatalf("a whole directory: %v", out)
	}
	out = l.read(t, gh.OpFileList, map[string]any{"recursive": true})
	if out["complete"] != false || !strings.Contains(fmt.Sprint(out["note"]), "cut this listing short") {
		t.Fatalf("everything: %v", out)
	}
	out = l.read(t, gh.OpFileSearch, map[string]any{"text": "Total("})
	if out["complete"] != false || out["total_matches"] != float64(2) {
		t.Fatalf("a search GitHub can't list the files of: %v", out)
	}
	for path, code := range map[string]string{"src/nowhere": "not_found", "src/order/order.go": "not_a_directory", "README.md/x": "not_a_directory", "../gadgets": "invalid_input", "src//order": "invalid_input"} {
		for _, limit := range []int{4, 0} {
			l.fake.SetTreeLimit(limit)
			_, err := l.as(t, l.work).callAs(t, extension.Authority{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1"}, gh.OpFileList, `{"path":"`+path+`"}`)
			if limit == 0 && path == "README.md/x" {
				code = "not_found"
			}
			if !refusedWith(err, code) {
				t.Fatalf("%s with limit %d: %v, want %s", path, limit, err, code)
			}
		}
	}
}

// The reads take only branches and commits of a repository the Work may
// read, and name what they don't have.
func TestReadRefusals(t *testing.T) {
	l := newReadLab(t)
	l.fake.AddCommit("20261224", githubtest.Commit{SHA: third, Parent: first, Message: "chore: dated", Parents: []string{side}})
	l.fake.SetCompare(second, third, first)
	if out := l.read(t, gh.OpCommitCompare, map[string]any{"head": "20261224"}); out["head"] != third || !strings.Contains(fmt.Sprint(out["note"]), "no file changed") {
		t.Fatalf("a branch named like a commit: %v", out)
	}
	if out := l.read(t, gh.OpCommitView, map[string]any{"commit": third}); !strings.Contains(fmt.Sprint(out["note"]), "a merge") || len(out["parents"].([]any)) != 2 {
		t.Fatalf("a merge: %v", out)
	}
	gone := strings.Repeat("0", 40)
	for _, tc := range []struct {
		op   string
		in   map[string]any
		code string
	}{
		{gh.OpCommitView, nil, "missing_field"},
		{gh.OpCommitView, map[string]any{"commit": "main"}, "invalid_input"},
		{gh.OpCommitView, map[string]any{"commit": gone}, "unknown_commit"},
		{gh.OpCommitView, map[string]any{"commit": "20261224"}, "unknown_commit"},
		{gh.OpCommitList, map[string]any{"commit": gone}, "unknown_commit"},
		{gh.OpCommitList, map[string]any{"commit": first, "branch": "main"}, "invalid_input"},
		{gh.OpCommitList, map[string]any{"branch": "nowhere"}, "unknown_branch"},
		{gh.OpCommitList, map[string]any{"branch": "../../../../gadgets/git/ref/heads/main"}, "invalid_input"},
		{gh.OpCommitList, map[string]any{"limit": 101}, "invalid_input"},
		{gh.OpCommitCompare, nil, "missing_field"},
		{gh.OpCommitCompare, map[string]any{"head": "mallory:main"}, "unknown_branch"},
		{gh.OpCommitCompare, map[string]any{"head": gone}, "not_comparable"},
		{gh.OpCommitCompare, map[string]any{"head": gone[:9]}, "unknown_commit"},
		{gh.OpFileList, map[string]any{"commit": gone}, "unknown_commit"},
		{gh.OpFileSearch, map[string]any{"commit": gone, "text": "x"}, "unknown_commit"},
	} {
		if out, err := l.try(t, tc.op, tc.in); !refusedWith(err, tc.code) {
			t.Errorf("%s %v: %v %v, want %s", tc.op, tc.in, out, err, tc.code)
		}
	}
	for _, op := range []string{gh.OpCommitList, gh.OpCommitView, gh.OpCommitCompare, gh.OpBranchList, gh.OpFileList, gh.OpFileSearch, gh.OpFileView} {
		in := map[string]any{"repo": "octo/elsewhere"}
		switch op {
		case gh.OpCommitView:
			in["commit"] = first
		case gh.OpCommitCompare:
			in["head"] = "main"
		case gh.OpFileSearch:
			in["text"] = "x"
		case gh.OpFileView:
			in["path"] = "README.md"
		}
		before := len(l.fake.Requests())
		if out, err := l.try(t, op, in); !refusedWith(err, "unregistered_repo") || len(l.fake.Requests()) != before {
			t.Errorf("%s of a repository the scope doesn't have: %v %v", op, out, err)
		}
	}
}
