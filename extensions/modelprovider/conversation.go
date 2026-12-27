package modelprovider

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Conversation writes a turn as extension.ConversationMediaType, for an
// executor whose transcript is in a form of its own. A line is final once
// it is written, because a follower prints only what comes after what it has.
// parent is the call that started the agent a line is about, "" for the turn's
// own agent.
type Conversation struct{ b bytes.Buffer }

type conversationLine struct {
	Type    string               `json:"type"`
	Subtype string               `json:"subtype,omitempty"`
	Model   string               `json:"model,omitempty"`
	Parent  string               `json:"parent_tool_use_id,omitempty"`
	Message *conversationMessage `json:"message,omitempty"`
	Result  string               `json:"result,omitempty"`
}

type conversationMessage struct {
	Content []conversationBlock `json:"content"`
}

type conversationBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	Thinking  string `json:"thinking,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Input     any    `json:"input,omitempty"`
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

// Started says the agent's session began, on model when that is known.
func (c *Conversation) Started(model string) {
	c.write(conversationLine{Type: "system", Subtype: "init", Model: model})
}

// Told is a message to the agent: what its turn starts with, or what reached it
// as it ran. One with no text is left out.
func (c *Conversation) Told(text string) {
	if text = strings.TrimSpace(text); text != "" {
		c.block("user", "", conversationBlock{Type: "text", Text: text})
	}
}

// Said is a message of the agent's. One with no text is left out.
func (c *Conversation) Said(parent, text string) {
	if text = strings.TrimSpace(text); text != "" {
		c.block("assistant", parent, conversationBlock{Type: "text", Text: text})
	}
}

// Thought is reasoning of the agent's that its CLI tells. The log leaves it out
// (RenderActivity).
func (c *Conversation) Thought(parent, text string) {
	if text = strings.TrimSpace(text); text != "" {
		c.block("assistant", parent, conversationBlock{Type: "thinking", Thinking: text})
	}
}

// Called is a tool call the agent made with input, its arguments. A log shows
// only their start, so what says most about the call goes first.
func (c *Conversation) Called(parent, id, name string, input any) {
	c.block("assistant", parent, conversationBlock{Type: "tool_use", ID: id, Name: name, Input: input})
}

// Arguments decodes a call's arguments for Called: a CLI may escape what a
// person reads there, `2>&1` as `2\u003e\u00261`.
func Arguments(raw json.RawMessage) any {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil || v == nil {
		return map[string]any{}
	}
	return v
}

// ServerCall is the name and input to give Called for a call of an MCP server's
// tool: the name as extension.ConversationMediaType has it, and the input with
// the operation first when it is the toolbelt's `call`.
func ServerCall(server, tool string, arguments json.RawMessage) (name string, input any) {
	name, input = "mcp__"+server+"__"+tool, Arguments(arguments)
	m, _ := input.(map[string]any)
	if tool != "call" || m["operation"] == nil {
		return name, input
	}
	for k := range m {
		if k != "operation" && k != "input" && k != "request_id" {
			return name, input // Another server's tool of that name.
		}
	}
	return name, struct {
		Operation any `json:"operation"`
		Input     any `json:"input,omitempty"`
		RequestID any `json:"request_id,omitempty"`
	}{m["operation"], m["input"], m["request_id"]}
}

// Returned is what call id gave, or why it failed.
func (c *Conversation) Returned(parent, id, output string, failed bool) {
	c.block("user", parent, conversationBlock{Type: "tool_result", ToolUseID: id, Content: output, IsError: failed})
}

// Ended says how a turn ended: "success", or another word for it and why.
func (c *Conversation) Ended(how, why string) {
	c.write(conversationLine{Type: "result", Subtype: how, Result: why})
}

// Bytes is the conversation so far.
func (c *Conversation) Bytes() []byte { return c.b.Bytes() }

func (c *Conversation) block(kind, parent string, b conversationBlock) {
	c.write(conversationLine{Type: kind, Parent: parent, Message: &conversationMessage{Content: []conversationBlock{b}}})
}

func (c *Conversation) write(l conversationLine) {
	e := json.NewEncoder(&c.b)
	e.SetEscapeHTML(false)
	_ = e.Encode(l) // Strings and decoded JSON always encode.
}
