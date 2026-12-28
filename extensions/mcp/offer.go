package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// What a server offers, in the form an entry's config pins it, so an
// operator adds a server by copying what they approve. The bridge lists the
// tools and events itself, as it does before each call, so what is shown is
// what a call will be checked against.

// Offer is what a server offers: the MCP revision it was spoken to in, and
// each tool and event as an entry's tools and events take it. Unusable are
// those no entry can take as they are. Changes, for an entry that exists, is
// how the server differs from what the entry pins, and nil otherwise.
type Offer struct {
	Version  string     `json:"version"`
	Tools    []Tool     `json:"tools"`
	Events   []Event    `json:"events,omitempty"`
	Unusable []Unusable `json:"unusable,omitempty"`
	Changes  []Change   `json:"changes,omitzero"`
}

// The kinds of thing a server offers.
const (
	KindTool  = "tool"
	KindEvent = "event"
)

// Unusable is a tool or event no entry can take, and why.
type Unusable struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// How a server's tool or event differs from what an entry pins.
const (
	ChangeAdded    = "added"
	ChangeRemoved  = "removed"
	ChangeReworded = "reworded"
)

// Change is a tool or event the server has added, removed or reworded (its
// description or a schema) since the entry's config was approved, with what
// was approved and what the server says now.
type Change struct {
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Change   string   `json:"change"`
	Approved *Wording `json:"approved,omitempty"`
	Current  *Wording `json:"current,omitempty"`
}

// drifts reports whether the bridge refuses the tool or event for it. One
// the server added is only news: nothing is offered until it is listed.
func (c Change) drifts() bool { return c.Change != ChangeAdded }

// Wording is what a config pins of a tool or event.
type Wording struct {
	Description   string          `json:"description"`
	InputSchema   json.RawMessage `json:"input_schema,omitempty"`
	PayloadSchema json.RawMessage `json:"payload_schema,omitempty"`
}

func (w Wording) same(x Wording) bool {
	return w.Description == x.Description && sameWhenGiven(w.InputSchema, x.InputSchema) && sameWhenGiven(w.PayloadSchema, x.PayloadSchema)
}

func sameWhenGiven(a, b json.RawMessage) bool {
	return len(a) == 0 && len(b) == 0 || sameJSON(a, b)
}

// listing is what a server lists.
type listing struct {
	version string
	tools   []ServerTool
	events  []ServerEvent
}

// list asks the server for its tools and, when it offers any, its events. A
// server that doesn't know the method has none.
func (s *session) list(ctx context.Context) (listing, error) {
	l := listing{version: s.version}
	unknown := func(err error) bool {
		var rpc *rpcError
		return errors.As(err, &rpc) && rpc.Code == codeMethodNotFound
	}
	var err error
	if l.tools, err = s.tools(ctx); err != nil && !unknown(err) {
		return l, err
	}
	if s.modern && s.offers(EventsExtension) {
		if l.events, err = s.events(ctx); err != nil && !unknown(err) {
			return l, err
		}
	}
	return l, nil
}

func pinnedTool(t Tool) Wording {
	return Wording{Description: t.Description, InputSchema: t.InputSchema}
}
func pinnedEventWording(e Event) Wording {
	return Wording{Description: e.Description, InputSchema: e.InputSchema, PayloadSchema: e.PayloadSchema}
}
func (t ServerTool) wording() Wording {
	return Wording{Description: t.Description, InputSchema: t.InputSchema}
}
func (e ServerEvent) wording() Wording {
	return Wording{Description: e.Description, InputSchema: e.InputSchema, PayloadSchema: e.PayloadSchema}
}

// changes is how the server differs from what cfg pins: first what the entry
// takes, in its order, then what the server has added.
func changes(cfg Config, l listing) []Change {
	out := []Change{}
	pinned := func(kind, name string, approved Wording, current *Wording) {
		switch {
		case current == nil:
			out = append(out, Change{Kind: kind, Name: name, Change: ChangeRemoved, Approved: &approved})
		case !approved.same(*current):
			out = append(out, Change{Kind: kind, Name: name, Change: ChangeReworded, Approved: &approved, Current: current})
		}
	}
	tools, events := map[string]Wording{}, map[string]Wording{}
	var order []Change
	note := func(seen map[string]Wording, kind, name string, w Wording) {
		if _, twice := seen[name]; !twice {
			seen[name] = w
			order = append(order, Change{Kind: kind, Name: name, Change: ChangeAdded, Current: &w})
		}
	}
	for _, t := range l.tools {
		note(tools, KindTool, t.Name, t.wording())
	}
	for _, e := range l.events {
		note(events, KindEvent, e.Name, e.wording())
	}
	find := func(seen map[string]Wording, name string) *Wording {
		if w, ok := seen[name]; ok {
			return &w
		}
		return nil
	}
	for _, t := range cfg.Tools {
		pinned(KindTool, t.Name, pinnedTool(t), find(tools, t.Name))
	}
	for _, e := range cfg.Events {
		pinned(KindEvent, e.Name, pinnedEventWording(e), find(events, e.Name))
	}
	for _, c := range order {
		_, event := cfg.eventNamed(c.Name)
		taken := c.Kind == KindEvent && event || c.Kind == KindTool && slices.ContainsFunc(cfg.Tools, func(t Tool) bool { return t.Name == c.Name })
		if !taken {
			out = append(out, c)
		}
	}
	return out
}

