package claudecode

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// Status is the structured result a structured turn ends with: the state
// the turn leaves the Work in, a one-line summary and, optionally, a note
// for a fresh session and a write-up for the operator. What each state means
// for a particular kind of Work is the playbook's to say.
type Status struct {
	State   string `json:"state"`
	Summary string `json:"summary"`
	Handoff string `json:"handoff,omitempty"`
	Report  string `json:"report,omitempty"`
	// Result is the answer the turn hands back to whoever asked for the Work,
	// an agent or a person (core.turn.v1 result); empty for Work nobody asked
	// for.
	Result string `json:"result,omitempty"`
}

// The turn states a structured status may report. They are this executor's
// default vocabulary for the playbooks it runs, not the core's: the host
// publishes a turn's end for any status (domain.ValidTurnStatus), and what
// each means is for the playbook and the extensions that read it.
const (
	StateBuilding = "building"
	StateReview   = "review"
	StateHelp     = "help"
	StateDone     = "done"
	StateFinished = "finished"
)

// StatusSchema is the JSON schema a structured turn is asked to end with.
// Its descriptions say what each state means to Open Conduit and nothing
// about any one kind of Work: the playbook says what they mean for its own.
var StatusSchema = map[string]any{
	"type": "object",
	"description": "How this turn ends, for Open Conduit and the run's history. Nobody in the conversation sees it: " +
		"anything a person or another agent should get must be in your text, in the result, or in the tool call that delivers it.",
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
		"handoff": map[string]any{"type": "string", "description": "A note to the session that picks this work up next if this one has gone cold or grown too large: " +
			"what is pending, the judgement calls you made and why, and what to look at next. Intent only; leave out what the work's own record already shows."},
		"report": map[string]any{"type": "string", "description": "Optional: a write-up for the operator, in Markdown, shown with this turn in the run's history. " +
			"Use it for findings too long for the one-line summary that aren't written down anywhere else; leave it out otherwise."},
		"result": map[string]any{"type": "string", "description": "Only when another agent asked for this work: your answer to it, in full, in Markdown. " +
			"It is all that agent receives (not your summary or your final text), so give it with the state finished once you have answered. Leave it out otherwise."},
	},
	"required":             []string{"state", "summary"},
	"additionalProperties": false,
}

// statusSchema is the schema of a turn of Work asker asked for. When that is a
// person, it asks for their answer; for any other Work it is StatusSchema.
func statusSchema(asker modelprovider.Asker) map[string]any {
	if asker != modelprovider.AskedByPerson {
		return StatusSchema
	}
	schema, fields := maps.Clone(StatusSchema), maps.Clone(StatusSchema["properties"].(map[string]any))
	for name, description := range map[string]string{"summary": modelprovider.PersonSummary, "report": modelprovider.PersonReport, "result": modelprovider.PersonResult} {
		fields[name] = map[string]any{"type": "string", "description": description}
	}
	schema["description"] = "How this turn ends. The person who started this work by hand reads the result; the rest is for Open Conduit and the run's history."
	schema["properties"], schema["required"] = fields, []string{"state", "summary", "result"}
	return schema
}

// Tokens are a turn's token counts.
type Tokens struct {
	Input         int64 `json:"input"`
	Output        int64 `json:"output"`
	CacheRead     int64 `json:"cache_read"`
	CacheCreation int64 `json:"cache_creation"`
}

// Add returns the sum; nil counts as zero.
func (t *Tokens) Add(u *Tokens) *Tokens {
	if t == nil && u == nil {
		return nil
	}
	out := &Tokens{}
	for _, x := range []*Tokens{t, u} {
		if x != nil {
			out.Input += x.Input
			out.Output += x.Output
			out.CacheRead += x.CacheRead
			out.CacheCreation += x.CacheCreation
		}
	}
	return out
}

// Totals are a session's cumulative cost and per-model usage as claude
// reports them on a result: a resumed session reports since it began.
type Totals struct {
	Session string            `json:"session"`
	Cost    *float64          `json:"cost,omitempty"`
	Models  map[string]Tokens `json:"models,omitempty"`
	// Detail is the rest of what a cost is worked out from (cost.go).
	Detail map[string]modelDetail `json:"detail,omitempty"`
}

