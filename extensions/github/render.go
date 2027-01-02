package github

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// RenderEvent renders one GitHub Event the way an agent reads it at the
// start of a turn, with each comment's
// reply hint naming the tool that answers it. ok is false for Events this
// extension does not own; the host falls back to the generic renderer.
//
// A render states what happened and never what to do about it: the same
// text reaches every Work subscribed to the item, whatever its role (the
// issue's author, a PR's reviewer), and the response belongs to that role's
// playbook. Pointers to the operation that shows more (`github.checks` for
// failed checks, the reply operation for a comment) are information.
//
// What people wrote is kept apart from what the daemon says. Everything the
// author of a PR or a comment chose is in the quotation at the end (quotation):
// the text, a PR's title, a commented file's path, and the failed checks, which
// a PR names in its own workflow files. So none of it can read as a heading, an
// event or a sentence of the daemon's. Names the repository's own people chose
// (its branches and required checks) stay outside, each on its line (oneLine).
// A comment says when its author isn't admitted (CommentPayload.Standing);
// named reports whether the Work's route names a login, which admits them
// there, and nil names nobody.
//
// News on a PR's own key names the PR's repository (pullRef). The Work that
// opened it may be an issue's or a PR's own, which takes a bare number, or a
// call without `repo`, for its own repository's.
func RenderEvent(e domain.Event, named func(login string) bool) (string, bool) {
	on := onPull(e)
	switch e.Type {
	case TypeCommentHuman, TypeCommentAgent, TypeCommentBot:
		var c CommentPayload
		if e.Data.Schema != SchemaComment || json.Unmarshal(e.Data.Data, &c) != nil {
			return "", false
		}
		return renderComment(c, pullRef{on, c.Repo, c.Number}, c.Standing.admitted() || c.Standing == StandingNone && named != nil && named(c.Author)), true
	case TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing:
		var c ChecksPayload
		if e.Data.Schema != SchemaChecks || json.Unmarshal(e.Data.Data, &c) != nil {
			return "", false
		}
		pr := pullRef{on, c.Repo, c.Number}
		switch e.Type {
		case TypeChecksNone:
			return fmt.Sprintf("### No checks ran on %s at %s\nThe repo has no CI or deploy previews.", pr, short(c.SHA)), true
		case TypeChecksPassed:
			s := fmt.Sprintf("### Checks passed on %s at %s", pr, short(c.SHA))
			if c.Preview != "" {
				s += "\nPreview: " + oneLine(c.Preview)
			}
			return s, true
		case TypeChecksMissing:
			return fmt.Sprintf("### Required checks never reported on %s at %s: %s\n%s", pr, short(c.SHA), oneLine(strings.Join(c.Missing, ", ")), missingFact), true
		}
		s := fmt.Sprintf("### Checks failed on %s at %s\nSee `call %s {%s\"number\": %d}` for links to each.", pr, short(c.SHA), OpChecks, pr.hint(), c.Number)
		if len(c.Missing) > 0 {
			s += fmt.Sprintf("\nThese required checks never reported either: %s. %s", oneLine(strings.Join(c.Missing, ", ")), missingFact)
		}
		return s + quotation("", chosen{"Failed", strings.Join(c.Failed, ", ")}), true
	case TypePullConflicts:
		var c ConflictsPayload
		if e.Data.Schema != SchemaConflict || json.Unmarshal(e.Data.Data, &c) != nil {
			return "", false
		}
		return fmt.Sprintf("### %s has conflicts with %s at %s\nIt can't merge until they're resolved.", pullRef{on, c.Repo, c.Number}, oneLine(c.BaseRef), short(c.HeadSHA)), true
	case TypePullDequeued:
		var p DequeuedPayload
		if e.Data.Schema != SchemaDequeued || json.Unmarshal(e.Data.Data, &p) != nil {
			return "", false
		}
		why := "GitHub gave no reason."
		if r := (queueRemoval{Reason: p.Reason}).why(); r != "" {
			why = "GitHub's reason: " + r + "."
		}
		return fmt.Sprintf("### %s left the merge queue without merging\n%s", pullRef{on, p.Repo, p.Number}, why), true
	case TypePullOpen:
		var p PullPayload
		if e.Data.Schema != SchemaPull || json.Unmarshal(e.Data.Data, &p) != nil {
			return "", false
		}
		return renderPullOpen(p, pullRef{on, p.Repo, p.Number}), true
	case TypePullMerged, TypePullClosed:
		var p PullPayload
		if e.Data.Schema != SchemaPull || json.Unmarshal(e.Data.Data, &p) != nil {
			return "", false
		}
		action := "closed"
		if e.Type == TypePullMerged {
			action = "merged"
		}
		return fmt.Sprintf("### %s %s", pullRef{on, p.Repo, p.Number}, action), true
	case TypeIssueClosed:
		var p IssuePayload
		if json.Unmarshal(e.Data.Data, &p) == nil && p.ReopenedAt != nil {
			return "### The issue was closed\nIt was reopened before that was seen, and is no longer yours to work.", true
		}
		return "### The issue was closed", true
	case TypeClaimRequested:
		if p, ok := claimedPull(e); ok {
			return fmt.Sprintf("### Claimed by hand\nYour operator gave you PR #%d, which was already open.\n\n%s", p.Number, renderPullOpen(p, pullRef{number: p.Number})), true
		}
		n := 0
		if e.CorrelationKey != nil {
			n, _, _ = ParseIssueKey(e.CorrelationKey.ExternalID)
		}
		return fmt.Sprintf("### Claimed by hand\nYour operator claimed issue #%d for you, whatever its labels; `call %s` shows it.", n, OpContext), true
	case TypeDependencyMet:
		return renderMet(e, nil), true
	case "core.wait.timeout":
		return "### What you were waiting for\nIt is now past the latest time you said to wait until, and none of what you waited for has happened.", true
	case TypeHoldReleased:
		var p ReleasedPayload
		_ = json.Unmarshal(e.Data.Data, &p)
		return renderReleased(p.Why), true
	}
	return "", false
}

