package storage

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
)

// Identifiers and keys are UTF-8 text with no NUL byte (#935). A store
// looks records up, selects and orders them by this text. A shared backend
// such as PostgreSQL can't store text with a NUL or bytes that aren't
// UTF-8, and records are JSON, which turns such bytes into U+FFFD, so an
// identifier like that never comes back as it went in.
//
// The rule covers every domain.ID a call is given or a record carries,
// and the text a record is found or told apart by: an Event's Type,
// Source and DeliveryID and its correlation key, a Work's Kind, State and
// correlation keys, an Execution's executor, binding, state and lease
// owner, an artifact ID, a Wait's state, match and owner, a lease or
// instance owner, a KV namespace and an Event's disposition. Everything
// else may hold any byte: names, display text, descriptions, payloads,
// audit records, and KV keys and values, which are bytes.
//
// A write can't introduce such text: it is refused with ErrInvalid before
// the backend sees it, so the transaction goes on as after any other
// refused input. Text a stored record already carries, written before the
// rule, is kept: the record can still be updated, finished or cancelled,
// an Event redelivered, and a KV namespace that holds entries written to.
// A correlation key a stored Work carries is kept by every record: the
// Events, Waits and Timers the runtime writes for that Work copy it.
// A read, or a write naming a record, by such text finds what is stored
// under it, so on a store that never held any it finds nothing.
//
// What a write introduces is also bounded, in every backend alike, by what
// the narrowest one can index and parse (#1162): identifier text and KV
// keys by MaxTextBytes, a Work's ID by MaxWorkIDBytes, and how deep a
// payload nests by MaxPayloadDepth. Past a bound a write is refused with
// ErrInvalid, and what a stored record already carries is kept, as above.

const (
	// MaxTextBytes bounds one identifier or key. PostgreSQL's indexes hold
	// at most 2,704 bytes an entry, and the widest keep two such texts (an
	// Event's source and delivery ID, a correlation key, a KV namespace
	// and key) beside a few fixed columns.
	MaxTextBytes = 1024
	// MaxWorkIDBytes bounds a Work's ID. It is lower than MaxTextBytes
	// because the runtime makes the IDs of the Work's attempts, timers and
	// Events by adding to it, and those have to fit too.
	MaxWorkIDBytes = MaxTextBytes - 128
	// MaxPayloadDepth bounds how many arrays and objects a payload's JSON
	// nests. SQLite's JSON functions, which its indexes use, parse 1,000
	// levels, the record around the payload among them.
	MaxPayloadDepth = 512
)

// ValidText reports whether s may be an identifier or key: it is UTF-8 and
// holds no NUL byte.
func ValidText(s string) bool { return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 }

// admitted reports whether s may be introduced as an identifier or key.
func admitted(s string) bool { return len(s) <= MaxTextBytes && ValidText(s) }

func admittedKey(k domain.CorrelationKey) bool { return admitted(k.Source) && admitted(k.ExternalID) }

// ValidDepth reports whether data, JSON, nests at most MaxPayloadDepth
// arrays and objects.
func ValidDepth(data []byte) bool { return !JSONDeeper(data, MaxPayloadDepth) }

// JSONDeeper reports whether data, JSON, nests more than limit arrays and
// objects, for a backend whose own parser has a limit.
func JSONDeeper(data []byte, limit int) bool {
	if len(data) <= limit {
		return false
	}
	depth, quoted := 0, false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '[' || c == '{':
			if depth++; depth > limit {
				return true
			}
		case c == ']' || c == '}':
			depth--
		}
	}
	return false
}

func validTexts[S ~string](s []S) bool {
	for _, v := range s {
		if !ValidText(string(v)) {
			return false
		}
	}
	return true
}

func validKey(k domain.CorrelationKey) bool { return ValidText(k.Source) && ValidText(k.ExternalID) }

func validKeys(keys []domain.CorrelationKey) bool {
	for _, k := range keys {
		if !validKey(k) {
			return false
		}
	}
	return true
}

func keyTexts(keys []domain.CorrelationKey) []string {
	out := make([]string, 0, 2*len(keys))
	for _, k := range keys {
		out = append(out, k.Source, k.ExternalID)
	}
	return out
}

func strs[S ~string](v ...S) []string {
	out := make([]string, len(v))
	for i, s := range v {
		out[i] = string(s)
	}
	return out
}