// parsed is how a turn ended, as read from claude's output.
type parsed struct {
	// Asked is the turn's (turnRecord.Asked), not parsed from output.
	Asked  bool
	OK     bool
	Status *Status
	// Text is claude's own result text: an unstructured turn's final
	// message, or what an error said.
	Text string
	// Final is the turn's final text (finalText), whatever the mode.
	Final      string
	Cost       *float64
	Tokens     *Tokens
	Models     []string
	ModelCalls int
	ToolCalls  int
	// Context is the session's context after the turn's last main-thread
	// model call (its input, cached or not, and its output), in tokens; 0
	// when the output carries no usage.
	Context  int64
	Error    string
	Subtype  string
	Limited  bool
	ResetsAt *time.Time
	// LimitClass is the only model family the limit is on (Account's Class),
	// "" for a limit on the whole account.
	LimitClass string
	// Refusal is why the model provider refused the turn (modelprovider's
	// reasons), "" when it didn't, and Permanent whether only a person can
	// fix it.
	Refusal   string
	Permanent bool
	// Cloud is the cloud provider the turn asked, a name in cloudEnvs, "" for
	// any other. Like Asked, it is the turn's.
	Cloud  string
	Totals *Totals
	// uses is what the turn used of each model, calls the requests its output
	// has, and Price whose prices Cost is worked out from
	// (extension.AttributionPrice).
	uses  map[string]modelUse
	calls []modelCall
	Price string
}

type result struct {
	Type             string                    `json:"type"`
	Subtype          string                    `json:"subtype"`
	IsError          bool                      `json:"is_error"`
	APIError         string                    `json:"api_error"`
	APIErrorStatus   any                       `json:"api_error_status"`
	APIErrorCode     string                    `json:"api_error_code"`
	Result           any                       `json:"result"`
	SessionID        string                    `json:"session_id"`
	TotalCostUSD     *float64                  `json:"total_cost_usd"`
	NumTurns         int                       `json:"num_turns"`
	StructuredOutput json.RawMessage           `json:"structured_output"`
	ModelUsage       map[string]map[string]any `json:"modelUsage"`
}

// lastResult is the last result in claude's output: one JSON object, or one
// per line (stream-json). A message that slipped in just after a result starts
// another in the same process; the totals are cumulative, so the last covers
// both.
func lastResult(stdout string) *result {
	var r result
	trimmed := strings.TrimSpace(stdout)
	if json.Unmarshal([]byte(trimmed), &r) == nil && r.Type == "result" {
		return &r
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var m result
		if json.Unmarshal([]byte(lines[i]), &m) == nil && m.Type == "result" {
			return &m
		}
	}
	return nil
}

// toolCalls counts the tool calls in the turn's assistant messages, a
// subagent's included.
func toolCalls(stdout string) int {
	n := 0
	for _, line := range strings.Split(stdout, "\n") {
		if !strings.Contains(line, `"tool_use"`) {
			continue
		}
		var m struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &m) != nil || m.Type != "assistant" {
			continue
		}
		for _, c := range m.Message.Content {
			if c.Type == "tool_use" {
				n++
			}
		}
	}
	return n
}

// statusTool is the tool claude offers a --json-schema turn to end with.
const statusTool = "StructuredOutput"

// finalTracker follows a turn's stream-json output for its final text: what
// the main thread wrote after its last tool call, the status call aside. It
// is what the person in the conversation reads as the turn's reply; text a
// subagent wrote, or text before a tool call ("let me look"), is not.
type finalTracker struct{ parts []string }

