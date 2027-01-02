package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// Reads of a repository for Work without a checkout: its commits, its
// branches, what a directory holds and what changed between two commits.
// They reach the repositories github.file.view does (readSource).
//
// The latest commits and the branches are always read as they are now.
// What the repository held is read at a commit (versionOf), and every
// answer names it, so later reads can be of the same one.
const (
	OpCommitList    = "github.commit.list"
	OpCommitView    = "github.commit.view"
	OpCommitCompare = "github.commit.compare"
	OpBranchList    = "github.branch.list"
	OpFileList      = "github.file.list"
)

const (
	// commitListMax and commitListDefault are how many commits
	// github.commit.list gives at most, and when it isn't told.
	commitListMax     = 100
	commitListDefault = 30
	// maxCommitTitle and maxCommitMessage bound a commit's first line in a
	// listing and its whole message in github.commit.view, the latter as the
	// agent is shown it (textSize), so its changes have the rest of the reply.
	maxCommitTitle   = 200
	maxCommitMessage = 16 << 10
	// maxCommitCache and maxTreeCache bound what repositoryReads keeps.
	maxCommitCache = 32 << 20
	maxTreeCache   = 32 << 20
)

// repositoryReads is what the reads keep between calls. A commit never
// changes, so neither do these.
type repositoryReads struct {
	commits lru[commitKey, rawCommit]
	trees   lru[commitKey, tree]
	packs   lru[commitKey, pack]
	// packing is held while an archive is read, one at a time, which
	// bounds the memory searches take.
	packing chan struct{}
}

func newRepositoryReads() repositoryReads {
	return repositoryReads{
		commits: lru[commitKey, rawCommit]{max: maxCommitCache},
		trees:   lru[commitKey, tree]{max: maxTreeCache},
		packs:   lru[commitKey, pack]{max: maxPack},
		packing: make(chan struct{}, 1),
	}
}

// commitKey is one commit, as one connection reads it.
type commitKey struct {
	client    *Client
	repo, sha string
}

// version is the commit a read is of. is says how it was chosen, or is
// empty when the call named it.
type version struct{ sha, is string }

func (v version) String() string {
	if v.is == "" {
		return short(v.sha)
	}
	return short(v.sha) + ", " + v.is
}

// in puts the commit an answer came from in it.
func (v version) in(out map[string]any) map[string]any {
	out["commit"] = v.sha
	if v.is != "" {
		out["commit_is"] = v.is
	}
	return out
}

// readSource is the repository that a read of one without a checkout acts on:
// pullSource's, else one that read_repos lists for the Work (readLists), as git
// may fetch it. The lists are read at each call, so a repository taken off one
// is refused at the next. A listed one is read by a client that can do nothing
// else (contentsReader), and on the connection the Work's own repository is
// read on, whichever the binding writes as: git alone signs in as the binding.
//
// Only operations that read contents, commits or branches may use it. Any other
// takes pullSource, which knows nothing of read_repos.
//
// A binding with access reads the repositories that allow the operation there
// (accessRead).
func (t *Tools) readSource(ctx context.Context, b *bound, repo string) (Source, error) {
	if b.access != nil {
		return t.accessRead(ctx, b, strings.TrimSpace(repo))
	}
	src, err := t.pullSource(b, repo)
	if !refusedAs(err, "unregistered_repo") {
		return src, err
	}
	lists, lerr := t.readLists(ctx, b)
	if lerr != nil {
		return Source{}, lerr
	}
	repo = strings.TrimSpace(repo)
	from, listed := findListed(lists, repo)
	if listed == "" {
		if len(lists) == 0 || !repoPattern.MatchString(repo) {
			return Source{}, err
		}
		var entries []string
		for _, l := range lists {
			entries = append(entries, l.entry)
		}
		return Source{}, refuse("unregistered_repo", "%s isn't a repository this Work's scope registers, its binding grants or read_repos lists. An operator can let this run read it: %s", repo, howToList(repo, entries))
	}
	return listedReader(ctx, from.Client, from.Connection, from.Settings.Scope, listed, "read_repos")
}

