package storage

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
)

// Identifiers and keys are UTF-8 text with no NUL byte (#935). A store
// looks records up, selects and orders them by this text. A shared backend
// such as PostgreSQL can't store text with a NUL or bytes that aren't
// UTF-8, and records are JSON, which turns such bytes into U+FFFD, so an
// identifier like that never comes back as it went in. Every backend
// refuses one the same way: with ErrInvalid, before the call reaches the
// store, so the transaction can go on as after any other refused input.
//
// The rule covers every domain.ID a call is given or a record carries,
// and the text a record is found or told apart by: an Event's Type,
// Source and DeliveryID and its correlation key, a Work's Kind, State and
// correlation keys, an Execution's executor, binding,
// state and lease owner, an artifact ID, a Wait's state, match and owner,
// a lease or instance owner, a KV namespace, an Event's disposition, and
// the same text in a read's arguments. Everything else may hold any byte:
// names, display text, descriptions, payloads, audit records, and KV keys
// and values, which are bytes.

// ValidText reports whether s may be an identifier or key: it is UTF-8 and
// holds no NUL byte.
func ValidText(s string) bool { return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 }

func validTexts[S ~string](s []S) bool {
	for _, v := range s {
		if !ValidText(string(v)) {
			return false
		}
	}
	return true
}

func validKeys(keys []domain.CorrelationKey) bool {
	for _, k := range keys {
		if !ValidText(k.Source) || !ValidText(k.ExternalID) {
			return false
		}
	}
	return true
}

func validEvent(e domain.Event) bool {
	return ValidText(string(e.ID)) && ValidText(e.Type) && ValidText(e.Source) && ValidText(e.DeliveryID) &&
		(e.CorrelationKey == nil || validKeys([]domain.CorrelationKey{*e.CorrelationKey})) &&
		ValidText(string(e.CausationID)) && ValidText(string(e.WorkID)) && ValidText(string(e.ExecutionID))
}

func validWork(w domain.Work) bool {
	return ValidText(string(w.ID)) && ValidText(w.Kind) && ValidText(string(w.ScopeID)) && ValidText(string(w.State)) &&
		validKeys(w.CorrelationKeys) && ValidText(string(w.ParentID))
}

func validRefs(refs []domain.ArtifactRef) bool {
	for _, r := range refs {
		if !ValidText(r.ID) {
			return false
		}
	}
	return true
}

func validExecution(x domain.Execution) bool {
	return ValidText(string(x.ID)) && ValidText(string(x.WorkID)) && ValidText(x.ExecutorBinding) && ValidText(x.Executor) &&
		ValidText(string(x.State)) && ValidText(string(x.TriggerID)) && ValidText(x.Lease.Owner) &&
		validRefs(x.Artifacts) && validRefs(x.EarlierArtifacts)
}

func validWait(w domain.Wait) bool {
	return ValidText(string(w.State)) && ValidText(string(w.ID)) && ValidText(string(w.WorkID)) && ValidText(string(w.ExecutionID)) &&
		validKeys(w.Match.Keys) && validTexts(w.Match.Types) && ValidText(string(w.TimeoutTimerID)) &&
		ValidText(string(w.WakeEventID)) && ValidText(w.Owner)
}

func validLease(l domain.LeaseRef) bool {
	return ValidText(string(l.ExecutionID)) && ValidText(l.Owner)
}

func validQuery(q WorkQuery) bool {
	return validTexts(q.States) && ValidText(string(q.ScopeID)) && ValidText(q.Kind) && ValidText(string(q.ParentID)) &&
		validTexts(q.Within) && validTexts(q.Sources) && ValidText(q.Executor) && (q.After == nil || ValidText(string(q.After.ID)))
}

// ValidGuard reports whether g's lease and instance references may be
// identifiers. A backend's Transact refuses a guard that isn't with
// ErrInvalid before it reads anything.
func ValidGuard(g Guard) bool {
	return (g.Lease == nil || validLease(*g.Lease)) && (g.Instance == nil || ValidText(g.Instance.Owner))
}

// CheckText is tx with every call whose identifiers or keys hold a NUL byte
// refused with ErrInvalid before tx sees it. A backend hands its Transact
// and View callbacks this, so each holds to the rule above the same way.
func CheckText(tx Tx) Tx { return checkText{tx} }