func (t *finalTracker) feed(line string) {
	if !strings.Contains(line, `"assistant"`) {
		return
	}
	var m struct {
		Type    string  `json:"type"`
		Parent  *string `json:"parent_tool_use_id"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(line), &m) != nil || m.Type != "assistant" || m.Parent != nil {
		return
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"name"`
	}
	if json.Unmarshal(m.Message.Content, &parts) != nil {
		var text string
		if json.Unmarshal(m.Message.Content, &text) == nil && strings.TrimSpace(text) != "" {
			t.parts = append(t.parts, strings.TrimSpace(text))
		}
		return
	}
	for _, p := range parts {
		switch {
		case p.Type == "text" && strings.TrimSpace(p.Text) != "":
			t.parts = append(t.parts, strings.TrimSpace(p.Text))
		case p.Type == "tool_use" && p.Name != statusTool:
			t.parts = nil
		}
	}
}

func (t *finalTracker) text() string { return strings.Join(t.parts, "\n\n") }

// finalText is the turn's final text (finalTracker) in its output.
func finalText(stdout string) string {
	var t finalTracker
	for _, line := range strings.Split(stdout, "\n") {
		t.feed(line)
	}
	return t.text()
}

// lastContext is the size of the session's context after the last model
// call of the main thread (a subagent's calls have their own context): the
// call's input, cached or not, and its output, which the next call reads.
func lastContext(stdout string) int64 {
	lines := strings.Split(stdout, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.Contains(lines[i], `"usage"`) {
			continue
		}
		var m struct {
			Type    string  `json:"type"`
			Parent  *string `json:"parent_tool_use_id"`
			Message struct {
				Usage *struct {
					Input         int64 `json:"input_tokens"`
					CacheRead     int64 `json:"cache_read_input_tokens"`
					CacheCreation int64 `json:"cache_creation_input_tokens"`
					Output        int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(lines[i]), &m) != nil || m.Type != "assistant" || m.Parent != nil || m.Message.Usage == nil {
			continue
		}
		u := m.Message.Usage
		return u.Input + u.CacheRead + u.CacheCreation + u.Output
	}
	return 0
}

func num(m map[string]any, k string) int64 {
	if f, ok := m[k].(float64); ok {
		return int64(f)
	}
	return 0
}

func modelTokens(raw map[string]map[string]any) map[string]Tokens {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]Tokens, len(raw))
	for model, m := range raw {
		out[model] = Tokens{Input: num(m, "inputTokens"), Output: num(m, "outputTokens"), CacheRead: num(m, "cacheReadInputTokens"), CacheCreation: num(m, "cacheCreationInputTokens")}
	}
	return out
}

// usage sums the tokens per model, less what before had for the same model,
// and lists the models that used any.
func usage(models, before map[string]Tokens) (*Tokens, []string) {
	if len(models) == 0 {
		return nil, nil
	}
	t := &Tokens{}
	var used []string
	for model, m := range models {
		b := before[model]
		u := Tokens{Input: m.Input - b.Input, Output: m.Output - b.Output, CacheRead: m.CacheRead - b.CacheRead, CacheCreation: m.CacheCreation - b.CacheCreation}
		if u == (Tokens{}) {
			continue
		}
		used = append(used, model)
		t = t.Add(&u)
	}
	sort.Strings(used)
	return t, used
}

// perTurn makes a parsed turn its own. On a resumed session claude reports
// the cost and tokens since the session began, so the totals of the session's
// previous result (kept in the executor's continuity) come off. A session that
// has gone backwards, as after a fork, is left as it is.
func perTurn(p parsed, prev *Totals) parsed {
	cur := p.Totals
	if cur == nil || cur.Session == "" || prev == nil || prev.Session != cur.Session {
		return p
	}
	if prev.Cost == nil || cur.Cost == nil || *prev.Cost > *cur.Cost {
		return p
	}
	for model, b := range prev.Models {
		m := cur.Models[model]
		if b.Input > m.Input || b.Output > m.Output || b.CacheRead > m.CacheRead || b.CacheCreation > m.CacheCreation {
			return p
		}
	}
	cost := *cur.Cost - *prev.Cost
	p.Cost = &cost
	p.Tokens, p.Models = usage(cur.Models, prev.Models)
	p.uses = usesSince(p.uses, prev)
	return p
}

