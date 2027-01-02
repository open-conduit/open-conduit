package human

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Event families. TypeAnswer is the answer action's Event on the ask key
// (source core.action); TypeAnswered is its alias in the asking Work, the
// only own-key family the ask's wait wakes on.
const (
	TypeAnswer   = "human.answer"
	TypeAnswered = "human.answered"

	SchemaAnswer = "human.answer.v1"
	SchemaFilter = "human.filter.v1"
	SchemaTool   = "human.tool.v1"
)

// Namespace is the coordination KV namespace of ask records: "ask/<id>"
// holds an Ask, "work/<work id>" the ID of that Work's latest ask, and
// "asks/<work id>/<id>" marks each of its asks (since issue #681; earlier
// ones are known by the latest alone).
const Namespace = "human.asks"

// Ask states.
const (
	StateOpen     = "open"
	StateAnswered = "answered"
	StateExpired  = "expired"
	// StateWithdrawn: the asker stopped waiting without an answer (its Work
	// ended, or its wait was woken another way).
	StateWithdrawn = "withdrawn"
)

// Ask is one question's record. It stays in Open Conduit's store: nothing
// in it is projected to the Work's source.
type Ask struct {
	ID    string    `json:"id"`
	Scope domain.ID `json:"scope"`
	Work  domain.ID `json:"work"`
	// Execution is the asking attempt, whose wait carries the ask.
	Execution domain.ID `json:"execution,omitempty"`
	// Provider is the action provider that answers it: the scope's first
	// entry, whichever entry asked (Entries.provider).
	Provider string `json:"provider"`
	// Entry is the entry whose gate an approval request is for. Empty, on
	// one recorded before a scope could have several, it is Provider.
	Entry string `json:"entry,omitempty"`
	// Gate is the operation an approval request is for ("" for a question
	// an agent asked with human.ask), and Request the call's identity (see
	// requestHash).
	Gate    string `json:"gate,omitempty"`
	Request string `json:"request,omitempty"`
	// Capability is the capability the gated call was made for, when a
	// client made it for the agent (extension.GateCall.Capability), and
	// Subject names that call in the agent's terms
	// (extension.CapabilityCall.Subject).
	Capability string `json:"capability,omitempty"`
	Subject    string `json:"subject,omitempty"`
	// Start marks an approval request for a Work's first start (see
	// StartGate): no execution waits on it, and its answer settles the
	// Work's hold. SettledAt is when it was settled.
	Start     bool      `json:"start,omitempty"`
	SettledAt time.Time `json:"settled_at,omitzero"`
	// Next are the requests of the other entries that hold the same start,
	// each asked once the one before it is approved (see nextStart). Their
	// times count from AskedAt, as if asked with this one.
	Next     []Ask     `json:"next,omitempty"`
	Question string    `json:"question"`
	Options  []string  `json:"options,omitempty"`
	Context  string    `json:"context,omitempty"`
	Deadline time.Time `json:"deadline,omitzero"`
	// Responders and Surfaces are the entry's at the time of asking.
	Responders []string `json:"responders"`
	// EscalateAt is when an unanswered approval request escalates to
	// EscalateTo as well as Responders (zero: it never escalates), and
	// EscalatedAt when settling recorded that it had.
	EscalateAt  time.Time `json:"escalate_at,omitzero"`
	EscalateTo  []string  `json:"escalate_to,omitempty"`
	EscalatedAt time.Time `json:"escalated_at,omitzero"`
	Surfaces    []string  `json:"surfaces"`
	AskedAt     time.Time `json:"asked_at"`
	// Sequence is the acceptance watermark when the ask was made: its
	// answers all come after it.
	Sequence uint64 `json:"sequence"`
	State    string `json:"state"`
	Answer   *Given `json:"answer,omitempty"`
	// Late are answers accepted after the first, which do not count.
	Late []Given `json:"late,omitempty"`
	// Checked is the sequence through which answers have been audited.
	Checked  uint64    `json:"checked,omitempty"`
	ClosedAt time.Time `json:"closed_at,omitzero"`
	// Binding is the binding a start approval's Work would start on (an
	// asking run's is its Execution's).
	Binding string `json:"binding,omitempty"`
	// Announce marks an ask whose changes are announced as request Events
	// (every ask since issue #758), and Announced the latest phase
	// announced (see Announce).
	Announce  bool   `json:"announce,omitempty"`
	Announced string `json:"announced,omitempty"`
	// Wants, Fields, Input and Confirm word an approval request for the
	// person asked (see wording): what the call does, its input's values,
	// the whole input when a value is nested, and the option to confirm.
	Wants   string                   `json:"wants,omitempty"`
	Fields  []extension.WordingField `json:"fields,omitempty"`
	Input   string                   `json:"input,omitempty"`
	Confirm string                   `json:"confirm,omitempty"`
}

