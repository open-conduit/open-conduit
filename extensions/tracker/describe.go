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
func (x *Extension) DescribeEvents(_ context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	out := map[domain.ID]extension.EventDescription{}
	for _, e := range events {
		if d, ok := DescribeEvent(x.k.Type, work, e); ok {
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
func DescribeEvent(typ string, work domain.Work, e domain.Event) (extension.EventDescription, bool) {
	var d extension.EventDescription
	t := TypesOf(typ)
	switch e.Type {
	case t.IssueOpen, t.IssueClosed:
		var p IssuePayload
		if e.Data.Schema != t.SchemaIssue || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Links = linkTo(p.Key, p.URL)
		if e.Type == t.IssueClosed {
			d.Summary = extension.Clip(p.Key+" was closed", extension.MaxEventSummary)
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
		switch {
		case p.Agent != nil && (p.Agent.Work == string(work.ID) || p.Agent.Work == ""):
			d.Speaker, d.Author = extension.SpeakerWork, ""
		case p.Agent != nil:
			d.Speaker, d.Author = extension.SpeakerOther, "Another agent"
		case p.Bot:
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
