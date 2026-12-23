package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	// maxDiffText bounds the text of one page of a diff or a file.
	maxDiffText = 48 << 10
	// maxDiffLine bounds one line of either (a minified file's), so a page
	// always holds whole lines and always moves on.
	maxDiffLine = 2000
	// diffFileCost is what a file's entry takes of a page besides its patch
	// and paths.
	diffFileCost = 160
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
	var paths []string
	for _, p := range in.Paths {
		if p = strings.Trim(strings.TrimSpace(p), "/"); p != "" {
			paths = append(paths, p)
		}
	}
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
	prUnlisted := unlisted > 0
	if in.Since != "" {
		cmp, err := c.Compare(ctx, repo, in.Since, p.Head.SHA)
		if IsStatus(err, http.StatusNotFound) {
			return nil, refuse("unknown_commit", "GitHub has no commit %s to compare PR #%d's head with; read the whole diff without since", short(in.Since), p.Number)
		}
		if err != nil {
			return nil, err
		}
		files, numbered = cmp.Files, sinceLegend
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
		var kept []rawFile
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
		files = kept
		var missing []string
		for i, ok := range found {
			if !ok {
				missing = append(missing, paths[i])
			}
		}
		if len(missing) > 0 {
			out["unmatched_paths"] = missing
			if unlisted != 0 {
				notes = append(notes, "unmatched_paths match no file GitHub lists, but may be among those it doesn't")
			} else {
				notes = append(notes, "unmatched_paths match no file changed here")
			}
		}
		out["matched_files"] = len(files)
	}

	// A page is of one diff: next only reads on in the diff it came from.
	key := digest(strings.Join(append([]string{repo, strconv.Itoa(p.Number), p.Head.SHA, base, strings.ToLower(in.Since)}, paths...), "\n"))[:12]
	first, line := 0, 0
	if in.Next != "" {
		var from string
		var ok bool
		if from, first, line, ok = parseDiffNext(in.Next); !ok {
			return nil, refuse("invalid_input", "next must be the next value %s returned", OpPRDiff)
		}
		if from != key {
			return nil, refuse("diff_moved", "that next is from another diff: the PR changed since (its head is now %s), or paths or since differ; read the diff again without next", short(p.Head.SHA))
		}
	}
	room, shown := maxDiffText, []diffFile{}
	next := ""
	for i := first; i < len(files); i++ {
		f := files[i]
		d := diffFile{Path: f.Filename, PreviousPath: f.Previous, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions}
		cost := diffFileCost + len(d.Path) + len(d.PreviousPath)
		var lines []string
		pr := inPR[f.Filename]
		switch {
		case in.Since != "" && pr == nil && len(paths) == 0:
			// Mostly what a merge of the base branch brought in, or a file
			// whose change was taken back.
			d.NoPatch = "the PR's own diff doesn't change this file (it came from the base branch, or its change was undone); name it in paths to read it"
			if prUnlisted {
				d.NoPatch = "this file isn't among those GitHub lists for the PR; name it in paths to read it"
			}
		case f.Patch == "":
			d.NoPatch = noPatch(f)
		default:
			var side map[int]bool
			if in.Since != "" {
				side = map[int]bool{}
				if pr != nil {
					side = rightLines(pr.Patch)
				}
			}
			var added, deleted int
			lines, added, deleted = numberPatch(f.Patch, side)
			if added < f.Additions || deleted < f.Deletions {
				d.Note = fmt.Sprintf("GitHub cut this patch short: it shows %d of %d additions and %d of %d deletions; read the rest with %s", added, f.Additions, deleted, f.Deletions, OpFileView)
			}
		}
		start := 0
		if i == first {
			start = min(line, len(lines))
		}
		end, size := start, 0
		for end < len(lines) && cost+size+len(lines[end])+1 <= room {
			size += len(lines[end]) + 1
			end++
		}
		// A file that doesn't fit starts the next page, unless it has this
		// one to itself: then the page holds what fits of it.
		if len(shown) > 0 && (cost > room || end < len(lines)) {
			next = diffNext(key, i, 0)
			break
		}
		d.Patch = strings.Join(lines[start:end], "\n")
		if start > 0 || end < len(lines) {
			d.PatchLines = fmt.Sprintf("%d-%d of %d", start+1, end, len(lines))
		}
		shown = append(shown, d)
		room -= cost + size
		if end < len(lines) {
			next = diffNext(key, i, end)
			break
		}
	}
	out["total_files"], out["files"] = total, shown
	out["complete"] = next == "" && unlisted == 0
	if next != "" {
		out["next"] = next
		at, _, _ := strings.Cut(strings.TrimPrefix(next, key+":"), ":")
		i, _ := strconv.Atoi(at)
		notes = append(notes, fmt.Sprintf("not everything is shown: %d more files are left, wholly or in part; call %s again with next to read on", len(files)-i, OpPRDiff))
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
		n += diffFileCost + len(f.Filename) + len(f.Previous) + len(f.Patch)
	}
	return n
}

// maxDiffCache bounds the diffs kept between pages, in bytes.
const maxDiffCache = 64 << 20

