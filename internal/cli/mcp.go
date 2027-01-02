package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// mcpProtocolVersion is the newest MCP revision this server speaks. A client
// asking for another revision gets this one back and decides (MCP version
// negotiation).
const mcpProtocolVersion = "2025-06-18"

var mcpVersions = map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true}

// mcpTool maps one MCP tool onto a toolbelt operation.
type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func object(props map[string]any, required ...string) map[string]any {
	props["request_id"] = map[string]any{"type": "string", "description": "Optional idempotency key: retrying with the same ID never repeats the effect."}
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var (
	payloadSchema = map[string]any{"type": "object", "description": "A payload: {schema, data}.", "properties": map[string]any{
		"schema": map[string]any{"type": "string", "description": "What the data is: a name with a namespace before a dot and no spaces, such as operator.task.v1. A media type such as text/plain is refused."},
		"data":   map[string]any{"description": "Any JSON value."},
	}}
	keySchema = map[string]any{"type": "object", "properties": map[string]any{
		"source": map[string]any{"type": "string"}, "external_id": map[string]any{"type": "string"},
	}, "required": []string{"source", "external_id"}}
)

// mcpTools are the builtin toolbelt operations, `call` for the operations
// extensions register and `guide`, which says what those are. Inputs are the
// toolbelt's own wire inputs, so MCP and the `os` CLI present one surface
// with one authority path.
var mcpTools = []mcpTool{
	guideTool,
	{Name: "read_context", Description: "Read this Work's accumulated context.", InputSchema: object(map[string]any{})},
	{Name: "emit", Description: "Emit a declared event for this Work.", InputSchema: object(map[string]any{
		"type":            map[string]any{"type": "string"},
		"delivery_id":     map[string]any{"type": "string", "description": "Your stable identity for this event; emitting it again is deduplicated."},
		"data":            payloadSchema,
		"correlation_key": keySchema,
		"occurred_at":     map[string]any{"type": "string", "description": "RFC 3339."},
	}, "type", "delivery_id")},
	{Name: "create_work", Description: "Hand a task to another agent as child Work in this scope, of a kind your grant lists. When it ends you receive a core.work.child.ended event with its result, and when it answers but keeps working, a core.work.child.reported event with its result; if it fails and won't be tried again by itself, a wait for either ends with a core.work.child.failed event. Wait for them after this call, never before.", InputSchema: object(map[string]any{
		"kind":             map[string]any{"type": "string", "description": "A kind of child Work your toolbelt guidance lists; the host refuses any other."},
		"id":               map[string]any{"type": "string"},
		"correlation_keys": map[string]any{"type": "array", "items": keySchema, "description": "Keys of your own for the child, each held by one Work. A key whose source belongs to an extension, such as an issue's or a PR's, is refused. Usually left out."},
		"context":          map[string]any{"type": "object", "description": "The task, as a payload: {schema, data}, for example {\"schema\": \"<kind>.v1\", \"data\": {\"task\": \"…\"}}.", "properties": payloadSchema["properties"]},
	}, "kind")},
	{Name: "cancel_work", Description: "Cancel child Work you asked for with create_work that hasn't ended yet, when you no longer need its answer. You still receive its core.work.child.ended event, in state cancelled.", InputSchema: object(map[string]any{
		"work_id": map[string]any{"type": "string", "description": "The child Work's ID, as create_work returned it."},
		"reason":  map[string]any{"type": "string", "description": "Why you no longer need it, in a few words; recorded on the child's history."},
	}, "work_id")},
	{Name: "wait", Description: "Suspend this Work until an event matching the types and/or correlation keys arrives, or the timeout passes, whichever comes first. To wait for a time alone, give timeout_seconds and leave match out; with neither, the call is refused. wait is the last call of a turn: after it, every other call is refused, so finish your turn. To hand a task over, call create_work first, then wait; a wait only for core.work.child.ended or core.work.child.reported with no child in progress is refused.", InputSchema: object(map[string]any{
		"match": map[string]any{"type": "object", "description": "The events that end the wait. Leave it out to wait for a time alone.", "properties": map[string]any{
			"types": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exact event types, such as operator.reply: any one of them ends the wait. No wildcards: \"*\" is refused. With keys and no types, any event on those keys ends it."},
			"keys":  map[string]any{"type": "array", "items": keySchema, "description": "Correlation keys this Work owns; every one it owns if omitted."},
		}},
		"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 31536000, "description": "End the wait after this many seconds if no event has ended it. Enough by itself, without match."},
		"after_sequence":  map[string]any{"type": "string"},
		"description":     map[string]any{"type": "string", "description": "What you are waiting for, in a few words (\"a reply in the thread\"). Shown to operators; its first line is kept, cut to 200 bytes."},
	})},
	{Name: "declare_outcome", Description: "Declare how this attempt ends (completed, failed or handoff); it applies when your turn finishes.", InputSchema: object(map[string]any{
		"kind":    map[string]any{"type": "string", "enum": []string{"completed", "failed", "handoff"}},
		"summary": map[string]any{"type": "string"},
		"data":    map[string]any{"type": "object", "description": "What you hand back, as a payload: {schema, data}. Give an answer to whoever asked for this Work as {\"schema\": \"core.turn.v1\", \"data\": {\"result\": \"…\"}}. Any other schema must be a name like that one, with a namespace before a dot and no spaces: text/plain is refused. Leave data out to keep what your turn reports by itself.", "properties": payloadSchema["properties"]},
	}, "kind")},
	{Name: "call", Description: "Call an operation an extension registered on the toolbelt (for example github.issue.comment); `guide` lists yours and says how to use them. A file_path in the input is sent to the host and named as the input's file; a downloaded file is written to the input's save_to.", InputSchema: object(map[string]any{
		"operation": map[string]any{"type": "string"},
		"input":     map[string]any{"type": "object", "description": "The operation's input object, for example {\"body\": \"…\"}."},
	}, "operation")},
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// mcp serves the toolbelt as an MCP server over stdio (newline-delimited
// JSON-RPC 2.0) until stdin closes. The credential is re-read for every call,
// so an adopted process keeps working after its token file is replaced.
//
// Stdin is the client's and is read as it comes, not through pipe.Reader:
// each request is answered before the next is read, so a read that stalls
// the process (golang/go#81759) never holds back an answer. Serving requests
// side by side would need it.
func (t *toolbelt) mcp(args []string) int {
	if len(args) != 0 {
		return t.usage("mcp takes no arguments")
	}
	in := bufio.NewScanner(t.stdin)
	in.Buffer(make([]byte, 64*1024), 8<<20)
	enc := json.NewEncoder(t.out)
	for in.Scan() {
		line := in.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // notifications (initialized, cancelled) need no answer
		}
		result, rerr := t.mcpHandle(req)
		resp := rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rerr}
		if rerr == nil && result == nil {
			resp.Result = map[string]any{}
		}
		if err := enc.Encode(resp); err != nil {
			return 1
		}
	}
	if err := in.Err(); err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(t.errOut, "os: mcp input unreadable")
		return 1
	}
	return 0
}

