package slack_test

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/slack"
)

func TestDescribeEventSaysWhoWroteWhat(t *testing.T) {
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	names := func(user string) string { return map[string]string{alice: "Alice"}[user] }
	work := domain.Work{ID: "w1", Kind: slack.WorkKind}
	posted := map[string]domain.ID{"1.1": "w1", "2.2": "w2"}
	msg := slack.MessagePayload{Team: "T0TEAM", Channel: chanA, TS: slack.TS(at), Thread: slack.TS(at), Root: true, User: alice, Text: "<@" + alice + "> asked: is a &lt; b? See <https://example.com/x|the doc> and <https://example.com/y>"}
	describe := func(typ string, edit func(*slack.MessagePayload)) extension.EventDescription {
		p := msg
		if edit != nil {
			edit(&p)
		}
		d, ok := slack.DescribeEvent(work, event(t, typ, p, at).Event, names, func(p slack.MessagePayload) domain.ID { return posted[p.TS] })
		if !ok || d.Validate() != nil {
			t.Fatalf("%s: %+v %v %v", typ, d, ok, d.Validate())
		}
		return d
	}
	d := describe(slack.TypeMessageHuman, nil)
	if d.Speaker != extension.SpeakerPerson || d.Author != "Alice" || d.Summary != "wrote in Slack" || len(d.Links) != 1 ||
		d.Text != "@Alice asked: is a < b? See [the doc](https://example.com/x) and https://example.com/y" {
		t.Errorf("a person's message: %+v", d)
	}
	for _, revises := range []bool{false, true} {
		p := msg
		p.Files = []slack.File{{ID: "F1", NotFound: true}}
		lost := event(t, slack.TypeMessageHuman, p, at).Event
		lost.Revises = revises
		d, ok := slack.DescribeEvent(work, lost, names, func(slack.MessagePayload) domain.ID { return "" })
		if !ok || d.Validate() != nil || (d.Author == "") != revises || strings.Contains(d.Summary, "no longer find a file") != revises || strings.Contains(d.Text, "File: a file Slack can't find") == revises {
			t.Errorf("a message without its file, seen before %v: %+v %v", revises, d, d.Validate())
		}
	}
	own := describe(slack.TypeMessageAgent, func(p *slack.MessagePayload) {
		p.TS, p.Root, p.Agent = "1.1", false, &slack.Agent{Work: "w1", Intent: "i"}
	})
	if own.Speaker != extension.SpeakerWork {
		t.Errorf("the Work's own reply: %+v", own)
	}
	other := describe(slack.TypeMessageAgent, func(p *slack.MessagePayload) {
		p.TS, p.Root, p.Agent = "2.2", false, &slack.Agent{Work: "w2", Intent: "i"}
	})
	if other.Speaker != extension.SpeakerOther {
		t.Errorf("another Work's reply: %+v", other)
	}
	forged := describe(slack.TypeMessageAgent, func(p *slack.MessagePayload) { p.Root, p.Agent = false, &slack.Agent{Work: "w1", Intent: "i"} })
	if forged.Speaker != extension.SpeakerOther || forged.Author != "A bot" {
		t.Errorf("another app's message with a copied marker: %+v", forged)
	}
	if stranger := describe(slack.TypeMessageHuman, func(p *slack.MessagePayload) { p.User = "U0NOBODY" }); stranger.Author != "U0NOBODY" {
		t.Errorf("a person without a known name: %+v", stranger)
	}
}
