// Package storage specifies atomic coordination storage and separate artifacts.
package storage

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

var (
	ErrNotFound  = errors.New("not found")
	ErrConflict  = errors.New("revision or identity conflict")
	ErrInvalid   = errors.New("invalid record or transition")
	ErrLeaseLost = errors.New("lease expired or superseded")
	ErrClaimed   = errors.New("execution or work already claimed")
	// ErrUnsupported refuses what this host or backend doesn't offer at all
	// (a host with no artifact store): asking again can't cure it.
	ErrUnsupported = errors.New("not supported by this store")
	// ErrReadOnly refuses a write in a View.
	ErrReadOnly = errors.New("write in a read-only view")
	// ErrTransient aborts a transaction for a reason that says nothing
	// about the records it touched: a serialization conflict with another
	// transaction, a lock it could not take in time. Nothing it did was
	// committed, so running the whole transaction again, callback and all,
	// rereads the state and may succeed (Retry does). It is never an
	// ErrConflict: that is a revision or identity clash, which rerunning
	// the same logic over the same records cannot cure. A backend that
	// cannot tell whether a commit took effect (the connection dropped
	// during COMMIT) must not report ErrTransient.
	ErrTransient = errors.New("transient abort, nothing committed: retry the transaction")
)

// Guard.Now is supplied by the trusted runtime clock, never by an executor.
// Lease fences every mutation in an executor-originated transaction, including KV.
// A nil Lease denotes trusted control-plane authority, not unauthenticated access.
// Instance is the instance lease the writer holds (InstanceLeaser): a backend
// with that lease refuses a stale one, or none while a holder is recorded,
// with ErrInstanceFenced. A backend without it refuses any Instance with
// ErrInvalid, so a holder is never silently unfenced.
type Guard struct {
	Now      time.Time
	Lease    *domain.LeaseRef
	Instance *InstanceRef
}
type Store interface {
	// Transact is serializable, all-or-nothing, and acknowledges only after commit.
	// It invokes fn once, never retries user callbacks, and rolls back on error,
	// panic or context cancellation before commit. Tx must not escape the callback.
	// A backend whose transactions can abort under contention returns
	// ErrTransient (on any call or from Transact itself) and commits
	// nothing; Retry is the one policy that reruns such a transaction.
	Transact(context.Context, Guard, func(Tx) error) error
}

// Viewer is a Store that can also read outside its transactions. View
// invokes fn once over a consistent snapshot of committed state, and may
// fail with ErrTransient as Transact may. It is
// read-only: every write fails with ErrReadOnly and nothing fn does is kept.
// Views run alongside each other and alongside Transact, so a read never
// waits for another read, or for a write to commit, and never sees a write
// that has not. Tx must not escape the callback.
type Viewer interface {
	View(context.Context, func(Tx) error) error
}

// View reads s through fn: through its View when s is a Viewer, else in a
// Transact at now whose writes are refused, which reads committed state as
// a View does but waits its turn with the writes.
func View(ctx context.Context, s Store, now time.Time, fn func(Tx) error) error {
	if v, ok := s.(Viewer); ok {
		return v.View(ctx, fn)
	}
	return s.Transact(ctx, Guard{Now: now}, func(tx Tx) error { return fn(ReadOnly(tx)) })
}

// DispositionUnanswered is the Disposition of an Event set aside until its
// route answers (Tx.SetAside). Such an Event is not routed: whether it is its
// Work's input at all isn't known yet.
const DispositionUnanswered = "unanswered"

// ReadOnly is tx with every write refused with ErrReadOnly, for a backend's
// View to hand its callback.
func ReadOnly(tx Tx) Tx { return readOnly{tx} }

type readOnly struct{ Tx }