// parse turns claude's output into a parsed turn. code is nil for an adopted
// turn, whose exit code is unknown.
func parse(stdout, stderr string, code *int, structured bool, now time.Time) parsed {
	r := lastResult(stdout)
	if r == nil {
		tail := strings.TrimSpace(stderr)
		if tail == "" {
			tail = strings.TrimSpace(stdout)
		}
		lines := strings.Split(tail, "\n")
		if len(lines) > 3 {
			lines = lines[len(lines)-3:]
		}
		tail = truncate(strings.Join(lines, " "), 300)
		exit := "unknown"
		if code != nil {
			exit = strconv.Itoa(*code)
		}
		msg := "claude exited " + exit + " without a result"
		if tail != "" {
			msg += ": " + tail
		}
		return parsed{Error: msg}
	}
	p := parsed{Subtype: r.Subtype, Cost: r.TotalCostUSD}
	if s, ok := r.Result.(string); ok {
		p.Text = s
	}
	models := modelTokens(r.ModelUsage)
	p.uses, p.calls = modelUses(r.ModelUsage), outputCalls(stdout)
	if r.SessionID != "" {
		p.Totals = &Totals{Session: r.SessionID, Cost: r.TotalCostUSD, Models: models, Detail: details(p.uses)}
	}
	p.ModelCalls, p.ToolCalls, p.Context = r.NumTurns, toolCalls(stdout), lastContext(stdout)
	p.Final = finalText(stdout)
	p.Tokens, p.Models = usage(models, nil)
	if r.IsError || (code != nil && *code != 0) {
		if p.Limited, p.ResetsAt, p.LimitClass = limitHit(r, stdout, now); !p.Limited && r.IsError {
			p.Refusal, p.Permanent = refusal(r, stdout)
		}
		text := truncate(p.Text, 300)
		// claude marks some failed turns "success", a limit hit among them: the
		// text alone says what went wrong.
		sub := r.Subtype
		switch {
		case text != "" && (sub == "success" || p.Limited):
			p.Error = text
		case text != "":
			p.Error = sub + ": " + text
		case p.Limited:
			p.Error = "hit the usage limit"
		case sub == "" || sub == "success":
			p.Error = "error"
		default:
			p.Error = sub
		}
		return p
	}
	if !structured {
		p.OK = true
		return p
	}
	var s Status
	if len(r.StructuredOutput) == 0 || json.Unmarshal(r.StructuredOutput, &s) != nil || s.State == "" {
		p.Error = fmt.Sprintf("the turn ended without a status (%s)", r.Subtype)
		return p
	}
	switch s.State {
	case StateBuilding, StateReview, StateHelp, StateDone, StateFinished:
	default:
		p.Error = "the turn ended with an unknown status"
		return p
	}
	p.OK = true
	p.Status = &s
	return p
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// limitHit reports whether a turn stopped on the subscription's usage limit,
// when the limit lifts if claude said, and the model family it is on when it
// is on one. The API error on the result or the
// assistant's stand-in message says so first-hand; claude's wording ("You've
// hit your session limit · resets 9:40am (Europe/London)") covers versions
// that don't carry it.
func limitHit(r *result, stdout string, now time.Time) (bool, *time.Time, string) {
	text, _ := r.Result.(string)
	hit := r.APIError == "usage_limit_reached" || limitText.MatchString(text)
	var resets *time.Time
	var class string
	for _, line := range strings.Split(stdout, "\n") {
		if !strings.Contains(line, `"resetsAt"`) || !strings.Contains(line, `"rejected"`) {
			continue
		}
		var m struct {
			APIError  string    `json:"api_error"`
			RateLimit rateLimit `json:"rate_limit_info"`
			Params    struct {
				RateLimit rateLimit `json:"rate_limit_info"`
			} `json:"api_error_params"`
		}
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		if m.APIError == "usage_limit_reached" {
			hit = true
		}
		// The assistant's error and the rate_limit_event before it both carry
		// the window that turned it away.
		for _, rl := range []rateLimit{m.Params.RateLimit, m.RateLimit} {
			if rl.Status == "rejected" && rl.ResetsAt > 0 {
				t := time.Unix(rl.ResetsAt, 0).UTC()
				resets, class = &t, limitClasses[rl.Type]
			}
		}
	}
	if !hit {
		return false, nil, ""
	}
	if resets == nil {
		resets, class = resetFromText(text, now), modelClass(limitText.FindString(text))
	}
	return true, resets, class
}

// refusal is why the model provider refused the turn, "" when it didn't,
// and whether only a person can fix it. The result carries the HTTP status and
// the provider's own code, when it gave one; claude's own name for the error,
// on its stand-in message, covers versions that don't.
func refusal(r *result, stdout string) (reason string, permanent bool) {
	text, _ := r.Result.(string)
	status := 0
	if f, ok := r.APIErrorStatus.(float64); ok {
		status = int(f)
	}
	switch name := apiErrorName(stdout); {
	case status != 0:
		reason = modelprovider.Classify(status, r.APIErrorCode, text)
	case r.APIError == "connection_failed", name == "server_error", name == "overloaded":
		// It couldn't connect, or the connection was cut off: claude has no
		// status then.
		reason = modelprovider.Unavailable
	default:
		switch name {
		case "rate_limit":
			reason = modelprovider.RateLimit
		case "billing_error":
			reason = modelprovider.NoCredit
		case "authentication_failed":
			reason = modelprovider.Auth
		case "invalid_request":
			// Only the message says more, such as a spend limit reached.
			reason = modelprovider.Classify(http.StatusBadRequest, r.APIErrorCode, text)
		}
	}
	return reason, modelprovider.Permanent(reason, status, r.APIErrorCode)
}

// apiErrorName is claude's name for the API error that ended the turn: the
// error on its last main-thread message, "" when that is no error.
func apiErrorName(stdout string) string {
	lines := strings.Split(stdout, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.Contains(lines[i], `"assistant"`) {
			continue
		}
		var m struct {
			Type   string  `json:"type"`
			Parent *string `json:"parent_tool_use_id"`
			Error  string  `json:"error"`
		}
		if json.Unmarshal([]byte(lines[i]), &m) == nil && m.Type == "assistant" && m.Parent == nil {
			return m.Error
		}
	}
	return ""
}

type rateLimit struct {
	Status   string `json:"status"`
	ResetsAt int64  `json:"resetsAt"`
	Type     string `json:"rateLimitType"`
}

var (
	limitText = regexp.MustCompile(`(?i)you've hit your .*limit`)
	// "resets 9:40am (Europe/London)", "resets 3am (Europe/London)",
	// "resets Oct 27, 3pm (Europe/London)".
	resetText = regexp.MustCompile(`(?i)resets (?:([A-Z][a-z]{2}) (\d{1,2}),? )?(\d{1,2})(?::(\d{2}))?\s*(am|pm)(?: \(([^)]+)\))?`)
)

// resetFromText reads the reset time out of claude's limit message: the next
// such time after now, in the zone it names (the local one if it names none
// or one this machine doesn't know).
func resetFromText(text string, now time.Time) *time.Time {
	m := resetText.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	loc := time.Local
	if m[6] != "" {
		if l, err := time.LoadLocation(m[6]); err == nil {
			loc = l
		}
	}
	hour, _ := strconv.Atoi(m[3])
	minute, _ := strconv.Atoi(m[4])
	if hour == 12 {
		hour = 0
	}
	if strings.EqualFold(m[5], "pm") {
		hour += 12
	}
	local := now.In(loc)
	if m[1] != "" {
		month, err := time.Parse("Jan", m[1])
		if err != nil {
			return nil
		}
		day, _ := strconv.Atoi(m[2])
		t := time.Date(local.Year(), month.Month(), day, hour, minute, 0, 0, loc)
		if t.Before(now.Add(-24 * time.Hour)) {
			t = t.AddDate(1, 0, 0)
		}
		t = t.UTC()
		return &t
	}
	t := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc)
	if !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	t = t.UTC()
	return &t
}