func (t *toolbelt) mcpHandle(req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := mcpProtocolVersion
		if mcpVersions[p.ProtocolVersion] {
			version = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "open-conduit", "version": "1"},
			"instructions":    t.mcpInstructions(),
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": mcpTools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		return t.mcpCall(p.Name, p.Arguments), nil
	}
	return nil, &rpcError{Code: -32601, Message: "method not found"}
}

// mcpCall performs one tool call. Toolbelt refusals are tool results with
// isError (safe error code only), not protocol errors, so the agent sees them.
func (t *toolbelt) mcpCall(name string, arguments json.RawMessage) map[string]any {
	fail := func(msg string) map[string]any {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": msg}}, "isError": true}
	}
	known := false
	for _, tool := range mcpTools {
		known = known || tool.Name == name
	}
	if !known {
		return fail("unknown tool")
	}
	if name == guideTool.Name {
		text, err := t.mcpGuide(arguments)
		if err != nil {
			return fail(err.Error())
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": false}
	}
	var args map[string]json.RawMessage
	if len(arguments) > 0 && string(arguments) != "null" {
		if err := json.Unmarshal(arguments, &args); err != nil {
			return fail("arguments must be an object")
		}
	}
	if name == "call" {
		if op, builtin := builtinCall(args); builtin {
			// A builtin reached through call does exactly what its own tool
			// does: the same input on the wire and the same part of the result
			// shown (read_context's context, emit's event), never call's empty
			// output.
			rerouted, err := builtinArguments(args)
			if err != nil {
				return fail(err.Error())
			}
			return t.mcpCall(op, rerouted)
		}
	}
	call := client.ToolCall{Operation: name}
	if raw, ok := args["request_id"]; ok {
		if json.Unmarshal(raw, &call.RequestID) != nil {
			return fail("request_id must be a string")
		}
		delete(args, "request_id")
	}
	switch name {
	case "call":
		if json.Unmarshal(args["operation"], &call.Operation) != nil || call.Operation == "" {
			return fail("call requires an operation")
		}
		if input, ok := args["input"]; ok && string(input) != "null" {
			wrapped, err := callInput(input, t.putFile)
			if err != nil {
				return fail(err.Error())
			}
			call.Input = wrapped
		}
	case "read_context":
	default:
		if len(args) > 0 {
			b, err := json.Marshal(args)
			if err != nil {
				return fail("invalid arguments")
			}
			call.Input = b
		}
	}
	result, err := t.toolbeltCall(call)
	if err != nil {
		return fail(callError(err))
	}
	var shown any
	switch name {
	case "read_context":
		shown = result.Context
		if shown == (*client.Payload)(nil) {
			shown = client.Payload{}
		}
	case "emit":
		shown = result.Event
	case "create_work", "cancel_work":
		shown = result.Work
	case "wait":
		shown = result.Wait
	case "declare_outcome":
		shown = map[string]string{"declared": "ok"}
	default:
		shown = result.Output
		if shown == (*client.Payload)(nil) {
			shown = client.Payload{}
		} else if shown, err = fileOutput(result.Output, t.openFile); err != nil {
			return fail(err.Error())
		}
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(resultText(shown))}}, "isError": false}
}

