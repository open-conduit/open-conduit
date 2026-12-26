package codex

import (
	"encoding/json"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// conversation is what the segment's agent has said and done so far
// (extension.ConversationMediaType), from codex's events.
func (rn *run) conversation() []byte {
	f, err := openRegular(filepath.Join(rn.records, eventsFile))
	if err != nil {
		return nil
	}
	defer f.Close()
	return conversationOf(f)
}

// shownItem is one thing codex says or does, as `codex exec --json` (0.164.0)
// writes it. A person reads this and nothing goes by it, so it is decoded apart
// from what a turn's outcome is read from (codexEvent), and a field in a form
// that isn't expected is only left out.
type shownItem struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Text   string `json:"text"`
	Status string `json:"status"`
	// A command_execution's.
	Command  string `json:"command"`
	Output   string `json:"aggregated_output"`
	ExitCode *int   `json:"exit_code"`
	// A file_change's.
	Changes []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
	// An mcp_tool_call's, and Tool a collab_tool_call's too.
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
	// A collab_tool_call's: what an agent is told, and how each stands.
	Prompt string `json:"prompt"`
	Agents map[string]struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"agents_states"`
	// A web_search's.
	Query   string          `json:"query"`
	Action  json.RawMessage `json:"action"`
	Results json.RawMessage `json:"results"`
	// A todo_list's.
	Items []struct {
		Text      string `json:"text"`
		Completed bool   `json:"completed"`
	} `json:"items"`
}

// conversationOf reads codex's events. A line of the conversation is final once
// written, so a call is written when it starts and what it gave when it ends.
// Codex writes a message only when it is whole.
func conversationOf(events io.Reader) []byte {
	var c modelprovider.Conversation
	turn, thread, todo := 0, "", ""
	called := map[string]bool{}
	for line := range lines(events) {
		var ev struct {
			Type   string          `json:"type"`
			Thread string          `json:"thread_id"`
			Error  json.RawMessage `json:"error"`
			Item   json.RawMessage `json:"item"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			// Every launch says so, a follow-up turn's on the same thread too.
			if ev.Thread != thread {
				thread = ev.Thread
				c.Started("")
			}
		case "turn.started":
			// Codex numbers each turn's items afresh.
			turn++
			todo = ""
		case "turn.completed":
			c.Ended("success", "")
		case "turn.failed":
			var why struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.Error, &why)
			c.Ended("error", modelprovider.Redact(why.Message))
		case "item.started", "item.updated", "item.completed":
			var it shownItem
			_ = json.Unmarshal(ev.Item, &it)
			id, ended := strconv.Itoa(turn)+"/"+it.ID, ev.Type == "item.completed"
			switch it.Type {
			case "agent_message":
				if s := statusOf(it.Text); s != nil {
					// A structured turn ends on its status, as a message.
					c.Called("", id, "status", s)
					c.Returned("", id, "", false)
				} else {
					c.Said("", it.Text)
				}
			case "reasoning":
				c.Thought("", it.Text)
			case "todo_list":
				// One item is every version of the turn's list, and its end
				// repeats the last.
				list := it.todo()
				if now := strings.Join(list, "\n"); now != todo {
					todo = now
					id += "/" + strconv.Itoa(len(called))
					called[id] = true
					c.Called("", id, it.Type, map[string]any{"items": list})
					c.Returned("", id, "", false)
				}
			default:
				name, input, ok := it.call()
				if !ok || !ended && it.unsaid() {
					continue
				}
				if !called[id] {
					called[id] = true
					c.Called("", id, name, input)
				}
				if ended {
					c.Returned("", id, it.returned(), it.Status == "failed" || it.Status == "declined")
				}
			}
		}
	}
	return c.Bytes()
}

// call is the tool an item is a call of and its arguments. Codex's own tools go
// by the item's type. ok is false for an item that is no call, such as a warning
// of codex's.
func (it shownItem) call() (name string, input any, ok bool) {
	switch it.Type {
	case "command_execution":
		return it.Type, map[string]any{"command": it.Command}, true
	case "file_change":
		changes := []string{}
		for _, ch := range it.Changes {
			changes = append(changes, ch.Kind+" "+ch.Path)
		}
		return it.Type, map[string]any{"changes": changes}, true
	case "mcp_tool_call":
		name, input = modelprovider.ServerCall(it.Server, it.Tool, it.Arguments)
		return name, input, true
	case "collab_tool_call":
		in := map[string]any{}
		if it.Prompt != "" {
			in["prompt"] = it.Prompt
		}
		return it.Tool, in, true
	case "web_search":
		// The action says more than the query: the page it opened, say.
		in, _ := modelprovider.Arguments(it.Action).(map[string]any)
		if len(in) < 2 {
			in = map[string]any{"query": it.Query}
		}
		return it.Type, in, true
	}
	return "", nil, false
}

// unsaid reports a call that has started and doesn't say what it is yet: the
// model's API searches the web itself, and names the query once it has.
func (it shownItem) unsaid() bool { return it.Type == "web_search" && it.Query == "" }

// returned is what a call that ended gave, or why it failed.
func (it shownItem) returned() string {
	var out []string
	add := func(s string) {
		if s != "" {
			out = append(out, s)
		}
	}
	switch it.Type {
	case "command_execution":
		if it.Status == "declined" {
			add("declined")
		} else if it.ExitCode != nil && *it.ExitCode != 0 {
			add("exit code " + strconv.Itoa(*it.ExitCode))
		}
		add(it.Output)
	case "mcp_tool_call":
		for _, part := range it.Result.Content {
			if part.Type != "text" {
				part.Text = "[" + part.Type + "]"
			}
			add(part.Text)
		}
		add(it.Error.Message)
	case "collab_tool_call":
		for _, agent := range slices.Sorted(maps.Keys(it.Agents)) {
			state := it.Agents[agent]
			if state.Message != "" {
				state.Status += ": " + state.Message
			}
			add(state.Status)
		}
	case "web_search":
		if s := string(it.Results); s != "null" {
			add(s)
		}
	}
	return strings.Join(out, "\n")
}

// todo is a todo_list's steps, each with whether it is done.
func (it shownItem) todo() []string {
	list := []string{}
	for _, step := range it.Items {
		mark := "[ ] "
		if step.Completed {
			mark = "[x] "
		}
		list = append(list, mark+step.Text)
	}
	return list
}