// diffCache keeps the diffs last read, so reading one page by page lists it
// once. It only saves requests: a diff it has dropped is read again. The
// caller checks that the Work may read the repository before asking it.
type diffCache struct {
	mu    sync.Mutex
	size  int
	order []diffKey // least recently used first
	diffs map[diffKey]pullDiff
}

func (c *diffCache) get(k diffKey) (pullDiff, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.diffs[k]
	if ok {
		c.drop(k)
		c.order = append(c.order, k)
	}
	return d, ok
}

func (c *diffCache) put(k diffKey, d pullDiff) {
	c.mu.Lock()
	defer c.mu.Unlock()
	size := d.size()
	if _, ok := c.diffs[k]; ok || size > maxDiffCache {
		return
	}
	for len(c.order) > 0 && c.size+size > maxDiffCache {
		old := c.order[0]
		c.size -= c.diffs[old].size()
		delete(c.diffs, old)
		c.drop(old)
	}
	if c.diffs == nil {
		c.diffs = map[diffKey]pullDiff{}
	}
	c.diffs[k], c.size, c.order = d, c.size+size, append(c.order, k)
}

func (c *diffCache) drop(k diffKey) {
	c.order = slices.DeleteFunc(c.order, func(o diffKey) bool { return o == k })
}

// under reports whether path is want or a file in the directory want.
func under(path, want string) bool {
	return path == want || strings.HasPrefix(path, want+"/")
}

// noPatch says why GitHub gave no patch for a changed file, as far as its
// counts tell.
func noPatch(f rawFile) string {
	switch {
	case f.Additions+f.Deletions > 0:
		return "too large for GitHub to show; read the file with " + OpFileView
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
	if len(s) <= maxDiffLine {
		return s
	}
	n := maxDiffLine
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return fmt.Sprintf("%s… [line cut: %d more bytes]", s[:n], len(s)-n)
}

type fileViewInput struct {
	Path   string `json:"path" doc:"the file's path in the repository"`
	Commit string `json:"commit" doc:"the SHA of the commit to read it at: a PR's head for the new file, or its merge_base for the old, as github.pr.diff gives them"`
	Start  int    `json:"start,omitempty" doc:"the first line to read; 1 if omitted"`
	End    int    `json:"end,omitempty" doc:"the last line to read; as much as fits if omitted"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the file is in; defaults to this Work's own, else this project's only one"`
}

// fileView is github.file.view: a text file's lines at a commit, in a
// repository the Work may read (pullSource).
func (t *Tools) fileView(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in fileViewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	in.Commit = strings.TrimSpace(in.Commit)
	if in.Path == "" || in.Commit == "" {
		return nil, refuse("missing_field", "path and commit are required")
	}
	if !commitSHA.MatchString(in.Commit) {
		return nil, refuse("invalid_input", "commit must be a commit's SHA, such as the head or merge_base %s gives", OpPRDiff)
	}
	// A dot segment could resolve to another repository's API path.
	for _, s := range strings.Split(in.Path, "/") {
		if s == "" || s == "." || s == ".." {
			return nil, refuse("invalid_input", "path must be a file's path from the repository's root, such as src/main.go")
		}
	}
	if in.Start < 0 || in.End < 0 || in.End > 0 && in.End < in.Start {
		return nil, refuse("invalid_input", "start and end are line numbers from 1, with end not before start")
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	repo := src.Settings.Repo
	content, err := src.Client.FileAt(ctx, repo, in.Path, in.Commit)
	if IsStatus(err, http.StatusNotFound) {
		return nil, refuse("not_found", "%s has no %s at %s (or this connection cannot see it)", repo, in.Path, short(in.Commit))
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"repo": repo, "path": in.Path, "commit": in.Commit, "size": len(content)}
	if !utf8.Valid(content) || strings.IndexByte(string(content), 0) >= 0 {
		return nil, refuse("binary_file", "%s is a binary file of %d bytes at %s, so it has no lines to show", in.Path, len(content), short(in.Commit))
	}
	if len(content) == 0 {
		out["total_lines"], out["complete"], out["text"], out["note"] = 0, true, "", "the file is empty"
		return out, nil
	}
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	start, last := max(in.Start, 1), len(lines)
	if start > last {
		return nil, refuse("past_end", "%s has %d lines at %s", in.Path, last, short(in.Commit))
	}
	if in.End > 0 {
		last = min(in.End, last)
	}
	var text strings.Builder
	end := start - 1
	for end < last {
		l := fmt.Sprintf("%6d %s\n", end+1, cutLine(lines[end]))
		if text.Len()+len(l) > maxDiffText {
			break
		}
		text.WriteString(l)
		end++
	}
	out["start"], out["end"], out["total_lines"], out["text"] = start, end, len(lines), text.String()
	out["complete"] = end == last
	if end < last {
		out["note"] = fmt.Sprintf("lines %d to %d are not shown: call %s again with start %d to read on", end+1, last, OpFileView, end+1)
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
		out["note"] = fmt.Sprintf("only the first %d of the changed files are listed; %s goes through them all", len(files), OpPRDiff)
	}
	return out, nil
}
