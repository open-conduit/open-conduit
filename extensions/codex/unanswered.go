package codex

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// Codex can end a turn with a tool call still unanswered (#1482). It runs a
// model's calls inside a script, and after 30 seconds tells the model that the
// script is still running and lets it carry on, or finish. Its MCP server goes
// when it exits, and the call with it. A call waits that long whenever the
// daemon is being restarted, so a turn could end saying it had set a wait that
// was never made, with nothing to wake its Work.
//
// The host can't see such a call, which may never have reached it. Codex's
// events show it: one that started and didn't complete. So the turn fails,
// however well it says it went, and the runtime tries it again. The next turn
// is told which calls had no answer. This is done where a segment is finished
// and not in its driver, so that no process is kept to wait for the daemon: a
// segment is only finished by one that is back.

// toolCall is a call an agent made to its toolbelt.
type toolCall struct {
	// Name is the operation, or the MCP tool for one of the toolbelt's own.
	Name string `json:"name"`
	// Input is its input as JSON text, cut at maxCallInput.
	Input string `json:"input,omitempty"`
}

// maxCallInput is the most of a call's input the next turn is shown. The
// thread it resumes has the whole of it.
const maxCallInput = 8000

// newToolCall is a call of the MCP tool with arguments. The toolbelt's `call`
// is named for the operation it was asked for.
func newToolCall(tool string, arguments json.RawMessage) toolCall {
	name, input := tool, arguments
	if tool == "call" {
		var in struct {
			Operation string          `json:"operation"`
			Input     json.RawMessage `json:"input"`
		}
		if json.Unmarshal(arguments, &in) == nil && in.Operation != "" {
			name, input = in.Operation, in.Input
		}
	}
	var line bytes.Buffer
	if json.Compact(&line, input) != nil || line.String() == "null" {
		line.Reset()
	}
	return toolCall{Name: name, Input: truncate(line.String(), maxCallInput)}
}

// openCalls are the calls a turn has made and not had an answer to, in the
// order it made them.
type openCalls struct {
	ids   []string
	calls []toolCall
}

func (o *openCalls) made(id string, c toolCall) {
	o.ids, o.calls = append(o.ids, id), append(o.calls, c)
}

func (o *openCalls) answered(id string) {
	if i := slices.Index(o.ids, id); i >= 0 {
		o.ids, o.calls = slices.Delete(o.ids, i, i+1), slices.Delete(o.calls, i, i+1)
	}
}

// drop ends the turn, giving the calls it left.
func (o *openCalls) drop() []toolCall {
	left := o.calls
	*o = openCalls{}
	return left
}

// callNames names each operation once: "github.wait", "a and b", "a, b and c".
func callNames(calls []toolCall) string {
	var names []string
	for _, c := range calls {
		if !slices.Contains(names, c.Name) {
			names = append(names, c.Name)
		}
	}
	last := len(names) - 1
	if last < 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// unansweredNote tells a turn of the calls an earlier one ended without an
// answer to; "" for none. No wait is among those carried out: the Work would
// have parked on it, and this turn would be the wake.
func unansweredNote(calls []toolCall) string {
	if len(calls) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Your last turn ended before these calls were answered\n\n```\n")
	for _, c := range calls {
		b.WriteString(strings.TrimSpace(c.Name+" "+c.Input) + "\n")
	}
	b.WriteString("```\n\n" +
		"Ending the turn dropped them, so don't take what you said then about them as done. " +
		"If one was to wait for something, no wait was set: make it again, unless you no longer need it. " +
		"Any other may have been carried out all the same: look first at whether it was, and make it again only if it wasn't.\n\n" +
		"When a call is slow to answer, stay with it until the answer comes. A call can take several minutes while Open Conduit restarts.\n\n" +
		"Then carry on from where that turn left off, without repeating what it did.")
	return b.String()
}
