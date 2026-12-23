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
func (*Extension) DescribeEvents(_ context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	out := map[domain.ID]extension.EventDescription{}
	for _, e := range events {
		if d, ok := DescribeEvent(work, e); ok {
			out[e.ID] = d
		}
	}
	return out, nil
}

// hidden is an HTML comment, which GitHub never shows: templates' notes, and
// the marks that say whose a comment is.
var hidden = regexp.MustCompile(`(?s)<!--.*?-->`)

func shown(body string) string {
	return extension.ClipText(hidden.ReplaceAllString(body, ""), extension.MaxEventText)
}

func linkTo(label, url string) []domain.Link {
	if !extension.DisplayURL(url) {
		return nil
	}
	return []domain.Link{{Label: extension.Clip(label, extension.MaxDisplayLinkLabel), URL: url}}
}

// openedBy reports whether a PR's body carries the mark that work opened it.
func openedBy(p PullPayload, work domain.ID) bool {
	a := ParseAgent(p.Body)
	return a != nil && work != "" && a.Work == string(work)
}

// DescribeEvent describes one GitHub Event in work's history.
func DescribeEvent(work domain.Work, e domain.Event) (extension.EventDescription, bool) {
	var d extension.EventDescription
	// who names an author: a bot is not a person.
	who := func(login, kind string) {
		d.Speaker, d.Author = extension.SpeakerPerson, extension.Clip(login, extension.MaxEventAuthor)
		if strings.EqualFold(kind, "bot") {
			d.Speaker = extension.SpeakerOther
		}
	}
	switch e.Type {
	case TypeIssueOpen, TypeIssueClosed:
		var p IssuePayload
		if e.Data.Schema != SchemaIssue || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Links = linkTo(fmt.Sprintf("Issue #%d", p.Number), p.URL)
		if e.Type == TypeIssueClosed {
			d.Summary = fmt.Sprintf("Issue #%d was closed", p.Number)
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
		d.Links = linkTo(fmt.Sprintf("PR #%d", p.Number), p.URL)
		switch e.Type {
		case TypePullMerged:
			d.Summary = fmt.Sprintf("PR #%d was merged", p.Number)
		case TypePullClosed:
			d.Summary = fmt.Sprintf("PR #%d was closed without merging", p.Number)
		default:
			d.Summary, d.Text = fmt.Sprintf("opened PR #%d", p.Number), shown(p.Title)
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
		d.Speaker, d.Summary = extension.SpeakerWork, fmt.Sprintf("opened PR #%d", p.Number)
		d.Links = linkTo(fmt.Sprintf("PR #%d", p.Number), p.URL)
	case TypePullConflicts:
		var p ConflictsPayload
		if e.Data.Schema != SchemaConflict || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Summary = extension.Clip(fmt.Sprintf("PR #%d has conflicts with %s", p.Number, p.BaseRef), extension.MaxEventSummary)
		d.Links = linkTo(fmt.Sprintf("PR #%d", p.Number), p.URL)
	case TypeCommentHuman, TypeCommentAgent, TypeCommentBot:
		var p CommentPayload
		if e.Data.Schema != SchemaComment || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		who(p.Author, p.AuthorType)
		switch {
		case p.Agent != nil && p.Agent.Work == string(work.ID):
			d.Speaker, d.Author = extension.SpeakerWork, ""
		case p.Agent != nil:
			d.Speaker, d.Author = extension.SpeakerOther, "Another agent"
		}
		d.Summary, d.Text = commented(p), shown(p.Body)
		d.Links = linkTo("Comment", p.URL)
		if p.Kind == KindReview {
			d.Links = linkTo("Review", p.URL)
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
			said = fmt.Sprintf("Checks passed on PR #%d", p.Number)
		case TypeChecksNone:
			said = fmt.Sprintf("PR #%d has no checks to run", p.Number)
		case TypeChecksMissing:
			said = fmt.Sprintf("Required checks never ran on PR #%d: %s", p.Number, strings.Join(p.Missing, ", "))
		default:
			said = fmt.Sprintf("Checks failed on PR #%d: %s", p.Number, strings.Join(p.Failed, ", "))
		}
		d.Summary = extension.Clip(strings.TrimSuffix(said, ": "), extension.MaxEventSummary)
	case TypeClaimRequested:
		d.Speaker, d.Summary = extension.SpeakerPerson, "claimed the issue by hand"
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

// commented is what a comment or review did.
func commented(p CommentPayload) string {
	on := fmt.Sprintf("PR #%d", p.Number)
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
