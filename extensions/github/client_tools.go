package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Client calls used by the agent-facing engineering tools (03-04). Writes
// that are not naturally idempotent are made idempotent by their callers:
// comments through Projector intents and markers, attachments through a
// deterministic path, PRs through GitHub's one-open-PR-per-head rule.

// AttachBranch holds files agents attach to comments: an orphan branch, so
// it shares no history with the base branch and runs none of its workflows.
const AttachBranch = "open-conduit-attachments"

// MaxAttachment bounds an upload: the most GitHub's contents API takes in
// one file. The file reaches the extension by reference
// (extension.ToolbeltFiles), so the protocol doesn't bound it.
const MaxAttachment = 100 << 20

// MaxFetch bounds an authenticated attachment download, which goes back to
// the caller by reference: what the extension holds in memory at once.
const MaxFetch = 100 << 20

// MaxJobLog bounds the tail of a job's log a call reads, excerpts or saves.
const MaxJobLog = 10 << 20

// DefaultBranch is the repository's default branch.
func (c *Client) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var out struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := c.call(ctx, false, repo, http.MethodGet, "/repos/"+repo, nil, &out); err != nil {
		return "", err
	}
	return out.DefaultBranch, nil
}

// Languages is how many bytes of each language GitHub counts in the
// repository, none for an empty one.
func (c *Client) Languages(ctx context.Context, repo string) (map[string]int64, error) {
	var out map[string]int64
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/languages"), nil, &out)
	return out, err
}

// OpenIssues lists a repository's open issues (not PRs), oldest first.
func (c *Client) OpenIssues(ctx context.Context, repo string) ([]rawIssue, error) {
	items, err := all[rawIssue](ctx, c, repo, repoPath(repo, "/issues?state=open&sort=created&direction=asc"))
	if err != nil {
		return nil, err
	}
	var out []rawIssue
	for _, i := range items {
		if i.PullRequest == nil {
			out = append(out, i)
		}
	}
	return out, nil
}

// RecentIssues lists issues created since a time (for marker recovery).
func (c *Client) RecentIssues(ctx context.Context, repo string, since time.Time) ([]rawIssue, error) {
	return all[rawIssue](ctx, c, repo, repoPath(repo, "/issues?state=all&sort=created&direction=desc&since=%s", url.QueryEscape(since.UTC().Format(time.RFC3339))))
}

// CreateIssue opens an issue as the writer. Callers include a marker: a lost
// response cannot be retried blindly.
func (c *Client) CreateIssue(ctx context.Context, repo, title, body string, labels []string) (rawIssue, error) {
	req := map[string]any{"title": title, "body": body}
	if len(labels) > 0 {
		req["labels"] = labels
	}
	var out rawIssue
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/issues"), req, &out)
	return out, err
}

// CloseIssue closes an issue as the writer, for one of closeReasons. Closing
// a closed issue changes nothing, so it is safe to repeat.
func (c *Client) CloseIssue(ctx context.Context, repo string, n int, reason string) error {
	_, err := c.call(ctx, true, repo, http.MethodPatch, repoPath(repo, "/issues/%d", n), map[string]string{"state": "closed", "state_reason": reason}, nil)
	return err
}

// PullsForHead lists every PR (open or not) from owner:branch.
func (c *Client) PullsForHead(ctx context.Context, repo, branch string) ([]rawPull, error) {
	owner, _, _ := strings.Cut(repo, "/")
	return all[rawPull](ctx, c, repo, repoPath(repo, "/pulls?state=all&head=%s", url.QueryEscape(owner+":"+branch)))
}

// CreatePull opens a PR as the writer.
func (c *Client) CreatePull(ctx context.Context, repo, title, body, head, base string, draft bool) (rawPull, error) {
	var out rawPull
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/pulls"), map[string]any{"title": title, "body": body, "head": head, "base": base, "draft": draft}, &out)
	return out, err
}

// EditPull changes a PR's title or body as the writer: fields holds only
// what changes ("title", "body").
func (c *Client) EditPull(ctx context.Context, repo string, n int, fields map[string]string) (rawPull, error) {
	var out rawPull
	_, err := c.call(ctx, true, repo, http.MethodPatch, repoPath(repo, "/pulls/%d", n), fields, &out)
	return out, err
}

// SetPullDraft marks a PR ready for review (draft false) or converts it to
// a draft (draft true) as the writer. REST can't change a PR's draft state,
// so this goes through GraphQL with the PR's node ID.
func (c *Client) SetPullDraft(ctx context.Context, repo, nodeID string, draft bool) error {
	mutation := `mutation($pr: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $pr}) { pullRequest { id isDraft } } }`
	if draft {
		mutation = `mutation($pr: ID!) { convertPullRequestToDraft(input: {pullRequestId: $pr}) { pullRequest { id isDraft } } }`
	}
	return c.graphql(ctx, true, repo, mutation, map[string]any{"pr": nodeID}, nil)
}

// PullComments lists a PR's inline review comments.
func (c *Client) PullComments(ctx context.Context, repo string, n int) ([]rawComment, error) {
	return all[rawComment](ctx, c, repo, repoPath(repo, "/pulls/%d/comments", n))
}

