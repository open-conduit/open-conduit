// Package human is the `human` extension (issue #52): private decisions a
// person makes for Work, wherever the Work came from.
//
// An agent calls `human.ask {question, options?, context?, deadline?}`. Its
// Work parks on a translated wait whose one dependency is a fresh `ask/<id>`
// key that no Work owns; the scope's `human` entry decides who may answer
// and where the ask is shown. A person answers through an action the
// extension authorises (the TUI's "answer" on the asking Work); the action's
// Event lands on the ask key under core.action and is aliased into the
// asking Work, which wakes on the first one. Nothing about the ask is
// projected to the Work's source.
package human

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Type is the extension type, the toolbelt registration name and the
// correlation source of ask keys.
const Type = "human"

// SurfaceTUI shows an ask on the asking Work in the TUI (its annotations)
// and answers it through the Work's "answer" action.
const SurfaceTUI = "tui"

// DefaultResponder is the owner's own operator credential (the state
// directory's), who answers from the TUI, the web view or the CLI. A named
// operator (operator:alice) is not it: a scope lets others answer by
// listing them, or a bare "operator" for any operator, in responders.
var DefaultResponder = extension.LocalOperator.Kind + ":" + extension.LocalOperator.ID

// Config is a scope's `human` entry.
type Config struct {
	// Responders are who may answer this scope's asks, each "kind:id" (a
	// caller identity) or a bare kind for any caller of that kind. Default
	// ["operator:local"].
	Responders []string `json:"responders,omitempty"`
	// Surfaces does nothing. It has one value, ["tui"], and where an ask is
	// shown isn't decided by it. Configs that have it are still read.
	Surfaces []string `json:"surfaces,omitempty"`
	// Gates are operations that need a person's approval before they run,
	// whoever calls them (see Gate), and Work that needs it before it first
	// starts (see StartGate).
	Gates []GateConfig `json:"gates,omitempty"`
}

// GateConfig is one approval gate of a scope's `human` entry.
type GateConfig struct {
	// Operations are toolbelt operation names ("github.pr.create"), or a
	// prefix ending in ".*" for every operation under it ("deploy.*").
	Operations []string `json:"operations,omitempty"`
	// ForBindings, when set, narrows Operations to calls made by a run on
	// one of these bindings, read from the calling Execution as stored, so
	// other bindings in the scope call the operations without approval.
	// Each must name a binding of the scope. It needs Operations, and does
	// not narrow Kinds or Bindings.
	ForBindings []string `json:"for_bindings,omitempty"`
	// Input, when set, narrows Operations to calls whose input has each of
	// these top-level fields with exactly this JSON value ({"role":
	// "write"}), so one operation can need approval for some inputs and
	// not others. A call whose input lacks a field, or has another value,
	// isn't held by the gate. It needs Operations, and does not narrow
	// Kinds or Bindings.
	Input map[string]json.RawMessage `json:"input,omitempty"`
	// Kinds are Work kinds ("github.issue"), or a prefix ending in ".*",
	// whose Work needs approval before its first attempt starts.
	Kinds []string `json:"kinds,omitempty"`
	// Bindings are binding names whose Work needs approval before its
	// first attempt starts on them.
	Bindings []string `json:"bindings,omitempty"`
	// Responders are who may approve, as in Config.Responders. Default the
	// entry's responders.
	Responders []string `json:"responders,omitempty"`
	// Timeout is how long an approval request waits for an answer, a Go
	// duration ("24h", at most a year). With no answer by then, the call
	// is refused, or with Escalate set, escalated. Default "24h".
	Timeout string `json:"timeout,omitempty"`
	// ValidFor, when set, makes an approval a grant with a life: once the
	// approved call goes through, the same call (the same operation and
	// input) from the same Work passes the gate without asking until
	// ValidFor has passed, a Go duration from 1m to 24h. What a person
	// approves is then "this run may do this now", not "this one process
	// may". Unset, an approval lets the call through once.
	ValidFor string `json:"valid_for,omitempty"`
	// Escalate, when set, widens an unanswered request to more responders
	// once Timeout passes, rather than refusing it; the call is refused
	// only if nobody answers by the escalation's own timeout as well.
	Escalate *EscalateConfig `json:"escalate,omitempty"`
	// Label, when set, says what a held call does in the words of the
	// person asked to approve it: a verb phrase that follows "wants to",
	// with {field} for a top-level value of the call's input ("sign in to
	// git for {path}"). It replaces the operation's own sentence; when a
	// field it names is absent, that sentence is used instead. For a start
	// gate, it says what the Work wants to do when it starts.
	Label string `json:"label,omitempty"`
	// Fields, when set, are the call's top-level input fields the person
	// asked is shown, each with the name it is shown under ("" keeps the
	// field's own: {"path": "Repository", "host": ""}). Unset, every
	// top-level value is shown under its field's name.
	Fields map[string]string `json:"fields,omitempty"`
	// Confirm, when set, is the option (approve or refuse) a person
	// confirms before it is sent, for a call where a slip would cost.
	Confirm string `json:"confirm,omitempty"`
	// timeout is Timeout parsed, and validFor ValidFor.
	timeout, validFor time.Duration
}

