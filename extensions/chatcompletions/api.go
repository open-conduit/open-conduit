package chatcompletions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// Message is one Chat Completions message as the executor keeps it in a
// Work's conversation: system, user, assistant (text and/or tool calls)
// or tool (one call's result).
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// MarshalJSON leaves out an assistant message's empty content when it
// carries tool calls, which every provider accepts, rather than an empty
// string, which some refuse.
func (m Message) MarshalJSON() ([]byte, error) {
	type wire struct {
		Role       string     `json:"role"`
		Content    *string    `json:"content,omitempty"`
		ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
	}
	w := wire{Role: m.Role, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID}
	if m.Content != "" || len(m.ToolCalls) == 0 {
		w.Content = &m.Content
	}
	return json.Marshal(w)
}

// ToolCall is one function call an assistant message asks for.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall is a call's function name and its arguments, a JSON text.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is one function the model may call.
type Tool struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

// FunctionDef is a tool's name, description and JSON Schema parameters.
type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// reply is one answered request: the assistant message, why it stopped
// and what it cost.
type reply struct {
	Message      Message
	FinishReason string
	Model        string
	Usage        roundUsage
}

// roundUsage is one round's usage as the provider reports it.
type roundUsage struct {
	Model            string   `json:"model,omitempty"`
	PromptTokens     uint64   `json:"prompt_tokens"`
	CompletionTokens uint64   `json:"completion_tokens"`
	CachedTokens     uint64   `json:"cached_tokens,omitempty"`
	Cost             *float64 `json:"cost,omitempty"`
}

// Why a request failed, as the attempt's reason.
const (
	failRateLimit = modelprovider.RateLimit
	failProvider  = modelprovider.Unavailable
	failTimeout   = "timeout"
	failContext   = "context_limit"
	failAuth      = modelprovider.Auth
	failCredit    = modelprovider.NoCredit
	failNotFound  = "not_found"
	failRequest   = "request_refused"
	failMalformed = "malformed_reply"
)

// requestError is a request that got no usable reply: its reason, the time
// the provider said to come back, if it named one, the HTTP status and the
// provider's own code, when it gave them, and a short detail that never holds
// the request.
type requestError struct {
	Reason  string
	ResetAt *time.Time
	Status  int
	Code    string
	Detail  string
}

func (e *requestError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s (HTTP %d): %s", e.Reason, e.Status, e.Detail)
	}
	return e.Reason + ": " + e.Detail
}

// endpoint is one binding's Chat Completions endpoint.
type endpoint struct {
	url     string
	key     string
	headers map[string]string
	model   string
	extra   map[string]json.RawMessage
	timeout time.Duration
	client  *http.Client
	now     func() time.Time
}

// maxReply bounds a reply body.
const maxReply = 16 << 20