// resultText is a call's result as an agent reads it, from the MCP server or
// a command of os.
func resultText(shown any) []byte {
	text, _ := json.MarshalIndent(shown, "", "  ")
	return client.PlainJSON(text)
}

// builtinCall reports the operation of a `call` tool call and whether it
// names one of the builtin tools (read_context, emit, wait, …) rather than an
// operation an extension registered.
func builtinCall(args map[string]json.RawMessage) (string, bool) {
	var op string
	if json.Unmarshal(args["operation"], &op) != nil {
		return op, false
	}
	return op, extension.BuiltinOperation(op)
}

// builtinArguments are a `call` tool call's arguments as the builtin tool it
// names takes them: the input object's fields, with the call's request_id.
func builtinArguments(args map[string]json.RawMessage) (json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if input, ok := args["input"]; ok && string(input) != "null" {
		if err := json.Unmarshal(input, &out); err != nil {
			return nil, errors.New("call input must be an object")
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
	}
	if raw, ok := args["request_id"]; ok {
		out["request_id"] = raw
	}
	return json.Marshal(out)
}

// callInput is a `call` tool input as the toolbelt wire expects it: the
// operation's input object becomes the payload's data (an explicit
// {schema, data} payload passes through), with file_path filled in.
func callInput(input json.RawMessage, put putFunc) (json.RawMessage, error) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(input, &probe) == nil {
		_, hasData := probe["data"]
		_, hasSchema := probe["schema"]
		if hasData && len(probe) <= 2 && (len(probe) == 1 || hasSchema) {
			data, err := fileInput(probe["data"], put)
			if err != nil {
				return nil, err
			}
			probe["data"] = data
			return json.Marshal(probe)
		}
	}
	data, err := fileInput(input, put)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]json.RawMessage{"data": data})
}

// BuiltinOperation is one builtin toolbelt operation as the MCP server
// presents it, for the generated operations reference page.
type BuiltinOperation struct {
	Name, Description string
	InputSchema       map[string]any
}

// BuiltinOperations are the core's toolbelt operations: every tool but
// `call` and `guide`, which reach and describe those extensions register.
func BuiltinOperations() []BuiltinOperation {
	var out []BuiltinOperation
	for _, t := range mcpTools {
		if extension.BuiltinOperation(t.Name) {
			out = append(out, BuiltinOperation{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
		}
	}
	return out
}
