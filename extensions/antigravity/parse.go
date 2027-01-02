package antigravity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// Turn states, as Claude Code's executor reports them, so every projector
// and playbook reads the same.
const (
	StateBuilding = "building"
	StateReview   = "review"
	StateHelp     = "help"
	StateDone     = "done"
	StateFinished = "finished"
)

// StatusSchema is the --json-schema a structured turn ends with. The CLI
// makes it the input of a finish tool, which the agent ends its turn with.
var StatusSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"state": map[string]any{
			"type": "string",
			"enum": []string{StateBuilding, StateReview, StateHelp, StateDone, StateFinished},
			"description": "The state this turn leaves the work in; your playbook says which fits. " +
				"building: you started something that will report back, and you are resumed when it does. " +
				"review: something is ready for the owner to look at. " +
				"help: you asked the owner something you cannot go on without. " +
				"done: everything asked is handled and only the owner's last step is left. " +
				"Each of these keeps the work open, and you are resumed with whatever arrives next. " +
				"finished: the work is over and you have cleaned up; it completes, and nothing resumes it.",
		},
		"summary": map[string]any{"type": "string", "description": "What this turn did, in one line: a note for the run's history. " +
			"Nobody in the conversation sees it, so it never carries a reply; write that as text before you end the turn."},
		"handoff": map[string]any{"type": "string", "description": "A note to whoever picks this work up next: " +
			"what is pending, the judgement calls you made and why, and what to look at next. Empty when there is nothing to add."},
		"report": map[string]any{"type": "string", "description": "A write-up for the operator, in Markdown, shown with this turn in the run's history, " +
			"for findings too long for the one-line summary that aren't written down anywhere else. Empty otherwise."},
	},
	"required":             []string{"state", "summary", "handoff", "report"},
	"additionalProperties": false,
}

// statusSchema is the schema of a turn of Work asker asked for: StatusSchema,
// with a result when somebody is owed one.
func statusSchema(asker modelprovider.Asker) map[string]any {
	if asker == modelprovider.AskedByNobody {
		return StatusSchema
	}
	schema, fields := maps.Clone(StatusSchema), maps.Clone(StatusSchema["properties"].(map[string]any))
	describe := func(name, description string) {
		fields[name] = map[string]any{"type": "string", "description": description}
	}
	if asker == modelprovider.AskedByPerson {
		describe("summary", modelprovider.PersonSummary)
		describe("report", modelprovider.PersonReport)
		describe("result", modelprovider.PersonResult)
	} else {
		describe("result", "Your answer to the agent that asked for this work, in full, in Markdown. "+
			"It is all that agent receives (not your summary or your final text), so give it with the state finished once you have answered. Empty until then.")
	}
	schema["properties"], schema["required"] = fields, append(slices.Clone(StatusSchema["required"].([]string)), "result")
	return schema
}

// Status is a structured turn's end.
type Status struct {
	State   string `json:"state"`
	Summary string `json:"summary"`
	Handoff string `json:"handoff,omitempty"`
	Report  string `json:"report,omitempty"`
	// Result is the turn's answer to whoever asked for the Work.
	Result string `json:"result,omitempty"`
}

// Tokens are token counts: a segment's, summed over its turns, or a
// conversation's running total. Input includes the cached tokens, as
// extension.Usage defines it; the CLI counts them apart.
type Tokens struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	CacheRead int64 `json:"cache_read"`
}

// parsed is what a segment's events say.
type parsed struct {
	Thread string
	Turns  int
	Failed bool
	Error  string
	// Tokens are the segment's own, nil when no turn reported any.
	Tokens *Tokens
	// Total is the conversation's running total once the segment ended.
	Total Tokens
	// Context is what the conversation's last model call left, in tokens.
	Context int64
	// Shrank says a model call read much less of the conversation than the one
	// before it left: the CLI compacted it, which it doesn't say.
	Shrank    bool
	ToolCalls int
	Text      string
	// Last is the last turn's structured output, once that turn has
	// completed: its status.
	Last json.RawMessage
	// Denied are the kinds of action the last turn was refused because
	// nobody was there to approve them.
	Denied []string
	// Unanswered are the toolbelt calls the segment's turns ended without an
	// answer to (unanswered.go).
	Unanswered []toolCall
	// Told says the conversation has the message of the last turn the driver
	// ran.
	Told bool
	// FollowUp are the digests of the injected Events that turn was given,
	// nil when it was the segment's first.
	FollowUp []string
	// SignedOut and NoToolbelt say why the driver started no turn.
	SignedOut, NoToolbelt bool
}