// asksForCaching says that the endpoint at base caches the model's prompts only
// for a request that asks, as OpenRouter does for Claude: without it, each round
// of a turn pays the full price of the whole conversation again. Asked at the top
// of the request, it moves the end of what is cached along as the conversation
// grows (https://openrouter.ai/docs/guides/best-practices/prompt-caching). Other
// models there are cached without asking, and another endpoint may refuse a field
// it doesn't know.
func asksForCaching(base, model string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return (host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai")) && strings.HasPrefix(strings.TrimPrefix(model, "~"), "anthropic/")
}

// complete sends one request, of the messages wire gives, and decodes its
// reply. ctx cancelling is returned as ctx's error, so the caller can tell an
// interrupt from a request that ran out of time.
func (p *endpoint) complete(ctx context.Context, messages []any, tools []Tool) (reply, error) {
	body := map[string]any{}
	for k, v := range p.extra {
		body[k] = v
	}
	if _, set := body["cache_control"]; !set && asksForCaching(p.url, p.model) {
		body["cache_control"] = map[string]string{"type": "ephemeral"}
	}
	body["model"], body["messages"], body["stream"] = p.model, messages, false
	if len(tools) > 0 {
		body["tools"] = tools
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return reply{}, &requestError{Reason: failRequest, Detail: "the request could not be encoded"}
	}
	rctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, p.url+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return reply{}, &requestError{Reason: failRequest, Detail: "the request could not be made"}
	}
	for k, v := range p.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return reply{}, ctx.Err()
		}
		if rctx.Err() != nil {
			return reply{}, &requestError{Reason: failTimeout, Detail: fmt.Sprintf("no reply within %s", p.timeout)}
		}
		if resp != nil {
			// The client has both only when it stops following redirects, so
			// the endpoint answered.
			return reply{}, &requestError{Reason: failRequest, Status: resp.StatusCode, Detail: "the endpoint redirects without end"}
		}
		return reply{}, &requestError{Reason: failProvider, Detail: "the endpoint could not be reached"}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		if ctx.Err() != nil {
			return reply{}, ctx.Err()
		}
		if rctx.Err() != nil {
			return reply{}, &requestError{Reason: failTimeout, Detail: fmt.Sprintf("no complete reply within %s", p.timeout)}
		}
		return reply{}, &requestError{Reason: failProvider, Detail: "the reply was cut off"}
	}
	if len(data) > maxReply {
		return reply{}, &requestError{Reason: failMalformed, Detail: "the reply is larger than 16 MiB"}
	}
	if resp.StatusCode != http.StatusOK {
		return reply{}, p.statusError(resp, data)
	}
	return decodeReply(data)
}

// statusError classifies a refused request. A rate limit, a server error or
// an overloaded provider may pass, at the time the provider says to come back
// (Retry-After) when it names one; a context-length refusal says the
// conversation outgrew the model; bad credentials or an unknown model
// won't cure themselves. An account out of credit, whatever status says so,
// is its own reason: a person adds credit rather than a key.
func (p *endpoint) statusError(resp *http.Response, data []byte) error {
	code, detail := providerCode(data), providerMessage(data)
	e := &requestError{Reason: classify(resp.StatusCode, code, detail), Status: resp.StatusCode, Code: code, Detail: detail}
	if !e.permanent() && (e.Status == http.StatusTooManyRequests || e.Reason == failProvider) {
		e.ResetAt = retryAfter(resp.Header.Get("Retry-After"), p.now())
	}
	return e
}

// classify is the reason for a refusal with an HTTP status, whether it came as
// the response's own or in an error in a 200 body (0 when that names
// none, or only a word such as "model_not_found"), so a provider's refusal
// reads the same either way. One with no HTTP status is a refusal like any other:
// the provider answered, so it is no outage to wait out. code is the
// provider's own (providerCode).
func classify(status int, code, detail string) string {
	switch {
	case status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests && contextLimit(detail):
		return failContext
	case status == http.StatusNotFound:
		return failNotFound
	}
	if reason := modelprovider.Classify(status, code, detail); reason != "" {
		return reason
	}
	return failRequest
}

// permanent reports a refusal trying again won't cure: an unknown model, or
// one only a person can fix (modelprovider.Permanent).
func (e *requestError) permanent() bool {
	return e.Reason == failNotFound || modelprovider.Permanent(e.Reason, e.Status, e.Code)
}

// contextLimit reports a refusal that names the model's context length.
func contextLimit(detail string) bool {
	d := strings.ToLower(detail)
	return strings.Contains(d, "context_length") || strings.Contains(d, "context length") || strings.Contains(d, "context window") || strings.Contains(d, "maximum context") || strings.Contains(d, "too many tokens")
}

// providerCode is the provider's own code for a refusal, "" when it gives
// none: where Anthropic puts it ({"error": {"details": {"error_code"}}}), or
// else where OpenAI does ({"error": {"code"}}), when that is a word.
func providerCode(data []byte) string {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				ErrorCode string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	// A field of another type is left empty and the rest still read.
	_ = json.Unmarshal(data, &body)
	if c := body.Error.Details.ErrorCode; c != "" {
		return c
	}
	return body.Error.Code
}

