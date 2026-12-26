package slack

import (
	"context"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

var _ extension.EventDescriber = (*Extension)(nil)

// DescribeEvents says what a thread's messages are to a person reading
// work's history, with names as ingress last read them.
func (x *Extension) DescribeEvents(ctx context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	out := map[domain.ID]extension.EventDescription{}
	for _, e := range events {
		var failed error
		d, ok := DescribeEvent(work, e, func(user string) string { return x.knownName(e.Source, user) }, func(p MessagePayload) (by domain.ID) {
			x.mu.Lock()
			s := x.sources[e.Source]
			x.mu.Unlock()
			if s != nil {
				by, failed = s.projector.PostedBy(ctx, p.Agent, p.Channel, p.TS)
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

// DescribeEvent describes one Slack Event in work's history; name is what a
// user goes by, "" when it isn't known, and postedBy the Work that posted a
// marked message (Projector.PostedBy), "" when none did: a marker alone
// proves nothing, so a message nobody's Work posted is another app's.
func DescribeEvent(work domain.Work, e domain.Event, name func(user string) string, postedBy func(MessagePayload) domain.ID) (extension.EventDescription, bool) {
	var d extension.EventDescription
	switch e.Type {
	case TypeMessageHuman, TypeMessageAgent, TypeMessageBot:
		var p MessagePayload
		if e.Data.Schema != SchemaMessage || json.Unmarshal(e.Data.Data, &p) != nil || p.Deleted {
			return d, false
		}
		if e.Revises && p.lostFile() {
			// Nobody wrote this: the message came before, with its file.
			d.Summary = "Slack can no longer find a file of a message in the thread"
			d.Links = threadLinks(p.Team, p.Channel, p.Thread, p.TS)
			return d, true
		}
		d.Summary = "replied in the thread"
		if p.Root {
			d.Summary = "wrote in Slack"
		}
		by := postedBy(p)
		switch {
		case e.Type == TypeMessageHuman:
			d.Speaker, d.Author = extension.SpeakerPerson, called(p.User, name)
		case by != "" && by == work.ID:
			d.Speaker, d.Summary = extension.SpeakerWork, "replied in Slack"
		case by != "":
			d.Speaker, d.Author = extension.SpeakerOther, "Another agent"
		default:
			d.Speaker, d.Author = extension.SpeakerOther, "A bot"
		}
		if p.Edited != "" && e.Type == TypeMessageHuman {
			d.Summary = "edited their message"
		}
		body := readable(p.Text, name)
		for _, f := range p.Files {
			body += "\n\nFile: " + fileName(f)
		}
		d.Text = extension.ClipText(body, extension.MaxEventText)
		d.Links = threadLinks(p.Team, p.Channel, p.Thread, p.TS)
	case TypeMessageDeleted, TypeMessageRemoved:
		d.Summary = "A message in the thread was deleted"
	case TypeThreadOpened:
		var p ThreadOpened
		if e.Data.Schema != SchemaThreadOpened || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Speaker, d.Summary = extension.SpeakerWork, "posted in Slack"
		d.Links = threadLinks(p.Team, p.Channel, p.TS, p.TS)
	case TypeFeedback:
		var p Feedback
		if e.Data.Schema != SchemaFeedback || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		d.Speaker, d.Author, d.Summary = extension.SpeakerPerson, called(p.User, name), "marked the reply as helpful"
		if p.Value == FeedbackNegative {
			d.Summary = "marked the reply as not helpful"
		}
		d.Links = threadLinks(p.Team, p.Channel, p.Thread, p.Message)
	case TypeRefused:
		var p Refused
		if e.Data.Schema != SchemaRefused || json.Unmarshal(e.Data.Data, &p) != nil {
			return d, false
		}
		what := "the " + refusedWords(p.Message)
		if p.Method == methodUpdate {
			what = "a change to " + what
		}
		d.Summary = extension.Clip("Slack refused "+what+": "+saidOf(p.Code, p.Detail), extension.MaxEventSummary)
		d.Links = threadLinks(p.Team, p.Channel, p.Thread, "")
	default:
		return d, false
	}
	return d, true
}

// called is what a person goes by in a description: their name, else their
// user ID.
func called(user string, name func(string) string) string {
	if n := name(user); n != "" {
		return extension.Clip(n, extension.MaxEventAuthor)
	}
	return extension.Clip(user, extension.MaxEventAuthor)
}

// threadLinks links to the thread a message is in.
func threadLinks(team, channel, thread, ts string) []domain.Link {
	if thread == "" {
		thread = ts
	}
	link := threadURL(team, channel, thread)
	if link == "" {
		return nil
	}
	return []domain.Link{{Label: "Slack thread", URL: link}}
}

// threadURL is a thread in Slack's own client, "" when a part is missing.
func threadURL(team, channel, thread string) string {
	if team == "" || channel == "" || thread == "" {
		return ""
	}
	link := "https://app.slack.com/client/" + url.PathEscape(team) + "/" + url.PathEscape(channel) + "/thread/" + url.PathEscape(channel+"-"+thread)
	if !extension.DisplayURL(link) {
		return ""
	}
	return link
}

// token is one of Slack's own <…> tokens: a person, a channel, a group or
// broadcast, or a link, each optionally with the words it shows.
var token = regexp.MustCompile(`<([@#!]?)([^<>|\s]+)(?:\|([^<>]*))?>`)

// readable is a message's text as a person reads it, in Markdown: names for
// user IDs, links for link tokens, and Slack's escaped &, < and > as
// themselves.
func readable(text string, name func(string) string) string {
	var b strings.Builder
	last := 0
	for _, m := range token.FindAllStringSubmatchIndex(text, -1) {
		b.WriteString(html.UnescapeString(text[last:m[0]]))
		last = m[1]
		part := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return html.UnescapeString(text[m[2*i]:m[2*i+1]])
		}
		kind, id, label := part(1), part(2), strings.TrimSpace(part(3))
		switch {
		case kind == "@":
			if n := name(id); n != "" {
				label = n
			}
			if label == "" {
				label = id
			}
			b.WriteString("@" + strings.TrimPrefix(label, "@"))
		case kind == "#":
			if label == "" {
				label = id
			}
			b.WriteString("#" + label)
		case kind == "!":
			if label == "" {
				label, _, _ = strings.Cut(id, "^")
			}
			b.WriteString("@" + strings.TrimPrefix(label, "@"))
		case label != "" && label != id && !strings.ContainsAny(label, "[]"):
			b.WriteString("[" + label + "](" + id + ")")
		default:
			b.WriteString(id)
		}
	}
	b.WriteString(html.UnescapeString(text[last:]))
	return b.String()
}