// EscalateConfig is who an unanswered approval request goes to next.
type EscalateConfig struct {
	// Responders may answer the request once it escalates, as well as the
	// gate's own. Required.
	Responders []string `json:"responders"`
	// Timeout is how much longer the escalated request waits, as the
	// gate's Timeout. Default "24h".
	Timeout string `json:"timeout,omitempty"`
	timeout time.Duration
}

// maxLabel bounds a gate's label, and maxFieldName a name its fields give.
const (
	maxLabel     = 200
	maxFieldName = 100
)

// DefaultGateTimeout is how long an approval request waits by default.
const DefaultGateTimeout = 24 * time.Hour

// maxGrant is the longest an approval's grant may last (valid_for).
const maxGrant = 24 * time.Hour

// maxGateTimeout is the longest an approval request may wait: the
// longest a wait's timeout may be.
const maxGateTimeout = 365 * 24 * time.Hour

var gateOperation = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,127}$`)

// ParseConfig parses and checks an entry's config, filling defaults. Its
// refusal is an *extension.ConfigError naming every field that is wrong.
func ParseConfig(data json.RawMessage) (Config, error) {
	var c Config
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, err
	}
	ce := &extension.ConfigError{}
	if len(c.Responders) == 0 {
		c.Responders = []string{DefaultResponder}
	}
	checkResponders(ce, "/responders", c.Responders)
	for i := range c.Gates {
		c.Gates[i].check(ce, extension.ConfigPointer("gates", i), c.Responders)
	}
	for i, s := range c.Surfaces {
		if s != SurfaceTUI {
			ce.Add(extension.ConfigPointer("surfaces", i), "unknown_surface", "surfaces must be "+SurfaceTUI+", the only place an ask can be shown")
		}
	}
	if len(c.Surfaces) == 0 {
		c.Surfaces = []string{SurfaceTUI}
	}
	return c, ce.Err()
}

// check adds to ce what is wrong with the gate at path, and fills its defaults;
// responders are the entry's.
func (g *GateConfig) check(ce *extension.ConfigError, path string, responders []string) {
	if len(g.Operations) == 0 && len(g.Kinds) == 0 && len(g.Bindings) == 0 && len(g.ForBindings) == 0 && len(g.Input) == 0 && len(g.Fields) == 0 && g.ValidFor == "" {
		ce.Add(path, "empty_gate", "a gate must name at least one of operations, kinds or bindings")
	}
	for i, k := range g.Kinds {
		if name := strings.TrimSuffix(k, ".*"); !gateOperation.MatchString(name) || strings.HasSuffix(name, ".") {
			ce.Add(path+extension.ConfigPointer("kinds", i), "invalid_kind", "kinds takes a Work kind or a prefix ending in .* (for example github.issue or github.*)")
		}
	}
	for _, l := range []struct {
		field string
		names []string
	}{{"bindings", g.Bindings}, {"for_bindings", g.ForBindings}} {
		for i, b := range l.names {
			if !validPart(b) {
				ce.Add(path+extension.ConfigPointer(l.field, i), "invalid_binding", l.field+" must be binding names")
			}
		}
	}
	if len(g.Operations) == 0 {
		// Each of these narrows or shows a call to one of the gate's operations.
		if len(g.ForBindings) > 0 {
			ce.Add(path+"/for_bindings", "missing_operations", "for_bindings needs operations, which it narrows; a binding's Work that needs approval to start goes in bindings")
		}
		if len(g.Input) > 0 {
			ce.Add(path+"/input", "missing_operations", "input needs operations, whose input it matches")
		}
		if g.ValidFor != "" {
			ce.Add(path+"/valid_for", "missing_operations", "valid_for needs operations, whose approval it lengthens")
		}
		if len(g.Fields) > 0 {
			ce.Add(path+"/fields", "missing_operations", "fields needs operations, whose input it shows")
		}
	}
	for _, field := range slices.Sorted(maps.Keys(g.Input)) {
		if field == "" {
			ce.Add(path+"/input", "empty_field", "an input field needs a name")
		}
		canon, err := canonical(g.Input[field])
		if err != nil {
			ce.Add(path+extension.ConfigPointer("input", field), "invalid_value", "an input field needs a JSON value to match")
		}
		g.Input[field] = canon
	}
	for i, op := range g.Operations {
		at, name := path+extension.ConfigPointer("operations", i), strings.TrimSuffix(op, ".*")
		switch {
		case !gateOperation.MatchString(name) || strings.HasSuffix(name, "."):
			ce.Add(at, "invalid_operation", "operations takes an operation name or a prefix ending in .* (for example github.pr.create or deploy.*)")
		case extension.BuiltinOperation(name):
			ce.Add(at, "builtin_operation", "a gate can't hold a builtin toolbelt operation; name an extension's operation")
		case name == Type || strings.HasPrefix(name, Type+"."):
			ce.Add(at, "own_operation", "human's own operations can't need approval")
		}
	}
	if len(g.Responders) == 0 {
		g.Responders = responders
	} else {
		checkResponders(ce, path+"/responders", g.Responders)
	}
	g.timeout = gateTimeout(ce, path+"/timeout", g.Timeout)
	if g.ValidFor != "" {
		d, err := time.ParseDuration(g.ValidFor)
		if err != nil || d < time.Minute || d > maxGrant {
			ce.Add(path+"/valid_for", "out_of_range", "valid_for must be a duration from 1m to 24h, such as 15m")
		}
		g.validFor = d
	}
	if len(g.Label) > maxLabel || strings.ContainsAny(g.Label, "\r\n") {
		ce.Add(path+"/label", "invalid_label", fmt.Sprintf("label must be one line of at most %d bytes", maxLabel))
	}
	for _, field := range slices.Sorted(maps.Keys(g.Fields)) {
		if name := g.Fields[field]; field == "" || len(name) > maxFieldName || strings.ContainsAny(name, "\r\n") {
			ce.Add(path+extension.ConfigPointer("fields", field), "invalid_field", fmt.Sprintf("fields needs a field name, and a name to show it under of one line of at most %d bytes", maxFieldName))
		}
	}
	if g.Confirm != "" && g.Confirm != OptionApprove && g.Confirm != OptionRefuse {
		ce.Add(path+"/confirm", "unknown_option", "confirm must be "+OptionApprove+" or "+OptionRefuse)
	}
	if e := g.Escalate; e != nil {
		if len(e.Responders) == 0 {
			ce.Add(path+"/escalate/responders", "missing_responders", "escalate.responders must name who an unanswered request goes to next")
		}
		checkResponders(ce, path+"/escalate/responders", e.Responders)
		e.timeout = gateTimeout(ce, path+"/escalate/timeout", e.Timeout)
		if g.timeout+e.timeout > maxGateTimeout {
			ce.Add(path+"/escalate/timeout", "out_of_range", "timeout and escalate.timeout together must be at most 8760h")
		}
	}
}

// gateTimeout parses the timeout at path, DefaultGateTimeout when it is empty,
// and adds to ce what is wrong with it. One that is wrong is 0.
func gateTimeout(ce *extension.ConfigError, path, s string) time.Duration {
	if s == "" {
		return DefaultGateTimeout
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Minute || d > maxGateTimeout {
		ce.Add(path, "out_of_range", "a timeout must be a duration from 1m to 8760h, such as 24h")
		return 0
	}
	return d
}

// checkResponders adds what is wrong with the responders listed at path.
func checkResponders(ce *extension.ConfigError, path string, responders []string) {
	for i, r := range responders {
		kind, id, scoped := strings.Cut(r, ":")
		// The ID may hold a colon itself: an operator a trusted issuer
		// names is operator:<issuer>:<subject>.
		if !validPart(kind) || (scoped && slices.ContainsFunc(strings.Split(id, ":"), func(part string) bool { return !validPart(part) })) {
			ce.Add(path+extension.ConfigPointer(i), "invalid_responder", "a responder is kind:id (for example "+DefaultResponder+"), or a bare kind for anyone of it")
		}
	}
}

// gates are the gates that name op, in order; with binding known, only
// those whose for_bindings, if any, name it (with it unknown, every gate
// that names op, so a filter never lets a call through unasked).
func (c Config) gates(op string, input json.RawMessage, binding string, known bool) []GateConfig {
	var out []GateConfig
	for _, g := range c.Gates {
		if !slices.ContainsFunc(g.Operations, func(pattern string) bool { return extension.MatchName(pattern, op) }) {
			continue
		}
		if known && len(g.ForBindings) > 0 && !slices.Contains(g.ForBindings, binding) {
			continue
		}
		if !g.holdsInput(input) {
			continue
		}
		out = append(out, g)
	}
	return out
}

// holdsInput reports whether the gate's input condition, if any, holds for
// a call's input, failing closed: the gate can't know how the operation
// reads its input, so every top-level key of the input that names a
// gated field under case folding counts, repeats included ({"role":
// "read", "Role": "write"}), and a field is matched when any of them has
// the gate's value. An input that isn't a JSON object is held, since what
// it says can't be read.
func (g GateConfig) holdsInput(input json.RawMessage) bool {
	if len(g.Input) == 0 {
		return true
	}
	if len(bytes.TrimSpace(input)) == 0 || bytes.Equal(bytes.TrimSpace(input), []byte("null")) {
		return false
	}
	pairs, ok := topLevel(input)
	if !ok {
		return true
	}
	for field, want := range g.Input {
		matched := false
		for _, p := range pairs {
			if !strings.EqualFold(p.key, field) {
				continue
			}
			if canon, err := canonical(p.value); err == nil && bytes.Equal(canon, want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

type pair struct {
	key   string
	value json.RawMessage
}

// topLevel is a JSON object's members, in order, repeats included.
func topLevel(data json.RawMessage) ([]pair, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []pair
	for dec.More() {
		t, err := dec.Token()
		k, ok := t.(string)
		if err != nil || !ok {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out = append(out, pair{k, v})
	}
	return out, true
}

// canonical is a JSON value in one form (objects' keys sorted, no
// insignificant space), so two spellings of a value compare equal.
func canonical(v json.RawMessage) (json.RawMessage, error) {
	var x any
	d := json.NewDecoder(bytes.NewReader(v))
	d.UseNumber()
	if err := d.Decode(&x); err != nil {
		return nil, err
	}
	if d.More() {
		return nil, errors.New("trailing data")
	}
	return json.Marshal(x)
}

// gate is the rule one call's approval request follows when the gates of an
// entry that match it are matched: the call is asked about once, whoever any of
// them names may answer, and the first of them (in config order) sets the
// timeout and the escalation.
func gate(matched []GateConfig) GateConfig {
	rule := matched[0]
	rule.Responders = slices.Clone(rule.Responders)
	for _, g := range matched[1:] {
		// A grant lasts only as long as every gate holding the call
		// allows: the shortest valid_for, and none if any gate has none.
		if g.validFor < rule.validFor {
			rule.validFor = g.validFor
		}
		for _, r := range g.Responders {
			if !slices.Contains(rule.Responders, r) {
				rule.Responders = append(rule.Responders, r)
			}
		}
	}
	return rule
}

// gateBindings are the binding names an entry's gates name (bindings and
// for_bindings), each once, for config check to find in the scope.
func gateBindings(raw json.RawMessage) []string {
	c, err := ParseConfig(raw)
	if err != nil {
		return nil
	}
	var out []string
	for _, g := range c.Gates {
		for _, b := range append(slices.Clone(g.Bindings), g.ForBindings...) {
			if !slices.Contains(out, b) {
				out = append(out, b)
			}
		}
	}
	return out
}

// gateReferences are the operations and Work kinds an entry's gates name, for
// config check to find among what is registered: a gate on an operation
// nobody registers would hold no call, and the one it was meant for would run
// without approval.
func gateReferences(raw json.RawMessage) []extension.ConfigReference {
	c, err := ParseConfig(raw)
	if err != nil {
		return nil
	}
	var out []extension.ConfigReference
	for i, g := range c.Gates {
		for j, op := range g.Operations {
			out = append(out, extension.ConfigReference{Operation: op, Path: extension.ConfigPointer("gates", i, "operations", j)})
		}
		for j, kind := range g.Kinds {
			out = append(out, extension.ConfigReference{WorkKind: kind, Path: extension.ConfigPointer("gates", i, "kinds", j)})
		}
	}
	return out
}

// startGate is the first gate that names the Work's kind or the binding
// its first attempt runs on, if any.
func (c Config) startGate(kind, binding string) (GateConfig, bool) {
	for _, g := range c.Gates {
		for _, pattern := range g.Kinds {
			if extension.MatchName(pattern, kind) {
				return g, true
			}
		}
		for _, b := range g.Bindings {
			if b == binding {
				return g, true
			}
		}
	}
	return GateConfig{}, false
}

func validPart(s string) bool {
	return s != "" && len(s) <= 128 && !strings.ContainsAny(s, ": \t\r\n")
}

// ValidateExtension is the entry type's config validator.
func ValidateExtension(config json.RawMessage, secretNames []string) error {
	if len(secretNames) > 0 {
		return extension.Invalid("", "takes_no_secrets", "a human entry takes no secrets; remove its secret_names")
	}
	_, err := ParseConfig(config)
	return err
}

// allowsResponder is Allows for a responder as an answer records it
// ("kind:id").
func (c Config) allowsResponder(who string) bool {
	kind, id, _ := strings.Cut(who, ":")
	return c.Allows(extension.Caller{Kind: kind, ID: id})
}

// Allows reports whether the entry lets c answer.
func (c Config) Allows(caller extension.Caller) bool {
	for _, r := range c.Responders {
		kind, id, scoped := strings.Cut(r, ":")
		if kind == caller.Kind && (!scoped || id == caller.ID) {
			return true
		}
	}
	return false
}

// Entry is one of a scope's effective `human` entries: its name and config.
type Entry struct {
	Name   string
	Config Config
	// Unreadable marks an entry whose config doesn't parse. It holds
	// nothing and answers for nothing, but still counts as the scope's
	// first when it is: the host names the provider after it.
	Unreadable bool
}

// Entries are a scope's effective `human` entries in config order: what it
// inherits first, root to leaf, then its own.
//
// Each entry's gates hold for themselves (holds, startHolds). The rest of
// what a scope has is one of each, and comes from the first entry, so that
// an entry a child scope adds for its gates doesn't also change who its
// questions go to.
type Entries []Entry

// provider is the name the scope's asks are answered under: the first
// entry's, which is the one the host gives the package's action provider
// (protocol.Provides.EntryNamed), whichever entry's gate asked.
func (es Entries) provider() string {
	if len(es) == 0 {
		return ""
	}
	return es[0].Name
}

// asks is the entry that says who answers the scope's human.ask questions
// and where they show: the first that can be read.
func (es Entries) asks() (Entry, bool) {
	for _, e := range es {
		if !e.Unreadable {
			return e, true
		}
	}
	return Entry{}, false
}

// hold is one entry's hold on a call or a start: the entry, and the rule
// its approval request follows.
type hold struct {
	entry Entry
	rule  GateConfig
}

// holds are the entries that hold a call, in order, each once. Every one of
// them has to be satisfied: merging them, as gates within an entry merge,
// would let a child scope's entry name responders who could then approve
// what its parent's entry keeps for others.
func (es Entries) holds(op string, input json.RawMessage, binding string, known bool) []hold {
	var out []hold
	for _, e := range es {
		if matched := e.Config.gates(op, input, binding, known); len(matched) > 0 {
			out = append(out, hold{e, gate(matched)})
		}
	}
	return out
}

// startHolds are the entries that hold a Work's first start, as holds.
func (es Entries) startHolds(kind, binding string) []hold {
	var out []hold
	for _, e := range es {
		if rule, ok := e.Config.startGate(kind, binding); ok {
			out = append(out, hold{e, rule})
		}
	}
	return out
}
