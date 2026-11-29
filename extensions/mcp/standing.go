package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Standing subscriptions. An operator lists subscriptions on an entry, and
// each occurrence of the event starts or feeds Work through a route
// (mcp-event), as a webhook hook's deliveries do. A standing subscription
// is one more holder of the same subscription a wait would join, so it
// shares the bridge's pinning, delivery, identity, loss handling and
// refresh: the holder is held for as long as the config lists it, rather
// than while a Work waits. Each occurrence is delivered on a key of its own
// beneath the holder's (standing/<subscription>/e/<event>), or, with a
// correlation key, on the key its value names (standing/<subscription>/c/
// <value>), which the route turns into Work. A subscription the server
// ends, or that drifts, is recorded as ended for doctor and the trail and
// not opened again until the operator changes what it pins or its
// arguments.

const (
	// RouteHandler is the route handler that turns a standing
	// subscription's occurrences into Work.
	RouteHandler = "mcp-event"
	// WorkKind is the kind of the Work it creates.
	WorkKind = Name + ".event"
	// StandingNamespace holds the standing subscriptions that ended, by
	// subscription key.
	StandingNamespace = Name + ".standing"
	// standingPrefix begins a standing holder's key.
	standingPrefix = "standing/"
	// maxCorrelation bounds a correlation value.
	maxCorrelation = 256
)

// standingSpec is one standing subscription a generation's config lists:
// the scope, entry, event and canonical arguments that make its
// subscription key, the pointer its occurrences correlate on, and a digest
// of what was approved (the pinned event and the subscription), which an
// ended one must change to be opened again.
type standingSpec struct {
	Scope     domain.ID
	Entry     string
	Event     string
	Operation string
	Arguments json.RawMessage
	Pointer   string
	Digest    string
}

func (s standingSpec) key() string { return subscriptionKey(s.Scope, s.Entry, s.Event, s.Arguments) }