// providerMessage is the error message a refusal carries ({"error":
// {"message"}}, or {"error": "…"}), clipped, or else the start of the body.
func providerMessage(data []byte) string {
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	msg := ""
	if json.Unmarshal(data, &body) == nil && len(body.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body.Error, &obj) == nil && obj.Message != "" {
			msg = obj.Message
		} else {
			_ = json.Unmarshal(body.Error, &msg)
		}
	}
	if msg == "" {
		msg = string(data)
	}
	return truncate(strings.TrimSpace(msg), 500)
}

// retryAfter is a Retry-After header's time: seconds or an HTTP date.
// Nil when absent, unreadable or past.
func retryAfter(v string, now time.Time) *time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	var at time.Time
	if s, err := strconv.ParseFloat(v, 64); err == nil && s >= 0 && s < 7*24*3600 {
		at = now.Add(time.Duration(s * float64(time.Second)))
	} else if t, err := http.ParseTime(v); err == nil {
		at = t
	} else {
		return nil
	}
	if !at.After(now) {
		return nil
	}
	at = at.UTC().Truncate(time.Second).Add(time.Second)
	return &at
}

// decodeReply reads a 200 reply, tolerating what providers differ in:
// an error object in a 200 body, content as a string, null or a list of
// text parts, and arguments as a JSON text or an object.
func decodeReply(data []byte) (reply, error) {
	var body struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content   json.RawMessage `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens        uint64   `json:"prompt_tokens"`
			CompletionTokens    uint64   `json:"completion_tokens"`
			Cost                *float64 `json:"cost"`
			PromptTokensDetails *struct {
				CachedTokens uint64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return reply{}, &requestError{Reason: failMalformed, Detail: "the reply is not a Chat Completions object"}
	}
	if len(body.Choices) == 0 {
		if len(body.Error) > 0 && string(body.Error) != "null" {
			// An error in a 200 body (OpenRouter passes a provider's
			// failure on this way) carries its HTTP code, when it has one.
			var e struct {
				Code json.RawMessage `json:"code"`
			}
			_ = json.Unmarshal(body.Error, &e)
			detail := providerMessage(data)
			name := strings.Trim(string(e.Code), `"`)
			code := status(name)
			if strings.Contains(name, "rate") {
				code = http.StatusTooManyRequests
			}
			own := providerCode(data)
			return reply{}, &requestError{Reason: classify(code, own, detail), Status: code, Code: own, Detail: detail}
		}
		return reply{}, &requestError{Reason: failMalformed, Detail: "the reply has no choices"}
	}
	c := body.Choices[0]
	r := reply{FinishReason: c.FinishReason, Model: body.Model}
	r.Message = Message{Role: "assistant", Content: textContent(c.Message.Content)}
	for _, call := range c.Message.ToolCalls {
		args := strings.TrimSpace(string(call.Function.Arguments))
		var s string
		if json.Unmarshal(call.Function.Arguments, &s) == nil {
			args = s
		}
		if args == "null" {
			args = ""
		}
		r.Message.ToolCalls = append(r.Message.ToolCalls, ToolCall{ID: call.ID, Type: "function", Function: FunctionCall{Name: call.Function.Name, Arguments: args}})
	}
	r.Usage.Model = body.Model
	if u := body.Usage; u != nil {
		r.Usage.PromptTokens, r.Usage.CompletionTokens, r.Usage.Cost = u.PromptTokens, u.CompletionTokens, u.Cost
		if u.PromptTokensDetails != nil {
			r.Usage.CachedTokens = u.PromptTokensDetails.CachedTokens
		}
	}
	return r, nil
}

// status is an error body's HTTP code, 0 when it isn't one.
func status(code string) int {
	n, err := strconv.Atoi(code)
	if err != nil || n < 100 || n > 599 {
		return 0
	}
	return n
}

// textContent is a message's content as text: a string, the text parts
// of a list, or "" for null.
func textContent(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

// asRequestError unwraps a requestError.
func asRequestError(err error) (*requestError, bool) {
	var re *requestError
	ok := errors.As(err, &re)
	return re, ok
}