// pullRef is a PR as news names it. elsewhere says that its number alone may be
// taken for another repository's PR, so that the repository is named too.
type pullRef struct {
	elsewhere bool
	repo      string
	number    int
}

func (p pullRef) String() string {
	if p.elsewhere && p.repo != "" {
		return fmt.Sprintf("PR %s#%d", p.repo, p.number)
	}
	return fmt.Sprintf("PR #%d", p.number)
}

// hint is the repo field of a call about the PR, as replyRepo gives it.
func (p pullRef) hint() string {
	if p.elsewhere && p.repo != "" {
		return fmt.Sprintf("\"repo\": %q, ", p.repo)
	}
	return ""
}

// claimedPull is the PR a TypeClaimRequested Event claims, or false for one
// that claims an issue.
func claimedPull(e domain.Event) (PullPayload, bool) {
	var p PullPayload
	ok := e.Data.Schema == SchemaPull && json.Unmarshal(e.Data.Data, &p) == nil
	return p, ok
}

// renderMet renders a TypeDependencyMet Event, the end of a wait. review is
// the review that met it, nil for anything else.
func renderMet(e domain.Event, review *CommentPayload) string {
	var p struct {
		SourceType string `json:"source_type"`
		Label      string `json:"label"`
	}
	_ = json.Unmarshal(e.Data.Data, &p)
	if p.Label == peerLabel {
		return "### What you were waiting for\nAnother agent commented while you waited; its comment is with this turn. What you were waiting for may not have happened yet."
	}
	c, err := ParseCond(p.Label)
	if err != nil {
		return "### What you were waiting for\nWhat you were waiting for has happened."
	}
	return fmt.Sprintf("### What you were waiting for\nYou were waiting for %s. That has happened: %s. Anything else you were waiting for may not have.", c.Describe(), happened(c, p.SourceType, review))
}

func renderReleased(why string) string {
	return "### What you were waiting for\n" + strings.TrimSpace(why)
}

// happened is Cond.Happened, and for a condition a review met, who gave the
// review and what they decided.
func happened(c Cond, sourceType string, review *CommentPayload) string {
	if review == nil {
		return c.Happened(sourceType)
	}
	s := review.Author + " " + commented(*review, pullRef{number: review.Number})
	if c.Project != "" {
		s += " in " + c.Project
	}
	return s
}

