package chatcompletions

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// toolbeltServer is the name the toolbelt's calls are shown under, the one its
// MCP server has for the agents that reach it over MCP.
const toolbeltServer = "open-conduit"

// activity is an attempt's conversation, as the attempt publishes it.
type activity struct {
	system, model string
	// ops are the attempt's operations by function name (toolset).
	ops      map[string]string
	messages []Message
	// from is the attempt's first message. The ones before it are earlier
	// attempts', which published them.
	from int
}

// conversation is what the attempt's agent was told, said and did
// (extension.ConversationMediaType). The system message is left out, as it is
// for an agent whose CLI has one of its own; the transcript has it. how and why
// say how the attempt ended, "" while it runs.
func (a activity) conversation(how, why string) []byte {
	if len(a.messages) == 0 {
		return nil
	}
	var c modelprovider.Conversation
	c.Started(a.model)
	// A provider may use a call's ID again in a later reply, so the place of
	// the reply tells the two apart.
	reply := 0
	id := func(call string) string { return strconv.Itoa(reply) + "/" + call }
	// earlier are the calls an earlier attempt's last reply asked for. Each is
	// shown only with an answer this attempt gave it (finishCalls).
	earlier := map[string]ToolCall{}
	for i, m := range a.messages {
		own := i >= a.from
		switch m.Role {
		case "user":
			if own {
				c.Told(m.Content)
			}
		case "assistant":
			reply = i
			clear(earlier)
			if own {
				c.Said("", m.Content)
			}
			for _, tc := range m.ToolCalls {
				if own {
					a.called(&c, id(tc.ID), tc)
				} else {
					earlier[tc.ID] = tc
				}
			}
		case "tool":
			if !own {
				continue
			}
			if tc, ok := earlier[m.ToolCallID]; ok {
				a.called(&c, id(tc.ID), tc)
			}
			c.Returned("", id(m.ToolCallID), m.Content, strings.HasPrefix(m.Content, callFailed) || strings.HasPrefix(m.Content, callNotRun))
		}
	}
	if how != "" {
		c.Ended(how, why)
	}
	return c.Bytes()
}

// called writes a call as one of the toolbelt's: a builtin operation is a tool
// of its server, and any other goes through its `call`. A function that is none
// of the attempt's operations keeps the name the model gave.
func (a activity) called(c *modelprovider.Conversation, id string, tc ToolCall) {
	args := json.RawMessage(strings.TrimSpace(tc.Function.Arguments))
	switch {
	case len(args) == 0:
		args = json.RawMessage(`{}`)
	case !json.Valid(args):
		// What the model wrote, which its answer says is no JSON.
		args, _ = json.Marshal(tc.Function.Arguments)
	}
	op := a.ops[tc.Function.Name]
	switch {
	case op == "":
		c.Called("", id, tc.Function.Name, modelprovider.Arguments(args))
		return
	case !extension.BuiltinOperation(op):
		args, _ = json.Marshal(map[string]any{"operation": op, "input": args})
		op = "call"
	}
	name, input := modelprovider.ServerCall(toolbeltServer, op, args)
	c.Called("", id, name, input)
}