type usage struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
	Cached int64 `json:"cache_read_tokens"`
}

func (u *usage) tokens() Tokens {
	if u == nil {
		return Tokens{}
	}
	return Tokens{Input: u.Input + u.Cached, Output: u.Output, CacheRead: u.Cached}
}

// agyEvent is one line of --output-format stream-json, or a driver's own.
type agyEvent struct {
	Event        string          `json:"event"`
	Conversation string          `json:"conversation_id"`
	Init         json.RawMessage `json:"init"`
	Step         *agyStep        `json:"step_update"`
	Result       *struct {
		Status     string          `json:"status"`
		Response   string          `json:"response"`
		Error      string          `json:"error"`
		Structured json.RawMessage `json:"structured_output"`
		Usage      *usage          `json:"usage"`
		Denied     []struct {
			Action string `json:"action"`
		} `json:"denied_actions"`
	} `json:"result"`
	// Inputs are what a driver's own event is about (takenEvent,
	// consumedEvent).
	Inputs []string `json:"inputs"`
}

// agyStep is one step of a conversation, as it starts, grows or ends. What only
// a person reads of it (activity.go) is kept raw, so that a form it isn't
// expected in loses nothing else of the event.
type agyStep struct {
	Conversation string `json:"conversation_id"`
	Index        int    `json:"step_index"`
	State        string `json:"state"`
	Type         string `json:"step_type"`
	Tool         string `json:"tool_name"`
	Text         string `json:"text_delta"`
	Usage        *usage `json:"usage"`
	Info         *struct {
		Parameters json.RawMessage `json:"parameters"`
		Output     json.RawMessage `json:"output"`
		Error      json.RawMessage `json:"error"`
	} `json:"tool_info"`
	Started json.RawMessage `json:"subagent_info"`
}

// fromModel reports whether the event shows that the model has answered: it
// finished a reply or called a tool. A reply that was cut off ends in ERROR, and
// the CLI words each try that failed as a step of its own.
func (ev agyEvent) fromModel() bool {
	s := ev.Step
	return ev.Event == "step_update" && s != nil && (s.Type == "tool" || s.Type == "agent_response" && s.State == "DONE")
}