// The identifier text each record carries.

func eventTexts(e domain.Event) []string {
	out := append(strs(e.ID, e.CausationID, e.WorkID, e.ExecutionID), e.Type, e.Source, e.DeliveryID)
	if e.CorrelationKey != nil {
		out = append(out, e.CorrelationKey.Source, e.CorrelationKey.ExternalID)
	}
	return out
}

func workTexts(w domain.Work) []string {
	return append(append(strs(w.ID, w.ScopeID, w.ParentID), w.Kind, string(w.State)), keyTexts(w.CorrelationKeys)...)
}

func refTexts(refs []domain.ArtifactRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.ID
	}
	return out
}

func executionTexts(x domain.Execution) []string {
	out := append(strs(x.ID, x.WorkID, x.TriggerID), x.ExecutorBinding, x.Executor, string(x.State), x.Lease.Owner)
	return append(append(out, refTexts(x.Artifacts)...), refTexts(x.EarlierArtifacts)...)
}

func waitTexts(w domain.Wait) []string {
	out := append(strs(w.ID, w.WorkID, w.ExecutionID, w.TimeoutTimerID, w.WakeEventID), string(w.State), w.Owner)
	return append(append(out, keyTexts(w.Match.Keys)...), w.Match.Types...)
}

func timerTexts(t domain.Timer) []string { return append(strs(t.ID), eventTexts(t.Event)...) }

func scopeTexts(s domain.Scope) []string { return strs(s.ID, s.ParentID) }

// kept reports whether every text in next that isn't admitted is one the
// stored record already carries.
func kept(next, stored []string) bool {
	for _, s := range next {
		if !admitted(s) && !slices.Contains(stored, s) {
			return false
		}
	}
	return true
}

