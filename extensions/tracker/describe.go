package tracker

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

var _ extension.EventDescriber = (*Extension)(nil)

// DescribeEvents says what a tracker's news is to a person reading work's
// history.
func (x *Extension) DescribeEvents(ctx context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	projectors := map[string]*Projector{}
	for _, s := range x.list() {
		projectors[s.settings.Namespace] = s.projector
	}
	out := map[domain.ID]extension.EventDescription{}
	for _, e := range events {
		var failed error
		d, ok := DescribeEvent(x.k.Type, work, e, func(a *Agent, id string) (by domain.ID) {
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

// hidden is an HTML comment, where some trackers keep a comment's mark.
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

// DescribeEvent describes one Event of the tracker typ in work's history.
// postedBy is the Work that posted a comment carrying a mark
// (Projector.PostedBy), "" when none did: a mark alone proves nothing, and
// neither does the agent account, which other Works and people may share, so
// a comment nobody's Work posted is its author's.
func DescribeEvent(typ string, work domain.Work, e domain.Event, postedBy func(a *Agent, comment string) domain.ID) (extension.EventDescription, bool) {
	var d extension.EventDescription
	t := TypesOf(typ)
	switch e.Type {
	case t.IssueOpen, t.IssueClosed:
		var p IssuePayload
		if e.Data.Schema != t.SchemaIssue || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Links = linkTo(p.Key, p.URL)
		d.Item = &extension.ItemNews{Key: domain.CorrelationKey{Source: e.Source, ExternalID: IssueKey(p.Key, "")}}
		if e.Type == t.IssueClosed {
			if p.ReopenedAt == nil {
				d.Item.Word, d.Item.Over = "closed", true
			}
			d.Summary = p.Key + " was closed"
			if p.ReopenedAt != nil {
				d.Summary += ", then reopened"
			}
			d.Summary = extension.Clip(d.Summary, extension.MaxEventSummary)
			break
		}
		d.Speaker, d.Author = extension.SpeakerPerson, extension.Clip(p.Author, extension.MaxEventAuthor)
		d.Summary, d.Text = extension.Clip("opened "+p.Key, extension.MaxEventSummary), shown(p.Body)
		if d.Text == "" {
			d.Text = shown(p.Title)
		}
	case t.CommentHuman, t.CommentAgent:
		var p CommentPayload
		if json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Speaker, d.Author = extension.SpeakerPerson, extension.Clip(p.Author, extension.MaxEventAuthor)
		switch by := postedBy(p.Agent, p.ID); {
		case by != "" && by == work.ID:
			d.Speaker, d.Author = extension.SpeakerWork, ""
		case by != "":
			d.Speaker, d.Author = extension.SpeakerOther, "Another agent"
		case p.Bot, p.Agent != nil && p.Agent.Work == "":
			// A bot, or the connection's agent account.
			d.Speaker = extension.SpeakerOther
		}
		d.Summary = "commented on " + strings.TrimSpace(p.Issue)
		if p.Edited {
			d.Summary = "edited a comment on " + strings.TrimSpace(p.Issue)
		}
		d.Summary, d.Text, d.Links = extension.Clip(d.Summary, extension.MaxEventSummary), shown(p.Body), linkTo("Comment", p.URL)
	case t.ClaimRequested:
		d.Speaker, d.Summary = extension.SpeakerPerson, "claimed the issue by hand"
	default:
		return d, false
	}
	return d, true
}
