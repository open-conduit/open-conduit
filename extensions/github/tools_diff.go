package github

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The read side of a review for Work without a checkout: what a PR changes,
// with each line numbered as github.pr.review takes it, and a file at a
// commit for the code around a change.
const (
	OpPRDiff   = "github.pr.diff"
	OpFileView = "github.file.view"
)

const (
	// maxDiffLine bounds one line of a diff or a file (a minified one's), so
	// a page always holds whole lines and always moves on.
	maxDiffLine = 2000
	// patchFields is what the names of a file's patch and patch_lines, and
	// the latter's value, take of a page.
	patchFields = 100
	// maxViewFiles is how many changed files github.pr.view lists.
	maxViewFiles = 100
	// diffReads is how often a diff is read again because the PR moved
	// while it was being read.
	diffReads = 3
)

// commitSHA is a commit named by its SHA: never a branch, a range or
// another fork's ref, any of which a comparison would also take.
var commitSHA = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

const (
	diffLegend = "each patch line starts with its number: R12 is line 12 on side RIGHT and L12 line 12 on side LEFT, " +
		"which is the path, line and side a github.pr.review comment takes"
	sinceLegend = "each patch line starts with its number in the new file; one marked R (R12) is also a line of the PR's diff, " +
		"so a github.pr.review comment can go on it (line 12, side RIGHT); on any other GitHub may refuse one"
)