// ReplyReview replies in an inline review thread as the writer.
func (c *Client) ReplyReview(ctx context.Context, repo string, n int, commentID int64, body string) (PostedComment, error) {
	var out PostedComment
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/pulls/%d/comments/%d/replies", n, commentID), map[string]string{"body": body}, &out)
	return out, err
}

// graphqlURL is the GraphQL endpoint of the client's GitHub:
// api.github.com/graphql, or <host>/api/graphql on Enterprise, whose REST
// API is <host>/api/v3.
func (c *Client) graphqlURL() string {
	api := strings.TrimRight(c.api, "/")
	if base, ok := strings.CutSuffix(api, "/api/v3"); ok {
		return base + "/api/graphql"
	}
	return api + "/graphql"
}

// graphql runs one GraphQL query or mutation as the reader (or writer) of
// repo and decodes its data into out. GitHub answers GraphQL errors with a
// 200; the first is returned as a StatusError (FORBIDDEN as 403, NOT_FOUND
// as 404, anything else as 422) so callers map it like a REST refusal,
// with the error's type and any X-Accepted-GitHub-Permissions header.
func (c *Client) graphql(ctx context.Context, write bool, repo, query string, vars map[string]any, out any) error {
	var res struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	resp, err := c.call(ctx, write, repo, http.MethodPost, c.graphqlURL(), map[string]any{"query": query, "variables": vars}, &res)
	if err != nil {
		return err
	}
	if len(res.Errors) > 0 {
		e := res.Errors[0]
		status := http.StatusUnprocessableEntity
		switch e.Type {
		case "FORBIDDEN":
			status = http.StatusForbidden
		case "NOT_FOUND":
			status = http.StatusNotFound
		}
		msg := strings.Join(strings.Fields(e.Message), " ")
		if len(msg) > 200 {
			msg = msg[:200]
		}
		se := &StatusError{Status: status, Message: msg, Type: e.Type}
		if resp != nil {
			se.Accepted = resp.Header.Get(acceptedHeader)
		}
		return se
	}
	if out != nil && len(res.Data) > 0 {
		if err := json.Unmarshal(res.Data, out); err != nil {
			return fmt.Errorf("github: decoding GraphQL data: %w", err)
		}
	}
	return nil
}

// ReviewThread is the review thread an inline comment opened or replied in.
type ReviewThread struct {
	// ID is the thread's GraphQL node ID, which only resolving needs.
	ID       string
	Resolved bool
}

const reviewThreadsQuery = `query($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $after) {
        nodes { id isResolved comments(first: 100) { nodes { databaseId } } }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}`

// FindReviewThread finds the review thread on PR n that holds the inline
// comment commentID (the one that opened it or any reply). ok is false when
// no thread holds it: the ID is not an inline comment on that PR, or sits
// past a thread's first hundred comments.
func (c *Client) FindReviewThread(ctx context.Context, repo string, n int, commentID int64) (thread ReviewThread, ok bool, err error) {
	err = c.reviewThreads(ctx, repo, n, func(t ReviewThread, comments []int64) bool {
		if ok = slices.Contains(comments, commentID); ok {
			thread = t
		}
		return !ok
	})
	return thread, ok, err
}