// keptBy is kept against the record read finds: a record not stored keeps
// nothing, and refuses the write.
func keptBy[R any](next []string, read func() (R, error), texts func(R) []string) error {
	if kept(next, nil) {
		return nil
	}
	old, err := read()
	if errors.Is(err, ErrNotFound) {
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	if !kept(next, texts(old)) {
		return ErrInvalid
	}
	return nil
}

// The payloads each record carries.

func workPayloads(w domain.Work) []domain.Payload { return []domain.Payload{w.Context} }

func executionPayloads(x domain.Execution) []domain.Payload {
	if x.Outcome == nil {
		return nil
	}
	return []domain.Payload{x.Outcome.Data}
}

func timerPayloads(t domain.Timer) []domain.Payload { return []domain.Payload{t.Event.Data} }

func scopePayloads(s domain.Scope) []domain.Payload {
	out := []domain.Payload{s.Config}
	for _, b := range s.Bindings {
		out = append(out, b.Config)
	}
	for _, r := range s.Routes {
		out = append(out, r.Config)
	}
	return out
}

// keptDepth is keptBy for payloads: one that nests too deep is refused
// unless the stored record carries it as it is.
func keptDepth[R any](next []domain.Payload, read func() (R, error), payloads func(R) []domain.Payload) error {
	deep := slices.DeleteFunc(slices.Clone(next), func(p domain.Payload) bool { return ValidDepth(p.Data) })
	if len(deep) == 0 {
		return nil
	}
	old, err := read()
	if errors.Is(err, ErrNotFound) {
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	stored := payloads(old)
	for _, p := range deep {
		if !slices.ContainsFunc(stored, func(s domain.Payload) bool { return bytes.Equal(s.Data, p.Data) }) {
			return ErrInvalid
		}
	}
	return nil
}

// CheckNewWork refuses, with ErrInvalid, a new Work whose ID, kind,
// correlation keys or context PutWork would refuse as text that isn't
// valid, too long or too deep, for a caller that has to tell that from
// PutWork's other refusals. A key a stored Work carries is the caller's to
// leave out.
func CheckNewWork(w domain.Work) error {
	if len(w.ID) > MaxWorkIDBytes || !kept(workTexts(w), nil) || !ValidDepth(w.Context.Data) {
		return ErrInvalid
	}
	return nil
}

func validLease(l domain.LeaseRef) bool {
	return ValidText(string(l.ExecutionID)) && ValidText(l.Owner)
}

// ValidGuard reports whether g's lease and instance references may be
// identifiers. A backend's Transact refuses a guard that isn't with
// ErrInvalid before it reads anything: the host makes both, and Claim
// and AcquireInstance never hand out one that isn't.
func ValidGuard(g Guard) bool {
	return (g.Lease == nil || validLease(*g.Lease)) && (g.Instance == nil || ValidText(g.Instance.Owner))
}

// CheckText is tx with every write that would introduce identifier text
// that isn't valid or is too long, or a payload that nests too deep,
// refused with ErrInvalid before tx sees it, and what a stored record
// already carries kept. Every backend hands its Transact and
// View callbacks this, so each holds to the rule above the same way.
func CheckText(tx Tx) Tx { return checkText{tx} }

type checkText struct{ Tx }

// unkept is keys without those a stored Work already carries: the
// runtime copies a Work's keys into the new Events, Waits and Timers it
// writes for it, so a key the Work keeps is kept by those too.
func (c checkText) unkept(keys []domain.CorrelationKey) ([]domain.CorrelationKey, error) {
	if !slices.ContainsFunc(keys, func(k domain.CorrelationKey) bool { return !admittedKey(k) }) {
		return keys, nil
	}
	out := make([]domain.CorrelationKey, 0, len(keys))
	for _, k := range keys {
		if !admittedKey(k) {
			_, err := c.Tx.WorkByCorrelation(k)
			if err == nil {
				continue
			}
			if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
		out = append(out, k)
	}
	return out, nil
}

// eventKeyKept is e without its correlation key when a stored Work
// carries the key.
func (c checkText) eventKeyKept(e domain.Event) (domain.Event, error) {
	if e.CorrelationKey == nil {
		return e, nil
	}
	keys, err := c.unkept([]domain.CorrelationKey{*e.CorrelationKey})
	if err == nil && len(keys) == 0 {
		e.CorrelationKey = nil
	}
	return e, err
}

func (c checkText) AcceptEvent(e domain.Event) (domain.AcceptedEvent, bool, error) {
	// Otherwise only a redelivery of an Event already stored may carry
	// such text: the store answers it as the duplicate it is.
	checked, err := c.eventKeyKept(e)
	if err != nil {
		return domain.AcceptedEvent{}, false, err
	}
	if err := keptBy(eventTexts(checked), func() (domain.AcceptedEvent, error) { return c.Tx.EventByDelivery(e.Source, e.DeliveryID) },
		func(a domain.AcceptedEvent) []string { return eventTexts(a.Event) }); err != nil {
		return domain.AcceptedEvent{}, false, err
	}
	if !ValidDepth(e.Data.Data) {
		// A redelivery's payload isn't stored again.
		if _, err := c.Tx.EventByDelivery(e.Source, e.DeliveryID); errors.Is(err, ErrNotFound) {
			return domain.AcceptedEvent{}, false, ErrInvalid
		} else if err != nil {
			return domain.AcceptedEvent{}, false, err
		}
	}
	return c.Tx.AcceptEvent(e)
}

func (c checkText) MarkRouted(eventID, workID domain.ID, disposition string) error {
	if !admitted(disposition) {
		return ErrInvalid
	}
	return c.Tx.MarkRouted(eventID, workID, disposition)
}

func (c checkText) SetAside(eventID, workID domain.ID) error {
	return c.Tx.SetAside(eventID, workID)
}

func (c checkText) SetEventScope(eventID, scopeID domain.ID) error {
	if err := keptBy(strs(scopeID), func() (domain.Scope, error) { return c.Tx.Scope(scopeID) }, scopeTexts); err != nil {
		return err
	}
	return c.Tx.SetEventScope(eventID, scopeID)
}

func (c checkText) PutWork(w domain.Work, expected domain.Revision) error {
	checked := w
	var err error
	if checked.CorrelationKeys, err = c.unkept(w.CorrelationKeys); err != nil {
		return err
	}
	read := func() (domain.Work, error) { return c.Tx.Work(w.ID) }
	if err := keptBy(workTexts(checked), read, workTexts); err != nil {
		return err
	}
	if len(w.ID) > MaxWorkIDBytes {
		if _, err := read(); errors.Is(err, ErrNotFound) {
			return ErrInvalid
		} else if err != nil {
			return err
		}
	}
	if err := keptDepth(workPayloads(w), read, workPayloads); err != nil {
		return err
	}
	return c.Tx.PutWork(w, expected)
}

func (c checkText) PutExecution(x domain.Execution, expected domain.Revision) error {
	read := func() (domain.Execution, error) { return c.Tx.Execution(x.ID) }
	if err := keptBy(executionTexts(x), read, executionTexts); err != nil {
		return err
	}
	if err := keptDepth(executionPayloads(x), read, executionPayloads); err != nil {
		return err
	}
	return c.Tx.PutExecution(x, expected)
}

func (c checkText) SetExecutionExecutor(execution domain.ID, executor string) error {
	if !admitted(executor) {
		return ErrInvalid
	}
	return c.Tx.SetExecutionExecutor(execution, executor)
}

func (c checkText) PublishFinishedArtifacts(execution domain.ID, refs []domain.ArtifactRef) error {
	if !kept(refTexts(refs), nil) {
		return ErrInvalid
	}
	return c.Tx.PublishFinishedArtifacts(execution, refs)
}

func (c checkText) Claim(execution domain.ID, owner string, ttl time.Duration) (domain.LeaseRef, error) {
	if !admitted(owner) {
		return domain.LeaseRef{}, ErrInvalid
	}
	return c.Tx.Claim(execution, owner, ttl)
}

func (c checkText) PutTimer(t domain.Timer, expected domain.Revision) error {
	checked := t
	var err error
	if checked.Event, err = c.eventKeyKept(t.Event); err != nil {
		return err
	}
	read := func() (domain.Timer, error) { return c.Tx.Timer(t.ID) }
	if err := keptBy(timerTexts(checked), read, timerTexts); err != nil {
		return err
	}
	if err := keptDepth(timerPayloads(t), read, timerPayloads); err != nil {
		return err
	}
	return c.Tx.PutTimer(t, expected)
}

func (c checkText) FireTimer(id domain.ID, expected domain.Revision, next *domain.Timer) error {
	if next != nil {
		// A rearm keeps what the timer it replaces carried.
		checked := *next
		var err error
		if checked.Event, err = c.eventKeyKept(next.Event); err != nil {
			return err
		}
		read := func() (domain.Timer, error) { return c.Tx.Timer(id) }
		if err := keptBy(timerTexts(checked), read, timerTexts); err != nil {
			return err
		}
		if err := keptDepth(timerPayloads(*next), read, timerPayloads); err != nil {
			return err
		}
	}
	return c.Tx.FireTimer(id, expected, next)
}

func (c checkText) PutWait(w domain.Wait, expected domain.Revision) error {
	checked := w
	var err error
	if checked.Match.Keys, err = c.unkept(w.Match.Keys); err != nil {
		return err
	}
	if err := keptBy(waitTexts(checked), func() (domain.Wait, error) { return c.Tx.Wait(w.ID) }, waitTexts); err != nil {
		return err
	}
	return c.Tx.PutWait(w, expected)
}

func (c checkText) PutScope(s domain.Scope, expected domain.Revision) error {
	read := func() (domain.Scope, error) { return c.Tx.Scope(s.ID) }
	if err := keptBy(scopeTexts(s), read, scopeTexts); err != nil {
		return err
	}
	if err := keptDepth(scopePayloads(s), read, scopePayloads); err != nil {
		return err
	}
	return c.Tx.PutScope(s, expected)
}

func (c checkText) Put(namespace, key string, value []byte) error {
	if !admitted(namespace) {
		// A namespace that already holds entries keeps its name.
		entries, err := c.Tx.List(namespace, "")
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return ErrInvalid
		}
	}
	if len(key) > MaxTextBytes {
		// An entry already stored keeps its key.
		if _, err := c.Tx.Get(namespace, key); errors.Is(err, ErrNotFound) {
			return ErrInvalid
		} else if err != nil {
			return err
		}
	}
	return c.Tx.Put(namespace, key, value)
}

// HoldsValidText is tx for a backend that can't store identifier text that
// isn't valid, such as PostgreSQL: every call that looks a record up or
// selects records by such text is answered as finding nothing, without tx
// seeing it, and every write that would store it is refused with
// ErrInvalid. The backend answers the same call as one that stores such
// text answers it when it holds none, and the transaction goes on. A
// backend hands it under CheckText: CheckText(HoldsValidText(tx)).
func HoldsValidText(tx Tx) Tx { return holdsValidText{tx} }

type holdsValidText struct{ Tx }

func validIDs(v ...domain.ID) bool { return validTexts(v) }

// only is the valid texts of v, nil when v is nil.
func only[S ~string](v []S) []S {
	if v == nil || validTexts(v) {
		return v
	}
	out := make([]S, 0, len(v))
	for _, s := range v {
		if ValidText(string(s)) {
			out = append(out, s)
		}
	}
	return out
}

func onlyKeys(keys []domain.CorrelationKey) []domain.CorrelationKey {
	if validKeys(keys) {
		return keys
	}
	out := make([]domain.CorrelationKey, 0, len(keys))
	for _, k := range keys {
		if validKey(k) {
			out = append(out, k)
		}
	}
	return out
}

func (h holdsValidText) AcceptEvent(e domain.Event) (domain.AcceptedEvent, bool, error) {
	if !validTexts(eventTexts(e)) {
		return domain.AcceptedEvent{}, false, ErrInvalid
	}
	return h.Tx.AcceptEvent(e)
}

func (h holdsValidText) Event(id domain.ID) (domain.AcceptedEvent, error) {
	if !validIDs(id) {
		return domain.AcceptedEvent{}, ErrNotFound
	}
	return h.Tx.Event(id)
}

func (h holdsValidText) UnroutedInput(target InputTarget, after, before uint64) ([]domain.AcceptedEvent, error) {
	if !validIDs(target.Work) {
		target.Work = ""
	}
	target.Keys = onlyKeys(target.Keys)
	return h.Tx.UnroutedInput(target, after, before)
}

func (h holdsValidText) UnroutedOfType(types []string) ([]domain.AcceptedEvent, error) {
	return h.Tx.UnroutedOfType(only(types))
}

func (h holdsValidText) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !validIDs(work) {
		return []domain.AcceptedEvent{}, nil
	}
	return h.Tx.WorkEvents(work, after, limit)
}

func (h holdsValidText) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return h.Tx.ScopeEvents(only(scopes), after, limit)
}