type prDiffInput struct {
	Number int      `json:"number" doc:"the PR whose changes to read"`
	Repo   string   `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
	Paths  []string `json:"paths,omitempty" doc:"only these files, or the files under these directories; every changed file if omitted"`
	Since  string   `json:"since,omitempty" doc:"a commit's SHA, such as the head you last reviewed: only what changed from it to the PR's head"`
	Next   string   `json:"next,omitempty" doc:"the next value of the page before, with the same paths and since, to read on"`
}

// diffFile is one changed file. It always has a patch or says in no_patch
// why not, so a file is never mistaken for one without changes.
type diffFile struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previous_path,omitempty"`
	Status       string `json:"status"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Patch        string `json:"patch,omitempty"`
	// PatchLines says which of the patch's lines a page holds, when it
	// doesn't hold them all.
	PatchLines string `json:"patch_lines,omitempty"`
	NoPatch    string `json:"no_patch,omitempty"`
	Note       string `json:"note,omitempty"`
}

// prDiff is github.pr.diff: a PR's changed files with their patches, a page
// at a time, all of them or only what changed since a commit.
func (t *Tools) prDiff(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prDiffInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Number <= 0 {
		return nil, refuse("missing_field", "number (the PR) is required")
	}
	in.Since = strings.TrimSpace(in.Since)
	if in.Since != "" && !commitSHA.MatchString(in.Since) {
		return nil, refuse("invalid_input", "since must be a commit's SHA, such as the head of an earlier %s", OpPRDiff)
	}
	paths := cleanPaths(in.Paths)
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	repo, c := src.Settings.Repo, src.Client
	p, diff, err := t.pullChanges(ctx, src, in.Number)
	if err != nil {
		return nil, err
	}
	base, files := diff.base, diff.files
	out := map[string]any{"repo": repo, "pr": p.Number, "head": p.Head.SHA, "base": p.Base.SHA, "base_branch": p.Base.Ref, "merge_base": base}
	var notes []string
	unlisted := max(p.ChangedFiles-len(files), 0)
	total := len(files) + unlisted
	numbered := diffLegend
	inPR := map[string]*rawFile{}
	for i := range files {
		inPR[files[i].Filename] = &files[i]
	}
	if unlisted > 0 {
		notes = append(notes, fmt.Sprintf("GitHub lists only %d of this PR's %d changed files; the other %d can't be shown here", len(files), total, unlisted))
	}
	prUnlisted, from := unlisted > 0, base
	if in.Since != "" {
		cmp, err := c.Compare(ctx, repo, in.Since, p.Head.SHA)
		if IsStatus(err, http.StatusNotFound) {
			return nil, refuse("unknown_commit", "GitHub has no commit %s to compare PR #%d's head with; read the whole diff without since", short(in.Since), p.Number)
		}
		if err != nil {
			return nil, err
		}
		files, numbered, from = cmp.Files, sinceLegend, cmp.MergeBase.SHA
		total, unlisted = len(files), 0
		out["since"] = in.Since
		if len(cmp.Files) >= maxCompareFiles {
			// GitHub doesn't say how many more there are.
			unlisted = -1
			notes = append(notes, fmt.Sprintf("GitHub lists at most %d files between two commits, so there may be more than these; read the whole diff without since for every file of the PR", maxCompareFiles))
		}
		if cmp.MergeBase.SHA != "" && !strings.HasPrefix(strings.ToLower(cmp.MergeBase.SHA), strings.ToLower(in.Since)) {
			out["since_base"] = cmp.MergeBase.SHA
			notes = append(notes, fmt.Sprintf("the PR's branch no longer contains %s (it was rebased or force-pushed), so these are the changes since %s, the last commit they share; they can include changes you have already read", short(in.Since), short(cmp.MergeBase.SHA)))
		}
	}
	if len(paths) > 0 {
		var missing []string
		files, missing = keepPaths(files, paths)
		if len(missing) > 0 {
			which := listUnmatched(out, missing)
			if unlisted != 0 {
				notes = append(notes, which+" match no file GitHub lists, but may be among those it doesn't")
			} else {
				notes = append(notes, which+" match no file changed here")
			}
		}
		out["matched_files"] = len(files)
	}

	// A page is of one diff: next only reads on in the diff it came from.
	key := digest(strings.Join(append([]string{repo, strconv.Itoa(p.Number), p.Head.SHA, base, strings.ToLower(in.Since)}, paths...), "\n"))[:12]
	first, line := 0, 0
	if in.Next != "" {
		var of string
		var ok bool
		if of, first, line, ok = parseDiffNext(in.Next); !ok {
			return nil, refuse("invalid_input", "next must be the next value %s returned", OpPRDiff)
		}
		if of != key {
			return nil, refuse("diff_moved", "that next is from another diff: the PR changed since (its head is now %s), or paths or since differ; read the diff again without next", short(p.Head.SHA))
		}
	}
	shown, item, at, more := diffPage(len(files), first, line, replyRoom(out, notes), func(i int) (diffFile, []string) {
		f := files[i]
		pr := inPR[f.Filename]
		var side map[int]bool
		if in.Since != "" {
			if pr == nil && len(paths) == 0 {
				// Mostly what a merge of the base branch brought in, or a
				// file whose change was taken back.
				d := changedFile(f)
				d.NoPatch = "the PR's own diff doesn't change this file (it came from the base branch, or its change was undone); name it in paths to read it"
				if prUnlisted {
					d.NoPatch = "this file isn't among those GitHub lists for the PR; name it in paths to read it"
				}
				return d, nil
			}
			side = map[int]bool{}
			if pr != nil {
				side = rightLines(pr.Patch)
			}
		}
		return patched(f, side, from, p.Head.SHA)
	})
	out["total_files"], out["files"] = total, shown
	out["complete"] = !more && unlisted == 0
	if more {
		out["next"] = diffNext(key, item, at)
		notes = append(notes, fmt.Sprintf("not everything is shown: %d more files are left, wholly or in part; call %s again with next to read on", len(files)-item, OpPRDiff))
	}
	if slices.ContainsFunc(shown, func(d diffFile) bool { return d.Patch != "" }) {
		out["lines"] = numbered
	}
	if total == 0 && unlisted == 0 {
		if in.Since != "" {
			notes = append(notes, "nothing changed between since and the PR's head")
		} else {
			notes = append(notes, "the PR changes no files")
		}
	}
	if len(notes) > 0 {
		out["note"] = strings.Join(notes, "; ")
	}
	return out, nil
}

// pullChanges reads a PR, its changed files and their merge base at one head
// and base: GitHub lists the files of the PR's current head, so a push
// between the two reads would give one commit's files as another's. What a
// head changes against a base never changes, so a large PR's listing (up to
// 30 requests) is read once and kept: each later page asks only where the PR
// is now.
func (t *Tools) pullChanges(ctx context.Context, src Source, n int) (rawPull, pullDiff, error) {
	repo, c := src.Settings.Repo, src.Client
	p, err := c.Pull(ctx, repo, n)
	if err != nil {
		return rawPull{}, pullDiff{}, err
	}
	for range diffReads {
		key := diffKey{c, repo, n, p.Head.SHA, p.Base.SHA}
		if d, ok := t.diffs.get(key); ok {
			return p, d, nil
		}
		files, err := c.PullFiles(ctx, repo, n)
		if err != nil {
			return rawPull{}, pullDiff{}, err
		}
		now, err := c.Pull(ctx, repo, n)
		if err != nil {
			return rawPull{}, pullDiff{}, err
		}
		if now.Head.SHA == p.Head.SHA && now.Base.SHA == p.Base.SHA {
			base, err := c.MergeBase(ctx, repo, p.Base.SHA, p.Head.SHA)
			if err != nil {
				return rawPull{}, pullDiff{}, err
			}
			d := pullDiff{base: base, files: files}
			t.diffs.put(key, d)
			return now, d, nil
		}
		p = now
	}
	return rawPull{}, pullDiff{}, refuse("head_moved", "PR #%d kept changing while its diff was being read; try again", n)
}

// diffKey is one state of one PR, as one connection reads it.
type diffKey struct {
	client     *Client
	repo       string
	number     int
	head, base string
}

// pullDiff is a PR's changed files against their merge base, base.
type pullDiff struct {
	base  string
	files []rawFile
}

func (d pullDiff) size() int {
	n := 0
	for _, f := range d.files {
		// 160 is roughly what the rest of a file takes.
		n += 160 + len(f.Filename) + len(f.Previous) + len(f.Patch)
	}
	return n
}

// maxDiffCache bounds the diffs kept between pages, in bytes.
const maxDiffCache = 64 << 20

// changedFile is a changed file without its patch.
func changedFile(f rawFile) diffFile {
	return diffFile{Path: f.Filename, PreviousPath: f.Previous, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions}
}

// patched is a changed file and its patch's lines, numbered as numberPatch
// says, or why it has none. The file changed from the commit base to the
// commit head, which is where to read what GitHub left out of the patch.
func patched(f rawFile, right map[int]bool, base, head string) (diffFile, []string) {
	d := changedFile(f)
	at := head
	if f.Status == "removed" {
		at = base
	}
	if f.Patch == "" {
		d.NoPatch = noPatch(f, at)
		return d, nil
	}
	lines, added, deleted := numberPatch(f.Patch, right)
	if added < f.Additions || deleted < f.Deletions {
		d.Note = fmt.Sprintf("GitHub cut this patch short: it shows %d of %d additions and %d of %d deletions; read the rest with %s at commit %s", added, f.Additions, deleted, f.Deletions, OpFileView, at)
	}
	return d, lines
}

// diffPage is a page of n changed files, from a line of the first of them,
// that takes at most room of a reply. file gives the i-th and its patch's
// lines. When the page doesn't end the diff, more is true and the next page
// starts at line at of file item.
func diffPage(n, first, line, room int, file func(i int) (diffFile, []string)) (shown []diffFile, item, at int, more bool) {
	shown = []diffFile{}
	for i := first; i < n; i++ {
		d, lines := file(i)
		start := 0
		if i == first {
			start = min(line, len(lines))
		}
		room -= jsonSize(d, 3) + patchFields
		end := start
		for ; end < len(lines); end++ {
			size := textSize(lines[end]) + textSize("\n")
			// A page holds at least a line, so the next one moves on.
			if size > room && (end > start || len(shown) > 0) {
				break
			}
			room -= size
		}
		// A file that doesn't fit starts the next page, unless it has this
		// one to itself: then the page holds what fits of it.
		if len(shown) > 0 && (room < 0 || end < len(lines)) {
			return shown, i, 0, true
		}
		d.Patch = strings.Join(lines[start:end], "\n")
		if start > 0 || end < len(lines) {
			d.PatchLines = fmt.Sprintf("%d-%d of %d", start+1, end, len(lines))
		}
		shown = append(shown, d)
		if end < len(lines) {
			return shown, i, end, true
		}
	}
	return shown, 0, 0, false
}

// cleanPaths are the paths a call names, without the slashes around them.
func cleanPaths(in []string) []string {
	var out []string
	for _, p := range in {
		if p = strings.Trim(strings.TrimSpace(p), "/"); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// keepPaths are the files that are one of paths, or in one of them, now or
// before a rename, and the paths that match none.
func keepPaths(files []rawFile, paths []string) (kept []rawFile, missing []string) {
	found := make([]bool, len(paths))
	for _, f := range files {
		keep := false
		for i, want := range paths {
			if under(f.Filename, want) || f.Previous != "" && under(f.Previous, want) {
				found[i], keep = true, true
			}
		}
		if keep {
			kept = append(kept, f)
		}
	}
	for i, ok := range found {
		if !ok {
			missing = append(missing, paths[i])
		}
	}
	return kept, missing
}

// listUnmatched puts the paths that match nothing in out, as many as a quarter
// of a reply takes, and is what a note calls them.
func listUnmatched(out map[string]any, missing []string) string {
	listed := fitPaths(missing, maxReply/4)
	out["unmatched_paths"] = listed
	if len(listed) < len(missing) {
		return fmt.Sprintf("unmatched_paths and %d more", len(missing)-len(listed))
	}
	return "unmatched_paths"
}

// under reports whether path is want or a file in the directory want.
func under(path, want string) bool {
	return path == want || strings.HasPrefix(path, want+"/")
}

// noPatch says why GitHub gave no patch for a changed file, as far as its
// counts tell, and at which commit to read it.
func noPatch(f rawFile, at string) string {
	switch {
	case f.Additions+f.Deletions > 0:
		return "too large for GitHub to show; read the file with " + OpFileView + " at commit " + at
	case f.Status == "renamed":
		return "renamed; GitHub reports no changed lines"
	}
	return "GitHub reports no changed lines: a binary file, an empty one or only a change of mode"
}

func diffNext(key string, file, line int) string {
	return fmt.Sprintf("%s:%d:%d", key, file, line)
}

func parseDiffNext(s string) (key string, file, line int, ok bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 3 {
		return "", 0, 0, false
	}
	file, err := strconv.Atoi(parts[1])
	line, lineErr := strconv.Atoi(parts[2])
	return parts[0], file, line, err == nil && lineErr == nil && file >= 0 && line >= 0
}

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,[0-9]+)? \+([0-9]+)(?:,[0-9]+)? @@`)