// parseEvents reads the events of every turn the segment ran. A turn that
// fails after an earlier one succeeded fails the segment. The CLI reports a
// conversation's usage as its running total, whichever process ran the
// earlier turns, so each turn is charged what it added: thread is the one the
// segment resumed (empty for a new one), total its total before and left the
// context its last turn ended with, 0 when unknown.
func parseEvents(path, thread string, total Tokens, left int64) parsed {
	p := parsed{Total: total}
	f, err := os.Open(path)
	if err != nil {
		return p
	}
	defer f.Close()
	var calls openCalls
	// steps is what the turn's own model calls used, for one that ends without
	// a total; texts, what the agent said in its last step that said anything.
	var steps Tokens
	seen, text := map[string]bool{}, ""
	settle := func(now Tokens) {
		spent := now.since(p.Total)
		if now == (Tokens{}) {
			spent, now = steps, steps.plus(p.Total)
		}
		if spent != (Tokens{}) || p.Tokens != nil {
			p.Tokens = p.Tokens.add(spent)
		}
		p.Total, steps = now, Tokens{}
	}
	for line := range lines(f) {
		var ev agyEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Event {
		case signedOutEvent:
			p.SignedOut = true
		case noToolbeltEvent:
			p.NoToolbelt = true
		case takenEvent:
			// The turn that follows may end before it says it started.
			p.Last, p.Told, p.FollowUp = nil, false, ev.Inputs
		case "init":
			p.Turns++
			if steps != (Tokens{}) {
				settle(Tokens{})
			}
			if p.Thread == "" {
				p.Thread = ev.Conversation
			}
			if ev.Conversation != thread {
				thread, p.Total, left = ev.Conversation, Tokens{}, 0
			}
			// The turn before took its MCP server with it.
			p.Unanswered = append(p.Unanswered, calls.drop()...)
			p.Failed, p.Error, p.Last, p.Denied = false, "", nil, nil
			seen = map[string]bool{}
		case "step_update":
			s := ev.Step
			if s == nil {
				continue
			}
			id := s.Conversation + "/" + strconv.Itoa(s.Index)
			first := !seen[id]
			seen[id] = true
			if s.Usage != nil {
				used := s.Usage.tokens()
				steps = steps.plus(used)
				if s.Type == "agent_response" && s.Conversation == thread {
					// A conversation only grows, but for what the CLI may leave out
					// of an earlier turn, such as its thoughts.
					p.Shrank = p.Shrank || used.Input < left/4*3
					left = used.Input + used.Output
					p.Context = left
				}
			}
			switch s.Type {
			case "user_input":
				// The CLI (1.6.4) has saved the message by then: resumed, the
				// conversation has it though the CLI was killed at once.
				p.Told = p.Told || s.State == "DONE"
			case "agent_response":
				p.Told = true
				if first {
					text = ""
				}
				if text += s.Text; s.Conversation == thread && strings.TrimSpace(text) != "" {
					p.Text = text
				}
			case "tool":
				p.Told = true
				if first {
					p.ToolCalls++
				}
				if s.State != "ACTIVE" {
					calls.answered(id)
				} else if first && s.Info != nil {
					if tool, args, ok := toolbeltCall(s.Tool, s.Info.Parameters); ok {
						calls.made(id, newToolCall(tool, args))
					}
				}
			}
		case "result":
			r := ev.Result
			if r == nil {
				continue
			}
			settle(r.Usage.tokens())
			if r.Status != "SUCCESS" {
				p.Failed, p.Error = true, r.Error
				continue
			}
			p.Last, p.Told = r.Structured, true
			for _, d := range r.Denied {
				p.Denied = append(p.Denied, d.Action)
			}
		}
	}
	if steps != (Tokens{}) {
		settle(Tokens{})
	}
	p.Unanswered = append(p.Unanswered, calls.drop()...)
	return p
}

// toolbeltCall is the toolbelt's tool a step calls and its arguments. The CLI
// names a tool it was given outright mcp_<server>_<tool>, and calls any other
// through call_mcp_tool.
func toolbeltCall(name string, parameters json.RawMessage) (string, json.RawMessage, bool) {
	if tool, ok := strings.CutPrefix(name, "mcp_"+mcpServer+"_"); ok {
		return tool, parameters, true
	}
	var in struct {
		Server    string          `json:"ServerName"`
		Tool      string          `json:"ToolName"`
		Arguments json.RawMessage `json:"Arguments"`
	}
	if name != "call_mcp_tool" || json.Unmarshal(parameters, &in) != nil || in.Server != mcpServer {
		return "", nil, false
	}
	return in.Tool, in.Arguments, true
}

// lines are r's lines, however long: the CLI puts a command's whole output
// on one, and what follows a long one still counts. The last may lack its
// newline. Each is valid until the next.
func lines(r io.Reader) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		b := bufio.NewReaderSize(r, 64<<10)
		var line []byte
		for {
			part, err := b.ReadSlice('\n')
			line = append(line, part...)
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if len(line) > 0 && !yield(line) || err != nil {
				return
			}
			line = line[:0]
		}
	}
}

// since is what a running total grew by from an earlier one. A total that
// went down started again, so all of it is new.
func (t Tokens) since(before Tokens) Tokens {
	if t.Input < before.Input || t.Output < before.Output || t.CacheRead < before.CacheRead {
		return t
	}
	return Tokens{Input: t.Input - before.Input, Output: t.Output - before.Output, CacheRead: t.CacheRead - before.CacheRead}
}

