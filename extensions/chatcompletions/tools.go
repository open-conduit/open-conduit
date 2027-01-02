package chatcompletions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Toolbelt is the toolbelt surface the executor uses (*client.Client over
// the execution's endpoint).
type Toolbelt interface {
	ToolbeltGuide(context.Context) (client.ToolbeltGuide, error)
	ToolbeltCall(context.Context, client.ToolCall) (client.ToolResult, error)
	OpenToolbeltFile(ctx context.Context, id string) (io.ReadCloser, error)
}

// toolset is the attempt's tools: one per granted operation the binding
// offers, by the function name the model calls it with.
type toolset struct {
	tools []Tool
	ops   map[string]string // function name → operation
	// answers are the Event types each operation offered answers, by its name
	// (extension.Operation.Answers).
	answers map[string][]string
	// system is the system message: what the toolbelt is, then the
	// guidance of the granted operations.
	system string
}

// systemBase opens every conversation's system message. An agent on a CLI knows
// what becomes of its text; a bare model takes it for its answer, as in a chat.
const systemBase = "You are working on a task for Open Conduit. Your tools are the operations of its toolbelt for this task: call them to read and change things. Only a tool call reaches anyone: text you write outside one is sent to nobody, so send whatever a person should read with the tool for it. End every turn with exactly one call to declare_outcome, or to wait when the task can't go on until something happens."

// fallbackBuiltins are the builtins offered when the daemon names no
// granted operations (an older one): those every agent binding is granted.
var fallbackBuiltins = []string{extension.ReadContext, extension.Wait, extension.DeclareOutcome}

// functionName is the shape every provider accepts for a function name.
var functionName = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// buildTools lists the attempt's tools from what the token is granted: the
// builtins (wait and declare_outcome whenever granted, others as the
// binding's operations offer them) and each granted operation the binding
// offers, typed from its input schema when it declares one.
func buildTools(guide client.ToolbeltGuide, c Config) toolset {
	ts := toolset{ops: map[string]string{}, answers: map[string][]string{}}
	granted := guide.Granted
	if granted == nil {
		// An older daemon names no grant: the described operations and
		// the builtins every agent binding has.
		granted = slices.Clone(fallbackBuiltins)
		for _, op := range guide.Operations {
			granted = append(granted, op.Name)
		}
	}
	docs := map[string]client.OperationDoc{}
	for _, op := range guide.Operations {
		docs[op.Name] = op
	}
	add := func(op, description string, params json.RawMessage) {
		name := functionName.ReplaceAllString(strings.ReplaceAll(op, ".", "_"), "_")
		if len(name) > 64 {
			name = name[:64]
		}
		for n := 2; ts.ops[name] != ""; n++ {
			suffix := fmt.Sprintf("_%d", n)
			base := name
			if len(base)+len(suffix) > 64 {
				base = base[:64-len(suffix)]
			}
			name = base + suffix
		}
		ts.ops[name] = op
		ts.tools = append(ts.tools, Tool{Type: "function", Function: FunctionDef{Name: name, Description: description, Parameters: params}})
	}
	for _, op := range builtinOrder {
		if !slices.Contains(granted, op) {
			continue
		}
		if op != extension.Wait && op != extension.DeclareOutcome && !c.offers(op) {
			continue
		}
		b := builtinTools[op]
		add(op, b.description, b.parameters)
	}
	files := false
	for _, name := range granted {
		if extension.BuiltinOperation(name) || !c.offers(name) {
			continue
		}
		op := docs[name]
		description := op.Summary
		if description == "" {
			description = "The toolbelt operation " + name + "."
		}
		params, saves := withoutDisk(objectSchema(op.Input))
		files = files || saves
		add(name, description, params)
		if len(op.Answers) > 0 {
			ts.answers[name] = op.Answers
		}
	}
	parts := []string{systemBase}
	if files {
		parts = append(parts, filesNote)
	}
	parts = append(parts, guide.Guidance...)
	ts.system = strings.Join(parts, "\n\n")
	return ts
}

// function is the function a model means by name: a function's own name, or
// the operation's, which is what guidance and playbooks call it. A name that is
// neither comes back as it is.
func (ts toolset) function(name string) string {
	if ts.ops[name] != "" {
		return name
	}
	for fn, op := range ts.ops {
		if op == name {
			return fn
		}
	}
	return name
}

// answering are the functions that answer an Event of one of types, in the
// order the model is offered them.
func (ts toolset) answering(types []string) (out []string) {
	for _, t := range ts.tools {
		if slices.ContainsFunc(ts.answers[ts.ops[t.Function.Name]], func(typ string) bool { return slices.Contains(types, typ) }) {
			out = append(out, t.Function.Name)
		}
	}
	return out
}

// objectSchema is an operation's input schema as function parameters,
// which must be an object: an empty one for none.
func objectSchema(raw json.RawMessage) json.RawMessage {
	var probe struct {
		Type json.RawMessage `json:"type"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &probe) != nil || string(probe.Type) != `"object"` {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
}

type builtinTool struct {
	description string
	parameters  json.RawMessage
}

var builtinOrder = []string{extension.ReadContext, extension.Emit, extension.CreateWork, extension.CancelWork, extension.Wait, extension.DeclareOutcome}

func schema(v map[string]any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

var (
	payloadSchema = map[string]any{"type": "object", "description": "A payload: {schema, data}.", "properties": map[string]any{
		"schema": map[string]any{"type": "string"}, "data": map[string]any{"description": "Any JSON value."},
	}}
	keySchema = map[string]any{"type": "object", "properties": map[string]any{
		"source": map[string]any{"type": "string"}, "external_id": map[string]any{"type": "string"},
	}, "required": []string{"source", "external_id"}}
)

// builtinTools are the builtins as this executor offers them: the wire
// inputs `os mcp` gives Claude Code, with the turn status wait and
// declare_outcome end a turn in, and declare_outcome's result, as fields of
// their own.
var builtinTools = map[string]builtinTool{
	extension.ReadContext: {"Read this Work's accumulated context.", schema(map[string]any{"type": "object", "properties": map[string]any{}})},
	extension.Emit: {"Emit a declared event for this Work.", schema(map[string]any{"type": "object", "properties": map[string]any{
		"type":            map[string]any{"type": "string"},
		"delivery_id":     map[string]any{"type": "string", "description": "Your stable identity for this event; emitting it again is deduplicated."},
		"data":            payloadSchema,
		"correlation_key": keySchema,
		"occurred_at":     map[string]any{"type": "string", "description": "RFC 3339."},
	}, "required": []string{"type", "delivery_id"}})},
	extension.CreateWork: {"Hand a task to another agent as child Work in this scope, of a kind your guidance lists. When it ends you receive a core.work.child.ended event with its result, and if it fails and won't be tried again by itself, a core.work.child.failed event; wait for them after this call, never before.", schema(map[string]any{"type": "object", "properties": map[string]any{
		"kind":             map[string]any{"type": "string", "description": "A kind of child Work your guidance lists; the host refuses any other."},
		"id":               map[string]any{"type": "string"},
		"correlation_keys": map[string]any{"type": "array", "items": keySchema, "description": "Keys of your own for the child, each held by one Work. A key whose source belongs to an extension, such as an issue's or a PR's, is refused. Usually left out."},
		"context":          payloadSchema,
	}, "required": []string{"kind"}})},
	extension.CancelWork: {"Cancel child Work you asked for with create_work that hasn't ended yet, when you no longer need its answer.", schema(map[string]any{"type": "object", "properties": map[string]any{
		"work_id": map[string]any{"type": "string", "description": "The child Work's ID, as create_work returned it."},
		"reason":  map[string]any{"type": "string", "description": "Why you no longer need it, in a few words."},
	}, "required": []string{"work_id"}})},
	extension.Wait: {"Park this Work until an event matching the types and/or correlation keys arrives, or the timeout passes, whichever comes first. To wait for a time alone, give timeout_seconds and leave match out; with neither, the call is refused. It ends your turn: make every other call first.", schema(map[string]any{"type": "object", "properties": map[string]any{
		"match": map[string]any{"type": "object", "description": "The events that end the wait. Leave it out to wait for a time alone.", "properties": map[string]any{
			"types": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exact event types, such as operator.reply: any one of them ends the wait. No wildcards: \"*\" is refused. With keys and no types, any event on those keys ends it."},
			"keys":  map[string]any{"type": "array", "items": keySchema, "description": "Correlation keys this Work owns; every one it owns if omitted."},
		}},
		"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 31536000, "description": "End the wait after this many seconds if no event has ended it. Enough by itself, without match."},
		"description":     map[string]any{"type": "string", "description": "What you are waiting for, in a few words (\"a reply in the thread\"). Shown to operators."},
		"status":          map[string]any{"type": "string", "description": "The status your instructions ask a turn to end in, if they name one (for example help, when you asked a person something): a lower-case word. Waiting ends the turn, so give it here."},
	}})},
	extension.DeclareOutcome: {"End your turn and say how it ended: completed (the task is done), handoff (you've done what you can for now and hand back until something new arrives) or failed. Make every other call first.", schema(map[string]any{"type": "object", "properties": map[string]any{
		"kind":    map[string]any{"type": "string", "enum": []string{"completed", "handoff", "failed"}},
		"summary": map[string]any{"type": "string", "description": "What the turn did, in a sentence or two; it is also your note to yourself for the next turn."},
		"status":  map[string]any{"type": "string", "description": "The status your instructions ask a turn to end in, if they name one (for example review): a lower-case word."},
		"result":  map[string]any{"description": "What you hand back to whoever asked for this Work, when your instructions ask for a result: any JSON value."},
	}, "required": []string{"kind", "summary"}})},
}

// callFailed and callNotRun start the answer to a call that failed or that was
// never made. No other answer starts with them: what a call gave is JSON.
const (
	callFailed = "error: "
	callNotRun = "not run: "
)

// cutOff marks a call its attempt's end cut off, unanswered.
const cutOff = "cut_off"

// maybeRun answers a call an earlier attempt made or was making when it
// ended: the host may have run it, and a new attempt is a new execution,
// whose calls the host doesn't replay, so it isn't made again.
const maybeRun = "unknown: your last attempt ended while this call was in progress, so it may or may not have taken effect. Check (for example by reading what it would have changed) before making it again."

// badStatus answers a call whose turn status hasn't a status's shape.
const badStatus = callFailed + "status must be a lower-case word (letters, digits, - or _)"

// badKind answers a declare_outcome of no known kind. The host's own refusal
// doesn't say what was wrong, and a model left to guess does its last step again,
// such as a reply it has already posted.
const badKind = callFailed + "kind must be completed, handoff or failed; a word your instructions name, such as done, goes in status. Only this call needs making again: what you did before it stands."

// unseen answers a call that would end the turn when text came with it, which
// nobody would ever see: the model hears so while it can still send it.
const unseen = callNotRun + "nobody has seen the text you wrote with this call: only a tool call reaches anyone. If a person is waiting for it and none of your calls this turn sent it, send it now with the tool for it. If one did, don't send it again. Then make this call again."

// unanswered answers a call that would end the turn when nothing in it has
// answered the person whose message it is on, and there is no text to show for it:
// a small model that meant to reply has ended its turn on a summary that said it
// hadn't yet (#1960). Only the model knows whether they need an answer, so it is
// told once and then decides.
func unanswered(functions []string) string {
	return callNotRun + "someone wrote to you, and no call before this one has answered them. Your summary doesn't reach them. If they need an answer, send it now with " + strings.Join(functions, " or ") + ". If they don't, or a later call in the same reply has sent it, send nothing more. Then make this call again."
}

// callOutcome is what a tool call did to the turn: nothing, or ended it
// with a wait (the core wait, or any operation whose result parks the run)
// or a declared outcome.
type callOutcome struct {
	ended   string // "", extension.Wait or extension.DeclareOutcome
	kind    domain.OutcomeKind
	summary string
	status  string
	result  json.RawMessage
	// picture is an image the call handed back, to show the model.
	picture *picture
}

// requestID is a tool call's idempotency key: the Work, the turn (which
// never repeats, a fresh conversation included), the call's place in the
// conversation and its ID. The host replays a key only within one
// execution, so it protects a call retried within the attempt; a call an
// ended attempt cut off is never made again (see finishCalls).
func requestID(work domain.ID, turn, index int, id string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%s", work, turn, index, id)))
	return "chat-" + hex.EncodeToString(sum[:12])
}

// call performs one tool call through the toolbelt and returns the text the
// model sees and what it did to the turn. A refusal or failure is text the
// model reads, never an attempt failure.
func call(ctx context.Context, tb Toolbelt, ts toolset, tc ToolCall, key string) (string, callOutcome) {
	op, ok := ts.ops[tc.Function.Name]
	if !ok {
		return callFailed + fmt.Sprintf("there is no tool called %q", tc.Function.Name), callOutcome{}
	}
	args := map[string]json.RawMessage{}
	if a := strings.TrimSpace(tc.Function.Arguments); a != "" {
		if err := json.Unmarshal([]byte(a), &args); err != nil {
			return callFailed + "the arguments are not a JSON object (" + truncate(err.Error(), 200) + "); call it again with valid JSON arguments", callOutcome{}
		}
		if args == nil {
			args = map[string]json.RawMessage{}
		}
	}
	var out callOutcome
	request := client.ToolCall{Operation: op, RequestID: key}
	switch op {
	case extension.ReadContext:
	case extension.DeclareOutcome:
		var d struct {
			Kind    string `json:"kind"`
			Summary string `json:"summary"`
			Status  string `json:"status"`
		}
		raw, _ := json.Marshal(args)
		_ = json.Unmarshal(raw, &d)
		if d.Status != "" && !domain.ValidTurnStatus(d.Status) {
			return badStatus, callOutcome{}
		}
		out = callOutcome{ended: op, kind: domain.OutcomeKind(d.Kind), summary: d.Summary, status: d.Status}
		switch out.kind {
		case domain.OutcomeCompleted, domain.OutcomeHandoff, domain.OutcomeFailed:
		default:
			return badKind, callOutcome{}
		}
		if r, ok := args["result"]; ok && string(r) != "null" {
			out.result = r
		}
		// The status and result are the executor's to report (core.turn.v1
		// on its result); the host takes the kind and summary.
		wire, _ := json.Marshal(map[string]string{"kind": d.Kind, "summary": d.Summary})
		request.Input = wire
	case extension.Wait:
		var description, status string
		_ = json.Unmarshal(args["description"], &description)
		if raw, ok := args["status"]; ok {
			if json.Unmarshal(raw, &status) != nil || status != "" && !domain.ValidTurnStatus(status) {
				return badStatus, callOutcome{}
			}
		}
		out = callOutcome{ended: op, summary: description, status: status}
		// As for declare_outcome, the status is the executor's to report.
		delete(args, "status")
		request.Input, _ = json.Marshal(args)
	case extension.Emit, extension.CreateWork, extension.CancelWork:
		request.Input, _ = json.Marshal(args)
	default:
		raw, _ := json.Marshal(args)
		request.Input, _ = json.Marshal(map[string]json.RawMessage{"data": raw})
	}
	result, err := tb.ToolbeltCall(ctx, request)
	if err != nil {
		if ctx.Err() != nil {
			// Cut off by an interrupt or stop: the host may have run it,
			// so it isn't answered as failed (finishCalls says so).
			return "", callOutcome{ended: cutOff}
		}
		return callFailed + toolError(err), callOutcome{}
	}
	if result.Wait != nil && op != extension.DeclareOutcome {
		// The call parked the run, whichever operation made it (the core
		// wait or a package's): the host has released the run's authority,
		// so the turn ends here as it does on wait.
		out = callOutcome{ended: extension.Wait, summary: firstNonEmpty(out.summary, result.Wait.Description), status: out.status}
	}
	var shown any
	switch op {
	case extension.ReadContext:
		shown = result.Context
		if result.Context == nil {
			shown = client.Payload{}
		}
	case extension.Emit:
		shown = result.Event
	case extension.CreateWork, extension.CancelWork:
		shown = result.Work
	case extension.Wait:
		shown = result.Wait
	case extension.DeclareOutcome:
		shown = map[string]string{"declared": "ok"}
	default:
		shown = map[string]any{}
		if result.Output != nil {
			switch {
			case result.Output.Schema == extension.FileSchema:
				shown, out.picture = showFile(ctx, tb, tc.Function.Name, result.Output.Data)
				if ctx.Err() != nil {
					return "", callOutcome{ended: cutOff}
				}
			case len(result.Output.Data) > 0:
				shown = result.Output.Data
			default:
				shown = result.Output
			}
		}
		if result.Wait != nil {
			// The model sees the wait it is parked on, with any output.
			if result.Output != nil {
				shown = map[string]any{"output": shown, "wait": result.Wait}
			} else {
				shown = result.Wait
			}
		}
	}
	text, _ := json.Marshal(shown)
	return string(client.PlainJSON(text)), out
}

// toolError is what the model reads of a refused or failed call.
func toolError(err error) string {
	var api *client.Error
	switch {
	case errors.As(err, &api):
		return api.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer from the toolbelt in time; the operation may still finish"
	case errors.Is(err, client.ErrUnreachable):
		return "the toolbelt is unreachable"
	}
	return "the toolbelt call failed"
}
