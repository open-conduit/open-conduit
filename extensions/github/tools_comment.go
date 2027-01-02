package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// OpCommentEdit replaces the text of a comment the Work posted, on the issue
// or PR it is working.
const OpCommentEdit = "github.comment.edit"

type commentEditInput struct {
	CommentID json.RawMessage `json:"comment_id" doc:"the ID (a number, or a string of digits) of a comment or inline reply this Work posted, as the call that posted it answered or github.issue.view and github.pr.view show it"`
	Body      string          `json:"body" doc:"the whole new text, in Markdown, which replaces the old; must not be empty"`
	Repo      string          `json:"repo,omitempty" doc:"the repository (owner/name) the comment is in; defaults to this Work's own"`
}

// commentEdit replaces the text of a comment the Work posted. The mark in a
// comment says whose it is, but anyone can copy one, so the record of the post
// proves it (Projector.posted). The edit keeps the mark, so neither a scan nor
// a webhook takes the comment for someone else's. Writing the same text twice
// changes nothing, so a retry needs no record of its own.
func (t *Tools) commentEdit(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in commentEditInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(strings.Trim(string(in.CommentID), `"`), 10, 64)
	// An agent that read the comment back may hand its mark back too.
	text := unmarked(in.Body)
	if err != nil || id <= 0 || strings.TrimSpace(text) == "" {
		return nil, refuse("missing_field", "comment_id (a comment this Work posted) and body are required")
	}
	sources, err := t.commentSources(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	src, kind, c, err := findComment(ctx, sources, id)
	if err != nil {
		return nil, err
	}
	mark := lastAgent(c.Body)
	if err := t.ownComment(ctx, b, src, c, mark); err != nil {
		return nil, err
	}
	number, ok := numberFromURL(c.IssueURL)
	if kind == KindReviewComment {
		number, ok = numberFromURL(c.PullRequestURL)
	}
	if !ok {
		return nil, fmt.Errorf("%w: a comment without its issue", errUnreadable)
	}
	if works, err := t.worksOn(ctx, b, src, number); err != nil {
		return nil, err
	} else if !works {
		return nil, refuse("other_item", "comment %d is on #%d of %s, which isn't the issue or PR this Work is working, so it can't be edited from here", id, number, src.Settings.Repo)
	}
	out := map[string]any{"comment_id": id, "url": c.HTMLURL}
	if sameBody(text, unmarked(c.Body)) {
		out["state"], out["note"] = "unchanged", "the comment already reads this way; nothing was changed"
		return out, nil
	}
	if src.Settings.Projection.DryRun {
		out["state"], out["note"] = "dry_run", fmt.Sprintf("dry run: would replace the text of comment %d on #%d", id, number)
		return out, nil
	}
	_, writer, err := t.bindingClient(b, src)
	if err != nil {
		return nil, err
	}
	// Signed as the post was: a reply in a review thread isn't (deliver).
	if kind != KindReviewComment && writer.Signs() {
		text = sign(text, isAgent(b.work.LatestExecutor))
	}
	repo := src.Settings.Repo
	if err := writer.EditComment(ctx, repo, kind, id, WithMarker(text, mark.Work, mark.Intent)); missing(err) {
		return nil, commentGone(id)
	} else if err != nil {
		return nil, forbidden(ctx, writer, repo, OpCommentEdit, "edit comments", err)
	}
	out["state"] = "edited"
	return out, nil
}

// commentGone refuses an edit of a comment GitHub doesn't have.
func commentGone(id int64) error {
	return refuse("comment_not_found", "there is no comment %d to edit: it was deleted, or the ID isn't a comment's (a review can't be edited); post a new comment instead", id)
}

// commentSources are the repositories a comment of the Work's may be in: the
// one the call names, else those of its issue and its code, of its PR, or of
// the PRs it opened.
func (t *Tools) commentSources(ctx context.Context, b *bound, repo string) ([]Source, error) {
	if strings.TrimSpace(repo) != "" {
		src, err := t.pullSource(b, repo)
		return []Source{src}, err
	}
	var all []Source
	switch {
	case b.number > 0:
		all = []Source{b.issue, b.code}
	case b.pull > 0:
		all = []Source{b.code}
	}
	if err := t.inherit(ctx, b); err != nil {
		return nil, err
	}
	for _, p := range t.ownedPulls(b, "") {
		all = append(all, p.src)
	}
	var out []Source
	for _, s := range all {
		if !registers(out, s.Settings.Repo) {
			out = append(out, s)
		}
	}
	if b.access != nil && len(out) > 0 {
		own := out[0]
		if out = b.allowed(out...); len(out) == 0 {
			return nil, b.allow(own)
		}
	}
	if len(out) == 0 {
		return nil, refuse("no_item", "this Work has no issue or PR of its own, so it has no comment it can edit; post a new one instead")
	}
	return out, nil
}

// findComment reads the conversation comment, or the inline one, with id.
func findComment(ctx context.Context, sources []Source, id int64) (Source, string, rawComment, error) {
	for _, src := range sources {
		for _, kind := range []string{KindIssue, KindReviewComment} {
			c, err := src.Client.CommentByID(ctx, src.Settings.Repo, kind, id)
			if missing(err) {
				continue
			}
			return src, kind, c, err
		}
	}
	return Source{}, "", rawComment{}, commentGone(id)
}

// ownComment refuses a comment the Work didn't post, saying whose it is, and
// one that isn't the agent's words: a notice of Open Conduit's about the Work,
// or what github.wait keeps on the issue, which says what holds it.
func (t *Tools) ownComment(ctx context.Context, b *bound, src Source, c rawComment, mark *Agent) error {
	const code = "not_own_comment"
	rec, ok, err := src.Projector.posted(ctx, mark, c.ID)
	switch {
	case err != nil:
		return err
	case !ok:
		return refuse(code, "comment %d is by %s, and nothing shows that this Work posted it, so it can't be edited from here", c.ID, c.User.Login)
	case rec.Work != b.work.ID:
		return refuse(code, "comment %d was posted by another Work (%s), so it can't be edited from here", c.ID, rec.Work)
	case !rec.byAgent():
		return refuse(code, "comment %d is Open Conduit's own notice about this Work, so it can't be edited", c.ID)
	}
	if _, held := HoldIn(c.Body); held {
		return refuse("wait_comment", "comment %d says what this Work waits for, so it can't be edited; call %s to change that", c.ID, OpWait)
	}
	return nil
}

// worksOn reports whether the issue or PR number of src's repository is the
// Work's: its issue, a PR of that issue's, the PR it is for, or one it opened.
func (t *Tools) worksOn(ctx context.Context, b *bound, src Source, number int) (bool, error) {
	at := func(s Source) bool { return strings.EqualFold(s.Settings.Repo, src.Settings.Repo) }
	if err := t.inherit(ctx, b); err != nil {
		return false, err
	}
	if slices.ContainsFunc(t.ownedPulls(b, src.Settings.Repo), func(p ownedPull) bool { return p.number == number }) {
		return true, nil
	}
	switch {
	case b.pull > 0:
		return at(b.code) && number == b.pull, nil
	case b.number == 0:
		return false, nil
	case at(b.issue) && number == b.number:
		return true, nil
	case b.ack || !at(b.code):
		return false, nil
	}
	p, err := b.code.Client.Pull(ctx, b.code.Settings.Repo, number)
	if missing(err) {
		return false, nil // another issue
	}
	if err != nil {
		return false, err
	}
	n, err := t.normalizer(ctx, b.code, newMemo())
	if err != nil {
		return false, err
	}
	if v, ok := n.pullIssue(p); !ok || v != b.number {
		return false, nil
	}
	return n.joins(ctx, p, b.key)
}
