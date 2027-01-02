package extension

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// RenderFunc is an Event in the words of the extension that owns its family,
// false when none has any for it. Each run is given one (RunRequest.Render).
type RenderFunc func(ctx context.Context, e domain.Event) (string, bool)

// renderTimeout is how long an Event's owner has to word it.
const renderTimeout = 5 * time.Second

// RenderEvent is an Event as an agent reads it, in Markdown: in the words of the
// extension that owns it, which own asks, else in general ones. Only the owner
// knows what an agent needs to be told of its Event, such as who wrote a message
// and how to open the file that came with it, so the general words are had only
// by asking it first. An executor that used them alone left all that out
// (#1891). A nil own is for a run whose host has no extensions to ask.
//
// In general words, the host's own Events that carry something for the agent (its
// task, the answer of Work it handed over, a turn cut off) are told in words and
// in full. Any other Event is read by the common fields many payloads carry
// (author, kind, number, path, line, state, url, title, body or text), and
// otherwise shows the rest of its payload as compact JSON, clipped.
//
// Every bundled executor for agents words Events with it, so an Event the host
// adds is worded here once. When each had a copy, one gave its agents a long
// task whole and the others cut it (#1781).
func RenderEvent(ctx context.Context, own RenderFunc, e domain.Event) string {
	if own != nil {
		ctx, cancel := context.WithTimeout(ctx, renderTimeout)
		defer cancel()
		if text, ok := own(ctx, e); ok {
			return text
		}
	}
	if note := hostNote(e); note != "" {
		return note
	}
	return renderFields(e)
}

// hostNote is one of the host's own Events in words, "" for any other, and for
// one that has nothing to say in words.
func hostNote(e domain.Event) string {
	switch e.Type {
	case domain.TypeExecutionTimeout:
		return turnLimitNote(e)
	case domain.TypeResourceAsked:
		// How that went is told with the workspace (Resource.AskNote).
		return "### You asked for your workspace"
	case domain.TypeResourceSettled:
		return SettledNote(e)
	case domain.TypeInputFailed:
		return InputFailedNote(e)
	case domain.TypeSourceUnheard:
		return SourceUnheardNote(e)
	case domain.TypeChildEnded:
		return childEndedNote(e)
	case domain.TypeChildReported:
		return childReportedNote(e)
	case domain.TypeChildFailed:
		return childFailedNote(e)
	case "core.work.created":
		return askedNote(e)
	}
	return ""
}

// turnLimitNote tells the agent its last turn was cut off at its time limit, so
// it can pick up where it left off.
func turnLimitNote(e domain.Event) string {
	var p domain.ExecutionTimeout
	_ = json.Unmarshal(e.Data.Data, &p)
	limit := "its time limit"
	if p.TimeoutSeconds > 0 {
		limit += " of " + spell(time.Duration(p.TimeoutSeconds)*time.Second)
	}
	return "### Your last turn ended at its time limit\nYour last turn ran for " + limit + " and was stopped partway through, perhaps in the middle of a command. Nothing failed. See where it got to (the workspace, anything it had started) and carry on from there."
}

// spell is a time limit in words: "1 hour", "90 minutes", "45s".
func spell(d time.Duration) string {
	unit := func(n int64, word string) string {
		if n == 1 {
			return "1 " + word
		}
		return fmt.Sprintf("%d %ss", n, word)
	}
	switch {
	case d%time.Hour == 0:
		return unit(int64(d/time.Hour), "hour")
	case d%time.Minute == 0:
		return unit(int64(d/time.Minute), "minute")
	}
	return d.String()
}

// childEndedNote gives the agent the answer of the child Work it asked for:
// which one ended, how, and its result in full.
func childEndedNote(e domain.Event) string {
	var c domain.ChildEnded
	_ = json.Unmarshal(e.Data.Data, &c)
	out := "### The " + c.Kind + " Work you asked for (" + c.Work + ") ended: " + string(c.State)
	if c.Summary != "" {
		out += "\nSummary: " + strings.TrimSpace(c.Summary)
	}
	if len(c.Result) == 0 {
		return out + "\n\nIt returned no result."
	}
	return out + "\n\nIts result:\n\n" + resultText(c.Result)
}

// childReportedNote gives the agent the answer a child Work it asked for
// reported while staying open: which one, the status its turn ended in, and its
// result in full.
func childReportedNote(e domain.Event) string {
	var c domain.ChildReported
	_ = json.Unmarshal(e.Data.Data, &c)
	out := "### The " + c.Kind + " Work you asked for (" + c.Work + ") reported"
	if c.Status != "" {
		out += " (" + c.Status + ")"
	}
	out += " and is still open: it can report again or end later"
	if c.Summary != "" {
		out += "\nSummary: " + strings.TrimSpace(c.Summary)
	}
	return out + "\n\nIts result:\n\n" + resultText(c.Result)
}