func (readOnly) AcceptEvent(domain.Event) (domain.AcceptedEvent, bool, error) {
	return domain.AcceptedEvent{}, false, ErrReadOnly
}
func (readOnly) MarkRouted(domain.ID, domain.ID, string) error        { return ErrReadOnly }
func (readOnly) SetAside(domain.ID, domain.ID) error                  { return ErrReadOnly }
func (readOnly) SetEventScope(domain.ID, domain.ID) error             { return ErrReadOnly }
func (readOnly) RetireEvent(domain.ID) error                          { return ErrReadOnly }
func (readOnly) EraseEvent(domain.ID, domain.Erasure) error           { return ErrReadOnly }
func (readOnly) EraseWork(domain.ID, domain.Erasure) error            { return ErrReadOnly }
func (readOnly) EraseExecution(domain.ID, domain.Erasure) error       { return ErrReadOnly }
func (readOnly) EraseWait(domain.ID, domain.Erasure) error            { return ErrReadOnly }
func (readOnly) PutWork(domain.Work, domain.Revision) error           { return ErrReadOnly }
func (readOnly) PutExecution(domain.Execution, domain.Revision) error { return ErrReadOnly }
func (readOnly) SetExecutionExecutor(domain.ID, string) error         { return ErrReadOnly }
func (readOnly) PublishFinishedArtifacts(domain.ID, []domain.ArtifactRef) error {
	return ErrReadOnly
}
func (readOnly) Claim(domain.ID, string, time.Duration) (domain.LeaseRef, error) {
	return domain.LeaseRef{}, ErrReadOnly
}
func (readOnly) Renew(domain.LeaseRef, time.Duration) error                { return ErrReadOnly }
func (readOnly) Release(domain.LeaseRef) error                             { return ErrReadOnly }
func (readOnly) DeleteTimer(domain.ID, domain.Revision) error              { return ErrReadOnly }
func (readOnly) PutTimer(domain.Timer, domain.Revision) error              { return ErrReadOnly }
func (readOnly) FireTimer(domain.ID, domain.Revision, *domain.Timer) error { return ErrReadOnly }
func (readOnly) PutWait(domain.Wait, domain.Revision) error                { return ErrReadOnly }
func (readOnly) PutScope(domain.Scope, domain.Revision) error              { return ErrReadOnly }
func (readOnly) Put(string, string, []byte) error                          { return ErrReadOnly }
func (readOnly) AppendAudit(domain.AuditRecord) (domain.AuditRecord, error) {
	return domain.AuditRecord{}, ErrReadOnly
}
func (readOnly) Delete(string, string) error { return ErrReadOnly }

