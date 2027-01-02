package codex

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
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

// StatusSchema is what a structured turn's last message matches. Codex checks
// an --output-schema strictly, so every property is required and the optional
// ones may be empty.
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

// promptSchema is a statusSchema as a turn's message shows it. Nothing holds the
// turn to that one, so it needn't require every field, and a field with nothing to
// say is left out: made to write several empty ones in a row, a model may lose
// count and end the object with a stray quote, which is no status (#1972).
func promptSchema(schema map[string]any) map[string]any {
	loose := maps.Clone(schema)
	loose["required"] = []string{"state", "summary"}
	return loose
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
	// Answered says the last turn the driver ran shows it had its message:
	// it completed, or the model said or did something.
	Answered bool
	// FollowUp are the digests of the injected Events that turn was given,
	// nil when it was the segment's first.
	FollowUp []string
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
			p.Answered, p.FollowUp = false, ev.Inputs
		case "turn.started":
			p.Turns++
			// The turn before took its MCP server with it, and codex numbers
			// each turn's items afresh.
			p.Unanswered = append(p.Unanswered, calls.drop()...)
			p.Failed, p.Error = false, ""
			last, p.Last = "", ""
		case "turn.completed":
			p.Last, p.Answered = last, true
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
			p.Answered = p.Answered || ev.Item != nil && fromModel(ev.Item.Type)
			if ev.Item != nil && ev.Item.Type == "mcp_tool_call" && ev.Item.Server == mcpServer {
				calls.made(ev.Item.ID, newToolCall(ev.Item.Tool, ev.Item.Arguments))
			}
		case "item.completed":
			if ev.Item == nil {
				continue
			}
			calls.answered(ev.Item.ID)
			p.Answered = p.Answered || fromModel(ev.Item.Type)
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

// fromModel reports whether an item is something the model said or did, which
// it does only once it has the turn's message. Codex's own warnings are items
// too, and come before.
func fromModel(item string) bool {
	switch item {
	case "agent_message", "command_execution", "mcp_tool_call", "file_change", "web_search":
		return true
	}
	return false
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

// statusOf reads a structured turn's last message: the status object, alone or
// in a code fence, or nil when the message is not one.
func statusOf(text string) *Status {
	text = strings.TrimSpace(text)
	if fenced, ok := strings.CutPrefix(text, "```"); ok {
		_, fenced, _ = strings.Cut(fenced, "\n")
		text = strings.TrimSuffix(fenced, "```")
	}
	var s Status
	if json.Unmarshal([]byte(text), &s) != nil {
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
	// A stream can also end because the model stopped short, which codex says
	// in the same words with the reason.
	refusedAway = regexp.MustCompile(`(?i)stream disconnected before completion|connection failed|error while reading the server response|selected model is at capacity|currently experiencing high demand|^request timed out`)
	stoppedFor  = regexp.MustCompile(`(?i)incomplete response returned`)
)

// networkWait is how long codex may wait for a provider it can't connect to
// before its turn is ended. Codex waits for the network for as long as it
// takes, holding the Work's slot and its container, where the host would let
// both go (extension.Outage).
const networkWait = 2 * time.Minute

// waitsForNetwork reports whether an error event is codex saying that it can't
// connect and goes on trying.
func waitsForNetwork(message string) bool {
	return strings.Contains(strings.ToLower(message), "waiting for network")
}

// refusal is why the model provider refused a turn, from the error codex
// reported (modelprovider's reasons), and whether only a person can fix it.
// It is "" for any other error.
func refusal(text string) (reason string, permanent bool) {
	status := 0
	switch m := refusedStatus.FindStringSubmatch(text); {
	case m != nil:
		status, _ = strconv.Atoi(m[1])
		reason = modelprovider.Classify(status, "", text)
	case refusedCredit.MatchString(text):
		reason = modelprovider.NoCredit
	case refusedLogin.MatchString(text):
		reason = modelprovider.Auth
	case refusedRate.MatchString(text):
		reason = modelprovider.RateLimit
	case refusedAway.MatchString(text) && !stoppedFor.MatchString(text):
		reason = modelprovider.Unavailable
	}
	return reason, modelprovider.Permanent(reason, status, "")
}

// sessionUsage is what codex's own file for a session last said of it.
type sessionUsage struct {
	// Context is what the last model call left, in tokens, 0 when unknown.
	Context int64
	// Total is the thread's running total, nil when unknown.
	Total *Tokens
	// Windows are the plan's usage windows, as the last event with any has
	// them, and Told each window's last figures and when codex wrote them.
	Windows []extension.PlanWindow
	Told    map[string]toldWindow
	// Model is the one codex last said a turn runs on, at ModelAt.
	Model   string
	ModelAt time.Time
	// Compactions counts the times codex has compacted the thread.
	Compactions int
}

// model is the one a turn that started then ran on, "" when codex didn't say: a
// resumed thread's file has earlier turns' too.
func (u sessionUsage) model(started time.Time) string {
	if started.IsZero() || u.ModelAt.Before(started) {
		return ""
	}
	return u.Model
}

type toldWindow struct {
	extension.PlanWindow
	at time.Time
}

// resets is when the plan's usage limit lifts: the last reset of the windows
// that are used up, nil when codex named none still to come.
func (u sessionUsage) resets(now time.Time) *time.Time {
	var at *time.Time
	for _, w := range u.Windows {
		if t := w.ResetsAt; w.UsedPercent != nil && *w.UsedPercent >= 100 && t != nil && t.After(now) && (at == nil || t.After(*at)) {
			at = t
		}
	}
	return at
}

// plan is how much of its plan the turn launched at started was told is used,
// nil when it was told nothing.
func (u sessionUsage) plan(started, now time.Time) *extension.PlanUsage {
	var p extension.PlanUsage
	for _, w := range u.Told {
		if started.IsZero() || w.at.Before(started) {
			continue
		}
		if w.at.After(p.ReadAt) {
			p.ReadAt = w.at
		}
		p.Windows = append(p.Windows, w.PlanWindow)
	}
	// The longest known first, as what is likeliest to matter.
	sort.Slice(p.Windows, func(i, j int) bool {
		a, b := p.Windows[i], p.Windows[j]
		if (a.Name == "") != (b.Name == "") {
			return b.Name == ""
		}
		if a.Length != b.Length {
			return a.Length > b.Length
		}
		return a.ID < b.ID
	})
	p, ok := p.Clean(now)
	if !ok {
		return nil
	}
	return &p
}

// planLimit is the limit codex has kept a plan's own windows under since it
// told more than one apart (limit_id); before, it named none.
const planLimit = "codex"

// planWindows are the windows of a token_count event's rate_limits. The file
// is codex's own and may change, so each figure is read by itself, and an odd
// one is left out. A limit other than the plan's own keeps its name, and is
// given none a person would take for the plan's.
func planWindows(raw json.RawMessage) []extension.PlanWindow {
	var limits map[string]json.RawMessage
	if json.Unmarshal(raw, &limits) != nil {
		return nil
	}
	var limit string
	_ = json.Unmarshal(limits["limit_id"], &limit)
	own := limit == "" || limit == planLimit
	var out []extension.PlanWindow
	for _, id := range []string{"primary", "secondary"} {
		var f map[string]any
		if json.Unmarshal(limits[id], &f) != nil || f == nil {
			continue
		}
		w := extension.PlanWindow{ID: id}
		if !own {
			w.ID = limit + "/" + id
		}
		if used, ok := f["used_percent"].(float64); ok {
			w.UsedPercent = &used
		}
		if at, ok := f["resets_at"].(float64); ok && at > 0 && at < 1<<40 {
			t := time.Unix(int64(at), 0).UTC()
			w.ResetsAt = &t
		}
		if m, ok := f["window_minutes"].(float64); ok && m >= 1 && m < 1<<20 {
			w.Length = time.Duration(m) * time.Minute
			if own {
				w.Name = windowName(int(m))
			}
		}
		out = append(out, w)
	}
	return out
}

// windowName is what a person calls a window of so many minutes.
func windowName(minutes int) string {
	for _, u := range []struct {
		name    string
		minutes int
	}{{"week", 7 * 24 * 60}, {"day", 24 * 60}, {"hour", 60}, {"minute", 1}} {
		if minutes == u.minutes {
			return u.name
		}
		if minutes%u.minutes == 0 && u.name != "week" {
			return strconv.Itoa(minutes/u.minutes) + " " + u.name + "s"
		}
	}
	return ""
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
		if bytes.Contains(line, []byte(`"turn_context"`)) {
			var ev struct {
				Timestamp time.Time `json:"timestamp"`
				Type      string    `json:"type"`
				Payload   struct {
					Model string `json:"model"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &ev) == nil && ev.Type == "turn_context" && ev.Payload.Model != "" {
				u.Model, u.ModelAt = ev.Payload.Model, ev.Timestamp
			}
			continue
		}
		if bytes.Contains(line, []byte(`"compacted"`)) {
			var ev struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(line, &ev) == nil && ev.Type == "compacted" {
				u.Compactions++
				continue
			}
		}
		if !bytes.Contains(line, []byte(`"token_count"`)) {
			continue
		}
		var ev struct {
			Timestamp any `json:"timestamp"`
			Payload   struct {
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
				Limits json.RawMessage `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &ev) != nil || ev.Payload.Type != "token_count" {
			continue
		}
		if l := ev.Payload.Limits; len(l) > 0 && string(l) != "null" {
			u.Windows = planWindows(l)
			said, _ := ev.Timestamp.(string)
			if at, err := time.Parse(time.RFC3339Nano, said); err == nil {
				if u.Told == nil {
					u.Told = map[string]toldWindow{}
				}
				for _, w := range u.Windows {
					u.Told[w.ID] = toldWindow{w, at.UTC()}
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

// sessionFiles are the session files codex keeps for a thread in its home. An
// empty one is none: codex makes the file before it writes to it, and refuses
// to resume a thread whose file it died without writing.
func sessionFiles(home, thread string) []string {
	if home == "" || thread == "" || strings.ContainsAny(thread, `/\*?[`) {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*-"+thread+".jsonl"))
	return slices.DeleteFunc(files, func(path string) bool {
		info, err := os.Stat(path)
		return err != nil || info.Size() == 0
	})
}

// messageDigest identifies a turn's message, as codex was given it or as its
// session file has it.
func messageDigest(text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(sum[:])
}

// messageSaved reports whether the thread's session file has a user's message
// with the digest. The file is codex's own, not an interface: a message this
// can't find there isn't taken for saved.
func messageSaved(home, thread, digest string) bool {
	for _, path := range sessionFiles(home, thread) {
		if fileHasMessage(path, digest) {
			return true
		}
	}
	return false
}

func fileHasMessage(path, digest string) bool {
	f, err := openRegular(path)
	if err != nil {
		return false
	}
	defer f.Close()
	for line := range lines(f) {
		if !bytes.Contains(line, []byte(`"user"`)) {
			continue
		}
		var ev struct {
			Payload struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &ev) != nil || ev.Payload.Type != "message" || ev.Payload.Role != "user" {
			continue
		}
		for _, part := range ev.Payload.Content {
			if messageDigest(part.Text) == digest {
				return true
			}
		}
	}
	return false
}

// sessionFiled reports whether codex's home has the thread's session file.
func sessionFiled(home, thread string) bool { return len(sessionFiles(home, thread)) > 0 }