// missingFact follows the required checks that never reported.
const missingFact = "The PR can't merge without them."

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// renderPullOpen renders an open PR's state. The same Event type carries
// the PR's opening and every later version of its payload (a push, or a
// new title, body, labels, base branch or draft state), so it leads with the head and says the PR may have
// changed rather than reading as a repeat of the opening.
func renderPullOpen(p PullPayload, pr pullRef) string {
	head := fmt.Sprintf("### %s is open", pr)
	if p.Draft {
		head = fmt.Sprintf("### %s is open as a draft", pr)
	}
	if p.HeadSHA != "" {
		head += " at " + short(p.HeadSHA)
	}
	lines := []string{head}
	opened := "Opened"
	if p.Author != "" {
		opened += " by " + p.Author
	}
	if !p.CreatedAt.IsZero() {
		opened += " at " + p.CreatedAt.UTC().Format(time.RFC3339)
	}
	if opened != "Opened" {
		lines = append(lines, opened)
	}
	if p.URL != "" {
		lines = append(lines, p.URL)
	}
	lines = append(lines, "This comes when the PR opens and again whenever anything about it changes: a push, or its title, body, labels, base branch or draft state. If its head isn't the one you last saw, it has new commits.")
	return strings.Join(lines, "\n") + quotation(unsigned(p.Body), chosen{"Title", p.Title})
}

// chosen is a value somebody chose, such as a PR's title, and the daemon's
// name for it.
type chosen struct{ name, value string }

// quotation ends a render with what somebody chose: each value that isn't
// empty on a line of its own, then the text they wrote. It is "" when there is
// nothing to quote.
func quotation(text string, values ...chosen) string {
	var said []string
	for _, v := range values {
		if s := strings.TrimSpace(oneLine(v.value)); s != "" {
			said = append(said, v.name+": "+s)
		}
	}
	q := quoted(strings.Join(said, "\n") + "\n\n" + text)
	if q == "" {
		return ""
	}
	return "\n\n" + q
}

// lineBreaks are the characters a reader may take for the end of a line,
// besides the newline.
var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// quoted is text somebody wrote as a Markdown quotation: every line of it is
// marked, so none can read as the daemon's, and its links and images still
// work.
func quoted(text string) string {
	text = strings.TrimSpace(lineBreaks.Replace(text))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight("> "+l, " ")
	}
	return strings.Join(lines, "\n")
}

// oneLine is a name somebody chose (a title, a path, a check) on one line. That
// alone doesn't keep a sentence in it from reading as the daemon's: a name an
// outsider may have chosen goes in a quotation.
func oneLine(s string) string { return strings.ReplaceAll(lineBreaks.Replace(s), "\n", " ") }

func renderComment(c CommentPayload, pr pullRef, admitted bool) string {
	var where, reply, file string
	switch c.Kind {
	case KindIssue:
		where = "Comment on the issue"
		reply = fmt.Sprintf("reply with `call %s {\"body\": …}`", OpIssueComment)
	case KindPullRequest:
		where = "Comment on " + pr.String()
		reply = fmt.Sprintf("reply with `call %s {%s\"number\": %d, \"body\": …}`", OpPRComment, pr.hint(), c.Number)
	case KindReviewComment:
		where = "Inline comment on " + pr.String()
		file = c.Path
		if file != "" && c.Line > 0 {
			file += fmt.Sprintf(":%d", c.Line)
		}
		reply = fmt.Sprintf("reply with `call %s {%s\"number\": %d, \"comment_id\": %d, \"body\": …}`", OpPRReply, pr.hint(), c.Number, c.ID)
	case KindReview:
		where = "Review on " + pr.String()
		if c.State != "" {
			where += " (" + strings.ReplaceAll(strings.ToLower(c.State), "_", " ") + ")"
		}
		reply = fmt.Sprintf("reply with `call %s {%s\"number\": %d, \"body\": …}`", OpPRComment, pr.hint(), c.Number)
	default:
		where = "Comment"
	}
	author := c.Author
	switch {
	case !admitted:
		author += ", who isn't admitted"
	case c.Agent != nil:
		author += " (an agent)"
	}
	at := c.CreatedAt
	if at.IsZero() {
		at = c.UpdatedAt
	}
	return fmt.Sprintf("### %s by %s (%s; %s)\n%s", where, author, at.UTC().Format(time.RFC3339), reply, c.URL) + quotation(unsigned(c.Body), chosen{"File", file})
}