// patchLine is one line of a patch: kind is its first byte ('+', '-' or
// ' '), or 0 for a hunk header or a marker, which have no number.
type patchLine struct {
	kind     byte
	old, new int
	text     string
}

func patchLines(patch string) []patchLine {
	var out []patchLine
	var before, after int
	for _, text := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if m := hunkHeader.FindStringSubmatch(text); m != nil {
			before, _ = strconv.Atoi(m[1])
			after, _ = strconv.Atoi(m[2])
			out = append(out, patchLine{text: text})
			continue
		}
		l := patchLine{text: text, old: before, new: after}
		switch {
		case text == "" || text[0] == ' ':
			l.kind = ' '
			before++
			after++
		case text[0] == '+':
			l.kind = '+'
			after++
		case text[0] == '-':
			l.kind = '-'
			before++
		}
		out = append(out, l)
	}
	return out
}

// rightLines are the new file's lines a patch shows: those an inline
// comment on side RIGHT may be on.
func rightLines(patch string) map[int]bool {
	out := map[int]bool{}
	if patch == "" {
		return out
	}
	for _, l := range patchLines(patch) {
		if l.kind == ' ' || l.kind == '+' {
			out[l.new] = true
		}
	}
	return out
}

// numberPatch puts each line's number before it, and counts the additions
// and deletions it shows. For the PR's own diff (right nil) every line can
// take a comment: a removed one at its old number (L), any other at its new
// (R). In a diff since a commit only the lines in right can, so only they
// are marked, and a removed line, which is that commit's and not the base's,
// has no number.
func numberPatch(patch string, right map[int]bool) (lines []string, added, deleted int) {
	for _, l := range patchLines(patch) {
		at := ""
		switch l.kind {
		case 0:
			lines = append(lines, cutLine(l.text))
			continue
		case '-':
			deleted++
			if right == nil {
				at = "L" + strconv.Itoa(l.old)
			}
		default:
			if l.kind == '+' {
				added++
			}
			at = strconv.Itoa(l.new)
			if right == nil || right[l.new] {
				at = "R" + at
			}
		}
		lines = append(lines, fmt.Sprintf("%6s %s", at, cutLine(l.text)))
	}
	return lines, added, deleted
}