// Sequences: every accepted Event has a sequence greater than any accepted
// before it, with gaps allowed. Sequences become visible in sequence order:
// a reader that sees sequence n, through any of the event reads or
// LatestSequence, already sees every Event with a sequence below n that
// will ever commit. So an exclusive "after" cursor, or a Wait's
// AfterSequence boundary, never skips an Event that commits later. A
// backend that allocates sequences before commit (an identity column
// under concurrent writers) must hold readers back to the highest sequence
// below which every allocation has committed or rolled back.
type Tx interface {
	AcceptEvent(domain.Event) (domain.AcceptedEvent, bool, error)
	Event(domain.ID) (domain.AcceptedEvent, error)
	// Events returns acceptance order, exclusively after sequence; zero limit = all.
	Events(after uint64, limit int) ([]domain.AcceptedEvent, error)
	// UnroutedEvents is Events restricted to events not yet marked routed.
	// Its cost follows the unrouted backlog, not retained history.
	UnroutedEvents(after uint64, limit int) ([]domain.AcceptedEvent, error)
	// UnroutedInput is UnroutedEvents restricted to the Events that could
	// be input to one Work (InputTarget), accepted after sequence after and
	// before sequence before (zero for no bound), in acceptance order. It is
	// the read routing makes for each Event: its cost follows that Work's
	// own unrouted input, not the unrouted backlog.
	UnroutedInput(target InputTarget, after, before uint64) ([]domain.AcceptedEvent, error)
	// UnroutedOfType is UnroutedEvents restricted to Events of the given
	// types, in acceptance order: the timer-driven Events the scheduler
	// acts on itself. Its cost follows those Events, not the backlog.
	UnroutedOfType(types []string) ([]domain.AcceptedEvent, error)
	// WorkEvents is Events restricted to one Work's events: those naming it
	// (Event.WorkID) and those routed to it (RoutedWorkID). Like
	// UnroutedEvents, its cost follows the Work's own events, not retained
	// history.
	WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error)
	// ScopeEvents is Events restricted to those whose recorded ScopeID is
	// one of scopes. An empty ID in scopes stands for "not recorded yet", so
	// a reader can ask for its scopes plus "" and resolve only the
	// unrecorded few. Like WorkEvents, its cost follows the scopes' own
	// events, not retained history.
	ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error)
	// TypeEvents is Events restricted to one type and, when scopes is not
	// nil, to those recorded in scopes ("" standing for not recorded yet).
	// Its cost follows the Events of that type, not retained history.
	TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error)
	// CorrelationEvents is Events restricted to those carrying key as their
	// Event.CorrelationKey, routed or not, as EventArchive's is over the
	// archive. Its cost follows the key's own Events, not retained history.
	// A key with an empty part is an empty page.
	CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error)
	// QueryEvents returns the Events q selects (EventQuery), in sequence
	// order or, with q.Newest, the latest first: the read behind a list an
	// operator filters. Its cost follows the Events of the first of q's
	// Key, WorkID, Type and Within that is given, not retained history.
	// SelectEvents gives its meaning.
	QueryEvents(q EventQuery) ([]domain.AcceptedEvent, error)
	// LatestSequence is the last accepted sequence visible to this
	// transaction, zero before any event. Every Event at or below it is
	// visible too (see Sequences above).
	LatestSequence() (uint64, error)
	// EventByDelivery finds an event by its delivery identity.
	EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error)
	// MarkRouted commits alongside route effects; replay with identical args is safe.
	// It keeps each Work's input in order: a mark for workID is ErrConflict
	// while an earlier Event for that Work is unrouted and not set aside.
	MarkRouted(eventID, workID domain.ID, disposition string) error
	// SetAside records that the route of an unrouted Event for workID has yet
	// to answer, so that it no longer holds back that Work's later input
	// (MarkRouted). The Event stays unrouted, with RoutedWorkID workID and
	// Disposition DispositionUnanswered: the unrouted reads and workID's
	// WorkEvents list it. MarkRouted then routes it like any other Event,
	// replacing both. Setting it aside again is nil, and for another Work
	// moves it there. A routed Event is ErrConflict, an empty workID
	// ErrInvalid, and an unknown Event or Work ErrNotFound.
	SetAside(eventID, workID domain.ID) error
	// SetEventScope records the Scope an Event was accepted into. It is
	// write-once: the same scope again is nil, another is ErrConflict, an
	// empty one ErrInvalid, and an unknown Event or Scope ErrNotFound.
	SetEventScope(eventID, scopeID domain.ID) error
	// RetireEvent moves a routed Event out of the live log, leaving a
	// tombstone: its envelope and routing metadata without its payload,
	// marked Retired. Event and EventByDelivery answer with the tombstone, so
	// a redelivery is still a duplicate, its ID and delivery stay taken (by
	// a new Event or a Timer's), and a new Event, a Timer, an attempt's
	// trigger or a Wait's wake can still cite it. The list reads (Events,
	// WorkEvents, ScopeEvents, TypeEvents, CorrelationEvents, QueryEvents and
	// the unrouted reads) omit it, as a gap in the sequence, and
	// LatestSequence and later sequences never go back past it. Its routing
	// and scope stay fixed: the same MarkRouted again is nil, and any change
	// is ErrConflict. Retiring it again is nil, an unrouted Event is
	// ErrInvalid and an unknown one ErrNotFound.
	RetireEvent(eventID domain.ID) error
	// Tombstones lists what RetireEvent left, in sequence order, exclusively
	// after after, at most limit (zero is all), so a backup can walk it
	// beside the archive and prove the archive holds what each stands for.
	// A store from before tombstones existed has none.
	Tombstones(after uint64, limit int) ([]domain.AcceptedEvent, error)
	// EraseEvent, EraseWork, EraseExecution and EraseWait take the words out
	// of one record of Work that has ended, for good, and mark it Erased
	// with by. ErasedEvent, ErasedWork, ErasedExecution and ErasedWait say
	// what goes and what stays. Every identity, key, kind, time, state and
	// link to another record stays, so each read lists the record where it
	// did, a redelivered Event is still a duplicate, and a record's UpdatedAt
	// is as it was; only the revision of a record that has one advances.
	// Erasing a record again is nil and keeps the first mark.
	//
	// An Event may be live or a tombstone. One not Routed, Work that has not
	// ended, and an attempt or Wait of such Work are ErrInvalid, as is a by
	// without a name or a time; an unknown record is ErrNotFound.
	EraseEvent(eventID domain.ID, by domain.Erasure) error
	EraseWork(workID domain.ID, by domain.Erasure) error
	EraseExecution(execution domain.ID, by domain.Erasure) error
	EraseWait(waitID domain.ID, by domain.Erasure) error
	ListWorks() ([]domain.Work, error)
	// LiveWorks is ListWorks restricted to Work that has not finished
	// (State not Terminal), in ID order. Like UnroutedEvents, its cost
	// follows the live set, not the history retained.
	LiveWorks() ([]domain.Work, error)
	// QueryWorks lists the Work q selects (WorkQuery), in q.Order, after
	// q.After, at most q.Limit. CountWorks is how many Work q selects, and
	// WorkFacets what they can be told apart by. Their cost follows the
	// Work they select, read through indexes, not the history retained;
	// SelectWorks gives their meaning.
	QueryWorks(q WorkQuery) ([]domain.Work, error)
	CountWorks(q WorkQuery) (int, error)
	WorkFacets(q WorkQuery) (WorkFacets, error)
	Work(domain.ID) (domain.Work, error)
	WorkByCorrelation(domain.CorrelationKey) (domain.Work, error)
	// Put methods require expected=0 for create, otherwise the exact current revision.
	// Backend assigns revision/timestamps. Work correlations are exclusively owned.
	// Finished Work goes on owning its keys, so a replayed Event can't make a
	// second Work for an old objective. A Work's kind, Scope and parent are
	// fixed at creation, which is also what keeps parent links free of cycles.
	// A Work's UpdatedAt (and a new Work's CreatedAt, equal to it) is the
	// transaction's Now, or the latest UpdatedAt already committed when
	// that is later (the clock stepped back): a Work written after another
	// is never stamped before it, so a reader listing Work changed since
	// the latest change it saw (LiveOrChanged) misses none. Claim stamps
	// the Work it moves to running the same way.
	PutWork(domain.Work, domain.Revision) error
	// Empty work ID lists all attempts for recovery.
	ListExecutions(domain.ID) ([]domain.Execution, error)
	// QueryExecutions lists the attempts q selects (ExecutionQuery), in
	// q.Order, after q.After, at most q.Limit. Its cost follows the
	// attempts it returns, read through indexes, not the history retained;
	// with q.WorkID, it follows that Work's attempts, unless q pages them
	// by attempt and by nothing else (ByAttemptAlone). ScanExecutions gives
	// its meaning.
	QueryExecutions(q ExecutionQuery) ([]domain.Execution, error)
	// LiveExecutions lists every attempt that has not finished (State not
	// Terminal: pending, running or parked), in ID order, at a cost that
	// follows the live set.
	LiveExecutions() ([]domain.Execution, error)
	Execution(domain.ID) (domain.Execution, error)
	PutExecution(domain.Execution, domain.Revision) error
	// SetExecutionExecutor records the Executor of an attempt registered
	// before attempts recorded it, finished or not, and the Work's
	// LatestExecutor when it is the latest. PutExecution keeps a recorded
	// executor when an update leaves it empty, and registering an attempt
	// sets its Work's LatestExecutor. It is write-once: the
	// same executor again is nil, another is ErrConflict, an empty one
	// ErrInvalid, and an unknown attempt ErrNotFound.
	SetExecutionExecutor(execution domain.ID, executor string) error
	// PublishFinishedArtifacts records refs as the artifacts of a finished
	// attempt's last turn, published after it finished: the attempt was
	// fenced (interrupted, cancelled, timed out) while that turn ran, and
	// its process wrote them once it stopped. As a turn's result does
	// through PutExecution, refs become the attempt's Artifacts and the
	// ones it held move to EarlierArtifacts (unless refs repeats them), so
	// the record keeps every one (PublishedArtifacts). The attempt's state,
	// outcome, lease and finish are unchanged; its revision and UpdatedAt
	// advance. It applies whatever the Work's state, since a cancel ends
	// the Work with the attempt. Refs the attempt already holds as its
	// Artifacts are nil and change nothing. An attempt not finished, no
	// refs or an invalid ref (empty ID, negative size, a duplicate) is
	// ErrInvalid, and an unknown attempt ErrNotFound.
	PublishFinishedArtifacts(execution domain.ID, refs []domain.ArtifactRef) error
	// ReferencedArtifacts returns the IDs among ids that some attempt
	// references, as one of its Artifacts or EarlierArtifacts, each once and
	// in byte order. Content no attempt references is an orphan (a
	// publication interrupted before its result was recorded, or content
	// never attached), which collection may delete once it is old enough.
	// Its cost follows len(ids), not the
	// attempts retained. More than MaxReferenceQuery IDs, or an empty one,
	// is ErrInvalid.
	ReferencedArtifacts(ids []string) ([]string, error)
	// ArtifactHolders returns the attempts that reference id, as one of
	// their Artifacts or EarlierArtifacts, each once and in ID order. Two
	// attempts may hold one ID, so content is released only once none that
	// still keeps its content holds it. Its cost follows the attempts
	// holding id, not the attempts retained. An empty ID is ErrInvalid.
	ArtifactHolders(id string) ([]domain.ID, error)
	// Claim enters running on both Work and Execution and advances the lease epoch.
	Claim(domain.ID, string, time.Duration) (domain.LeaseRef, error)
	// Renew extends the lease to now+ttl, keeping the stored expiry when
	// that is later (the clock stepped back): it never shortens a lease.
	Renew(domain.LeaseRef, time.Duration) error
	Release(domain.LeaseRef) error
	ListTimers() ([]domain.Timer, error)
	Timer(domain.ID) (domain.Timer, error)
	DeleteTimer(domain.ID, domain.Revision) error
	// PutTimer arms or replaces a timer. Revisions go on rising when a timer
	// is deleted or fired and its ID used again, so a stale FireTimer or
	// DeleteTimer can't act on the timer that replaced the one it read.
	PutTimer(domain.Timer, domain.Revision) error
	// FireTimer accepts the due event and deletes or replaces the timer atomically.
	// Replacement keeps the timer ID with a later FireAt and a new event identity.
	FireTimer(domain.ID, domain.Revision, *domain.Timer) error
	ListWaits(domain.ID) ([]domain.Wait, error)
	// ActiveWaits lists every Wait still active, in ID order, at a cost
	// that follows the active set.
	ActiveWaits() ([]domain.Wait, error)
	Wait(domain.ID) (domain.Wait, error)
	// Timeout Timer must exist at registration; history remains valid after firing/deletion.
	PutWait(domain.Wait, domain.Revision) error
	ListScopes() ([]domain.Scope, error)
	Scope(domain.ID) (domain.Scope, error)
	PutScope(domain.Scope, domain.Revision) error
	// Namespace is mandatory. Keys are compared as bytes: List returns the
	// keys that begin with prefix byte for byte (no character in prefix is
	// a wildcard, so "%" and "_" match only themselves), in byte order,
	// never a collation's.
	Get(namespace, key string) ([]byte, error)
	Put(namespace, key string, value []byte) error
	Delete(namespace, key string) error
	List(namespace, prefix string) ([]Entry, error)
	// AppendAudit adds r to the audit ledger, committing with the rest of
	// the transaction, and returns it as stored. Storage numbers it one
	// past the last record (1 for the first), so the ledger has no gaps;
	// sets At to the Guard's Now, Prev to the last record's Hash ("" for
	// the first) and Hash to the record's Digest; and ignores a writer's
	// values for them. An empty Action or Outcome is ErrInvalid. Records
	// are never changed or removed.
	AppendAudit(r domain.AuditRecord) (domain.AuditRecord, error)
	// AuditRecords returns the ledger in sequence order, exclusively
	// after sequence; zero limit = all. A record is visible only once
	// every record before it is, so an "after" cursor never skips one.
	AuditRecords(after uint64, limit int) ([]domain.AuditRecord, error)
}