// listedReader is repo, which by lists for reading, as a Source on client's
// connection that can read its contents and do nothing else. None of an entry's
// settings are its: its base branch is its default one.
func listedReader(ctx context.Context, client *Client, connection, scope, repo, by string) (Source, error) {
	reader, err := client.contentsReader(ctx, repo)
	switch {
	case errors.Is(err, ErrStaticToken):
		return Source{}, refuse("github_static_token", "%s lists %s, but this GitHub connection signs in with a token, not an App, so there is no token to mint that can only read it", by, repo)
	case noAccess(err):
		return Source{}, refuse("read_repo_unavailable", "%s lists %s, but GitHub gives %s no token to read it: ask an operator to install the App on it, with Contents read", by, repo, client.Writer())
	case err != nil:
		return Source{}, err
	}
	return Source{Settings: Settings{Scope: scope, Repo: repo, TrackerRepo: repo}, Connection: connection, Client: reader}, nil
}

// versionOf is the commit a read of src's repository is of: the one the
// call names, else the version the Work is at (workVersion), else the head
// of the PR the Work is for, else the head of the base branch. A read never
// moves the Work's version: only the resource's provider names it (decision
// B12).
func (t *Tools) versionOf(ctx context.Context, b *bound, src Source, named string) (version, error) {
	if named = strings.TrimSpace(named); named != "" {
		if !commitSHA.MatchString(named) {
			return version{}, refuse("invalid_input", "commit must be a commit's SHA; %s gives the one each branch is at", OpBranchList)
		}
		sha, err := fullSHA(ctx, src, named)
		return version{sha: sha}, err
	}
	if sha, err := t.workVersion(ctx, b, src); err != nil || sha != "" {
		return version{sha, "this Work's version of the repository, without any changes made in its checkout"}, err
	}
	if b.pull > 0 && strings.EqualFold(src.Settings.Repo, b.code.Settings.Repo) {
		// The base branch is the code before the change the Work is about.
		// src may be able to read contents alone.
		p, err := b.code.Client.Pull(ctx, src.Settings.Repo, b.pull)
		return version{p.Head.SHA, fmt.Sprintf("the head of PR #%d when this was read", b.pull)}, err
	}
	branch, sha, err := baseHead(ctx, src)
	return version{sha, "the head of " + branch + " when this was read"}, err
}

// workVersion is the commit the Work is at in src's repository, as its
// binding's `git` resource gives it, or "" when it has none there. The
// version is a commit of the resource's repository and of no other. A
// resource that names its repository says which that is. One that names a
// checkout on the host doesn't, so its version is only used for the Work's
// own repository when the Work has one, and only where GitHub has it.
func (t *Tools) workVersion(ctx context.Context, b *bound, src Source) (string, error) {
	r := b.a.Resource
	if r == nil || r.Provider != "git" || !commitSHA.MatchString(r.Snapshot) {
		return "", nil
	}
	sha, repo := strings.ToLower(r.Snapshot), src.Settings.Repo
	if host, of, ok := ResourceRepository(r.Provider, r.Config); ok {
		if strings.EqualFold(host, src.Client.Host()) && strings.EqualFold(of, repo) {
			return sha, nil
		}
		return "", nil
	}
	own := b.number > 0 || b.pull > 0
	if own && !strings.EqualFold(repo, b.code.Settings.Repo) {
		return "", nil
	}
	switch err := src.Client.HasCommit(ctx, repo, sha); {
	case err == nil:
		return sha, nil
	case !unknownCommit(err):
		return "", err
	case own:
		// Never another version in its place: the agent would take what it
		// read for what its checkout is based on.
		return "", refuse("unknown_version", "this Work is at commit %s, which GitHub doesn't have in %s; name the commit to read (%s gives the one each branch is at)", short(sha), repo, OpBranchList)
	}
	return "", nil
}

// baseHead is the base branch of src's repository and the commit it is at.
func baseHead(ctx context.Context, src Source) (branch, sha string, err error) {
	if branch, err = baseOf(ctx, src); err != nil {
		return "", "", err
	}
	sha, err = branchHead(ctx, src, branch)
	return branch, sha, err
}

func baseOf(ctx context.Context, src Source) (string, error) {
	if src.Settings.BaseBranch != "" {
		return src.Settings.BaseBranch, nil
	}
	return src.Client.DefaultBranch(ctx, src.Settings.Repo)
}