// cutLine is a line, cut to maxDiffLine with what was left out said.
func cutLine(s string) string {
	kept, left := cutText(s, maxDiffLine)
	if left == 0 {
		return s
	}
	return fmt.Sprintf("%s… [line cut: %d more bytes]", kept, left)
}

// cutText is the first n bytes of s, less any part of a character, and how
// many bytes that leaves out.
func cutText(s string, n int) (string, int) {
	if len(s) <= n {
		return s, 0
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], len(s) - n
}

type fileViewInput struct {
	Path   string `json:"path" doc:"the file's path in the repository"`
	Commit string `json:"commit,omitempty" doc:"the SHA of the commit to read it at, such as a PR's head for the new file or its merge_base for the old, as github.pr.diff gives them; if omitted, this Work's version of the repository, or when it has none the head of the PR it is for, else of the base branch"`
	Start  int    `json:"start,omitempty" doc:"the first line to read; 1 if omitted"`
	End    int    `json:"end,omitempty" doc:"the last line to read; as much as fits if omitted"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the file is in, which may be another that read_repos lists; defaults to this Work's own, else this project's only one"`
}

// fileView is github.file.view: a text file's lines at a commit, in a
// repository the Work may read (readSource).
func (t *Tools) fileView(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in fileViewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Path == "" {
		return nil, refuse("missing_field", "path is required")
	}
	if !repositoryPath(in.Path) {
		return nil, refuse("invalid_input", "path must be a file's path from the repository's root, such as src/main.go")
	}
	if in.Start < 0 || in.End < 0 || in.End > 0 && in.End < in.Start {
		return nil, refuse("invalid_input", "start and end are line numbers from 1, with end not before start")
	}
	src, err := t.readSource(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	at, err := t.versionOf(ctx, b, src, in.Commit)
	if err != nil {
		return nil, err
	}
	repo, commit := src.Settings.Repo, at.sha
	content, err := src.Client.FileAt(ctx, repo, in.Path, commit)
	if IsStatus(err, http.StatusNotFound) {
		return nil, refuse("not_found", "%s has no %s at %s (or this connection cannot see it)", repo, in.Path, at)
	}
	if err != nil {
		return nil, err
	}
	out := at.in(map[string]any{"repo": repo, "path": in.Path, "size": len(content)})
	if !utf8.Valid(content) || strings.IndexByte(string(content), 0) >= 0 {
		return nil, refuse("binary_file", "%s is a binary file of %d bytes at %s, so it has no lines to show", in.Path, len(content), at)
	}
	if len(content) == 0 {
		out["total_lines"], out["complete"], out["text"], out["note"] = 0, true, "", "the file is empty"
		return out, nil
	}
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	start, last := max(in.Start, 1), len(lines)
	if start > last {
		return nil, refuse("past_end", "%s has %d lines at %s", in.Path, last, at)
	}
	if in.End > 0 {
		last = min(in.End, last)
	}
	var text strings.Builder
	end, room := start-1, replyRoom(out, nil)
	for end < last {
		l := fmt.Sprintf("%6d %s\n", end+1, cutLine(lines[end]))
		if room -= textSize(l); room < 0 && end >= start {
			break
		}
		text.WriteString(l)
		end++
	}
	out["start"], out["end"], out["total_lines"], out["text"] = start, end, len(lines), text.String()
	out["complete"] = end == last
	if end < last {
		out["note"] = fmt.Sprintf("lines %d to %d are not shown: call %s again with start %d and this commit to read on", end+1, last, OpFileView, end+1)
	}
	return out, nil
}

// viewedFiles is what github.pr.view says of a PR's changed files: their
// names and counts, and where to read the changes.
func viewedFiles(ctx context.Context, c *Client, repo string, p rawPull, hint string) (map[string]any, error) {
	files, more, err := page[rawFile](ctx, c, repo, repoPath(repo, "/pulls/%d/files", p.Number), 1, maxViewFiles)
	if err != nil {
		return nil, err
	}
	list := []diffFile{}
	for _, f := range files {
		list = append(list, diffFile{Path: f.Filename, PreviousPath: f.Previous, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions})
	}
	total := max(p.ChangedFiles, len(files))
	out := map[string]any{"total": total, "files": list,
		"read": fmt.Sprintf("call %s {%s\"number\": %d} for the changes themselves", OpPRDiff, hint, p.Number)}
	if more || total > len(files) {
		out["note"] = someFiles(len(files))
	}
	return out, nil
}

func someFiles(n int) string {
	return fmt.Sprintf("only the first %d of the changed files are listed; %s goes through them all", n, OpPRDiff)
}

// fitFiles is what viewedFiles gave with only as many of the files as fit in
// room bytes of github.pr.view's reply.
func fitFiles(changes map[string]any, room int) map[string]any {
	files, _ := changes["files"].([]diffFile)
	out := maps.Clone(changes)
	out["files"], out["note"] = []diffFile{}, someFiles(len(files))
	room -= jsonSize(out, 2)
	n := 0
	for n < len(files) {
		if room -= jsonSize(files[n], 4); room < 0 {
			out["files"], out["note"] = files[:n], someFiles(n)
			return out
		}
		n++
	}
	return changes
}