func (h holdsValidText) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !ValidText(eventType) {
		return []domain.AcceptedEvent{}, nil
	}
	return h.Tx.TypeEvents(eventType, only(scopes), after, limit)
}

func (h holdsValidText) CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !validKey(key) {
		return []domain.AcceptedEvent{}, nil
	}
	return h.Tx.CorrelationEvents(key, after, limit)
}

func (h holdsValidText) QueryEvents(q EventQuery) ([]domain.AcceptedEvent, error) {
	if !validIDs(q.WorkID) || !ValidText(q.Key) || !ValidText(q.Type) || !ValidText(q.Source) {
		return []domain.AcceptedEvent{}, nil
	}
	q.Within = only(q.Within)
	return h.Tx.QueryEvents(q)
}

func (h holdsValidText) EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error) {
	if !ValidText(source) || !ValidText(deliveryID) {
		return domain.AcceptedEvent{}, ErrNotFound
	}
	return h.Tx.EventByDelivery(source, deliveryID)
}

func (h holdsValidText) MarkRouted(eventID, workID domain.ID, disposition string) error {
	if !validIDs(eventID, workID) {
		return ErrNotFound
	}
	if !ValidText(disposition) {
		return ErrInvalid
	}
	return h.Tx.MarkRouted(eventID, workID, disposition)
}

