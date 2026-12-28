package email

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// RenderEvent renders a message the way an agent reads it at the start of a
// turn, with the call that answers it. What its sender wrote, the subject and
// their name included, is quoted: mail carries other people's words, forwarded
// and pasted, and none of them should read as a heading, an event or Open
// Conduit's own. ok is false for Events this extension doesn't own.
func RenderEvent(e domain.Event) (string, bool) {
	p, ok := payloadOf(e)
	if !ok {
		return "", false
	}
	what := "Reply in the email thread"
	switch {
	case p.Agent != nil:
		what = "An answer sent in the email thread"
	case e.Type == TypeMessageAuto && p.First:
		what = "Automatic mail starting the thread"
	case e.Type == TypeMessageAuto:
		what = "Automatic mail in the email thread"
	case p.First:
		what = "Email starting the thread"
	}
	head := "### " + what + ", from " + p.From.Address + " (" + e.OccurredAt.UTC().Format(time.RFC3339)
	switch {
	case !p.Heard:
		head += "; not heard: " + unheardWords(p)
	case e.Type == TypeMessageAuto:
		head += "; a system sent it, so it can't be answered"
	default:
		head += "; reply with `" + replyCall(p.Message) + "`"
	}
	head += ")"
	said := []string{"From: " + p.From.String()}
	if to := names(append(append([]Person{}, p.To...), p.Cc...)); to != "" {
		said = append(said, "To: "+to)
	}
	said = append(said, "Subject: "+p.Subject)
	out := head + "\n" + quotation(strings.Join(said, "\n")+"\n\n"+p.Text)
	if p.TextBytes > 0 {
		out += fmt.Sprintf("\n\nThat is the first %d bytes of %d. To read it all, `%s` and open it.", len(p.Text), p.TextBytes, fileCall(p.Message, fileText))
	}
	if len(p.Files) > 0 {
		out += "\n\n" + filesNote(p, e.Type == TypeMessageAuto)
	}
	return out, true
}

func payloadOf(e domain.Event) (p MessagePayload, ok bool) {
	switch e.Type {
	case TypeMessageHuman, TypeMessageAuto, TypeMessageAgent:
		ok = e.Data.Schema == SchemaMessage && json.Unmarshal(e.Data.Data, &p) == nil
	}
	return p, ok
}

func names(list []Person) string {
	out := make([]string, len(list))
	for i, p := range list {
		out[i] = p.String()
	}
	return strings.Join(out, ", ")
}

// filesNote tells the agent that it sees only the names of a message's
// attachments, and how to read them. Of automatic mail there is nobody to ask.
func filesNote(p MessagePayload, automatic bool) string {
	var said, calls []string
	for _, f := range p.Files {
		said = append(said, f.Name)
		calls = append(calls, "`"+fileCall(p.Message, f.ID)+"`")
	}
	only, one := "You see only the attachment's name", "it"
	if len(calls) > 1 {
		only, one = "You see only the attachments' names", "one"
	}
	otherwise := "ask what it says"
	if automatic {
		otherwise = "say so"
	}
	return quotation("Attached: "+strings.Join(said, ", ")) + "\n\n" + only + ". To read " + one + ", save it with " + strings.Join(calls, " or ") +
		" and open it. If you can't, " + otherwise + " rather than guess."
}

// replyCall is the call that answers a message, and fileCall the one that
// saves a file of it.
func replyCall(message string) string {
	return fmt.Sprintf("call %s {\"message\": %q, \"text\": …}", OpReply, message)
}

func fileCall(message, id string) string {
	return fmt.Sprintf("call %s {\"message\": %q, \"file_id\": %q, \"save_to\": …}", OpFile, message, id)
}

// DescribeEvents says what a thread's messages are to a person reading work's
// history.
func (x *Extension) DescribeEvents(_ context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	out := map[domain.ID]extension.EventDescription{}
	for _, e := range events {
		if d, ok := DescribeEvent(work, e); ok {
			out[e.ID] = d
		}
	}
	return out, nil
}

// DescribeEvent describes one message in work's history.
func DescribeEvent(work domain.Work, e domain.Event) (extension.EventDescription, bool) {
	p, ok := payloadOf(e)
	if !ok {
		return extension.EventDescription{}, false
	}
	who := p.From.Name
	if who == "" {
		who = p.From.Address
	}
	d := extension.EventDescription{Speaker: extension.SpeakerPerson, Author: extension.Clip(who, extension.MaxEventAuthor), Summary: "replied by email"}
	switch {
	case p.Agent != nil && p.Agent.Work == string(work.ID):
		d.Speaker, d.Author = extension.SpeakerWork, ""
		if p.Detail != "" {
			d.Summary = "replied by email, which may not have been sent"
		}
	case e.Type != TypeMessageHuman:
		d.Speaker, d.Summary = extension.SpeakerOther, "sent automatic mail"
	case !p.Heard:
		d.Speaker, d.Summary = extension.SpeakerOther, "wrote by email, and wasn't heard ("+strings.ReplaceAll(p.Reason, "_", " ")+")"
	case p.First:
		d.Summary = "wrote by email"
	}
	body := p.Text
	for _, f := range p.Files {
		body += "\n\nFile: " + f.Name
	}
	d.Text = extension.ClipText(body, extension.MaxEventText)
	return d, true
}