// standingRecord is what the bridge keeps of a standing subscription that
// ended: why, when, and the digest of what it pinned then.
type standingRecord struct {
	Scope  domain.ID `json:"scope"`
	Entry  string    `json:"entry"`
	Event  string    `json:"event"`
	Digest string    `json:"digest"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// standingSpecs are the standing subscriptions entries list, by
// subscription key. An entry whose config doesn't parse lists none.
func standingSpecs(entries []ConfiguredEntry) map[string]standingSpec {
	out := map[string]standingSpec{}
	for _, e := range entries {
		cfg, err := Parse(e.Type, e.Config)
		if err != nil {
			continue
		}
		for _, s := range cfg.Subscriptions {
			ev, _ := cfg.eventNamed(s.Event)
			pinned, _ := json.Marshal(ev)
			h := sha256.New()
			for _, p := range []string{e.Type, string(pinned), string(s.Arguments), s.CorrelationKey} {
				fmt.Fprintf(h, "%d:%s", len(p), p)
			}
			spec := standingSpec{Scope: e.Scope, Entry: e.Name, Event: ev.Name, Operation: ev.wait(), Arguments: s.Arguments, Pointer: s.CorrelationKey, Digest: hex.EncodeToString(h.Sum(nil))[:32]}
			out[spec.key()] = spec
		}
	}
	return out
}

func (b *Bridge) standingSpec(key string) (standingSpec, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.standing[key]
	return s, ok
}

func (b *Bridge) standingList() []standingSpec {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]standingSpec, 0, len(b.standing))
	for _, s := range b.standing {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		a, c := out[i], out[j]
		if a.Scope != c.Scope {
			return a.Scope < c.Scope
		}
		if a.Entry != c.Entry {
			return a.Entry < c.Entry
		}
		if a.Event != c.Event {
			return a.Event < c.Event
		}
		return string(a.Arguments) < string(c.Arguments)
	})
	return out
}

// standingHolder is the holder a standing subscription holds its
// subscription with.
func standingHolder(s standingSpec, at time.Time) holder {
	return holder{Key: standingPrefix + s.key(), At: at, Standing: true, Pointer: s.Pointer}
}

// wantsStanding reports whether the config still lists the standing
// subscription a holder is.
func (b *Bridge) wantsStanding(x holder) bool {
	_, ok := b.standingSpec(strings.TrimPrefix(x.Key, standingPrefix))
	return ok
}

func (b *Bridge) generation() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gen
}

func (b *Bridge) reconciledGeneration() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reconciled
}

func (b *Bridge) setReconciled(gen uint64) {
	b.mu.Lock()
	b.reconciled = gen
	b.mu.Unlock()
}

// reconcile makes the bridge's subscriptions match the standing
// subscriptions the config lists: each one listed holds its subscription,
// opened by the task's next pass if it isn't open, unless it ended with
// what it pins now; one no longer listed is due at once, so the pass
// releases it. It forgets each ended record the config has moved past.
func (b *Bridge) reconcile(ctx context.Context, h EventHost) error {
	now := b.o.Now().UTC()
	ended, err := h.List(ctx, StandingNamespace, "")
	if err != nil {
		return err
	}
	stopped := map[string]bool{}
	for _, e := range ended {
		var r standingRecord
		spec, ok := b.standingSpec(e.Key)
		if json.Unmarshal(e.Value, &r) == nil && ok && spec.Digest == r.Digest {
			stopped[e.Key] = true
			continue
		}
		_ = h.Update(ctx, StandingNamespace, e.Key, func([]byte, bool) ([]byte, error) { return nil, nil })
	}
	for _, spec := range b.standingList() {
		if stopped[spec.key()] {
			continue
		}
		me := standingHolder(spec, now)
		if err := h.Update(ctx, SubsNamespace, spec.key(), func(old []byte, found bool) ([]byte, error) {
			var sub subscription
			if !found || json.Unmarshal(old, &sub) != nil || sub.Event != spec.Event {
				sub = subscription{Scope: spec.Scope, Entry: spec.Entry, Event: spec.Event, Operation: spec.Operation, Arguments: spec.Arguments, NextAt: now, Holders: []holder{me}}
				return json.Marshal(sub)
			}
			i := slices.IndexFunc(sub.Holders, func(x holder) bool { return x.Key == me.Key })
			switch {
			case i < 0:
				sub.Holders = append(sub.Holders, me)
			case sub.Holders[i].Pointer != spec.Pointer:
				sub.Holders[i].Pointer = spec.Pointer
			default:
				return old, nil
			}
			return json.Marshal(sub)
		}); err != nil {
			return err
		}
	}
	return nil
}

// dropsStanding reports whether a subscription has a standing holder the
// config no longer lists.
func (b *Bridge) dropsStanding(sub subscription) bool {
	return slices.ContainsFunc(sub.Holders, func(x holder) bool { return x.Standing && !b.wantsStanding(x) })
}

// recordEnded records the standing subscription among holders as ended,
// for doctor, when the config still lists it.
func (b *Bridge) recordEnded(ctx context.Context, h EventHost, key string, holders []holder, why string) {
	if !slices.ContainsFunc(holders, func(x holder) bool { return x.Standing }) {
		return
	}
	spec, ok := b.standingSpec(key)
	if !ok {
		return
	}
	_ = h.Update(ctx, StandingNamespace, key, func([]byte, bool) ([]byte, error) {
		return json.Marshal(standingRecord{Scope: spec.Scope, Entry: spec.Entry, Event: spec.Event, Digest: spec.Digest, Reason: why, At: b.o.Now().UTC()})
	})
}

// modeFor is the delivery mode the bridge uses for an event the server
// lists as server: a webhook where the entry, the server and the host
// allow it, else a poll where both allow it, else "".
func (b *Bridge) modeFor(typ string, ev Event, server ServerEvent) string {
	switch {
	case typ == HTTPType && ev.allows(DeliveryWebhook) && slices.Contains(server.Delivery, DeliveryWebhook) && b.webhookURL() != "":
		return DeliveryWebhook
	case ev.allows(DeliveryPoll) && slices.Contains(server.Delivery, DeliveryPoll):
		return DeliveryPoll
	}
	return ""
}

var errNoMode = refuse("unsupported", "the event can't be delivered here: the bridge receives webhooks only from an mcp-http entry when Open Conduit has an https public URL, and otherwise polls, and the server and the entry's delivery allow neither")

// choose picks the mode of a subscription a standing subscription made,
// which no wait has picked one for, from what the server lists now.
func (b *Bridge) choose(ctx context.Context, h EventHost, s *session, c Call, ev Event, key string, sub *subscription) error {
	listed, err := s.events(ctx)
	if err != nil {
		return refuse("server_unavailable", "the MCP server didn't list its events: "+limit(err.Error()))
	}
	server, err := pinnedEvent(ev, listed)
	if err != nil {
		return err
	}
	mode := b.modeFor(c.Type, ev, server)
	if mode == "" {
		return errNoMode
	}
	return b.save(ctx, h, key, func(x *subscription) {
		if x.Mode == "" {
			x.Mode = mode
			if mode == DeliveryWebhook {
				x.Secret, x.URL = mintSecret(), b.webhookURL()+"/"+key
			}
		}
		*sub = *x
	})
}

// transient reports whether a refusal is one worth another try: the
// server didn't answer.
func transient(err error) bool {
	var oe *extension.OperationError
	return errors.As(err, &oe) && oe.Code == "server_unavailable"
}

// deliverOccurrence delivers an occurrence to each holder it is for: the
// waits on their own keys, together, and a standing subscription on the
// key its correlation value (or the event's ID) names, with the event's
// pinned description. It reports whether every one was accepted.
func (b *Bridge) deliverOccurrence(ctx context.Context, h EventHost, sub subscription, hs []holder, o Occurrence) bool {
	ns := Namespace(sub.Scope, sub.Entry)
	var waits []string
	ok := true
	for _, x := range hs {
		if !x.isFor(o) {
			continue
		}
		if !x.Standing {
			waits = append(waits, x.Key)
			continue
		}
		env := occurrence(sub, o)
		env.Payload.Description = b.description(sub)
		key := x.Key + "/e/" + shortDigest(o.EventID)
		if x.Pointer != "" {
			if v, found := pointerValue(o.Data, x.Pointer); found {
				env.Payload.Correlation = v
				key = x.Key + "/c/" + shortDigest(v)
			}
		}
		ok = b.deliver(ctx, h, ns, []string{key}, env) && ok
	}
	return b.deliver(ctx, h, ns, waits, occurrence(sub, o)) && ok
}

// description is the pinned description of a subscription's event, as
// the entry's config has it now ("" if it no longer pins it).
func (b *Bridge) description(sub subscription) string {
	ent, ok := b.entry(sub.Scope, sub.Entry)
	if !ok {
		return ""
	}
	cfg, ok := parseQuiet(ent)
	if !ok {
		return ""
	}
	ev, ok := cfg.event(sub.Operation)
	if !ok || ev.Name != sub.Event {
		return ""
	}
	return ev.Description
}

func shortDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// pointerValue reads the string, number or boolean a JSON pointer names in
// data, as webhook correlation keys are read.
func pointerValue(data json.RawMessage, pointer string) (string, bool) {
	parts, err := splitPointer(pointer)
	if err != nil {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if dec.Decode(&doc) != nil {
		return "", false
	}
	for _, p := range parts {
		switch node := doc.(type) {
		case map[string]any:
			doc = node[p]
		case []any:
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(node) || (len(p) > 1 && p[0] == '0') {
				return "", false
			}
			doc = node[i]
		default:
			return "", false
		}
	}
	var v string
	switch x := doc.(type) {
	case string:
		v = x
	case json.Number:
		v = x.String()
	case bool:
		v = strconv.FormatBool(x)
	}
	if v == "" || len(v) > maxCorrelation || !utf8.ValidString(v) {
		return "", false
	}
	return v, true
}

// splitPointer parses an RFC 6901 JSON pointer into its unescaped tokens.
// The whole document ("") isn't a key.
func splitPointer(p string) ([]string, error) {
	if !strings.HasPrefix(p, "/") {
		return nil, errors.New("not a JSON pointer")
	}
	parts := strings.Split(p[1:], "/")
	for i, s := range parts {
		for j := 0; j < len(s); j++ {
			if s[j] == '~' && (j+1 >= len(s) || (s[j+1] != '0' && s[j+1] != '1')) {
				return nil, errors.New("a bad ~ escape")
			}
		}
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
	}
	return parts, nil
}

// Check is doctor's mcp-subscriptions check: each standing subscription
// the config lists, whether it is open, opening or ended, and why it
// ended. It fails when one has ended.
func (b *Bridge) Check(ctx context.Context, h EventHost) (string, error) {
	specs := b.standingList()
	if len(specs) == 0 {
		return "no standing MCP subscriptions are configured", nil
	}
	var items []string
	var failed error
	for _, spec := range specs {
		name := spec.name()
		raw, _, err := h.Get(ctx, StandingNamespace, spec.key())
		var r standingRecord
		if err == nil && json.Unmarshal(raw, &r) == nil && r.Digest == spec.Digest {
			items = append(items, fmt.Sprintf("%s: ended at %s: %s", name, stamp(r.At), r.Reason))
			failed = errors.New("a standing MCP subscription has ended")
			continue
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			items = append(items, name+": unreadable")
			failed = errors.New("a standing MCP subscription couldn't be read")
			continue
		}
		raw, _, err = h.Get(ctx, SubsNamespace, spec.key())
		var sub subscription
		switch {
		case err == nil && json.Unmarshal(raw, &sub) == nil && sub.Opened:
			line := name + ": open by " + sub.Mode
			if sub.Mode == DeliveryWebhook {
				line += ", refreshed before " + stamp(sub.RefreshBefore)
			}
			if sub.Failures > 0 {
				line += fmt.Sprintf(", the server unreachable %d times running", sub.Failures)
			}
			items = append(items, line)
		case sub.Failures > 0:
			items = append(items, fmt.Sprintf("%s: opening, the server unreachable %d times running", name, sub.Failures))
		default:
			items = append(items, name+": opening")
		}
	}
	return strings.Join(items, "; "), failed
}

// CheckDrift is doctor's deep mcp-subscriptions-drift check: it lists
// each entry's events and reports each standing subscription whose event
// has drifted from what the entry pins, which a poll alone wouldn't
// notice. It fails when one has.
func (b *Bridge) CheckDrift(ctx context.Context, h EventHost) (string, error) {
	specs := b.standingList()
	if len(specs) == 0 {
		return "no standing MCP subscriptions are configured", nil
	}
	var items []string
	var failed error
	listed := map[string][]ServerEvent{}
	for _, spec := range specs {
		why := b.driftOf(ctx, h, spec, listed)
		if why == "" {
			items = append(items, spec.name()+": as pinned")
			continue
		}
		items = append(items, spec.name()+": "+why)
		failed = errors.New("a standing MCP subscription's event has drifted, or the server couldn't be asked")
	}
	return strings.Join(items, "; "), failed
}

// name is how doctor names a standing subscription.
func (s standingSpec) name() string {
	name := fmt.Sprintf("%s: %s: %s", s.Scope, s.Entry, s.Event)
	if string(s.Arguments) != "{}" {
		name += " " + string(s.Arguments)
	}
	return name
}

// driftOf lists the entry's events (once per entry) and says how the
// subscription's event has drifted from what it pins, or "".
func (b *Bridge) driftOf(ctx context.Context, h EventHost, spec standingSpec, listed map[string][]ServerEvent) string {
	ent, ok := b.entry(spec.Scope, spec.Entry)
	if !ok {
		return ""
	}
	cfg, ok := parseQuiet(ent)
	if !ok {
		return ""
	}
	ev, ok := cfg.eventNamed(spec.Event)
	if !ok {
		return ""
	}
	k := sessionKey(spec.Scope, spec.Entry)
	events, ok := listed[k]
	if !ok {
		ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.timeout())*time.Second)
		defer cancel()
		c := Call{Type: ent.typ, Entry: spec.Entry, Scope: spec.Scope, Config: ent.config}
		s, err := b.eventSession(ctx, h, c, cfg)
		if err != nil {
			return "the server couldn't be asked for its events: " + reasonOf(err)
		}
		if events, err = s.events(ctx); err != nil {
			b.drop(c, s)
			return "the server didn't list its events: " + limit(err.Error())
		}
		listed[k] = events
	}
	if _, err := pinnedEvent(ev, events); err != nil {
		return reasonOf(err)
	}
	return ""
}

// Route is the mcp-event route handler: a standing subscription's
// occurrence whose key no Work owns opens mcp.event Work; a later
// occurrence on the same key (the same correlation value) is that Work's
// input. Once the Work has finished, the key's next occurrence opens a
// successor, as a webhook thread's does.
type Route struct{}

var _ extension.RouteHandler = Route{}

// RouteConfig is an mcp-event route's config: the entries and events (by
// the server's name) it takes, every one of the scope's when empty.
type RouteConfig struct {
	Entries []string `json:"entries,omitempty"`
	Events  []string `json:"events,omitempty"`
}

// ParseRoute strictly decodes a route's config.
func ParseRoute(raw json.RawMessage) (RouteConfig, error) {
	var c RouteConfig
	if len(bytes.TrimSpace(raw)) == 0 {
		return c, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil || dec.More() {
		return c, extension.Invalid("", "invalid_mcp_route", "an mcp-event route's config is {entries?, events?}, each a list of names")
	}
	for _, e := range c.Entries {
		if e == "" {
			return c, extension.Invalid("/entries", "invalid_mcp_route", "entries lists entry names")
		}
	}
	for _, e := range c.Events {
		if e == "" {
			return c, extension.Invalid("/events", "invalid_mcp_route", "events lists event names, as the server names them")
		}
	}
	return c, nil
}

func (Route) Match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if e.Type != TypeOccurred {
		return extension.Skip("not an MCP event occurrence"), nil
	}
	if e.CorrelationKey == nil || e.CorrelationKey.Source != e.Source || !strings.HasPrefix(e.Source, Name+"/"+string(in.Scope.ID)+"/") || !strings.HasPrefix(e.CorrelationKey.ExternalID, standingPrefix) {
		return extension.Skip("not an occurrence of one of this scope's standing subscriptions"), nil
	}
	rc, err := ParseRoute(in.Route.Config.Data)
	if err != nil {
		return extension.Skip("the route config is unreadable"), nil
	}
	var p EventPayload
	if e.Data.Schema != SchemaEvent || json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("the occurrence's data is unreadable"), nil
	}
	if len(rc.Entries) > 0 && !slices.Contains(rc.Entries, p.Entry) {
		return extension.Skip("an entry this route doesn't take"), nil
	}
	if len(rc.Events) > 0 && !slices.Contains(rc.Events, p.Event) {
		return extension.Skip("an event this route doesn't take"), nil
	}
	if in.Work != nil {
		if in.Work.Kind != WorkKind {
			return extension.Skip("the key is owned by other Work"), nil
		}
		if in.Work.State.Terminal() {
			next := NextGeneration(in.Work.ID)
			key := domain.CorrelationKey{Source: e.Source, ExternalID: strings.TrimPrefix(string(next), e.Source+"/")}
			return extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: WorkKind, AttachKeys: []domain.CorrelationKey{key},
				Display: Display(p), Reason: "an occurrence of " + p.Event + " after its Work finished"}, nil
		}
		return extension.RouteDecision{Match: true, Reason: "a later occurrence on the same correlation key"}, nil
	}
	return extension.RouteDecision{Match: true, CreateID: domain.ID(e.Source + "/" + e.CorrelationKey.ExternalID), Kind: WorkKind,
		Display: Display(p), Reason: "a new occurrence of " + p.Event}, nil
}

// NextGeneration is the ID of the Work that succeeds a finished one on the
// same key: <Work>/g2 for the first, then /g3 and on.
func NextGeneration(id domain.ID) domain.ID {
	base, n := string(id), 1
	if i := strings.LastIndex(base, "/g"); i >= 0 {
		if g, err := strconv.Atoi(base[i+2:]); err == nil && g > 1 {
			base, n = base[:i], g
		}
	}
	return domain.ID(base + "/g" + strconv.Itoa(n+1))
}

// Display titles an occurrence's Work with its event, entry and
// correlation value (or event ID).
func Display(p EventPayload) *domain.WorkDisplay {
	ref := p.Correlation
	if ref == "" {
		ref = p.EventID
	}
	ref = strings.Join(strings.Fields(ref), " ")
	title := p.Event + " on " + p.Entry
	if ref != "" {
		title += ": " + ref
	}
	return &domain.WorkDisplay{Title: extension.Clip(title, extension.MaxDisplayTitle), Ref: extension.Clip(ref, extension.MaxDisplayRef)}
}