// branchHead is the commit a branch of src's repository is at now.
func branchHead(ctx context.Context, src Source, branch string) (string, error) {
	branch = strings.TrimSpace(branch)
	if !repositoryPath(branch) {
		return "", refuse("invalid_input", "%q isn't a branch's name", branch)
	}
	sha, err := src.Client.BranchHead(ctx, src.Settings.Repo, branch)
	if IsStatus(err, http.StatusNotFound) {
		return "", refuse("unknown_branch", "%s has no branch %s (or this connection cannot see it); %s lists them", src.Settings.Repo, branch, OpBranchList)
	}
	return sha, err
}

// fullSHA is the whole SHA of a commit named by one (commitSHA). A whole
// one is taken as it is: the read it is for finds out whether it exists.
func fullSHA(ctx context.Context, src Source, named string) (string, error) {
	named = strings.ToLower(named)
	if len(named) == 40 || len(named) == 64 {
		return named, nil
	}
	c, err := src.Client.Commit(ctx, src.Settings.Repo, named, 1, 1)
	// GitHub also takes a branch's or a tag's name here.
	if unknownCommit(err) || err == nil && !strings.HasPrefix(c.SHA, named) {
		return "", noSuchCommit(src, named)
	}
	return c.SHA, err
}

// unknownCommit reports whether err is GitHub's answer for a commit it
// doesn't have: 404, or 422 where it wants a SHA it knows.
func unknownCommit(err error) bool {
	return IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusUnprocessableEntity)
}

// refusedAs reports whether err is a refusal with that code.
func refusedAs(err error, code string) bool {
	var op *extension.OperationError
	return errors.As(err, &op) && op.Code == code
}

func noSuchCommit(src Source, sha string) error {
	return refuse("unknown_commit", "%s has no commit %s (or this connection cannot see it)", src.Settings.Repo, short(sha))
}

// repositoryPath reports whether p is a path from a repository's root, or a
// branch's name, that is safe to put in an API path: a dot segment could
// resolve to another repository's.
func repositoryPath(p string) bool {
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." || s == ".." {
			return false
		}
	}
	return true
}

// readNext is where a paged read goes on: which read it is (readKey), at
// which commits, and from which item, and line of it. It carries the
// commits so that a read which named none stays at the ones it began with.
type readNext struct {
	key        string
	commits    []string
	item, line int
}

func (n readNext) String() string {
	return fmt.Sprintf("%s:%s:%d:%d", n.key, strings.Join(n.commits, "."), n.item, n.line)
}

// readKey names a read by what it asks for.
func readKey(op, repo string, asked ...string) string {
	return digest(append([]string{op, strings.ToLower(repo)}, asked...)...)[:12]
}

// parseNext reads the next value of the read key names, of that many
// commits.
func parseNext(op, s, key string, commits int) (readNext, error) {
	bad := refuse("invalid_input", "next must be the next value %s returned", op)
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 4 {
		return readNext{}, bad
	}
	n := readNext{key: parts[0], commits: strings.Split(parts[1], ".")}
	var itemErr, lineErr error
	n.item, itemErr = strconv.Atoi(parts[2])
	n.line, lineErr = strconv.Atoi(parts[3])
	if itemErr != nil || lineErr != nil || n.item < 0 || n.line < 0 || len(n.commits) != commits ||
		slices.ContainsFunc(n.commits, func(c string) bool { return !commitSHA.MatchString(c) }) {
		return readNext{}, bad
	}
	if n.key != key {
		return readNext{}, refuse("invalid_input", "that next is from a read that asked for something else; repeat its other inputs with it, or read again without next")
	}
	return n, nil
}

// commitTitle is the first line of a commit's message, cut for a listing.
func commitTitle(message string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	title, left := cutText(line, maxCommitTitle)
	if left > 0 {
		title += "…"
	}
	return title
}

