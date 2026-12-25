package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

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

// StatusSchema is the --output-schema a structured turn ends with. Codex
// checks it strictly, so every property is required and the optional ones
// may be empty.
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

// Status is a structured turn's end.
type Status struct {
	State   string `json:"state"`
	Summary string `json:"summary"`
	Handoff string `json:"handoff,omitempty"`
	Report  string `json:"report,omitempty"`
}

// Tokens are token counts: a segment's, summed over its turns, or a
// thread's running total. Input includes the cached tokens, as codex counts
// it and extension.Usage defines it.
type Tokens struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	CacheRead int64 `json:"cache_read"`
}

// parsed is what a segment's `codex exec --json` events say.
type parsed struct {
	Thread string
	Turns  int
	Failed bool
	Error  string
	// Tokens are the segment's own, nil when no turn reported any.
	Tokens *Tokens
	// Total is the thread's running total once the segment ended.
	Total     Tokens
	ToolCalls int
	Text      string
	// Last is the last message of the last turn, once that turn has
	// completed: a structured turn's status.
	Last string
	// Unanswered are the toolbelt calls the segment's turns ended without an
	// answer to (unanswered.go).
	Unanswered []toolCall
}

type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		InputTokens       int64 `json:"input_tokens"`
		CachedInputTokens int64 `json:"cached_input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
	} `json:"usage"`
	Item *struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Text string `json:"text"`
		// An mcp_tool_call's.
		Server    string          `json:"server"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"item"`
	// Inputs are what a driver's own event is about (takenEvent,
	// consumedEvent).
	Inputs []string `json:"inputs"`
}

// parseEvents reads the events of every turn the segment ran. A turn
// that fails after an earlier one succeeded fails the segment. Codex
// reports a thread's usage as its running total, whichever process ran the
// earlier turns, so each turn is charged what it added: thread is the one
// the segment resumed (empty for a new one) and total its total before.
func parseEvents(path, thread string, total Tokens) parsed {
	p := parsed{Total: total}
	f, err := os.Open(path)
	if err != nil {
		return p
	}
	defer f.Close()
	last := ""
	var calls openCalls
	for line := range lines(f) {
		var ev codexEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			if p.Thread == "" {
				p.Thread = ev.ThreadID
			}
			if ev.ThreadID != thread {
				thread, p.Total = ev.ThreadID, Tokens{}
			}
		case takenEvent:
			// The turn that follows may end before it says it started.
			p.Last = ""
		case "turn.started":
			p.Turns++
			// The turn before took its MCP server with it, and codex numbers
			// each turn's items afresh.
			p.Unanswered = append(p.Unanswered, calls.drop()...)
			p.Failed, p.Error = false, ""
			last, p.Last = "", ""
		case "turn.completed":
			p.Last = last
			if ev.Usage != nil {
				now := Tokens{Input: ev.Usage.InputTokens, Output: ev.Usage.OutputTokens, CacheRead: ev.Usage.CachedInputTokens}
				p.Tokens = p.Tokens.add(now.since(p.Total))
				p.Total = now
			}
		case "turn.failed":
			p.Failed = true
			if ev.Error != nil {
				p.Error = ev.Error.Message
			}
		case "error":
			if p.Error == "" {
				p.Error = ev.Message
			}
		case "item.started":
			if ev.Item != nil && ev.Item.Type == "mcp_tool_call" && ev.Item.Server == mcpServer {
				calls.made(ev.Item.ID, newToolCall(ev.Item.Tool, ev.Item.Arguments))
			}
		case "item.completed":
			if ev.Item == nil {
				continue
			}
			calls.answered(ev.Item.ID)
			switch ev.Item.Type {
			case "agent_message":
				p.Text, last = ev.Item.Text, ev.Item.Text
			case "command_execution", "mcp_tool_call", "file_change", "web_search":
				p.ToolCalls++
			}
		}
	}
	p.Unanswered = append(p.Unanswered, calls.drop()...)
	return p
}

// lines are r's lines, however long: codex puts a command's whole output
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

func (t *Tokens) add(u Tokens) *Tokens {
	if t != nil {
		u.Input += t.Input
		u.Output += t.Output
		u.CacheRead += t.CacheRead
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
		if !bytes.HasPrefix(line, []byte(`{`)) || !bytes.Contains(line, []byte(`"open-conduit.`)) {
			continue
		}
		var ev codexEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		into := map[string]map[string]bool{takenEvent: taken, consumedEvent: consumed}[ev.Type]
		for _, digest := range ev.Inputs {
			if into != nil {
				into[digest] = true
			}
		}
	}
	return taken, consumed
}

// statusOf reads a structured turn's last message: the status object,
// or nil when the message is not one.
func statusOf(text string) *Status {
	var s Status
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &s) != nil {
		return nil
	}
	switch s.State {
	case StateBuilding, StateReview, StateHelp, StateDone, StateFinished:
		return &s
	}
	return nil
}