// Given is an accepted answer.
type Given struct {
	Event     domain.ID `json:"event"`
	Sequence  uint64    `json:"sequence"`
	Responder string    `json:"responder"`
	Answer    string    `json:"answer"`
	At        time.Time `json:"at"`
}

// Key is the ask's correlation key, which no Work owns.
func (a Ask) Key() domain.CorrelationKey {
	return domain.CorrelationKey{Source: Type, ExternalID: "ask/" + a.ID}
}

// entry is the entry whose gate the ask is for.
func (a Ask) entry() string {
	if a.Entry != "" {
		return a.Entry
	}
	return a.Provider
}

// AnswerPayload is a TypeAnswer Event's data.
type AnswerPayload struct {
	Ask       string `json:"ask"`
	Question  string `json:"question"`
	Answer    string `json:"answer"`
	Option    int    `json:"option,omitempty"`
	Responder string `json:"responder"`
	// Operation is the gated operation when the ask is an approval
	// request.
	Operation string `json:"operation,omitempty"`
	// Capability and Subject are the approval request's (Ask.Capability,
	// Ask.Subject): a client made the call for the agent, so the agent is
	// told what to do in its own terms.
	Capability string `json:"capability,omitempty"`
	Subject    string `json:"subject,omitempty"`
}

// filter is a dependency's opaque filter: the ask, and the provider whose
// answer action alone counts.
type filter struct {
	Ask      string `json:"ask"`
	Provider string `json:"provider"`
}

// DependencyFilter counts only the answer action's Event for the ask: an
// Event of the same family and key that did not come through the
// provider's authorised action (a posted Event, another provider's action)
// is not an answer. It is pure: core calls it inside transactions.
func DependencyFilter(f domain.Payload, e domain.Event) bool {
	var want filter
	if f.Schema != SchemaFilter || json.Unmarshal(f.Data, &want) != nil || want.Ask == "" {
		return false
	}
	if e.Type != TypeAnswer || e.Source != extension.ActionSource || !strings.HasPrefix(e.DeliveryID, want.Provider+"/"+ActionAnswer+"/") {
		return false
	}
	var p AnswerPayload
	return e.Data.Schema == SchemaAnswer && json.Unmarshal(e.Data.Data, &p) == nil && p.Ask == want.Ask
}

func getAsk(tx storage.Tx, id string) (Ask, error) {
	var a Ask
	b, err := tx.Get(Namespace, "ask/"+id)
	if err != nil {
		return a, err
	}
	return a, json.Unmarshal(b, &a)
}

func putAsk(tx storage.Tx, a Ask) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return tx.Put(Namespace, "ask/"+a.ID, b)
}

// latestAsk is the Work's latest ask (ErrNotFound when it has none).
func latestAsk(tx storage.Tx, work domain.ID) (Ask, error) {
	id, err := tx.Get(Namespace, "work/"+string(work))
	if err != nil {
		return Ask{}, err
	}
	return getAsk(tx, string(id))
}

// askWait is the asking Work's wait for a, when it has registered: the
// asking attempt's wait, registered at or after the ask, that wakes only on
// its answer, preferring one still active. The wait's watermark is the
// attempt's acknowledged input, which can come before a.Sequence (an Event
// accepted while the turn ran), so it does not tell the wait apart.
func askWait(tx storage.Tx, a Ask) (domain.Wait, bool, error) {
	waits, err := tx.ListWaits(a.Work)
	if err != nil {
		return domain.Wait{}, false, err
	}
	var found domain.Wait
	ok := false
	for _, w := range waits {
		if !slices.Equal(w.Match.Types, []string{TypeAnswered}) || w.CreatedAt.Before(a.AskedAt) || a.Execution != "" && w.ExecutionID != a.Execution {
			continue
		}
		if w.State == domain.WaitActive {
			return w, true, nil
		}
		if !ok {
			found, ok = w, true
		}
	}
	return found, ok, nil
}

// escalated reports whether the ask has escalated by now.
func (a Ask) escalated(now time.Time) bool {
	return !a.EscalateAt.IsZero() && !now.Before(a.EscalateAt)
}

