package claudecode

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// PluginName is the plugin the playbooks are loaded as, and so the prefix of
// their skills: a turn starts with /open-conduit:<playbook> <args>.
const PluginName = "open-conduit"

// Renderer turns accepted Events into the markdown a turn reads. The default
// is RenderEvents; an extension that owns a payload schema may supply a
// richer one through Options.
type Renderer func([]domain.Event) string

var firstNumber = regexp.MustCompile(`\d+`)

// expand fills the playbook's argument template: {key} is the
// Work's first correlation key other than its lineage key (domain.SubjectKey), {number} the first number in it (the key when
// it has none) and {work} the Work ID.
func expand(template string, w domain.Work) string {
	key := ""
	if k, ok := domain.SubjectKey(w.CorrelationKeys); ok {
		key = k.ExternalID
	}
	return fill(template, key, w.ID)
}

func fill(template, key string, work domain.ID) string {
	number := firstNumber.FindString(key)
	if number == "" {
		number = key
	}
	return strings.NewReplacer("{key}", key, "{number}", number, "{work}", string(work)).Replace(template)
}

// branch is the workspace branch w asks for. Its {key} is the item w is on
// (extension.ItemOf), so all Work on one item shares the branch.
func (c Config) branch(w domain.Work) string { return fill(c.Branch, extension.ItemOf(w), w.ID) }

// turnKind is how a turn starts: a session's first, a handoff to a fresh
// session, or one more turn on events since the last.
type turnKind string

const (
	kindStart   turnKind = "start"
	kindEvents  turnKind = "events"
	kindHandoff turnKind = "handoff"
)

// body composes the args and body of a turn.
func body(kind turnKind, args, note string, events string) (string, string) {
	switch kind {
	case kindHandoff:
		return strings.TrimSpace(args + " handoff"), "## Handoff from your last session\n\n" + strings.TrimSpace(note) + "\n\n## Since your last turn\n\n" + events
	case kindStart:
		if events == "" {
			return args, ""
		}
		return args, "## Already waiting\n\n" + events
	}
	return strings.TrimSpace(args + " events"), "## Since your last turn\n\n" + events
}

// cutOffNote tells a turn that resumes its session that the turn before it
// failed with taken in the session, which core presents to no later attempt;
// "" when it didn't. The retry's own Event says nothing of them, and claude
// closes a message left without an answer with a "No response requested." of
// its own, so without this an agent may well take them for dealt with (#1572).
// A turn that its time limit ended has a note of its own (renderTurnLimit).
func cutOffNote(taken, inputs []domain.Event) string {
	if len(taken) == 0 || slices.ContainsFunc(inputs, func(e domain.Event) bool { return e.Type == domain.TypeExecutionTimeout }) {
		return ""
	}
	return "## Your last turn was cut off\n\n" +
		"It failed before it was done, and nobody will send you its message again. " +
		"Look back at that message in this session, whatever the reply after it says. " +
		"Do what it still needs, and carry on from anything you had already done."
}

// prompt is the first user message: the playbook skill with its arguments,
// then the body.
func prompt(playbook, args, body string) string {
	if playbook == "-" || playbook == "" {
		return strings.TrimSpace(args + "\n\n" + body)
	}
	text := "/" + PluginName + ":" + playbook
	if args != "" {
		text += " " + args
	}
	if body != "" {
		text += "\n\n" + body
	}
	return text
}

// dryRunPrompt wraps a turn's prompt for a dry run: the agent
// is told to do nothing and call no tools.
func dryRunPrompt(text string, structured bool) string {
	end := "End with a one-line summary."
	if structured {
		end = `End with state=review and summary="dry run".`
	}
	return "This is an Open Conduit dry run: do nothing and call no tools. The real prompt would have been:\n\n" + text + "\n\n" + end
}

// interjection is an Event handed to a turn that is already running.
func interjection(render Renderer, e domain.Event) string {
	return "## Arrived during this turn\n\nThis came in while you were working. Take it into account now, in this turn, as you would the events at the start of one.\n\n" + render([]domain.Event{e})
}

// RenderEvents is the generic renderer. It knows no service schema: it reads
// the common fields many payloads carry (author, kind, number, path, line,
// state, url, title, body or text) and otherwise shows the compact payload.
func RenderEvents(events []domain.Event) string {
	parts := make([]string, 0, len(events))
	for _, e := range events {
		parts = append(parts, renderEvent(e))
	}
	return strings.Join(parts, "\n\n")
}