type commitListInput struct {
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one"`
	Branch string `json:"branch,omitempty" doc:"the branch whose commits to list; the base branch if omitted"`
	Commit string `json:"commit,omitempty" doc:"list back from this commit's SHA instead of a branch's head"`
	Path   string `json:"path,omitempty" doc:"only commits that changed this file, or a file under this directory"`
	Limit  int    `json:"limit,omitempty" doc:"the most commits to return, 1 to 100 (default 30)"`
	Next   string `json:"next,omitempty" doc:"the next value of the page before, with the same other inputs, to read on"`
}

// commitList is github.commit.list: a branch's commits as it is now, newest
// first. It never lists from the Work's version, which may not be the
// latest.
func (t *Tools) commitList(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in commitListInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	in.Branch, in.Commit, in.Path = strings.TrimSpace(in.Branch), strings.ToLower(strings.TrimSpace(in.Commit)), strings.Trim(strings.TrimSpace(in.Path), "/")
	if in.Branch != "" && in.Commit != "" {
		return nil, refuse("invalid_input", "give branch or commit, not both")
	}
	if in.Commit != "" && !commitSHA.MatchString(in.Commit) {
		return nil, refuse("invalid_input", "commit must be a commit's SHA; name a branch with branch")
	}
	if in.Limit == 0 {
		in.Limit = commitListDefault
	}
	if in.Limit < 1 || in.Limit > commitListMax {
		return nil, refuse("invalid_input", "limit must be between 1 and %d", commitListMax)
	}
	src, err := t.readSource(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	repo := src.Settings.Repo
	out := map[string]any{"repo": repo}
	at := readNext{key: readKey(OpCommitList, repo, in.Branch, in.Commit, in.Path, strconv.Itoa(in.Limit))}
	switch {
	case in.Next != "":
		at, err = parseNext(OpCommitList, in.Next, at.key, 1)
	case in.Commit != "":
		at.commits = make([]string, 1)
		at.commits[0], err = fullSHA(ctx, src, in.Commit)
	default:
		if in.Branch == "" {
			if in.Branch, err = baseOf(ctx, src); err != nil {
				return nil, err
			}
		}
		at.commits = make([]string, 1)
		at.commits[0], err = branchHead(ctx, src, in.Branch)
	}
	if err != nil {
		return nil, err
	}
	if in.Branch != "" {
		out["branch"] = in.Branch
	}
	q := url.Values{"sha": {at.commits[0]}}
	if in.Path != "" {
		q.Set("path", in.Path)
		out["path"] = in.Path
	}
	commits, more, err := page[rawCommit](ctx, src.Client, repo, repoPath(repo, "/commits?%s", q.Encode()), at.item+1, in.Limit)
	if unknownCommit(err) {
		return nil, noSuchCommit(src, at.commits[0])
	}
	if err != nil {
		return nil, err
	}
	list := []map[string]any{}
	for _, c := range commits {
		list = append(list, map[string]any{"commit": c.SHA, "title": commitTitle(c.Commit.Message), "author": c.author(), "at": stamp(c.Commit.Committer.Date)})
	}
	out["from"], out["commits"], out["complete"] = at.commits[0], list, !more
	if more {
		at.item++
		out["next"] = at.String()
	}
	if len(list) == 0 && in.Path != "" && at.item == 0 {
		out["note"] = "no commit listed here changed " + in.Path + "; check the path"
	}
	return out, nil
}

type commitViewInput struct {
	Commit string   `json:"commit" doc:"the commit's SHA, as github.commit.list gives it"`
	Repo   string   `json:"repo,omitempty" doc:"the repository (owner/name) the commit is in, which may be another that read_repos lists; defaults to this Work's own, else this project's only one"`
	Paths  []string `json:"paths,omitempty" doc:"only these files, or the files under these directories; every changed file if omitted"`
	Next   string   `json:"next,omitempty" doc:"the next value of the page before, with the same other inputs, to read on"`
}

// commitView is github.commit.view: one commit's message and what it
// changed, a page at a time. The commit must be named: read with none, a
// Work's version could be taken for the latest commit.
func (t *Tools) commitView(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in commitViewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	in.Commit = strings.TrimSpace(in.Commit)
	if in.Commit == "" {
		return nil, refuse("missing_field", "commit is required; %s gives the latest", OpCommitList)
	}
	src, err := t.readSource(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	at, err := t.versionOf(ctx, b, src, in.Commit)
	if err != nil {
		return nil, err
	}
	c, err := t.commit(ctx, src, at.sha)
	if err != nil {
		return nil, err
	}
	parents := []string{}
	for _, p := range c.Parents {
		parents = append(parents, p.SHA)
	}
	out := map[string]any{"repo": src.Settings.Repo, "commit": c.SHA, "parents": parents, "author": c.author(), "at": stamp(c.Commit.Committer.Date), "url": c.HTMLURL}
	if in.Next == "" {
		message := strings.TrimSpace(c.Commit.Message)
		if n := fitText(message, maxCommitMessage); n < len(message) {
			message = fmt.Sprintf("%s… [cut: %d more bytes]", message[:n], len(message)-n)
		}
		out["message"] = message
	}
	var notes []string
	if len(parents) > 1 {
		notes = append(notes, "a merge: these are its changes against its first parent")
	}
	base := ""
	if len(parents) > 0 {
		base = parents[0]
	}
	ch := changes{op: OpCommitView, files: c.Files, base: base, head: c.SHA, commits: []string{c.SHA}, limit: maxCommitFiles}
	return ch.page(out, src, cleanPaths(in.Paths), in.Next, notes)
}

// commit is a commit with every file GitHub lists of it. One of more than a
// page of files is kept, so its later pages don't list them again.
func (t *Tools) commit(ctx context.Context, src Source, sha string) (rawCommit, error) {
	c, repo := src.Client, src.Settings.Repo
	first, err := c.Commit(ctx, repo, sha, 1, 100)
	if unknownCommit(err) {
		return rawCommit{}, noSuchCommit(src, sha)
	}
	if err != nil || len(first.Files) < 100 {
		return first, err
	}
	key := commitKey{c, repo, sha}
	if kept, ok := t.reads.commits.get(key); ok {
		return kept, nil
	}
	for n := 2; len(first.Files) < maxCommitFiles; n++ {
		more, err := c.Commit(ctx, repo, sha, n, 100)
		if err != nil {
			return rawCommit{}, err
		}
		first.Files = append(first.Files, more.Files...)
		if len(more.Files) < 100 {
			break
		}
	}
	t.reads.commits.put(key, first)
	return first, nil
}

type commitCompareInput struct {
	Head  string   `json:"head" doc:"the branch, or commit's SHA, whose changes to read"`
	Base  string   `json:"base,omitempty" doc:"the branch, or commit's SHA, they are changes from; the base branch if omitted"`
	Repo  string   `json:"repo,omitempty" doc:"the repository (owner/name) both are in, which may be another that read_repos lists; defaults to this Work's own, else this project's only one"`
	Paths []string `json:"paths,omitempty" doc:"only these files, or the files under these directories; every changed file if omitted"`
	Next  string   `json:"next,omitempty" doc:"the next value of the page before, with the same other inputs, to read on"`
}

// commitCompare is github.commit.compare: what changed on head since the
// last commit it shares with base, as a PR between them would show it.
func (t *Tools) commitCompare(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in commitCompareInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	in.Base, in.Head = strings.TrimSpace(in.Base), strings.TrimSpace(in.Head)
	if in.Head == "" {
		return nil, refuse("missing_field", "head (a branch, or a commit's SHA) is required")
	}
	src, err := t.readSource(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	repo := src.Settings.Repo
	ch := changes{op: OpCommitCompare, asked: []string{in.Base, in.Head}, commits: make([]string, 2), limit: maxCompareFiles}
	if in.Next != "" {
		// The branches may have moved since the page before.
		at, err := parseNext(OpCommitCompare, in.Next, ch.key(repo, cleanPaths(in.Paths)), 2)
		if err != nil {
			return nil, err
		}
		ch.commits = at.commits
	} else {
		if in.Base == "" {
			_, ch.commits[0], err = baseHead(ctx, src)
		} else {
			ch.commits[0], err = commitOf(ctx, src, in.Base)
		}
		if err != nil {
			return nil, err
		}
		if ch.commits[1], err = commitOf(ctx, src, in.Head); err != nil {
			return nil, err
		}
	}
	base, head := ch.commits[0], ch.commits[1]
	cmp, err := src.Client.Compare(ctx, repo, base, head)
	if IsStatus(err, http.StatusNotFound) {
		return nil, refuse("not_comparable", "GitHub can't compare %s with %s in %s: it doesn't have one of them, or they share no commit%s", short(base), short(head), repo, reason(err))
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"repo": repo, "base": base, "head": head, "merge_base": cmp.MergeBase.SHA, "ahead_by": cmp.AheadBy, "behind_by": cmp.BehindBy}
	var notes []string
	if cmp.BehindBy > 0 {
		notes = append(notes, fmt.Sprintf("base has %d commits that head doesn't, and what they changed isn't shown: these are head's changes since merge_base, the last commit they share", cmp.BehindBy))
	}
	ch.files, ch.base, ch.head = cmp.Files, cmp.MergeBase.SHA, head
	return ch.page(out, src, cleanPaths(in.Paths), in.Next, notes)
}

// commitOf is the commit a branch or a SHA names. A name that could be
// either (20261224) is a commit's if GitHub has one, else a branch's.
func commitOf(ctx context.Context, src Source, name string) (string, error) {
	if commitSHA.MatchString(name) {
		sha, err := fullSHA(ctx, src, name)
		if err == nil || !refusedAs(err, "unknown_commit") {
			return sha, err
		}
		if head, branchErr := branchHead(ctx, src, name); branchErr == nil {
			return head, nil
		}
		return "", err
	}
	return branchHead(ctx, src, name)
}

// changes is a diff from the commit base to the commit head, as a read
// shows it.
type changes struct {
	op string
	// asked is what the call named besides paths, and commits the ones its
	// next carries.
	asked, commits []string
	files          []rawFile
	base, head     string
	// limit is how many files GitHub lists of such a diff.
	limit int
}

const changesLegend = "each patch line starts with its number: R12 is line 12 of the file after the change and L12 line 12 of it before"

func (ch changes) key(repo string, paths []string) string {
	return readKey(ch.op, repo, append(slices.Clone(ch.asked), paths...)...)
}

// page adds a page of the diff to out: the changed files with their
// patches.
func (ch changes) page(out map[string]any, src Source, paths []string, next string, notes []string) (any, error) {
	at := readNext{key: ch.key(src.Settings.Repo, paths), commits: ch.commits}
	if next != "" {
		n, err := parseNext(ch.op, next, at.key, len(ch.commits))
		if err != nil {
			return nil, err
		}
		if !slices.Equal(n.commits, ch.commits) {
			return nil, refuse("invalid_input", "that next is from a read of another commit; read again without next")
		}
		at = n
	}
	files, unlisted := ch.files, len(ch.files) >= ch.limit
	out["total_files"] = len(files)
	if unlisted {
		// GitHub doesn't say how many more there are.
		notes = append(notes, fmt.Sprintf("GitHub lists at most %d files here, so there may be more than these", ch.limit))
	}
	if len(paths) > 0 {
		var missing []string
		if files, missing = keepPaths(files, paths); len(missing) > 0 {
			notes = append(notes, listUnmatched(out, missing)+" match no changed file GitHub lists")
		}
		out["matched_files"] = len(files)
	}
	shown, item, line, more := diffPage(len(files), at.item, at.line, replyRoom(out, notes), func(i int) (diffFile, []string) {
		return patched(files[i], nil, ch.base, ch.head)
	})
	out["files"], out["complete"] = shown, !more && !unlisted
	if more {
		at.item, at.line = item, line
		out["next"] = at.String()
		notes = append(notes, fmt.Sprintf("not everything is shown: %d more files are left, wholly or in part; call %s again with next to read on", len(files)-item, ch.op))
	}
	if slices.ContainsFunc(shown, func(d diffFile) bool { return d.Patch != "" }) {
		out["lines"] = changesLegend
	}
	if len(ch.files) == 0 {
		notes = append(notes, "no file changed")
	}
	if len(notes) > 0 {
		out["note"] = strings.Join(notes, "; ")
	}
	return out, nil
}

type branchListInput struct {
	Repo  string `json:"repo,omitempty" doc:"the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one"`
	Match string `json:"match,omitempty" doc:"only branches whose name contains this"`
	Next  string `json:"next,omitempty" doc:"the next value of the page before, with the same match, to read on"`
}

// branchList is github.branch.list: the branches there are now, by name,
// each with the commit it is at.
func (t *Tools) branchList(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in branchListInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	src, err := t.readSource(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	found, err := src.Client.Branches(ctx, src.Settings.Repo, strings.TrimSpace(in.Match), strings.TrimSpace(in.Next))
	if err != nil {
		return nil, err
	}
	list := []map[string]any{}
	for _, x := range found.Branches {
		list = append(list, map[string]any{"name": x.Name, "commit": x.SHA, "title": commitTitle(x.Title), "at": stamp(x.At)})
	}
	out := map[string]any{"repo": src.Settings.Repo, "default_branch": found.Default, "total": found.Total, "branches": list, "complete": found.Next == ""}
	if found.Next != "" {
		out["next"] = found.Next
	}
	return out, nil
}

type fileListInput struct {
	Path      string `json:"path,omitempty" doc:"the directory to list, from the repository's root; the root if omitted"`
	Commit    string `json:"commit,omitempty" doc:"the SHA of the commit to list it at; if omitted, this Work's version of the repository, or when it has none the head of the PR it is for, else of the base branch"`
	Recursive bool   `json:"recursive,omitempty" doc:"list every file beneath the directory, not only what is directly in it"`
	Repo      string `json:"repo,omitempty" doc:"the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one"`
	Next      string `json:"next,omitempty" doc:"the next value of the page before, with the same other inputs, to read on"`
}

// fileList is github.file.list: what a directory holds at a commit, as
// paths from the repository's root.
func (t *Tools) fileList(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in fileListInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	dir := strings.Trim(strings.TrimSpace(in.Path), "/")
	if dir == "." {
		dir = ""
	}
	if dir != "" && !repositoryPath(dir) {
		return nil, refuse("invalid_input", "path must be a directory's path from the repository's root, such as src/api")
	}
	src, err := t.readSource(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	repo := src.Settings.Repo
	next := readNext{key: readKey(OpFileList, repo, dir, strings.ToLower(strings.TrimSpace(in.Commit)), strconv.FormatBool(in.Recursive))}
	var at version
	if in.Next != "" {
		if next, err = parseNext(OpFileList, in.Next, next.key, 1); err != nil {
			return nil, err
		}
		at.sha = next.commits[0]
	} else if at, err = t.versionOf(ctx, b, src, in.Commit); err != nil {
		return nil, err
	}
	next.commits = []string{at.sha}
	entries, whole, err := t.listing(ctx, src, at, dir, in.Recursive)
	if err != nil {
		return nil, err
	}
	out := at.in(map[string]any{"repo": repo, "path": dir, "total": len(entries)})
	names, room := []string{}, replyRoom(out, nil)
	var links, modules []string
	i := next.item
	for ; i < len(entries); i++ {
		e := entries[i]
		name := e.path
		if e.kind == kindDir {
			name += "/"
		}
		cost := jsonSize(name, 3)
		if e.kind == kindLink || e.kind == kindModule {
			// It is listed as one too.
			cost *= 2
		}
		if room -= cost; room < 0 && len(names) > 0 {
			break
		}
		names = append(names, name)
		switch e.kind {
		case kindLink:
			links = append(links, name)
		case kindModule:
			modules = append(modules, name)
		}
	}
	out["entries"] = names
	if len(links) > 0 {
		out["symlinks"] = links
	}
	if len(modules) > 0 {
		out["submodules"] = modules
	}
	var notes []string
	if !whole {
		notes = append(notes, "GitHub cut this listing short, as it is too large, so there are more files than these; list a directory further down")
	}
	if i < len(entries) {
		next.item = i
		out["next"] = next.String()
		notes = append(notes, fmt.Sprintf("%d more are left; call %s again with next to read on", len(entries)-i, OpFileList))
	}
	out["complete"] = whole && i == len(entries)
	if len(notes) > 0 {
		out["note"] = strings.Join(notes, "; ")
	}
	return out, nil
}

// The kinds of thing a tree holds.
const (
	kindFile   = 'f'
	kindDir    = 'd'
	kindLink   = 'l'
	kindModule = 'm'
)

// tree is everything a commit holds, by path from the repository's root.
// It isn't whole when GitHub cut the listing short.
type tree struct {
	entries []treeEntry
	whole   bool
}

type treeEntry struct {
	path string
	kind byte
}

func (t tree) size() int {
	n := 0
	for _, e := range t.entries {
		n += len(e.path) + 24
	}
	return n
}

func entriesOf(raw rawTree, under string) []treeEntry {
	out := make([]treeEntry, 0, len(raw.Tree))
	for _, e := range raw.Tree {
		kind := byte(kindFile)
		switch {
		case e.Type == "tree":
			kind = kindDir
		case e.Type == "commit":
			kind = kindModule
		case e.Mode == "120000":
			kind = kindLink
		}
		out = append(out, treeEntry{under + e.Path, kind})
	}
	return out
}

// tree is what the commit sha holds, kept so that its later pages and other
// directories don't ask for it again.
func (t *Tools) tree(ctx context.Context, src Source, sha string) (tree, error) {
	key := commitKey{src.Client, src.Settings.Repo, sha}
	if kept, ok := t.reads.trees.get(key); ok {
		return kept, src.stillHas(ctx, sha)
	}
	raw, err := src.Client.Tree(ctx, src.Settings.Repo, sha, true)
	if unknownCommit(err) {
		return tree{}, noSuchCommit(src, sha)
	}
	if err != nil {
		return tree{}, err
	}
	out := tree{entriesOf(raw, ""), !raw.Truncated}
	t.reads.trees.put(key, out)
	return out, nil
}

// stillHas asks GitHub for a commit before what was kept of it is used, so
// a connection that has lost its access reads nothing more.
func (src Source) stillHas(ctx context.Context, sha string) error {
	err := src.Client.HasCommit(ctx, src.Settings.Repo, sha)
	if unknownCommit(err) {
		return noSuchCommit(src, sha)
	}
	return err
}

// listing is what the directory dir ("" is the root) holds at a commit:
// what is directly in it, or every file beneath it. whole is false when
// GitHub didn't list everything.
func (t *Tools) listing(ctx context.Context, src Source, at version, dir string, recursive bool) (entries []treeEntry, whole bool, err error) {
	all, err := t.tree(ctx, src, at.sha)
	if err != nil {
		return nil, false, err
	}
	if !all.whole {
		// Too large to list at once: go down to the directory.
		if all, err = subtree(ctx, src, at, dir, recursive); err != nil {
			return nil, false, err
		}
	}
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	for _, e := range all.entries {
		rest, in := strings.CutPrefix(e.path, prefix)
		switch {
		case e.path == dir && e.kind != kindDir:
			return nil, false, notDirectory(dir, at)
		case !in, recursive && e.kind == kindDir, !recursive && strings.Contains(rest, "/"):
		default:
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 && dir != "" {
		return nil, false, noDirectory(src, dir, at)
	}
	return entries, all.whole, nil
}

func notDirectory(dir string, at version) error {
	return refuse("not_a_directory", "%s isn't a directory at %s; %s reads a file", dir, at, OpFileView)
}

func noDirectory(src Source, dir string, at version) error {
	return refuse("not_found", "%s has no directory %s at %s", src.Settings.Repo, dir, at)
}

// subtree lists dir alone, reaching it a directory at a time from the root.
func subtree(ctx context.Context, src Source, at version, dir string, recursive bool) (tree, error) {
	repo, sha, prefix := src.Settings.Repo, at.sha, ""
	if dir != "" {
		for _, name := range strings.Split(dir, "/") {
			raw, err := src.Client.Tree(ctx, repo, sha, false)
			if err != nil {
				return tree{}, err
			}
			i := slices.IndexFunc(raw.Tree, func(e rawTreeEntry) bool { return e.Path == name })
			switch {
			case i < 0:
				return tree{}, noDirectory(src, dir, at)
			case raw.Tree[i].Type != "tree":
				return tree{}, notDirectory(prefix+name, at)
			}
			sha, prefix = raw.Tree[i].SHA, prefix+name+"/"
		}
	}
	raw, err := src.Client.Tree(ctx, repo, sha, recursive)
	return tree{entriesOf(raw, prefix), !raw.Truncated}, err
}
