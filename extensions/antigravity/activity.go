package antigravity

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// conversation is what the segment's agent has said and done so far
// (extension.ConversationMediaType), from the CLI's events.
func (rn *run) conversation() []byte {
	f, err := os.Open(filepath.Join(rn.records, eventsFile))
	if err != nil {
		return nil
	}
	defer f.Close()
	return conversationOf(f)
}

// subagent is one a step of the CLI's starts. Its conversation is known only
// once it has started.
type subagent struct {
	Type         string `json:"type_name"`
	Role         string `json:"role"`
	Prompt       string `json:"initial_prompt"`
	Conversation string `json:"conversation_id,omitempty"`
}

// conversationOf reads the CLI's events (1.6.4). They come as each step starts,
// as its text grows and as it ends, and a line of the conversation is final once
// written, so a message is written when it is whole and a call when it starts.
func conversationOf(events io.Reader) []byte {
	var c modelprovider.Conversation
	type message struct{ id, parent, text string }
	var writing []message // oldest first
	say := func(m message) {
		if s := statusOf(json.RawMessage(m.text)); s != nil {
			// A structured turn's end: the CLI says its status as a message,
			// before a step of its own that has nothing in it.
			c.Called(m.parent, m.id, "finish", s)
			c.Returned(m.parent, m.id, "", false)
			return
		}
		c.Said(m.parent, m.text)
	}
	cutOff := func() {
		for _, m := range writing {
			say(m)
		}
		writing = nil
	}
	turn, thread := 0, ""
	called, returned, parents := map[string]bool{}, map[string]bool{}, map[string]string{}
	for line := range lines(events) {
		var ev agyEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Event {
		case "init":
			cutOff()
			// Every launch is an init, a follow-up turn's too.
			if turn++; ev.Conversation != thread {
				thread = ev.Conversation
				var in struct {
					Model string `json:"model"`
				}
				_ = json.Unmarshal(ev.Init, &in)
				c.Started(in.Model)
			}
		case "step_update":
			s := ev.Step
			if s == nil {
				continue
			}
			id, parent := fmt.Sprintf("%d/%s/%d", turn, s.Conversation, s.Index), parents[s.Conversation]
			switch s.Type {
			case "agent_response":
				i := slices.IndexFunc(writing, func(m message) bool { return m.id == id })
				if i < 0 {
					i, writing = len(writing), append(writing, message{id: id, parent: parent})
				}
				writing[i].text += s.Text
				if s.State != "ACTIVE" {
					say(writing[i])
					writing = slices.Delete(writing, i, i+1)
				}
			case "tool", "subagent":
				if !called[id] {
					called[id] = true
					name, input := s.call()
					c.Called(parent, id, name, input)
				}
				for _, a := range s.subagents() {
					if a.Conversation != "" {
						parents[a.Conversation] = id
					}
				}
				if s.State != "ACTIVE" && !returned[id] {
					returned[id] = true
					output, failure := s.returned()
					c.Returned(parent, id, output+failure, failure != "" || s.State != "DONE")
				}
			}
		case "result":
			if ev.Result == nil {
				continue
			}
			// A turn that is stopped ends without ending its last message.
			cutOff()
			c.Ended(strings.ToLower(ev.Result.Status), modelprovider.Redact(ev.Result.Error))
		}
	}
	return c.Bytes()
}

// call is the tool a step calls and its arguments. The toolbelt's are named as
// extension.ConversationMediaType names an MCP server's.
func (s *agyStep) call() (string, any) {
	if agents := s.subagents(); len(agents) == 1 {
		return s.Tool, agents[0]
	} else if len(agents) > 1 {
		return s.Tool, map[string]any{"subagents": agents}
	}
	if s.Info == nil {
		return s.Tool, modelprovider.Arguments(nil)
	}
	tool, args, ok := toolbeltCall(s.Tool, s.Info.Parameters)
	if !ok {
		return s.Tool, modelprovider.Arguments(s.Info.Parameters)
	}
	name, in := "mcp__"+mcpServer+"__"+tool, modelprovider.Arguments(args)
	if m, _ := in.(map[string]any); tool == "call" && m != nil {
		return name, struct {
			Operation any `json:"operation"`
			Input     any `json:"input,omitempty"`
			RequestID any `json:"request_id,omitempty"`
		}{m["operation"], m["input"], m["request_id"]}
	}
	return name, in
}

// returned is what a step that ended gave, and why it failed if it did.
func (s *agyStep) returned() (output, failure string) {
	if s.Info == nil {
		return "", ""
	}
	var e struct {
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(s.Info.Error, &e) != nil || e.Message == nil {
		e.Message = s.Info.Error
	}
	return textOf(s.Info.Output), textOf(e.Message)
}

// textOf is a JSON string's text, or any other JSON as it is.
func textOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return string(raw)
	}
	return s
}

// subagents are those a step starts.
func (s *agyStep) subagents() []subagent {
	var in struct {
		Subagents []subagent `json:"subagents"`
	}
	_ = json.Unmarshal(s.Started, &in)
	return in.Subagents
}
