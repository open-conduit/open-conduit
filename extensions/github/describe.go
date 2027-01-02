package github

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

var _ extension.EventDescriber = (*Extension)(nil)

// DescribeEvents says what GitHub's news is to a person reading work's
// history.
func (x *Extension) DescribeEvents(ctx context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	projectors := map[string]*Projector{}
	for _, e := range x.list() {
		projectors[e.ingress.Settings().Namespace] = e.projector
	}
	out := map[domain.ID]extension.EventDescription{}
	for _, e := range events {
		var failed error
		d, ok := DescribeEvent(work, e, func(a *Agent, id int64) (by domain.ID) {
			if p := projectors[e.Source]; p != nil {
				by, failed = p.PostedBy(ctx, a, id)
			}
			return by
		})
		if failed != nil {
			return nil, failed
		}
		if ok {
			out[e.ID] = d
		}
	}
	return out, nil
}

// hidden is an HTML comment, which GitHub never shows: templates' notes, and
// the marks that say whose a comment is.
var hidden = regexp.MustCompile(`(?s)<!--.*?-->`)

// shown is what a person is shown of a body: the event already says who wrote
// it, so the signature is left out too.
func shown(body string) string {
	return extension.ClipText(hidden.ReplaceAllString(unsigned(body), ""), extension.MaxEventText)
}

func linkTo(label, url string) []domain.Link {
	if !extension.DisplayURL(url) {
		return nil
	}
	return []domain.Link{{Label: extension.Clip(label, extension.MaxDisplayLinkLabel), URL: url}}
}

// openedBy reports whether work, an issue's, opened a PR. The mark in the
// body names the Work, but anyone who opens a PR can copy it, so the head
// proves it, as for github.pr.edit: the issue's own branch in the repository
// itself, which only someone who can push there makes.
func openedBy(p PullPayload, work domain.ID) bool {
	a := ParseAgent(p.Body)
	return a != nil && work != "" && a.Work == string(work) && !p.Fork && p.Issue != nil && (p.IssueBranch || p.HeadRef == issueBranch(p.Issue.Number))
}

