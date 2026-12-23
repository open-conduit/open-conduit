package human

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

var _ extension.EventDescriber = (*Extension)(nil)

// DescribeEvents says who answered a Work's question, and with what.
func (x *Extension) DescribeEvents(ctx context.Context, _ domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	out := map[domain.ID]extension.EventDescription{}
	lookup := Lookup(ctx, x.host.Store, x.host.Now)
	for _, e := range events {
		if d, ok := DescribeEvent(e, lookup); ok {
			out[e.ID] = d
		}
	}
	return out, nil
}

// DescribeEvent describes the Event a Work wakes on when its question is
// answered. answer looks up the answer behind it, as for RenderEvent.
func DescribeEvent(e domain.Event, answer func(domain.ID) (domain.Event, bool)) (extension.EventDescription, bool) {
	d := extension.EventDescription{Speaker: extension.SpeakerPerson}
	if e.Type != TypeAnswered {
		return d, false
	}
	src, ok := answer(e.CausationID)
	var p AnswerPayload
	if !ok || src.Type != TypeAnswer || src.Data.Schema != SchemaAnswer || json.Unmarshal(src.Data.Data, &p) != nil {
		return d, false
	}
	// A responder is kind:id; the owner's own credential names nobody.
	_, id, _ := strings.Cut(p.Responder, ":")
	if p.Responder == extension.LocalOperator.String() {
		id = "The operator"
	}
	d.Author = extension.Clip(id, extension.MaxEventAuthor)
	d.Summary = "answered the agent's question"
	if p.Operation != "" {
		d.Summary = extension.Clip("answered the request to use "+p.Operation, extension.MaxEventSummary)
	}
	d.Text = extension.ClipText("**"+strings.ReplaceAll(strings.TrimSpace(p.Question), "\n", " ")+"**\n\n"+p.Answer, extension.MaxEventText)
	return d, true
}