func (h holdsValidText) SetAside(eventID, workID domain.ID) error {
	if !validIDs(eventID, workID) {
		return ErrNotFound
	}
	return h.Tx.SetAside(eventID, workID)
}

func (h holdsValidText) SetEventScope(eventID, scopeID domain.ID) error {
	if !validIDs(eventID) {
		return ErrNotFound
	}
	if !validIDs(scopeID) {
		return ErrInvalid
	}
	return h.Tx.SetEventScope(eventID, scopeID)
}

func (h holdsValidText) RetireEvent(eventID domain.ID) error {
	if !validIDs(eventID) {
		return ErrNotFound
	}
	return h.Tx.RetireEvent(eventID)
}

func (h holdsValidText) EraseEvent(eventID domain.ID, by domain.Erasure) error {
	if !validIDs(eventID) {
		return ErrNotFound
	}
	return h.Tx.EraseEvent(eventID, by)
}

func (h holdsValidText) EraseWork(workID domain.ID, by domain.Erasure) error {
	if !validIDs(workID) {
		return ErrNotFound
	}
	return h.Tx.EraseWork(workID, by)
}

func (h holdsValidText) EraseExecution(execution domain.ID, by domain.Erasure) error {
	if !validIDs(execution) {
		return ErrNotFound
	}
	return h.Tx.EraseExecution(execution, by)
}