// childFailedNote tells the agent that the run of a child Work it asked for
// failed and won't be tried again by itself: which one, what went wrong, and
// that it is still open, so its answer may yet come.
func childFailedNote(e domain.Event) string {
	var c domain.ChildFailed
	_ = json.Unmarshal(e.Data.Data, &c)
	out := "### The " + c.Kind + " Work you asked for (" + c.Work + ") failed, and won't be tried again by itself"
	if c.Summary != "" {
		out += "\nSummary: " + strings.TrimSpace(c.Summary)
	}
	return out + "\n\nThis gives you no result. The Work is still open: if somebody retries it, you hear its answer or its end as usual, but don't count on that."
}

// resultText is a child's result as text: a string's own words, anything else
// as its JSON.
func resultText(result json.RawMessage) string {
	var text string
	if json.Unmarshal(result, &text) != nil {
		text = string(result)
	}
	return strings.TrimSpace(text)
}

// askedNote shows Work's first turn what it was asked: its kind and the task its
// creation's context carries, from whoever started it (an operator, for Work
// made through the management API, else the agent that asked for a child). It is
// "" for Work nobody asked for, such as a successor.
func askedNote(e domain.Event) string {
	var c struct {
		ParentID domain.ID
		Kind     string
		Context  *domain.Payload
	}
	if json.Unmarshal(e.Data.Data, &c) != nil {
		return ""
	}
	var out string
	switch {
	case e.Source == ManualSource && c.Kind != "":
		out = "### An operator started this " + c.Kind + " Work"
	case c.ParentID != "":
		out = "### Another agent asked for this " + c.Kind + " Work"
	default:
		return ""
	}
	if c.Context == nil || len(c.Context.Data) == 0 {
		return out + "\n\nIt gave no task."
	}
	return out + ". The task:\n\n" + askedTask(c.Context.Data)
}

// askedTask is the task a creation's context carries: its task, else its body or
// text, under its title when it has one; a title alone; else the context as it
// is.
func askedTask(data []byte) string {
	var fields map[string]any
	if json.Unmarshal(data, &fields) == nil {
		title, _ := fields["title"].(string)
		title = strings.TrimSpace(title)
		for _, k := range []string{"task", "body", "text"} {
			if v, ok := fields[k].(string); ok && strings.TrimSpace(v) != "" {
				if title != "" {
					return "Title: " + title + "\n\n" + strings.TrimSpace(v)
				}
				return strings.TrimSpace(v)
			}
		}
		if title != "" {
			return title
		}
	}
	return strings.TrimSpace(string(data))
}

// renderFields is an Event whose schema isn't known here: a heading of the
// common fields it has, then its body or text, else the rest of its payload.
func renderFields(e domain.Event) string {
	var m map[string]any
	_ = json.Unmarshal(e.Data.Data, &m)
	shown := map[string]bool{}
	str := func(k string) string {
		v := ""
		switch x := m[k].(type) {
		case string:
			v = strings.TrimSpace(x)
		case float64:
			if x != 0 {
				v = fmt.Sprintf("%v", x)
			}
		}
		if v != "" {
			shown[k] = true
		}
		return v
	}
	head := "### " + e.Type
	if kind := str("kind"); kind != "" {
		head += " (" + kind + ")"
	}
	if n := str("number"); n != "" {
		head += " #" + n
	}
	if path := str("path"); path != "" {
		head += " at " + path
		if line := str("line"); line != "" {
			head += ":" + line
		}
	}
	if author := str("author"); author != "" {
		head += " by " + author
	}
	at := e.OccurredAt
	if at.IsZero() {
		at = e.ReceivedAt
	}
	if !at.IsZero() {
		head += " (" + at.UTC().Format(time.RFC3339) + ")"
	}
	lines := []string{head}
	if state := str("state"); state != "" {
		lines = append(lines, "State: "+state)
	}
	if title := str("title"); title != "" {
		lines = append(lines, "Title: "+title)
	}
	if url := str("url"); url != "" {
		lines = append(lines, url)
	}
	text := str("body")
	if text == "" {
		text = str("text")
	}
	if text == "" {
		text = unshown(e.Data.Data, shown)
	}
	out := strings.Join(lines, "\n")
	if text != "" {
		out += "\n\n" + text
	}
	return out
}

// payloadClip is the most of a payload's remaining JSON a turn shows.
const payloadClip = 2000

// unshown is the rest of a payload without a body or text, beyond the fields
// renderFields has already worded (shown), as compact JSON with each value's
// exact bytes, so an Event whose schema no renderer knows still reaches the
// turn with its data (#574). A common field the heading couldn't word (an
// object author, a line without a path) stays in. A payload that isn't an
// object is shown as it is. Either is clipped, and says so. It is empty when
// nothing is left.
func unshown(raw []byte, shown map[string]bool) string {
	if t := strings.TrimSpace(string(raw)); t == "" || t == "null" {
		return ""
	}
	text := string(raw)
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil {
		for k := range shown {
			delete(fields, k)
		}
		if len(fields) == 0 {
			return ""
		}
		var rest strings.Builder
		enc := json.NewEncoder(&rest)
		enc.SetEscapeHTML(false)
		if enc.Encode(fields) != nil {
			return ""
		}
		text = strings.TrimSpace(rest.String())
	}
	if len(text) <= payloadClip {
		return text
	}
	return ClipText(text, payloadClip) + fmt.Sprintf("\n\n(clipped: the payload has %d bytes)", len(text))
}