func (t Tokens) plus(u Tokens) Tokens {
	return Tokens{Input: t.Input + u.Input, Output: t.Output + u.Output, CacheRead: t.CacheRead + u.CacheRead}
}

func (t *Tokens) add(u Tokens) *Tokens {
	if t != nil {
		u = u.plus(*t)
	}
	return &u
}

// marked are the digests of the injected Events a segment's driver says a
// follow-up turn was given (taken), and those one has had (consumed).
func marked(path string) (taken, consumed map[string]bool) {
	taken, consumed = map[string]bool{}, map[string]bool{}
	f, err := os.Open(path)
	if err != nil {
		return taken, consumed
	}
	defer f.Close()
	for line := range lines(f) {
		if !bytes.HasPrefix(line, []byte(`{"event":"open-conduit.`)) {
			continue
		}
		var ev agyEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		into := map[string]map[string]bool{takenEvent: taken, consumedEvent: consumed}[ev.Event]
		for _, digest := range ev.Inputs {
			if into != nil {
				into[digest] = true
			}
		}
	}
	return taken, consumed
}

// statusOf reads a structured turn's status, or nil when it gave none.
func statusOf(raw json.RawMessage) *Status {
	var s Status
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return nil
	}
	switch s.State {
	case StateBuilding, StateReview, StateHelp, StateDone, StateFinished:
		return &s
	}
	return nil
}

// How the CLI (1.6.4) words what stopped a turn. A key's refusal it passes on
// with the HTTP status. The words for a plan that is used up are those in the
// CLI itself, not ones seen on a real account.
var (
	refusedStatus = regexp.MustCompile(`\bError (\d{3}), Message:`)
	// refusedAway is a request that got no answer, or a 408, which the CLI
	// words for a person. It has gone on trying for two and a half minutes by
	// then, as after a 502, 503 or 504.
	refusedAway  = regexp.MustCompile(`(?i)^there was a network issue connecting to the server|^the request timed out waiting for a response from the server`)
	refusedLogin = regexp.MustCompile(`(?i)authentication (required|failed)|not (signed|logged) in|API key not valid|API_KEY_INVALID|\bUNAUTHENTICATED\b`)
	// conversationGone is its answer to --conversation with an ID it has no
	// conversation for.
	conversationGone = regexp.MustCompile(`^conversation ".*" not found`)
	usedUp           = regexp.MustCompile(`(?i)(quota|usage limit) (limit )?(reached|exhausted)|reached your .{1,80}(quota|limit)|exhausted your (quota|capacity)`)
)

// limited reports a plan's usage limit in the CLI's error text. Its end can
// be hours away, unlike a rate limit's.
func limited(text string) bool { return usedUp.MatchString(text) }

// refusal is why the model provider refused a turn, from the error the CLI
// reported (modelprovider's reasons), and whether only a person can fix it.
// It is "" for any other error.
func refusal(text string) (reason string, permanent bool) {
	status := 0
	if m := refusedStatus.FindStringSubmatch(text); m != nil {
		status, _ = strconv.Atoi(m[1])
		reason = modelprovider.Classify(status, "", text)
	}
	switch {
	case reason != "":
	case refusedAway.MatchString(text):
		reason = modelprovider.Unavailable
	case refusedLogin.MatchString(text):
		reason = modelprovider.Auth
	}
	return reason, modelprovider.Permanent(reason, status, "")
}

// stateDir is where the CLI keeps its state, beneath its home.
const stateDir = ".gemini"

// conversationsDir is where it keeps its conversations, each in <id>.db.
// That file is all that resuming one needs.
const conversationsDir = stateDir + "/antigravity-cli/conversations"

// sessionFiled reports whether the CLI's home has the conversation. An empty
// file is none: the CLI refuses to resume it.
func sessionFiled(home, id string) bool {
	if home == "" || id == "" || strings.ContainsAny(id, `/\`) {
		return false
	}
	info, err := os.Stat(filepath.Join(home, filepath.FromSlash(conversationsDir), id+".db"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}