// reviewThreads reads PR n's review threads a page at a time and gives each
// to visit with the IDs of its first hundred comments, until visit returns
// false.
func (c *Client) reviewThreads(ctx context.Context, repo string, n int, visit func(t ReviewThread, comments []int64) bool) error {
	owner, name, _ := strings.Cut(repo, "/")
	vars := map[string]any{"owner": owner, "name": name, "number": n}
	for {
		var out struct {
			Repository *struct {
				PullRequest *struct {
					ReviewThreads struct {
						Nodes []struct {
							ID         string `json:"id"`
							IsResolved bool   `json:"isResolved"`
							Comments   struct {
								Nodes []struct {
									DatabaseID int64 `json:"databaseId"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := c.graphql(ctx, false, repo, reviewThreadsQuery, vars, &out); err != nil {
			return err
		}
		if out.Repository == nil || out.Repository.PullRequest == nil {
			return &StatusError{Status: http.StatusNotFound}
		}
		threads := out.Repository.PullRequest.ReviewThreads
		for _, t := range threads.Nodes {
			var comments []int64
			for _, x := range t.Comments.Nodes {
				comments = append(comments, x.DatabaseID)
			}
			if !visit(ReviewThread{ID: t.ID, Resolved: t.IsResolved}, comments) {
				return nil
			}
		}
		if !threads.PageInfo.HasNextPage || threads.PageInfo.EndCursor == "" {
			return nil
		}
		vars["after"] = threads.PageInfo.EndCursor
	}
}

// ResolveReviewThread resolves a review thread as the writer. Resolving a
// resolved thread changes nothing, so a retry is safe.
func (c *Client) ResolveReviewThread(ctx context.Context, repo, threadID string) error {
	return c.graphql(ctx, true, repo, `mutation($thread: ID!) { resolveReviewThread(input: {threadId: $thread}) { thread { id isResolved } } }`,
		map[string]any{"thread": threadID}, nil)
}

// ReviewRequest is a pull request review to submit.
type ReviewRequest struct {
	Event    string         `json:"event"`
	Body     string         `json:"body"`
	Comments []ReviewInline `json:"comments,omitempty"`
}

// CreateReview submits a review, with its inline comments, as the writer.
// Callers must mark the body: a lost response cannot be retried blindly.
func (c *Client) CreateReview(ctx context.Context, repo string, n int, r ReviewRequest) (PostedComment, error) {
	var out PostedComment
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/pulls/%d/reviews", n), r, &out)
	return out, err
}

// CheckState reads the newest run of each check on a commit (or, when check
// runs are refused, of each Actions workflow) and its statuses; from is RunsFromCheckRuns,
// RunsFromWorkflows or RunsUnreadable (neither kind of run could be read).
func (c *Client) CheckState(ctx context.Context, repo, sha string) ([]rawCheckRun, []rawStatus, string, error) {
	return c.checkState(ctx, repo, sha, nil)
}

// CommitTime is a commit's committer date.
func (c *Client) CommitTime(ctx context.Context, repo, sha string) (time.Time, error) {
	var out struct {
		Commit struct {
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/commits/%s", url.PathEscape(sha)), nil, &out)
	return out.Commit.Committer.Date.UTC(), err
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// SafeName is an uploaded file's name with anything unsafe replaced.
func SafeName(name string) string {
	name = strings.Trim(unsafeName.ReplaceAllString(path.Base(name), "-"), "-")
	if name == "" || name == "." {
		return "file"
	}
	return name
}

// Attach commits data to the attachments branch at file (a path the caller
// makes deterministic for the request) and links to it. A ?raw=true link on
// the web host serves the file itself, so an image shows inline even in a
// private repository. A repeated upload to the same path keeps the first.
func (c *Client) Attach(ctx context.Context, repo, file, message string, data []byte) (string, error) {
	if len(data) > MaxAttachment {
		return "", fmt.Errorf("github: attachment exceeds %d MiB", MaxAttachment>>20)
	}
	err := c.attach(ctx, true, repo, file, message, data)
	if c.hasBot() && (IsStatus(err, http.StatusForbidden) || IsStatus(err, http.StatusNotFound)) {
		err = c.attach(ctx, false, repo, file, message, data)
	}
	if err != nil {
		return "", err
	}
	segs := strings.Split(file, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return fmt.Sprintf("%s/%s/blob/%s/%s?raw=true", c.web, repo, AttachBranch, strings.Join(segs, "/")), nil
}

func (c *Client) attach(ctx context.Context, write bool, repo, file, message string, data []byte) error {
	if err := c.ensureAttachBranch(ctx, write, repo); err != nil {
		return err
	}
	req := map[string]string{"message": message, "content": base64.StdEncoding.EncodeToString(data), "branch": AttachBranch}
	segs := strings.Split(file, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	_, err := c.call(ctx, write, repo, http.MethodPut, repoPath(repo, "/contents/%s", strings.Join(segs, "/")), req, nil)
	if IsStatus(err, http.StatusUnprocessableEntity) {
		return nil // the path exists: an earlier attempt of this request uploaded it
	}
	return err
}

// ensureAttachBranch creates the attachments branch the first time: a
// commit with a README and no parents.
func (c *Client) ensureAttachBranch(ctx context.Context, write bool, repo string) error {
	_, err := c.call(ctx, write, repo, http.MethodGet, repoPath(repo, "/branches/%s", AttachBranch), nil, nil)
	if !IsStatus(err, http.StatusNotFound) {
		return err
	}
	readme := "Files Open Conduit's agents attached to issue and PR comments, one folder per issue. Nothing here is built or merged.\n"
	var tree, commit struct {
		SHA string `json:"sha"`
	}
	if _, err := c.call(ctx, write, repo, http.MethodPost, repoPath(repo, "/git/trees"), map[string]any{
		"tree": []map[string]string{{"path": "README.md", "mode": "100644", "type": "blob", "content": readme}},
	}, &tree); err != nil {
		return err
	}
	if _, err := c.call(ctx, write, repo, http.MethodPost, repoPath(repo, "/git/commits"), map[string]any{
		"message": "Start the attachments branch", "tree": tree.SHA, "parents": []string{},
	}, &commit); err != nil {
		return err
	}
	_, err = c.call(ctx, write, repo, http.MethodPost, repoPath(repo, "/git/refs"), map[string]string{"ref": "refs/heads/" + AttachBranch, "sha": commit.SHA}, nil)
	if IsStatus(err, http.StatusUnprocessableEntity) {
		return nil // another agent made it first
	}
	return err
}

// ErrForeignLink means a link is not on this GitHub host, so the sign-in
// token must not be sent to it.
var ErrForeignLink = errors.New("github: link is not on this GitHub host")

// ErrNoRepoLink means a link is on this GitHub host but under no
// repository (an organisation's settings, a user's profile, an API call
// outside /repos/), so no repository's grant covers it.
var ErrNoRepoLink = errors.New("github: link is under no repository")

// ErrPlainLink means a link Fetch would get is http, and the connection's
// api_url is https.
var ErrPlainLink = errors.New("github: link is not https")

// plain reports whether the connection reaches its GitHub over http.
func (c *Client) plain() bool { return strings.HasPrefix(strings.ToLower(c.api), "http://") }

// FetchLink is a link Fetch may get: the URL it requests, the repository
// the link is under ("" for a user attachment, which belongs to whatever
// issue or PR it was posted on) and whether it is sent signed in.
type FetchLink struct {
	URL    *url.URL
	Repo   string
	Signed bool
}

// unsignedHosts serve links that carry their own signature or none at
// all: images posted in comments (user-images, and private-user-images
// with its jwt parameter) and camo, GitHub's proxy for images hosted
// elsewhere. They are fetched without the sign-in token.
var unsignedHosts = map[string]bool{
	"user-images.githubusercontent.com":         true,
	"private-user-images.githubusercontent.com": true,
	"camo.githubusercontent.com":                true,
}

// ParseFetchLink reads a link a comment holds into what Fetch gets and
// which repository it is under:
//
//   - <web>/user-attachments/… is a user attachment, signed in;
//   - <web>/<owner>/<repo>/… and raw.githubusercontent.com/<owner>/<repo>/…
//     are under <owner>/<repo>, signed in (a github.com blob or raw page is
//     fetched from raw.githubusercontent.com);
//   - <api>/repos/<owner>/<repo>/… is under <owner>/<repo>, signed in;
//   - user-images, private-user-images and camo on githubusercontent.com
//     are fetched without the token.
//
// Any other host is ErrForeignLink; anything else on this host is
// ErrNoRepoLink. A link is https, so that neither the token nor the file goes
// in the clear, unless the connection's own api_url is http: any other is
// ErrPlainLink.
func (c *Client) ParseFetchLink(link string) (FetchLink, error) {
	l, err := c.parseFetchLink(link)
	if err == nil && !c.plain() && !strings.HasPrefix(strings.ToLower(link), "https://") {
		return FetchLink{}, ErrPlainLink
	}
	return l, err
}

func (c *Client) parseFetchLink(link string) (FetchLink, error) {
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return FetchLink{}, ErrForeignLink
	}
	// The path is checked as the server will read it: a dot segment or an
	// encoded slash could resolve to a repository other than the one named.
	esc := strings.ToLower(u.EscapedPath())
	if strings.Contains(esc, "%2f") || strings.Contains(esc, "%5c") || strings.Contains(u.Path, "\\") {
		return FetchLink{}, ErrNoRepoLink
	}
	var parts []string
	for _, s := range strings.Split(u.Path, "/") {
		switch s {
		case "":
		case ".", "..":
			return FetchLink{}, ErrNoRepoLink
		default:
			parts = append(parts, s)
		}
	}
	host := strings.ToLower(u.Host)
	repoOf := func(parts []string) (string, bool) {
		if len(parts) < 2 {
			return "", false
		}
		return parts[0] + "/" + parts[1], true
	}
	api, _ := url.Parse(c.api)
	if api != nil && host == strings.ToLower(api.Host) {
		prefix := strings.Split(strings.Trim(api.Path, "/"), "/")
		if prefix[0] == "" {
			prefix = nil
		}
		if len(parts) > len(prefix) && slices.Equal(parts[:len(prefix)], prefix) && parts[len(prefix)] == "repos" {
			if repo, ok := repoOf(parts[len(prefix)+1:]); ok {
				return FetchLink{URL: u, Repo: repo, Signed: true}, nil
			}
			return FetchLink{}, ErrNoRepoLink
		}
		if host != strings.ToLower(c.host) {
			return FetchLink{}, ErrNoRepoLink
		}
	}
	switch {
	case host == strings.ToLower(c.host):
		if len(parts) > 0 && parts[0] == "user-attachments" {
			return FetchLink{URL: u, Signed: true}, nil
		}
		repo, ok := repoOf(parts)
		if !ok || len(parts) < 3 {
			return FetchLink{}, ErrNoRepoLink
		}
		// github.com/<owner>/<repo>/blob/<ref>/<path> is a page; raw.githubusercontent.com serves the file.
		if c.host == "github.com" && len(parts) >= 4 && (parts[2] == "blob" || parts[2] == "raw") {
			u = &url.URL{Scheme: "https", Host: "raw.githubusercontent.com", Path: "/" + repo + "/" + strings.Join(parts[3:], "/")}
		}
		return FetchLink{URL: u, Repo: repo, Signed: true}, nil
	case c.host == "github.com" && host == "raw.githubusercontent.com":
		repo, ok := repoOf(parts)
		if !ok || len(parts) < 3 {
			return FetchLink{}, ErrNoRepoLink
		}
		return FetchLink{URL: u, Repo: repo, Signed: true}, nil
	case c.host == "github.com" && unsignedHosts[host]:
		return FetchLink{URL: u}, nil
	}
	return FetchLink{}, ErrForeignLink
}

// fetchToken is the token a signed fetch is sent with, and what to call
// once the fetch is done. A sign-in App mints one read-only for just the
// repositories given (perms: readPermissions, or actionsReadPermissions for
// a job's log), revoked afterwards, so a link can
// never reach another repository the installation covers. A token
// connection has nothing to mint: its own token goes, and the repository
// check before the fetch is what bounds it.
func (c *Client) fetchToken(ctx context.Context, repos []string, perms map[string]string) (string, func(), error) {
	read := c.who.Load().read
	app, ok := read.(*appToken)
	if !ok {
		tok, err := read.token(ctx, repos[0])
		return tok, func() {}, err
	}
	tok, _, err := app.scopedTo(ctx, repos, perms)
	if err != nil {
		return "", nil, err
	}
	return tok, func() {
		// A token left unrevoked expires within the hour on its own.
		_ = c.RevokeToken(context.WithoutCancel(ctx), tok)
	}, nil
}

// Fetch downloads a file a comment links to (an attachment, an image, a
// file in a repository) parsed by ParseFetchLink. A signed link is sent
// signed in for repos (one owner's), which the caller has checked the Work
// may read: the link's own repository, or for a user attachment the
// repositories of the issue or PR it was posted on. Redirects are followed
// without the Authorization header once they leave the host (the signed
// storage link an attachment ends at).
func (c *Client) Fetch(ctx context.Context, repos []string, link FetchLink) ([]byte, string, error) {
	res, done, err := c.openFetch(ctx, repos, link, readPermissions)
	if err != nil {
		return nil, "", err
	}
	defer done()
	data, err := io.ReadAll(io.LimitReader(res.Body, MaxFetch+1))
	if err != nil {
		return nil, "", errors.New("github: fetch: reading the body failed")
	}
	if len(data) > MaxFetch {
		return nil, "", fmt.Errorf("github: the file is over the %d MiB a download takes", MaxFetch>>20)
	}
	return data, res.Header.Get("Content-Type"), nil
}

// openFetch starts a fetch, signed in with perms when the link is signed.
// The caller reads the response and calls done, which closes it and revokes
// the token.
func (c *Client) openFetch(ctx context.Context, repos []string, link FetchLink, perms map[string]string) (*http.Response, func(), error) {
	if link.URL == nil || len(repos) == 0 {
		return nil, nil, ErrForeignLink
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL.String(), nil)
	if err != nil {
		return nil, nil, ErrForeignLink
	}
	revoke := func() {}
	if link.Signed {
		tok, done, err := c.fetchToken(ctx, repos, perms)
		if err != nil {
			return nil, nil, err
		}
		revoke = done
		// A fetch skips the transport (its redirects leave GitHub), so an
		// API link checks the budget it would spend here.
		if link.URL.Host == c.tr.apiHost {
			if limit := c.tr.budgets.limited(c.tr.budgets.of(tokenDigest(tok)), endpoint(link.URL), c.now()); limit != nil {
				revoke()
				return nil, nil, limit
			}
		}
		req.Header.Set("Authorization", "token "+tok)
	}
	req.Header.Set("User-Agent", "open-conduit")
	client := &http.Client{Transport: fetching{c.tr}, Timeout: 2 * time.Minute, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("github: fetch: too many redirects")
		}
		if next.URL.Scheme != "https" && !c.plain() {
			return ErrPlainLink
		}
		// The sign-in token goes only to the host it was given for: never to
		// the signed storage link (or any other host:port) a redirect names.
		if next.URL.Host != via[0].URL.Host {
			next.Header.Del("Authorization")
		}
		return nil
	}}
	res, err := client.Do(req)
	if err != nil {
		revoke()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if errors.Is(err, ErrPlainLink) {
			return nil, nil, ErrPlainLink
		}
		return nil, nil, errors.New("github: fetch: transport failure")
	}
	if res.StatusCode >= 300 {
		res.Body.Close()
		revoke()
		return nil, nil, &StatusError{Status: res.StatusCode, Message: "fetch refused"}
	}
	return res, func() { res.Body.Close(); revoke() }, nil
}

// ActionsJob is one GitHub Actions job of a workflow run. Its name is the
// check's name.
type ActionsJob struct {
	ID         int64         `json:"id"`
	RunID      int64         `json:"run_id"`
	RunAttempt int           `json:"run_attempt"`
	HeadSHA    string        `json:"head_sha"`
	Name       string        `json:"name"`
	Status     string        `json:"status"`
	Conclusion string        `json:"conclusion"`
	HTMLURL    string        `json:"html_url"`
	StartedAt  *time.Time    `json:"started_at"`
	Steps      []ActionsStep `json:"steps"`
}

// ActionsStep is one step of a job, in the order they ran. Its times are in
// whole seconds.
type ActionsStep struct {
	Name        string     `json:"name"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// HeadJobs are the jobs of a commit's workflow runs, the newest run of each as
// github.checks counts them (newestCheckRuns).
func (c *Client) HeadJobs(ctx context.Context, repo, sha string) ([]ActionsJob, error) {
	runs, err := c.workflowRuns(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	type runJob struct {
		ActionsJob
		run workflowRun
	}
	var all []runJob
	for _, r := range runs {
		of, err := c.RunJobs(ctx, repo, r.ID, 0)
		if err != nil {
			return nil, err
		}
		for _, j := range of {
			all = append(all, runJob{j, r})
		}
	}
	var jobs []ActionsJob
	for _, j := range newestRuns(all, func(j runJob) ranRun { return j.run.job(j.Name, j.StartedAt) }) {
		jobs = append(jobs, j.ActionsJob)
	}
	return jobs, nil
}

// RunJobs are the jobs of one attempt of a workflow run, the latest when
// attempt is 0.
func (c *Client) RunJobs(ctx context.Context, repo string, run, attempt int64) ([]ActionsJob, error) {
	path := fmt.Sprintf("/actions/runs/%d/jobs?filter=latest&", run)
	if attempt > 0 {
		path = fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs?", run, attempt)
	}
	var jobs []ActionsJob
	for n := 1; ; n++ {
		var page struct {
			TotalCount int          `json:"total_count"`
			Jobs       []ActionsJob `json:"jobs"`
		}
		if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "%sper_page=100&page=%d", path, n), nil, &page); err != nil {
			return nil, err
		}
		jobs = append(jobs, page.Jobs...)
		if len(page.Jobs) < 100 || n*100 >= page.TotalCount {
			return jobs, nil
		}
		if n == 20 {
			return nil, errors.New("github: workflow jobs exceed the page bound")
		}
	}
}

// Job is one Actions job by its ID, whichever attempt of its run it is from.
func (c *Client) Job(ctx context.Context, repo string, id int64) (ActionsJob, error) {
	var job ActionsJob
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/actions/jobs/%d", id), nil, &job)
	return job, err
}

// actionsReadPermissions is what a job log's token is minted with.
var actionsReadPermissions = map[string]string{"actions": "read"}

// JobLog reads a job's log, its last MaxJobLog bytes, and its whole size. An
// App's token is minted for this repository with Actions read alone and
// revoked afterwards; GitHub redirects to a signed storage link, which the
// token is not sent to.
func (c *Client) JobLog(ctx context.Context, repo string, job int64) ([]byte, int64, error) {
	u, err := url.Parse(c.api + repoPath(repo, "/actions/jobs/%d/logs", job))
	if err != nil {
		return nil, 0, err
	}
	res, done, err := c.openFetch(ctx, []string{repo}, FetchLink{URL: u, Repo: repo, Signed: true}, actionsReadPermissions)
	if err != nil {
		return nil, 0, err
	}
	defer done()
	log, size, err := readTail(res.Body, MaxJobLog)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, errors.New("github: job log: reading the body failed")
	}
	return log, size, nil
}

// BehindBase is how many of base's commits head lacks (GET compare
// base...head's behind_by): 0 when head holds every commit of base.
func (c *Client) BehindBase(ctx context.Context, repo, base, head string) (int, error) {
	var out struct {
		Status   string `json:"status"`
		BehindBy int    `json:"behind_by"`
	}
	if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/compare/%s...%s", url.PathEscape(base), url.PathEscape(head)), nil, &out); err != nil {
		return 0, err
	}
	return out.BehindBy, nil
}

// PullFiles lists the files a PR changes, against its merge base. GitHub
// lists at most 3,000 of them; the PR's ChangedFiles counts them all.
func (c *Client) PullFiles(ctx context.Context, repo string, n int) ([]rawFile, error) {
	return all[rawFile](ctx, c, repo, repoPath(repo, "/pulls/%d/files", n))
}

// maxCompareFiles is how many files GitHub lists for a comparison, however
// many changed. It lists them on the first page only.
const maxCompareFiles = 300

// Comparison is what changed from the last commit two commits share, the
// merge base, to the second of them.
type Comparison struct {
	MergeBase struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	// AheadBy is how many commits the second has that the first doesn't,
	// and BehindBy the reverse.
	AheadBy  int       `json:"ahead_by"`
	BehindBy int       `json:"behind_by"`
	Files    []rawFile `json:"files"`
}

// Compare compares two commits by SHA.
func (c *Client) Compare(ctx context.Context, repo, base, head string) (Comparison, error) {
	var out Comparison
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/compare/%s...%s?per_page=1", url.PathEscape(base), url.PathEscape(head)), nil, &out)
	return out, err
}

// MergeBase is the last commit base and head share: what a PR's diff is
// against. It asks for the comparison's second page, which has no files.
func (c *Client) MergeBase(ctx context.Context, repo, base, head string) (string, error) {
	var out Comparison
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/compare/%s...%s?per_page=1&page=2", url.PathEscape(base), url.PathEscape(head)), nil, &out)
	return out.MergeBase.SHA, err
}

// escapePath escapes each segment of a path or a branch's name for an API
// path.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// maxCommitFiles is how many of the files a commit changed GitHub lists.
const maxCommitFiles = 3000

// Commit reads a commit by its SHA, whole or short, with a page of the
// files it changed against its first parent.
func (c *Client) Commit(ctx context.Context, repo, sha string, n, files int) (rawCommit, error) {
	var out rawCommit
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/commits/%s?per_page=%d&page=%d", url.PathEscape(sha), files, n), nil, &out)
	return out, err
}

// HasCommit is nil when the repository has a commit, by its whole SHA, and
// a 404 when it doesn't.
func (c *Client) HasCommit(ctx context.Context, repo, sha string) error {
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/git/commits/%s", url.PathEscape(sha)), nil, nil)
	return err
}

// BranchHead is the commit a branch is at.
func (c *Client) BranchHead(ctx context.Context, repo, branch string) (string, error) {
	var out struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/git/ref/heads/%s", escapePath(branch)), nil, &out)
	return out.Object.SHA, err
}

// headAt is the head PR p of repo had at a time, by GitHub's record of the
// pushes to its branch. It is the head p has now when that can't be told: the
// connection may not read the record (a private fork's, say), or the record
// doesn't end at that head.
func (c *Client) headAt(ctx context.Context, repo string, p rawPull, at time.Time) (string, error) {
	if p.Head.Repo == nil {
		return p.Head.SHA, nil
	}
	var moves []struct {
		Before    string    `json:"before"`
		After     string    `json:"after"`
		Timestamp time.Time `json:"timestamp"`
	}
	// The newest hundred: of more pushes than that, the head before the oldest
	// of them is as good, since all that matters is that it isn't p's now.
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(p.Head.Repo.FullName, "/activity?direction=desc&per_page=100&ref=%s", url.QueryEscape("refs/heads/"+p.Head.Ref)), nil, &moves)
	if err != nil && !refused(err) {
		return "", err
	}
	// A branch has no commit (all zeros) before it is made and once it is
	// deleted, as a merged PR's often is.
	none := func(sha string) bool { return strings.Trim(sha, "0") == "" }
	head, newest := p.Head.SHA, true
	for _, m := range moves {
		if none(m.After) {
			continue
		}
		if newest && m.After != p.Head.SHA {
			break
		}
		if newest = false; !m.Timestamp.After(at) {
			return m.After, nil
		}
		if head = m.After; !none(m.Before) {
			head = m.Before
		}
	}
	return head, nil
}

// Tree reads a directory by its tree's SHA, or a commit's root by the
// commit's: what is in it, or with recursive everything beneath it.
func (c *Client) Tree(ctx context.Context, repo, sha string, recursive bool) (rawTree, error) {
	path := repoPath(repo, "/git/trees/%s", url.PathEscape(sha))
	if recursive {
		path += "?recursive=1"
	}
	var out rawTree
	_, err := c.call(ctx, false, repo, http.MethodGet, path, nil, &out)
	return out, err
}

// Archive reads the repository's files at a commit, as a gzipped tar
// without its history. The caller calls done. An App's token is minted for
// this repository alone, read-only, and revoked afterwards; GitHub redirects
// to a link of its own, which the token is not sent to.
func (c *Client) Archive(ctx context.Context, repo, sha string) (body io.Reader, done func(), err error) {
	u, err := url.Parse(c.api + repoPath(repo, "/tarball/%s", url.PathEscape(sha)))
	if err != nil {
		return nil, nil, err
	}
	res, done, err := c.openFetch(ctx, []string{repo}, FetchLink{URL: u, Repo: repo, Signed: true}, readPermissions)
	if err != nil {
		return nil, nil, err
	}
	return res.Body, done, nil
}

// Branches is a page of a repository's branches, by name.
type Branches struct {
	Default  string
	Total    int
	Branches []Branch
	// Next is where the next page starts, empty on the last.
	Next string
}

// Branch is a branch and the commit it is at.
type Branch struct {
	Name, SHA, Title string
	At               time.Time
}

const branchesQuery = `query($owner: String!, $name: String!, $match: String, $after: String) {
  repository(owner: $owner, name: $name) {
    defaultBranchRef { name }
    refs(refPrefix: "refs/heads/", first: 100, query: $match, after: $after) {
      totalCount
      nodes { name target { oid ... on Commit { messageHeadline committedDate } } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`

// Branches lists the branches whose name contains match, a hundred from
// after. It goes through GraphQL because REST can neither filter them nor
// say when each last changed.
func (c *Client) Branches(ctx context.Context, repo, match, after string) (Branches, error) {
	owner, name, _ := strings.Cut(repo, "/")
	vars := map[string]any{"owner": owner, "name": name}
	if match != "" {
		vars["match"] = match
	}
	if after != "" {
		vars["after"] = after
	}
	var out struct {
		Repository *struct {
			DefaultBranchRef *struct {
				Name string `json:"name"`
			} `json:"defaultBranchRef"`
			Refs struct {
				TotalCount int `json:"totalCount"`
				Nodes      []struct {
					Name   string `json:"name"`
					Target struct {
						OID   string    `json:"oid"`
						Title string    `json:"messageHeadline"`
						At    time.Time `json:"committedDate"`
					} `json:"target"`
				} `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"refs"`
		} `json:"repository"`
	}
	if err := c.graphql(ctx, false, repo, branchesQuery, vars, &out); err != nil {
		return Branches{}, err
	}
	if out.Repository == nil {
		return Branches{}, &StatusError{Status: http.StatusNotFound}
	}
	refs := out.Repository.Refs
	found := Branches{Total: refs.TotalCount}
	if d := out.Repository.DefaultBranchRef; d != nil {
		found.Default = d.Name
	}
	for _, n := range refs.Nodes {
		found.Branches = append(found.Branches, Branch{Name: n.Name, SHA: n.Target.OID, Title: n.Target.Title, At: n.Target.At})
	}
	if refs.PageInfo.HasNextPage {
		found.Next = refs.PageInfo.EndCursor
	}
	return found, nil
}

// maxFileView bounds a file FileAt reads.
const maxFileView = 10 << 20

// FileAt reads a file at a commit. The contents API leaves out the content
// of one over 1 MB, which is then read as a blob.
func (c *Client) FileAt(ctx context.Context, repo, file, commit string) ([]byte, error) {
	var raw json.RawMessage
	if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/contents/%s?ref=%s", escapePath(file), url.QueryEscape(commit)), nil, &raw); err != nil {
		return nil, err
	}
	if len(raw) > 0 && raw[0] == '[' {
		return nil, refuse("not_a_file", "%s is a directory", file)
	}
	var f struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		SHA      string `json:"sha"`
		Size     int    `json:"size"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%w: decoding a file: %w", errUnreadable, err)
	}
	if f.Type != "file" {
		return nil, refuse("not_a_file", "%s is a %s, not a file", file, f.Type)
	}
	if f.Size > maxFileView {
		return nil, refuse("file_too_large", "%s is %d bytes, over the %d MiB this reads", file, f.Size, maxFileView>>20)
	}
	if f.Encoding != "base64" {
		if _, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/git/blobs/%s", url.PathEscape(f.SHA)), nil, &f); err != nil {
			return nil, err
		}
	}
	if f.Encoding != "base64" {
		return nil, fmt.Errorf("%w: a file's content is encoded as %q", errUnreadable, f.Encoding)
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("%w: decoding a file: %w", errUnreadable, err)
	}
	return data, nil
}

// MergePull merges a PR at head (GitHub refuses with 409 when the head has
// moved) by method (merge, squash or rebase) as the writer, and returns the
// merge commit.
func (c *Client) MergePull(ctx context.Context, repo string, n int, head, method string) (string, error) {
	var out struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	_, err := c.call(ctx, true, repo, http.MethodPut, repoPath(repo, "/pulls/%d/merge", n), map[string]any{"sha": head, "merge_method": method}, &out)
	return out.SHA, err
}

// UpdatePullBranch merges a PR's base into its head as the writer, only
// while the head is still expected (GitHub refuses with 422 otherwise).
func (c *Client) UpdatePullBranch(ctx context.Context, repo string, n int, expected string) error {
	_, err := c.call(ctx, true, repo, http.MethodPut, repoPath(repo, "/pulls/%d/update-branch", n), map[string]any{"expected_head_sha": expected}, nil)
	return err
}

// DispatchWorkflow starts a workflow_dispatch run of a workflow file on ref
// with inputs as the writer.
func (c *Client) DispatchWorkflow(ctx context.Context, repo, workflow, ref string, inputs map[string]any) error {
	body := map[string]any{"ref": ref}
	if len(inputs) > 0 {
		body["inputs"] = inputs
	}
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/actions/workflows/%s/dispatches", url.PathEscape(workflow)), body, nil)
	return err
}

// RerunFailedJobs runs a finished workflow run's failed jobs again, and the
// jobs that need them, as the writer: a new attempt of the run at the same
// commit.
func (c *Client) RerunFailedJobs(ctx context.Context, repo string, run int64) error {
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/actions/runs/%d/rerun-failed-jobs", run), nil, nil)
	return err
}

// RerunJob is RerunFailedJobs for one job of a run.
func (c *Client) RerunJob(ctx context.Context, repo string, job int64) error {
	_, err := c.call(ctx, true, repo, http.MethodPost, repoPath(repo, "/actions/jobs/%d/rerun", job), nil, nil)
	return err
}

// WorkflowRun is one run of a workflow, as the runs listing gives it.
type WorkflowRun struct {
	ID        int64     `json:"id"`
	Event     string    `json:"event"`
	Branch    string    `json:"head_branch"`
	CreatedAt time.Time `json:"created_at"`
	HTMLURL   string    `json:"html_url"`
}

// DispatchedRuns are a workflow's workflow_dispatch runs on ref created at
// or after since, newest first (the first page, which is all a retried
// dispatch needs).
func (c *Client) DispatchedRuns(ctx context.Context, repo, workflow, ref string, since time.Time) ([]WorkflowRun, error) {
	var out struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	q := url.Values{"event": {"workflow_dispatch"}, "branch": {ref}, "created": {">=" + since.UTC().Format(time.RFC3339)}}
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/actions/workflows/%s/runs", url.PathEscape(workflow))+"?"+q.Encode(), nil, &out)
	return out.Runs, err
}