// InputTarget is what an Event can be input to: an Event targets it when
// it names Work (Event.WorkID), names one of Work's recorded attempts
// (Event.ExecutionID), or carries one of Keys (Event.CorrelationKey).
// Keys are given rather than read from Work, so a caller can ask for the
// input of Work it has not stored yet, or with keys it is about to attach.
type InputTarget struct {
	Work domain.ID
	Keys []domain.CorrelationKey
}

type Entry struct {
	Key   string
	Value []byte
}

// PrefixEnd is the least key greater than every one that begins with prefix,
// compared as bytes, so a backend's List can read a range of its index. There
// is none, and ok is false, when prefix is empty or all 0xff.
func PrefixEnd(prefix string) (end string, ok bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}

// Artifacts do not participate in coordination transactions. See contract
// docs, and ArtifactStore for a backend's whole artifact store.
type ArtifactRef = domain.ArtifactRef
type ArtifactWriter interface {
	io.WriteCloser
	// Commit closes, publishes immutable content and returns its durable
	// reference, with the content's size and SHA-256. Close without Commit
	// aborts; unsuccessful Commit never yields a valid ref.
	Commit(context.Context) (ArtifactRef, error)
}

// Artifacts is what every participant uses to publish and read content.
type Artifacts interface {
	// Create starts a writer. Each commit gets an ID the store has never
	// given before, even for identical bytes: the host releases content by
	// ID, so a store that reused one could have new content deleted with
	// the old.
	Create(context.Context, string) (ArtifactWriter, error)
	// Open streams committed content. The ref must be the one Commit
	// returned: a different size, media type or digest is ErrInvalid, and
	// an unknown or deleted ID ErrNotFound. Uncommitted content is never
	// readable. The reader verifies the size and digest as it goes and
	// returns ErrCorrupt in place of io.EOF when they don't match, so only
	// a read to EOF proves the content.
	Open(context.Context, ArtifactRef) (io.ReadCloser, error)
	// Delete removes committed content. It is idempotent: an absent ID is
	// nil. A ref that doesn't match the stored content is ErrInvalid and
	// removes nothing.
	Delete(context.Context, ArtifactRef) error
}