func renderEvent(e domain.Event) string {
	switch e.Type {
	case domain.TypeExecutionTimeout:
		return renderTurnLimit(e)
	case domain.TypeResourceAsked:
		// How that went is told with the workspace (extension.Resource.AskNote).
		return "### You asked for your workspace"
	case domain.TypeResourceSettled:
		if note := extension.SettledNote(e); note != "" {
			return note
		}
	case domain.TypeInputFailed:
		if note := extension.InputFailedNote(e); note != "" {
			return note
		}
	case domain.TypeChildEnded:
		return renderChildEnded(e)
	case domain.TypeChildReported:
		return renderChildReported(e)
	case "core.work.created":
		if out, ok := renderAsked(e); ok {
			return out
		}
	}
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

// AdditionsDir is where a project keeps additions to a playbook, in its
// checkout: <dir>/<playbook>.md.
const AdditionsDir = ".open-conduit/playbooks"

// maxAdditions is the most of a project's additions a turn is given.
const maxAdditions = 128 << 10

// projectAdditions reads a project's additions to a playbook from the turn's
// working directory, without any frontmatter; empty when it has none. They
// only ever add to the built-in playbook, never replace it.
func projectAdditions(root, playbook string) string {
	if playbook == "" || playbook == "-" || root == "" {
		return ""
	}
	name := additionsFile(playbook)
	data, err := extension.ReadWorkspaceFile(root, name, maxAdditions)
	if errors.Is(err, extension.ErrFileTooLarge) {
		return fmt.Sprintf("(Not loaded: %s is over the limit of %d KiB.)", name, maxAdditions>>10)
	}
	if err != nil {
		return ""
	}
	return parseAdditions(string(data))
}

// additionsFile is a playbook's additions, relative to the checkout.
func additionsFile(playbook string) string {
	return filepath.ToSlash(filepath.Join(AdditionsDir, playbook+".md"))
}

// siteAdditions are a playbook's additions as the provider read them from
// a workspace at a site (extension.Resource.Files), which the host can't
// read itself.
func siteAdditions(files map[string]string, playbook string) string {
	if playbook == "" || playbook == "-" {
		return ""
	}
	data, ok := files[additionsFile(playbook)]
	if !ok {
		return ""
	}
	return parseAdditions(data)
}

// parseAdditions drops an additions file's frontmatter.
func parseAdditions(data string) string {
	text := strings.ReplaceAll(data, "\r\n", "\n")
	if strings.HasPrefix(text, "---\n") {
		if i := strings.Index(text[4:], "\n---\n"); i >= 0 {
			text = text[4+i+5:]
		}
	}
	return strings.TrimSpace(text)
}

// withAdditions adds a project's additions to a turn's message.
func withAdditions(body, extra string) string {
	if extra == "" {
		return body
	}
	add := "## This project's additions to the playbook\n\nFollow these as well as the playbook. They add to its steps and never replace them.\n\n" + extra
	if body == "" {
		return add
	}
	return body + "\n\n" + add
}

// renderChildEnded gives the agent the answer of the child Work it asked
// for: which one ended, how, and its result in full.
func renderChildEnded(e domain.Event) string {
	var c domain.ChildEnded
	_ = json.Unmarshal(e.Data.Data, &c)
	out := "### The " + c.Kind + " Work you asked for (" + c.Work + ") ended: " + string(c.State)
	if c.Summary != "" {
		out += "\nSummary: " + strings.TrimSpace(c.Summary)
	}
	if len(c.Result) == 0 {
		return out + "\n\nIt returned no result."
	}
	var text string
	if json.Unmarshal(c.Result, &text) != nil {
		text = string(c.Result)
	}
	return out + "\n\nIts result:\n\n" + strings.TrimSpace(text)
}

// renderChildReported gives the agent the answer a child Work it asked
// for reported while staying open: which one, the status its turn ended
// in, and its result in full.
func renderChildReported(e domain.Event) string {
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
	var text string
	if json.Unmarshal(c.Result, &text) != nil {
		text = string(c.Result)
	}
	return out + "\n\nIts result:\n\n" + strings.TrimSpace(text)
}

// renderAsked shows Work's first turn what it was asked: its kind and the
// task its creation's context carries, from whoever started it (an operator,
// for Work made through the management API, else the agent that asked for a
// child). ok is false for Work nobody asked for, such as a successor.
func renderAsked(e domain.Event) (string, bool) {
	var c struct {
		ParentID domain.ID
		Kind     string
		Context  *domain.Payload
	}
	if json.Unmarshal(e.Data.Data, &c) != nil {
		return "", false
	}
	var out string
	switch {
	case e.Source == extension.ManualSource && c.Kind != "":
		out = "### An operator started this " + c.Kind + " Work"
	case c.ParentID != "":
		out = "### Another agent asked for this " + c.Kind + " Work"
	default:
		return "", false
	}
	if c.Context == nil || len(c.Context.Data) == 0 {
		return out + "\n\nIt gave no task.", true
	}
	return out + ". The task:\n\n" + askedTask(c.Context.Data), true
}

// askedTask is the task a creation's context carries: its task, else its
// body or text, under its title when it has one; a title alone; else the
// context as it is.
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

// renderTurnLimit tells the agent its last turn was cut off at its time
// limit, so it can pick up where it left off.
func renderTurnLimit(e domain.Event) string {
	var p domain.ExecutionTimeout
	_ = json.Unmarshal(e.Data.Data, &p)
	limit := "its time limit"
	if p.TimeoutSeconds > 0 {
		limit += " of " + spell(time.Duration(p.TimeoutSeconds)*time.Second)
	}
	return "### Your last turn ended at its time limit\nYour last turn ran for " + limit + " and was stopped partway through, perhaps in the middle of a command. Nothing failed. See where it got to (the workspace, anything it had started) and carry on from there. If your toolbelt lists `" + OpTaskStart + "`, run a single step that takes long as a task, which outlives the turn."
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

// payloadClip is the most of a payload's remaining JSON a turn shows.
const payloadClip = 2000

// unshown is the rest of a payload without a body or text, beyond the fields
// renderEvent has already worded (shown), as compact JSON with each value's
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
	return truncate(text, payloadClip) + fmt.Sprintf("\n\n(clipped: the payload has %d bytes)", len(text))
}