func (h holdsValidText) EraseWait(waitID domain.ID, by domain.Erasure) error {
	if !validIDs(waitID) {
		return ErrNotFound
	}
	return h.Tx.EraseWait(waitID, by)
}

// query is q with text no Work can carry made to select no Work: a scalar
// filter by such text, or a list filter left with none of its values,
// selects none, which an empty Within says. A page cursor by such text is
// one this store never handed out.
func (h holdsValidText) query(q WorkQuery) (WorkQuery, error) {
	if q.After != nil && !validIDs(q.After.ID) {
		return q, ErrInvalid
	}
	none := !validIDs(q.ScopeID, q.ParentID) || !ValidText(q.Kind) || !ValidText(q.Executor) || !ValidText(q.Key) || !validKey(q.KeyPrefix)
	for _, list := range [][]string{strs(q.States...), strs(q.Within...), q.Sources} {
		if len(list) > 0 && len(only(list)) == 0 {
			none = true
		}
	}
	if none {
		return WorkQuery{Order: q.Order, Within: []domain.ID{}}, nil
	}
	q.States, q.Within, q.Sources = only(q.States), only(q.Within), only(q.Sources)
	return q, nil
}

func (h holdsValidText) QueryWorks(q WorkQuery) ([]domain.Work, error) {
	q, err := h.query(q)
	if err != nil {
		return nil, err
	}
	return h.Tx.QueryWorks(q)
}

func (h holdsValidText) CountWorks(q WorkQuery) (int, error) {
	q, err := h.query(q)
	if err != nil {
		return 0, err
	}
	return h.Tx.CountWorks(q)
}

func (h holdsValidText) WorkFacets(q WorkQuery) (WorkFacets, error) {
	q, err := h.query(q)
	if err != nil {
		return WorkFacets{}, err
	}
	return h.Tx.WorkFacets(q)
}

// QueryExecutions makes a query by text no attempt can carry select none, as
// query does for Work.
func (h holdsValidText) QueryExecutions(q ExecutionQuery) ([]domain.Execution, error) {
	if q.After != nil && !validIDs(q.After.ID) {
		return nil, ErrInvalid
	}
	if !q.Valid() {
		return nil, ErrInvalid
	}
	states, within := only(q.States), only(q.Within)
	if !validIDs(q.WorkID, q.ScopeID) || len(q.States) > 0 && len(states) == 0 {
		return h.Tx.QueryExecutions(ExecutionQuery{Within: []domain.ID{}})
	}
	q.States, q.Within = states, within
	return h.Tx.QueryExecutions(q)
}

func (h holdsValidText) Work(id domain.ID) (domain.Work, error) {
	if !validIDs(id) {
		return domain.Work{}, ErrNotFound
	}
	return h.Tx.Work(id)
}

func (h holdsValidText) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	if !validKey(k) {
		return domain.Work{}, ErrNotFound
	}
	return h.Tx.WorkByCorrelation(k)
}

func (h holdsValidText) PutWork(w domain.Work, expected domain.Revision) error {
	if !validTexts(workTexts(w)) {
		return ErrInvalid
	}
	return h.Tx.PutWork(w, expected)
}

func (h holdsValidText) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	if !validIDs(work) {
		return []domain.Execution{}, nil
	}
	return h.Tx.ListExecutions(work)
}

func (h holdsValidText) Execution(id domain.ID) (domain.Execution, error) {
	if !validIDs(id) {
		return domain.Execution{}, ErrNotFound
	}
	return h.Tx.Execution(id)
}

func (h holdsValidText) PutExecution(x domain.Execution, expected domain.Revision) error {
	if !validTexts(executionTexts(x)) {
		return ErrInvalid
	}
	return h.Tx.PutExecution(x, expected)
}

func (h holdsValidText) SetExecutionExecutor(execution domain.ID, executor string) error {
	if !validIDs(execution) {
		return ErrNotFound
	}
	if !ValidText(executor) {
		return ErrInvalid
	}
	return h.Tx.SetExecutionExecutor(execution, executor)
}

