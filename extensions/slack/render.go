package slack

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// RenderEvent renders one Slack Event the way an agent reads it at the start
// of a turn, with the tool that answers it. ok is false for Events this
// extension does not own; the host falls back to the generic renderer.
func RenderEvent(e domain.Event) (string, bool) {
	return renderEvent(e, func() string { return "" })
}

// renderEvent is RenderEvent given why no file can be read, "" when some may
// be; it is asked only of a message with files.
func renderEvent(e domain.Event, unreadable func() string) (string, bool) {
	switch e.Type {
	case TypeMessageHuman, TypeMessageAgent, TypeMessageBot, TypeMessageDeleted:
		var p MessagePayload
		if e.Data.Schema != SchemaMessage || json.Unmarshal(e.Data.Data, &p) != nil {
			return "", false
		}
		if p.Deleted {
			return "### A message in the thread was deleted", true
		}
		where := "Reply in the thread"
		if p.Root {
			where = "Message starting the thread"
		}
		who := author(p)
		if p.Agent != nil {
			who += " (an agent)"
		}
		if p.External {
			who += ", who is outside your organisation"
		}
		at := ""
		if t, ok := TSTime(p.TS); ok {
			at = t.Format(time.RFC3339)
		}
		edited := ""
		if p.Edited != "" {
			edited = ", edited"
		}
		text := strings.TrimSpace(p.Text)
		if len(p.Files) > 0 {
			names := make([]string, 0, len(p.Files))
			for _, f := range p.Files {
				names = append(names, fileName(f))
			}
			text += "\n\n(Files: " + strings.Join(names, ", ") + ")"
		}
		if p.External {
			text = quoted(text)
		}
		if len(p.Files) > 0 {
			text += "\n\n" + filesNote(p, unreadable)
		}
		return fmt.Sprintf("### %s by %s (%s%s; reply with `%s`)\n%s", where, who, at, edited, replyCall(p.Thread), text), true
	case TypeMessageRemoved:
		return "### A message in the thread was deleted", true
	}
	return "", false
}

// filesNote tells the agent that it sees no more of a message's files than
// their names, and how to read them or why it can't, and which files Slack
// can't find. unreadable is as for renderEvent, asked only for a file Slack may
// still have.
func filesNote(p MessagePayload, unreadable func() string) string {
	var calls []string
	for _, f := range p.Files {
		if !f.NotFound {
			calls = append(calls, "`"+fileCall(p.Thread, f.ID)+"`")
		}
	}
	lost, which := "", "the file"
	if len(p.Files) > 1 {
		which = "one of the files"
	}
	switch n := len(p.Files) - len(calls); {
	case n == 1:
		lost = "Slack no longer has " + which + ", or the app can't see it: it may have been deleted. If you need it, ask for it again."
	case n > 1:
		lost = fmt.Sprintf("Slack no longer has %d of the files, or the app can't see them: they may have been deleted. If you need them, ask for them again.", n)
	}
	if len(calls) == 0 {
		return lost
	}
	if lost != "" {
		lost = "\n\n" + lost
	}
	only, one, them := "You see only the file's name", "it", "it shows"
	if len(calls) > 1 {
		only, one, them = "You see only the files' names", "one", "they show"
	}
	if why := unreadable(); why != "" {
		return only + ", and can't read more: " + why + ". Ask what " + them + " rather than guess." + lost
	}
	return only + ". To read " + one + ", save it with " + strings.Join(calls, " or ") + " and open it. If you can't, ask what it shows rather than guess." + lost
}

// fileName is what a message's file goes by: a push from a channel shared with
// another workspace may leave the name out, and Slack does for a file it can't
// find.
func fileName(f File) string {
	switch {
	case f.Name != "":
		return f.Name
	case f.NotFound:
		return "a file Slack can't find"
	}
	return "a file with no name given"
}

// replyCall is the call that answers in a thread. It names the thread: a
// Work may hold several, and a turn have messages from more than one.
func replyCall(thread string) string {
	return fmt.Sprintf("call %s {\"thread_ts\": %q, \"text\": …}", OpReply, thread)
}