// responders are who may answer the ask now: its own, and once it has
// escalated, those it escalated to.
func (a Ask) responders(now time.Time) []string {
	if !a.escalated(now) {
		return a.Responders
	}
	out := slices.Clone(a.Responders)
	for _, r := range a.EscalateTo {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// expired reports whether the ask's deadline has passed.
func (a Ask) expired(now time.Time) bool {
	return !a.Deadline.IsZero() && !now.Before(a.Deadline)
}

// outstanding reports whether a person can answer the ask now: it is open
// and in time, and its Work is parked on its wait. It reads no Events.
func outstanding(tx storage.Tx, a Ask, now time.Time) (bool, error) {
	if a.State != StateOpen || a.expired(now) {
		return false, nil
	}
	w, err := tx.Work(a.Work)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if a.Start {
		// Nothing waits on a start's approval: the Work is held, ready,
		// until it is settled.
		return w.State == domain.WorkReady, nil
	}
	if w.State != domain.WorkWaiting {
		return false, nil
	}
	wait, ok, err := askWait(tx, a)
	return ok && wait.State == domain.WaitActive, err
}

// answers are the answer Events accepted for the ask after through, in
// acceptance order, and the sequence they were read through.
func answers(tx storage.Tx, a Ask, through uint64) ([]Given, uint64, error) {
	after := max(a.Sequence, through)
	key := a.Key()
	// Read before the answers, so any at or below it is among them even
	// where the two reads aren't one snapshot (sdk.Store).
	latest, err := tx.LatestSequence()
	if err != nil {
		return nil, after, err
	}
	all, err := tx.CorrelationEvents(key, after, 0)
	if err != nil {
		return nil, after, err
	}
	f := filterPayload(a)
	var out []Given
	for _, e := range all {
		latest = max(latest, e.Sequence)
		if !DependencyFilter(f, e.Event) {
			continue
		}
		var p AnswerPayload
		_ = json.Unmarshal(e.Event.Data.Data, &p)
		out = append(out, Given{Event: e.Event.ID, Sequence: e.Sequence, Responder: p.Responder, Answer: p.Answer, At: e.Event.ReceivedAt})
	}
	return out, max(after, latest), nil
}

func filterPayload(a Ask) domain.Payload {
	data, _ := json.Marshal(filter{Ask: a.ID, Provider: a.Provider})
	return domain.Payload{Schema: SchemaFilter, Data: data}
}

// choose matches one line of input against the ask's options: an option's
// text (case-insensitive) or its number. With no options any text is an
// answer. ok is false when it matches none.
func (a Ask) choose(input string) (answer string, option int, ok bool) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", 0, false
	}
	if len(a.Options) == 0 {
		return input, 0, true
	}
	if n, err := strconv.Atoi(input); err == nil && n >= 1 && n <= len(a.Options) {
		return a.Options[n-1], n, true
	}
	for i, o := range a.Options {
		if strings.EqualFold(o, input) {
			return o, i + 1, true
		}
	}
	return "", 0, false
}

// numbered lists the options as "1. yes, 2. no".
func numbered(options []string) string {
	parts := make([]string, len(options))
	for i, o := range options {
		parts[i] = strconv.Itoa(i+1) + ". " + o
	}
	return strings.Join(parts, ", ")
}

// markLatest records id as work's latest ask, and as one of its asks.
func markLatest(tx storage.Tx, work domain.ID, id string) error {
	if err := tx.Put(Namespace, "work/"+string(work), []byte(id)); err != nil {
		return err
	}
	return tx.Put(Namespace, "asks/"+string(work)+"/"+id, []byte(id))
}

// workAsks are every ask work made that the store still marks, and its
// latest, in the order they were asked.
func workAsks(tx storage.Tx, work domain.ID) ([]Ask, error) {
	seen := map[string]bool{}
	var out []Ask
	add := func(id string) error {
		if id == "" || seen[id] {
			return nil
		}
		seen[id] = true
		a, err := getAsk(tx, id)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err == nil && a.Work == work {
			out = append(out, a)
		}
		return err
	}
	rows, err := tx.List(Namespace, "asks/"+string(work)+"/")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if err := add(string(row.Value)); err != nil {
			return nil, err
		}
	}
	if latest, err := tx.Get(Namespace, "work/"+string(work)); err == nil {
		if err := add(string(latest)); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b Ask) int { return a.AskedAt.Compare(b.AskedAt) })
	return out, nil
}