func (h holdsValidText) PublishFinishedArtifacts(execution domain.ID, refs []domain.ArtifactRef) error {
	if !validIDs(execution) {
		return ErrNotFound
	}
	if !validTexts(refTexts(refs)) {
		return ErrInvalid
	}
	return h.Tx.PublishFinishedArtifacts(execution, refs)
}

func (h holdsValidText) ReferencedArtifacts(ids []string) ([]string, error) {
	if err := ValidReferenceQuery(ids); err != nil {
		return nil, err
	}
	return h.Tx.ReferencedArtifacts(only(ids))
}

func (h holdsValidText) ArtifactHolders(id string) ([]domain.ID, error) {
	if id != "" && !ValidText(id) {
		return []domain.ID{}, nil
	}
	return h.Tx.ArtifactHolders(id)
}

func (h holdsValidText) Claim(execution domain.ID, owner string, ttl time.Duration) (domain.LeaseRef, error) {
	if !validIDs(execution) {
		return domain.LeaseRef{}, ErrNotFound
	}
	if !ValidText(owner) {
		return domain.LeaseRef{}, ErrInvalid
	}
	return h.Tx.Claim(execution, owner, ttl)
}

func (h holdsValidText) Renew(l domain.LeaseRef, ttl time.Duration) error {
	if !validIDs(l.ExecutionID) {
		return ErrNotFound
	}
	return h.Tx.Renew(l, ttl)
}

func (h holdsValidText) Release(l domain.LeaseRef) error {
	if !validIDs(l.ExecutionID) {
		return ErrNotFound
	}
	return h.Tx.Release(l)
}

func (h holdsValidText) Timer(id domain.ID) (domain.Timer, error) {
	if !validIDs(id) {
		return domain.Timer{}, ErrNotFound
	}
	return h.Tx.Timer(id)
}

func (h holdsValidText) DeleteTimer(id domain.ID, expected domain.Revision) error {
	if !validIDs(id) {
		return ErrNotFound
	}
	return h.Tx.DeleteTimer(id, expected)
}

func (h holdsValidText) PutTimer(t domain.Timer, expected domain.Revision) error {
	if !validTexts(timerTexts(t)) {
		return ErrInvalid
	}
	return h.Tx.PutTimer(t, expected)
}

func (h holdsValidText) FireTimer(id domain.ID, expected domain.Revision, next *domain.Timer) error {
	if !validIDs(id) {
		return ErrNotFound
	}
	if next != nil && !validTexts(timerTexts(*next)) {
		return ErrInvalid
	}
	return h.Tx.FireTimer(id, expected, next)
}

func (h holdsValidText) ListWaits(work domain.ID) ([]domain.Wait, error) {
	if !validIDs(work) {
		return []domain.Wait{}, nil
	}
	return h.Tx.ListWaits(work)
}

func (h holdsValidText) Wait(id domain.ID) (domain.Wait, error) {
	if !validIDs(id) {
		return domain.Wait{}, ErrNotFound
	}
	return h.Tx.Wait(id)
}

func (h holdsValidText) PutWait(w domain.Wait, expected domain.Revision) error {
	if !validTexts(waitTexts(w)) {
		return ErrInvalid
	}
	return h.Tx.PutWait(w, expected)
}

func (h holdsValidText) Scope(id domain.ID) (domain.Scope, error) {
	if !validIDs(id) {
		return domain.Scope{}, ErrNotFound
	}
	return h.Tx.Scope(id)
}

func (h holdsValidText) PutScope(s domain.Scope, expected domain.Revision) error {
	if !validTexts(scopeTexts(s)) {
		return ErrInvalid
	}
	return h.Tx.PutScope(s, expected)
}

func (h holdsValidText) Get(namespace, key string) ([]byte, error) {
	if !ValidText(namespace) {
		return nil, ErrNotFound
	}
	return h.Tx.Get(namespace, key)
}

func (h holdsValidText) Put(namespace, key string, value []byte) error {
	if !ValidText(namespace) {
		return ErrInvalid
	}
	return h.Tx.Put(namespace, key, value)
}

func (h holdsValidText) Delete(namespace, key string) error {
	if !ValidText(namespace) {
		return nil
	}
	return h.Tx.Delete(namespace, key)
}

func (h holdsValidText) List(namespace, prefix string) ([]Entry, error) {
	if !ValidText(namespace) {
		return []Entry{}, nil
	}
	return h.Tx.List(namespace, prefix)
}