// DescribeEvent describes one GitHub Event in work's history. postedBy is
// the Work that posted a comment carrying a mark (Projector.PostedBy), ""
// when none did: a mark alone proves nothing, so a comment nobody's Work
// posted is its author's.
func DescribeEvent(work domain.Work, e domain.Event, postedBy func(a *Agent, comment int64) domain.ID) (extension.EventDescription, bool) {
	var d extension.EventDescription
	// who names an author: a bot is not a person.
	who := func(login, kind string) {
		d.Speaker, d.Author = extension.SpeakerPerson, extension.Clip(login, extension.MaxEventAuthor)
		if strings.EqualFold(kind, "bot") {
			d.Speaker = extension.SpeakerOther
		}
	}
	pr := func(repo string, number int) string { return pullFor(&work, e, repo, number).String() }
	switch e.Type {
	case TypeIssueOpen, TypeIssueClosed:
		var p IssuePayload
		if e.Data.Schema != SchemaIssue || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Links = linkTo(fmt.Sprintf("Issue #%d", p.Number), p.URL)
		d.Item = &extension.ItemNews{Key: domain.CorrelationKey{Source: e.Source, ExternalID: IssueKey(p.Number, "")}}
		if e.Type == TypeIssueClosed {
			if p.ReopenedAt == nil {
				d.Item.Word, d.Item.Over = "closed", true
			}
			d.Summary = fmt.Sprintf("Issue #%d was closed", p.Number)
			if p.ReopenedAt != nil {
				d.Summary += ", then reopened"
			}
			break
		}
		who(p.Author, p.AuthorType)
		d.Summary, d.Text = fmt.Sprintf("opened issue #%d", p.Number), shown(p.Body)
		if d.Text == "" {
			d.Text = shown(p.Title)
		}
	case TypePullOpen, TypePullMerged, TypePullClosed:
		var p PullPayload
		if e.Data.Schema != SchemaPull || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Links = linkTo(pr(p.Repo, p.Number), p.URL)
		d.Item = pullNews(e, p.Number, "")
		switch e.Type {
		case TypePullMerged:
			d.Item.Word, d.Item.Over = "merged", true
			d.Summary = pr(p.Repo, p.Number) + " was merged"
		case TypePullClosed:
			d.Item.Word, d.Item.Over = "closed without merging", true
			d.Summary = pr(p.Repo, p.Number) + " was closed without merging"
		default:
			d.Summary, d.Text = "opened "+pr(p.Repo, p.Number), shown(p.Title)
			if openedBy(p, work.ID) {
				d.Speaker = extension.SpeakerWork
			} else {
				who(p.Author, p.AuthorType)
			}
		}
	case TypePullOwned:
		var p PullOwned
		if e.Data.Schema != SchemaPullOwned || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Speaker, d.Summary = extension.SpeakerWork, "opened "+pr(p.Repo, p.Number)
		d.Links = linkTo(pr(p.Repo, p.Number), p.URL)
	case TypePullConflicts:
		var p ConflictsPayload
		if e.Data.Schema != SchemaConflict || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Summary = extension.Clip(fmt.Sprintf("%s has conflicts with %s", pr(p.Repo, p.Number), p.BaseRef), extension.MaxEventSummary)
		d.Links = linkTo(pr(p.Repo, p.Number), p.URL)
	case TypePullDequeued:
		var p DequeuedPayload
		if e.Data.Schema != SchemaDequeued || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Summary = pr(p.Repo, p.Number) + " left the merge queue without merging"
		if why := (queueRemoval{Reason: p.Reason}).why(); why != "" {
			d.Summary = extension.Clip(d.Summary+": "+why, extension.MaxEventSummary)
		}
		d.Links = linkTo(pr(p.Repo, p.Number), p.URL)
	case TypeCommentHuman, TypeCommentAgent, TypeCommentBot:
		var p CommentPayload
		if e.Data.Schema != SchemaComment || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		who(p.Author, p.AuthorType)
		switch by := postedBy(p.Agent, p.ID); {
		case by == "":
		case by == work.ID:
			d.Speaker, d.Author = extension.SpeakerWork, ""
		default:
			d.Speaker, d.Author = extension.SpeakerOther, "Another agent"
		}
		d.Summary, d.Text = commented(p, pullFor(&work, e, p.Repo, p.Number)), shown(p.Body)
		if e.Revises && p.Edited {
			// Its first version is in the history too, as what it did.
			d.Summary = revised(p, pullFor(&work, e, p.Repo, p.Number))
		}
		d.Links = linkTo("Comment", p.URL)
		if p.Kind == KindReview {
			d.Links = linkTo("Review", p.URL)
			switch strings.ToLower(p.State) {
			case "approved":
				d.Item = pullNews(e, p.Number, "approved")
			case "changes_requested":
				d.Item = pullNews(e, p.Number, "sent back")
			default:
				d.Item = pullNews(e, p.Number, "reviewed")
			}
		}
	case TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing:
		var p ChecksPayload
		if e.Data.Schema != SchemaChecks || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Links = linkTo("Preview", p.Preview)
		var said string
		switch e.Type {
		case TypeChecksPassed:
			said = "Checks passed on " + pr(p.Repo, p.Number)
		case TypeChecksNone:
			said = pr(p.Repo, p.Number) + " has no checks to run"
		case TypeChecksMissing:
			said = fmt.Sprintf("Required checks never ran on %s: %s", pr(p.Repo, p.Number), strings.Join(p.Missing, ", "))
		default:
			said = fmt.Sprintf("Checks failed on %s: %s", pr(p.Repo, p.Number), strings.Join(p.Failed, ", "))
		}
		d.Summary = extension.Clip(strings.TrimSuffix(said, ": "), extension.MaxEventSummary)
	case TypeClaimRequested:
		d.Speaker, d.Summary = extension.SpeakerPerson, "claimed the issue by hand"
		if p, ok := claimedPull(e); ok {
			d.Summary, d.Links = fmt.Sprintf("claimed PR #%d by hand", p.Number), linkTo(fmt.Sprintf("PR #%d", p.Number), p.URL)
		}
	case TypeDependencyMet:
		var p struct {
			SourceType string `json:"source_type"`
			Label      string `json:"label"`
		}
		_ = json.Unmarshal(e.Data.Data, &p)
		d.Summary = "What it was waiting for has happened"
		if c, err := ParseCond(p.Label); err == nil && p.Label != peerLabel {
			d.Summary = extension.Clip("What it was waiting for has happened: "+c.Happened(p.SourceType), extension.MaxEventSummary)
		}
	default:
		return d, false
	}
	return d, true
}

// pullNews is how e leaves PR number.
func pullNews(e domain.Event, number int, word string) *extension.ItemNews {
	return &extension.ItemNews{Key: domain.CorrelationKey{Source: e.Source, ExternalID: PullRequestKey(number)}, Word: word}
}

// revised is what an edit of a comment or review already seen did.
func revised(p CommentPayload, pr pullRef) string {
	switch p.Kind {
	case KindIssue:
		return "edited a comment on the issue"
	case KindReview:
		return "edited a review of " + pr.String()
	}
	return "edited a comment on " + pr.String()
}

// commented is what a comment or review did.
func commented(p CommentPayload, pr pullRef) string {
	on := pr.String()
	switch p.Kind {
	case KindIssue:
		on = "the issue"
	case KindReview:
		switch strings.ToLower(p.State) {
		case "approved":
			return "approved " + on
		case "changes_requested":
			return "asked for changes to " + on
		}
		return "reviewed " + on
	case KindReviewComment:
		if p.Path != "" {
			return extension.Clip("commented on "+p.Path+" in "+on, extension.MaxEventSummary)
		}
	}
	if p.Edited {
		return "edited a comment on " + on
	}
	return "commented on " + on
}