type checkText struct{ Tx }

func ids(v ...domain.ID) bool { return validTexts(v) }

func (c checkText) AcceptEvent(e domain.Event) (domain.AcceptedEvent, bool, error) {
	if !validEvent(e) {
		return domain.AcceptedEvent{}, false, ErrInvalid
	}
	return c.Tx.AcceptEvent(e)
}

func (c checkText) Event(id domain.ID) (domain.AcceptedEvent, error) {
	if !ids(id) {
		return domain.AcceptedEvent{}, ErrInvalid
	}
	return c.Tx.Event(id)
}

func (c checkText) UnroutedInput(target InputTarget, after, before uint64) ([]domain.AcceptedEvent, error) {
	if !ids(target.Work) || !validKeys(target.Keys) {
		return nil, ErrInvalid
	}
	return c.Tx.UnroutedInput(target, after, before)
}

func (c checkText) UnroutedOfType(types []string) ([]domain.AcceptedEvent, error) {
	if !validTexts(types) {
		return nil, ErrInvalid
	}
	return c.Tx.UnroutedOfType(types)
}

func (c checkText) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !ids(work) {
		return nil, ErrInvalid
	}
	return c.Tx.WorkEvents(work, after, limit)
}

func (c checkText) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !validTexts(scopes) {
		return nil, ErrInvalid
	}
	return c.Tx.ScopeEvents(scopes, after, limit)
}

func (c checkText) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !ValidText(eventType) || !validTexts(scopes) {
		return nil, ErrInvalid
	}
	return c.Tx.TypeEvents(eventType, scopes, after, limit)
}

func (c checkText) EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error) {
	if !ValidText(source) || !ValidText(deliveryID) {
		return domain.AcceptedEvent{}, ErrInvalid
	}
	return c.Tx.EventByDelivery(source, deliveryID)
}

func (c checkText) MarkRouted(eventID, workID domain.ID, disposition string) error {
	if !ids(eventID, workID) || !ValidText(disposition) {
		return ErrInvalid
	}
	return c.Tx.MarkRouted(eventID, workID, disposition)
}

func (c checkText) SetEventScope(eventID, scopeID domain.ID) error {
	if !ids(eventID, scopeID) {
		return ErrInvalid
	}
	return c.Tx.SetEventScope(eventID, scopeID)
}

func (c checkText) RetireEvent(eventID domain.ID) error {
	if !ids(eventID) {
		return ErrInvalid
	}
	return c.Tx.RetireEvent(eventID)
}

func (c checkText) QueryWorks(q WorkQuery) ([]domain.Work, error) {
	if !validQuery(q) {
		return nil, ErrInvalid
	}
	return c.Tx.QueryWorks(q)
}

func (c checkText) CountWorks(q WorkQuery) (int, error) {
	if !validQuery(q) {
		return 0, ErrInvalid
	}
	return c.Tx.CountWorks(q)
}

func (c checkText) WorkFacets(q WorkQuery) (WorkFacets, error) {
	if !validQuery(q) {
		return WorkFacets{}, ErrInvalid
	}
	return c.Tx.WorkFacets(q)
}

func (c checkText) Work(id domain.ID) (domain.Work, error) {
	if !ids(id) {
		return domain.Work{}, ErrInvalid
	}
	return c.Tx.Work(id)
}

func (c checkText) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	if !validKeys([]domain.CorrelationKey{k}) {
		return domain.Work{}, ErrInvalid
	}
	return c.Tx.WorkByCorrelation(k)
}

func (c checkText) PutWork(w domain.Work, expected domain.Revision) error {
	if !validWork(w) {
		return ErrInvalid
	}
	return c.Tx.PutWork(w, expected)
}

func (c checkText) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	if !ids(work) {
		return nil, ErrInvalid
	}
	return c.Tx.ListExecutions(work)
}

func (c checkText) Execution(id domain.ID) (domain.Execution, error) {
	if !ids(id) {
		return domain.Execution{}, ErrInvalid
	}
	return c.Tx.Execution(id)
}

func (c checkText) PutExecution(x domain.Execution, expected domain.Revision) error {
	if !validExecution(x) {
		return ErrInvalid
	}
	return c.Tx.PutExecution(x, expected)
}