// offerOf is what the server lists as an entry of type typ takes it. What cfg
// already takes keeps the settings the operator gave it (its operation,
// summary, toolset and the rest), with the server's words of now.
func offerOf(typ string, l listing, cfg Config) Offer {
	o := Offer{Version: l.version, Tools: []Tool{}}
	// The operations taken so far. What cfg takes keeps its own, so those are
	// taken first.
	ops := map[string]bool{}
	for _, t := range cfg.Tools {
		ops[t.op()] = true
		ops[t.wait()] = ops[t.wait()] || t.Task
	}
	for _, e := range cfg.Events {
		ops[e.wait()] = true
	}
	unusable := func(kind, name, reason string) {
		o.Unusable = append(o.Unusable, Unusable{Kind: kind, Name: name, Reason: reason})
	}
	seen := map[string]bool{}
	for _, s := range l.tools {
		if seen[s.Name] {
			unusable(KindTool, s.Name, "the server lists it twice")
			continue
		}
		seen[s.Name] = true
		t := Tool{Name: s.Name}
		if i := slices.IndexFunc(cfg.Tools, func(t Tool) bool { return t.Name == s.Name }); i >= 0 {
			t = cfg.Tools[i]
		} else if !extension.EntryOperationSegment(s.Name) || ops[s.Name] {
			t.Operation = operationFor(s.Name, "", ops)
		}
		t.Description, t.InputSchema = s.Description, s.InputSchema
		reason := takes(typ, Config{Tools: []Tool{t}})
		if reason != "" && t.Summary == "" {
			// A description that gives no summary is no reason not to take it.
			t.Summary = "Calls the MCP server's " + t.op() + " tool"
			reason = takes(typ, Config{Tools: []Tool{t}})
		}
		if reason == "" && typ == HTTPType {
			if _, err := headerMarks(t.InputSchema); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			unusable(KindTool, s.Name, reason)
			continue
		}
		ops[t.op()] = true
		o.Tools = append(o.Tools, t)
	}
	clear(seen)
	for _, s := range l.events {
		if seen[s.Name] {
			unusable(KindEvent, s.Name, "the server lists it twice")
			continue
		}
		seen[s.Name] = true
		e := Event{Name: s.Name}
		if had, ok := cfg.eventNamed(s.Name); ok {
			e = had
		} else if !extension.EntryOperationSegment(e.op()) || !extension.EntryOperationSegment(e.wait()) || ops[e.wait()] {
			e.Operation = operationFor(s.Name, WaitSuffix, ops)
		}
		e.Description, e.InputSchema, e.PayloadSchema = s.Description, s.InputSchema, s.PayloadSchema
		reason := takes(typ, Config{Events: []Event{e}})
		if reason != "" && e.Summary == "" {
			e.Summary = "Waits for the MCP server's " + e.op() + " event"
			reason = takes(typ, Config{Events: []Event{e}})
		}
		if reason != "" {
			unusable(KindEvent, s.Name, reason)
			continue
		}
		ops[e.wait()] = true
		o.Events = append(o.Events, e)
	}
	return o
}

// takes is why an entry of type typ can't take the one tool or event of cfg,
// or "": Parse's own answer, so config check says the same.
func takes(typ string, cfg Config) string {
	if typ == StdioType {
		cfg.Command = []string{"server"}
	} else {
		cfg.URL = "https://mcp.invalid/mcp"
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "its schema isn't JSON"
	}
	if _, err = Parse(typ, raw); err == nil {
		return ""
	}
	return problem(err)
}

// problem is what a config refusal says, without its path.
func problem(err error) string {
	var bad *extension.ConfigError
	if errors.As(err, &bad) && len(bad.Diagnostics) > 0 {
		return bad.Diagnostics[0].Message
	}
	return err.Error()
}

var (
	wordStart  = regexp.MustCompile(`([a-z0-9])([A-Z])|([A-Z])([A-Z][a-z])`)
	notSegment = regexp.MustCompile(`[^a-z0-9_-]+`)
)

// maxSegment is the longest name extension.EntryOperationSegment allows.
const maxSegment = 63

// operationFor is an operation name for a server's name that can't be one, or
// that another operation has: lookupCustomer is lookup_customer. suffix is
// what the operation's own name ends in, which it leaves room for.
func operationFor(name, suffix string, taken map[string]bool) string {
	s := strings.ToLower(wordStart.ReplaceAllString(name, "${1}${3}_${2}${4}"))
	s = strings.Trim(notSegment.ReplaceAllString(s, "_"), "_-")
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = strings.TrimSuffix("op_"+s, "_")
	}
	for i := 1; ; i++ {
		n := ""
		if i > 1 {
			n = "_" + strconv.Itoa(i)
		}
		op := s[:min(len(s), maxSegment-len(suffix)-len(n))] + n
		if !taken[op+suffix] {
			return op
		}
	}
}