// limited reports a subscription's usage limit in codex's error text. Its
// end can be hours away, unlike a rate limit's.
func limited(text string) bool {
	return strings.Contains(strings.ToLower(text), "usage limit")
}

// How codex words a provider's refusal: with the HTTP status ("unexpected
// status 401 Unauthorized: …", "exceeded retry limit, last status: 429 Too
// Many Requests"), or in words of its own.
var (
	refusedStatus = regexp.MustCompile(`(?:unexpected status|last status:) (\d{3})\b`)
	refusedCredit = regexp.MustCompile(`(?i)quota exceeded|insufficient_quota|exceeded your current quota|out of credits`)
	refusedLogin  = regexp.MustCompile(`(?i)please log out and sign in again`)
	refusedRate   = regexp.MustCompile(`(?i)rate limit`)
)

// refusal is why the model provider refused a turn, from the error codex
// reported (modelprovider's reasons), and whether only a person can fix it.
// It is "" for any other error.
func refusal(text string) (reason string, permanent bool) {
	status := 0
	switch m := refusedStatus.FindStringSubmatch(text); {
	case m != nil:
		status, _ = strconv.Atoi(m[1])
		reason = modelprovider.Classify(status, text)
	case refusedCredit.MatchString(text):
		reason = modelprovider.NoCredit
	case refusedLogin.MatchString(text):
		reason = modelprovider.Auth
	case refusedRate.MatchString(text):
		reason = modelprovider.RateLimit
	}
	return reason, modelprovider.Permanent(reason, status)
}

// sessionUsage is what codex's own file for a session last said of it.
type sessionUsage struct {
	// Context is what the last model call left, in tokens, 0 when unknown.
	Context int64
	// Total is the thread's running total, nil when unknown.
	Total *Tokens
	// Windows are the plan's usage windows.
	Windows []usageWindow
}

// usageWindow is one of a plan's usage windows: how much of it is used, and
// when it resets (Unix seconds).
type usageWindow struct {
	Used     float64 `json:"used_percent"`
	ResetsAt int64   `json:"resets_at"`
}

// resets is when the plan's usage limit lifts: the last reset of the windows
// that are used up, nil when codex named none still to come.
func (u sessionUsage) resets(now time.Time) *time.Time {
	var at *time.Time
	for _, w := range u.Windows {
		if t := time.Unix(w.ResetsAt, 0).UTC(); w.Used >= 100 && t.After(now) && (at == nil || t.After(*at)) {
			at = &t
		}
	}
	return at
}

// threadUsage is a thread's usage from the last token_count events in the
// session file codex keeps under
// <home>/sessions/YYYY/MM/DD/rollout-<time>-<thread>.jsonl. The file is
// codex's own, not an interface, so a context that is missing or unreadable
// is 0, which never hands a thread off.
func threadUsage(home, thread string) (u sessionUsage) {
	files := sessionFiles(home, thread)
	if len(files) == 0 {
		return u
	}
	sort.Strings(files)
	f, err := os.Open(files[len(files)-1])
	if err != nil {
		return u
	}
	defer f.Close()
	for line := range lines(f) {
		if !bytes.Contains(line, []byte(`"token_count"`)) {
			continue
		}
		var ev struct {
			Payload struct {
				Type string `json:"type"`
				Info *struct {
					Last *struct {
						Total int64 `json:"total_tokens"`
					} `json:"last_token_usage"`
					Total *struct {
						Input  int64 `json:"input_tokens"`
						Cached int64 `json:"cached_input_tokens"`
						Output int64 `json:"output_tokens"`
					} `json:"total_token_usage"`
				} `json:"info"`
				Limits *struct {
					Primary   *usageWindow `json:"primary"`
					Secondary *usageWindow `json:"secondary"`
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &ev) != nil || ev.Payload.Type != "token_count" {
			continue
		}
		if l := ev.Payload.Limits; l != nil {
			u.Windows = nil
			for _, w := range []*usageWindow{l.Primary, l.Secondary} {
				if w != nil {
					u.Windows = append(u.Windows, *w)
				}
			}
		}
		if ev.Payload.Info == nil {
			continue
		}
		if last := ev.Payload.Info.Last; last != nil {
			u.Context = last.Total
		}
		if t := ev.Payload.Info.Total; t != nil {
			u.Total = &Tokens{Input: t.Input, Output: t.Output, CacheRead: t.Cached}
		}
	}
	return u
}

// sessionFiles are the session files codex keeps for a thread in its home.
func sessionFiles(home, thread string) []string {
	if home == "" || thread == "" || strings.ContainsAny(thread, `/\*?[`) {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*-"+thread+".jsonl"))
	return files
}

// sessionFiled reports whether codex's home has the thread's session file.
func sessionFiled(home, thread string) bool { return len(sessionFiles(home, thread)) > 0 }