func (c checkText) SetExecutionExecutor(execution domain.ID, executor string) error {
	if !ids(execution) || !ValidText(executor) {
		return ErrInvalid
	}
	return c.Tx.SetExecutionExecutor(execution, executor)
}

func (c checkText) PublishFinishedArtifacts(execution domain.ID, refs []domain.ArtifactRef) error {
	if !ids(execution) || !validRefs(refs) {
		return ErrInvalid
	}
	return c.Tx.PublishFinishedArtifacts(execution, refs)
}

func (c checkText) ReferencedArtifacts(refs []string) ([]string, error) {
	if !validTexts(refs) {
		return nil, ErrInvalid
	}
	return c.Tx.ReferencedArtifacts(refs)
}

func (c checkText) ArtifactHolders(id string) ([]domain.ID, error) {
	if !ValidText(id) {
		return nil, ErrInvalid
	}
	return c.Tx.ArtifactHolders(id)
}

func (c checkText) Claim(execution domain.ID, owner string, ttl time.Duration) (domain.LeaseRef, error) {
	if !ids(execution) || !ValidText(owner) {
		return domain.LeaseRef{}, ErrInvalid
	}
	return c.Tx.Claim(execution, owner, ttl)
}

func (c checkText) Renew(l domain.LeaseRef, ttl time.Duration) error {
	if !validLease(l) {
		return ErrInvalid
	}
	return c.Tx.Renew(l, ttl)
}

func (c checkText) Release(l domain.LeaseRef) error {
	if !validLease(l) {
		return ErrInvalid
	}
	return c.Tx.Release(l)
}

func (c checkText) Timer(id domain.ID) (domain.Timer, error) {
	if !ids(id) {
		return domain.Timer{}, ErrInvalid
	}
	return c.Tx.Timer(id)
}

func (c checkText) DeleteTimer(id domain.ID, expected domain.Revision) error {
	if !ids(id) {
		return ErrInvalid
	}
	return c.Tx.DeleteTimer(id, expected)
}

func (c checkText) PutTimer(t domain.Timer, expected domain.Revision) error {
	if !ids(t.ID) || !validEvent(t.Event) {
		return ErrInvalid
	}
	return c.Tx.PutTimer(t, expected)
}

func (c checkText) FireTimer(id domain.ID, expected domain.Revision, next *domain.Timer) error {
	if !ids(id) || next != nil && (!ids(next.ID) || !validEvent(next.Event)) {
		return ErrInvalid
	}
	return c.Tx.FireTimer(id, expected, next)
}

func (c checkText) ListWaits(work domain.ID) ([]domain.Wait, error) {
	if !ids(work) {
		return nil, ErrInvalid
	}
	return c.Tx.ListWaits(work)
}

func (c checkText) Wait(id domain.ID) (domain.Wait, error) {
	if !ids(id) {
		return domain.Wait{}, ErrInvalid
	}
	return c.Tx.Wait(id)
}

func (c checkText) PutWait(w domain.Wait, expected domain.Revision) error {
	if !validWait(w) {
		return ErrInvalid
	}
	return c.Tx.PutWait(w, expected)
}

func (c checkText) Scope(id domain.ID) (domain.Scope, error) {
	if !ids(id) {
		return domain.Scope{}, ErrInvalid
	}
	return c.Tx.Scope(id)
}

func (c checkText) PutScope(s domain.Scope, expected domain.Revision) error {
	if !ids(s.ID, s.ParentID) {
		return ErrInvalid
	}
	return c.Tx.PutScope(s, expected)
}

func (c checkText) Get(namespace, key string) ([]byte, error) {
	if !ValidText(namespace) {
		return nil, ErrInvalid
	}
	return c.Tx.Get(namespace, key)
}

func (c checkText) Put(namespace, key string, value []byte) error {
	if !ValidText(namespace) {
		return ErrInvalid
	}
	return c.Tx.Put(namespace, key, value)
}

func (c checkText) Delete(namespace, key string) error {
	if !ValidText(namespace) {
		return ErrInvalid
	}
	return c.Tx.Delete(namespace, key)
}

func (c checkText) List(namespace, prefix string) ([]Entry, error) {
	if !ValidText(namespace) {
		return nil, ErrInvalid
	}
	return c.Tx.List(namespace, prefix)
}
