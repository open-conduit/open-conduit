package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	mathrand "math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var (
	ErrIngressBusy     = errors.New("ingress scan already running")
	ErrScanLeaseLost   = errors.New("ingress scan lease expired or superseded")
	ErrIngressProvider = errors.New("ingress provider failed")
	// ErrIngressNamespaceOwned is a source namespace another registration
	// holds: one in this runtime, or one stored for another Scope that the
	// active generation still declares. ErrIngressNameTaken is a
	// registration name stored for another namespace that the active
	// generation still declares. Both also match extension.ErrConflict.
	ErrIngressNamespaceOwned = errors.New("ingress namespace belongs to another scope")
	ErrIngressNameTaken      = errors.New("ingress name belongs to another source")
	// ErrPushTimeout is a TimedPusher's push that reached its limit.
	ErrPushTimeout = errors.New("the provider did not read the delivery in time")
)

// TimedPusher is optional: an extension.Ingress that applies a push's time
// limit (IngressOptions.PageTimeout) itself, because it can tell the
// provider's time from what the provider spends waiting for this host's own
// store, which is no reason to give a delivery up. It returns ErrPushTimeout
// once the provider has used up limit.
type TimedPusher interface {
	PushWithin(ctx context.Context, limit time.Duration, s extension.Source, d extension.Delivery) (extension.PushResult, error)
}

// IngressConflictError is a registration Register refused because what it
// names is held by another source: Err is ErrIngressNamespaceOwned or
// ErrIngressNameTaken. Namespace, Name and ScopeID are the holding source's,
// configuration identifiers only, so a host may show them to an operator
// ("its namespace belongs to scope ScopeID").
type IngressConflictError struct {
	Err       error
	Namespace string
	Name      string
	ScopeID   domain.ID
}

func (e *IngressConflictError) Error() string {
	if e.Err == ErrIngressNameTaken {
		return fmt.Sprintf("%v: %v: %s is stored for namespace %s in scope %s", e.Err, extension.ErrConflict, e.Name, e.Namespace, e.ScopeID)
	}
	return fmt.Sprintf("%v: %v: %s is stored for scope %s as %s", e.Err, extension.ErrConflict, e.Namespace, e.ScopeID, e.Name)
}

func (e *IngressConflictError) Unwrap() []error { return []error{e.Err, extension.ErrConflict} }

type IngressOptions struct {
	ScanLease, PageTimeout                   time.Duration
	MaxPageItems, MaxScanItems, MaxScanPages int
	MaxPageBytes, MaxScanBytes               int
	// Declared returns the sources the active generation declares, each
	// registration name with its namespace. What the store holds for an
	// entry the generation no longer declares is free to pass on: Register
	// moves a namespace stored for another Scope once the entry the store
	// names no longer declares it, and gives a name stored for another
	// namespace to its new source once no entry declares that namespace.
	// Without Declared it does neither.
	Declared func() map[string]string
	// Moved, when set, hears of each registration that took over a
	// namespace another entry held in the store: a configuration entry
	// renamed or moved to another Scope (Register). It is called after the
	// move commits.
	Moved func(IngressMove)
	// Reassigned, when set, hears of each registration that took a name the
	// store held for another namespace: a configuration entry pointed at
	// another account (Register). It is called after the change commits.
	Reassigned func(IngressReassignment)
	// LeftOut, when set, hears of each observation a delivery reported that
	// was left out because its Work is in another Scope (Deliver). It is
	// called after the rest of the delivery commits.
	LeftOut func(IngressLeftOut)
	// LeftBehind, when set, hears of each unfinished Work a registration
	// ended or told, because a source it heard from belongs to another Scope
	// now (Register). It is called after that commits.
	LeftBehind func(WorkLeftBehind)
	// Standing, when set, reports whether a Work kind is standing
	// (WorkKindPolicy.Standing). Such Work, when it isn't waiting for what it
	// no longer hears about, only has that in its history: as input it would
	// be a run that nothing asked for.
	Standing func(kind string) bool
	// Late, when set, hears of each new Event that was slow to be accepted
	// (LateAfter), and why. It is called after the Event commits.
	Late func(IngressLate)
}

// LateAfter is how long an Event may take to be accepted before the host is
// told (IngressOptions.Late), and to be routed before it should say so.
const LateAfter = 5 * time.Second

// IngressLate is an Event that was slow to be accepted: a delivery's from
// when it was received. One only a scan found is slow from when it happened,
// or from when the last complete scan began if that is later: that scan would
// have found it, so what is new since is the change and not the item. An
// Event of an old item says when the item began, not when it changed.
type IngressLate struct {
	Name                  string
	Source                extension.Source
	EventID               domain.ID
	EventType, DeliveryID string
	// WorkID is the Work the Event is for, "" when it is for none yet.
	WorkID domain.ID
	After  time.Duration
	// Scan is an Event a scan found, so no delivery brought it: none was
	// sent, or the host didn't take it. Known is one of those whose item the
	// host had already accepted another version of (domain.Event.Revises), so
	// what no delivery brought is a change to it. The rest is zero.
	Scan, Known bool
	// Held is how long the delivery waited before its source was asked to
	// read it, Read how long the source took, and Stored how long the write
	// did, its wait for the database included.
	Held, Read, Stored time.Duration
}

// IngressLeftOut is an observation of a delivery that wasn't accepted,
// because the Work it is for is in another Scope than its source.
type IngressLeftOut struct {
	Name                  string
	Source                extension.Source
	EventType, DeliveryID string
	WorkID, WorkScopeID   domain.ID
}

// IngressMove is a namespace that passed, with its stored source,
// checkpoint and history, from the entry the store named to a new one.
type IngressMove struct {
	Namespace string
	From, To  string    // the registration names
	FromScope domain.ID // the Scope its Events went to until now
	ToScope   domain.ID
}

// IngressReassignment is a registration name that passed from one source to
// another. The old source keeps its checkpoint and history in the store, for
// whichever entry next declares its namespace.
type IngressReassignment struct {
	Name     string
	From, To extension.Source
}
type ingressRegistration struct {
	name    string
	source  extension.Source
	adapter extension.Ingress
	// every is the reconcile interval. Each copy of the registration shares
	// it, so a scan under way when it changes (SetInterval) ends by the new one.
	every    *atomic.Int64
	families map[string]extension.EventFamily
	// pushOnly is a source with no re-derivable family. A scan can't bring
	// one anything, since an observation must be of a re-derivable family
	// (validateObservation), so none is ever due: each would only wake a
	// host that sleeps idle daemons.
	pushOnly bool
}

func (r ingressRegistration) interval() time.Duration { return time.Duration(r.every.Load()) }

type Ingress struct {
	store storage.Store
	// patient is store, asking again until the caller's context ends when a
	// transaction could not have its turn.
	patient       storage.Store
	now           func() time.Time
	options       IngressOptions
	mu            sync.RWMutex
	registrations map[string]ingressRegistration
	// registered holds the namespace of every source registered here so far,
	// still registered or not: only those can have a scan of this Ingress in
	// flight.
	registered map[string]bool
	// missed counts, by source name, the deliveries lost since the store
	// last took a scan for the source (Missed).
	missed map[string]uint64
}

// patience is Ingress.patient's: a delivery's sender may never send it again,
// so a store that is busy for minutes is waited for.
var patience = storage.RetryPolicy{Attempts: math.MaxInt, Backoff: func(n int) time.Duration {
	step := 10 * time.Millisecond << min(n-1, 7)
	return step/2 + mathrand.N(step/2+1)
}}

// NewIngress is the one Ingress of a host that has the store to itself, as a
// daemon does by its lock or its instance lease. So a scan its sources had in
// flight before is one that no host will finish (Register).
func NewIngress(store storage.Store, now func() time.Time, options IngressOptions) (*Ingress, error) {
	if store == nil || now == nil {
		return nil, storage.ErrInvalid
	}
	if options.ScanLease == 0 {
		options.ScanLease = time.Minute
	}
	if options.PageTimeout == 0 {
		options.PageTimeout = 30 * time.Second
	}
	if options.MaxPageItems == 0 {
		options.MaxPageItems = extension.MaxPageItems
	}
	if options.MaxScanItems == 0 {
		options.MaxScanItems = 10000
	}
	if options.MaxScanPages == 0 {
		options.MaxScanPages = 1000
	}
	if options.MaxPageBytes == 0 {
		options.MaxPageBytes = extension.MaxPageBytes
	}
	if options.MaxScanBytes == 0 {
		options.MaxScanBytes = 32 << 20
	}
	if options.ScanLease <= 0 || options.PageTimeout <= 0 || options.PageTimeout >= options.ScanLease || options.MaxPageItems < 1 || options.MaxPageItems > 10000 || options.MaxScanItems < options.MaxPageItems || options.MaxScanItems > 1000000 || options.MaxScanPages < 1 || options.MaxScanPages > 10000 || options.MaxPageBytes < 1 || options.MaxPageBytes > 64<<20 || options.MaxScanBytes < options.MaxPageBytes || options.MaxScanBytes > 256<<20 {
		return nil, storage.ErrInvalid
	}
	return &Ingress{store: store, patient: storage.Retry(store, patience), now: now, options: options, registrations: map[string]ingressRegistration{}, registered: map[string]bool{}, missed: map[string]uint64{}}, nil
}
func sourceNamespace(source extension.Source) string {
	return "core.ingress." + identity(source.Namespace)
}

type ingressState struct {
	Name                                       string
	Source                                     extension.Source
	Checkpoint, ScanID, Cursor, PageCheckpoint string
	SeenCursors                                []string
	// NextDue is when the next scan is due; zero for a push-only source.
	NextDue, LeaseUntil time.Time
	LeaseToken          string
	Failures            uint32
	LastError           string
	// Failure says more about LastError (IngressStatus.Failure); nil in
	// state written before it.
	Failure      *IngressFailure `json:",omitempty"`
	LastComplete time.Time
	// Began is when the current generation's first page was claimed, and
	// LastBegan when that of the last complete one was; zero in state written
	// before they were kept.
	Began, LastBegan time.Time `json:",omitzero"`
	// PacedSince is when the provider first deferred a page of the current
	// generation (Snapshot.NotBefore); zero when it hasn't.
	PacedSince time.Time `json:",omitzero"`
	// Requests counts operator reconcile requests; GenerationRequests is its
	// value when the current generation's first page was claimed. A request
	// that arrives after that claim (a page in flight, or a generation part
	// way through its pages) may not be reflected in the generation, so its
	// completion leaves the source due instead of waiting a full interval.
	Requests, GenerationRequests uint64
	// Missed is set when a delivery was lost (SettleMissed), until the next
	// generation's first page is claimed, which reads what it said.
	Missed bool `json:",omitempty"`
	// Overlapped is set once an item turned up on two pages of the current
	// generation with different versions: the source changed under it.
	Overlapped bool `json:",omitempty"`
	// FailingSince is when the current page first failed, zero when it
	// hasn't, and Refusals how many of its answers in a row the host
	// refused.
	FailingSince time.Time `json:",omitzero"`
	Refusals     uint32    `json:",omitempty"`
	// Staged counts the items the current generation has staged, and
	// StagedBytes their size. A generation begun before they were kept
	// counts from there, so it may outgrow its limits by what it had.
	Staged      int `json:",omitempty"`
	StagedBytes int `json:",omitempty"`
	// Read is set once the current generation's last page is staged. What is
	// left of it is to publish, without asking the provider again.
	Read bool `json:",omitempty"`
	// Discard is the last generation, by its scan's ID, while any of its
	// staging is still to be deleted. No generation begins until it is gone,
	// since a provider may use a scan's ID again.
	Discard string `json:",omitempty"`
	// Unread counts the items the current generation's provider could not
	// read (Snapshot.Unread), and FirstUnread is the first of them.
	Unread      int                   `json:",omitempty"`
	FirstUnread *extension.UnreadItem `json:",omitempty"`
	// LeftOut is what the last scan read to its end left out
	// (IngressStatus.LeftOut).
	LeftOut []IngressScopeItems `json:",omitempty"`
	// Restarts counts the generations that ended without completing since
	// the last complete one.
	Restarts uint32 `json:",omitempty"`
	// Exceeded is the limit the source's scan outgrew. It outlives the next
	// generation's good pages, until one reads to its end.
	Exceeded *IngressFailure `json:",omitempty"`
}

// Register gives a source to this Ingress, under the name of the entry that
// declares it. A source the store holds for another entry or Scope passes to
// this one, unless an entry of the active generation still declares it there.
//
// Unfinished Work the source started in another Scope is ended in the same
// transaction (leftBehindInTx), and other Work there that heard from it is told
// that it won't any more (tellUnheardInTx), whether the source moves now or
// moved before: a host that didn't do so may have left some.
func (i *Ingress) Register(ctx context.Context, name string, source extension.Source, adapter extension.Ingress, interval time.Duration) error {
	if len(name) > 128 || len(source.Namespace) > 1024 || name == "" || strings.TrimSpace(name) != name || source.Namespace == "" || strings.HasPrefix(source.Namespace, "core.") || source.ScopeID == "" || adapter == nil || !validInterval(interval) {
		return storage.ErrInvalid
	}
	families := map[string]extension.EventFamily{}
	pushOnly := true
	for _, family := range adapter.Spec().Families {
		if !validType(family.Type) || strings.HasPrefix(family.Type, "core.") || !family.ReDerivable && strings.TrimSpace(family.Loss) == "" {
			return extension.ErrInvalid
		}
		if _, ok := families[family.Type]; ok {
			return extension.ErrConflict
		}
		families[family.Type] = family
		pushOnly = pushOnly && !family.ReDerivable
	}
	if len(families) == 0 {
		return extension.ErrInvalid
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, ok := i.registrations[name]; ok {
		return extension.ErrConflict
	}
	for _, r := range i.registrations {
		if r.source.Namespace == source.Namespace {
			return &IngressConflictError{Err: ErrIngressNamespaceOwned, Namespace: source.Namespace, Name: r.name, ScopeID: r.source.ScopeID}
		}
	}
	var declared map[string]string
	if i.options.Declared != nil {
		declared = i.options.Declared()
	}
	var move *IngressMove
	var reassigned *IngressReassignment
	var left []WorkLeftBehind
	register := func(tx storage.Tx) error {
		move, reassigned = nil, nil
		if _, err := tx.Scope(source.ScopeID); err != nil {
			return err
		}
		var registeredSource extension.Source
		nameErr := getJSON(tx, "core.ingress.registration", identity(name), &registeredSource)
		if nameErr == nil && registeredSource.Namespace != source.Namespace {
			if i.options.Declared == nil || namespaceDeclared(declared, registeredSource.Namespace) {
				return &IngressConflictError{Err: ErrIngressNameTaken, Namespace: registeredSource.Namespace, Name: name, ScopeID: registeredSource.ScopeID}
			}
			// The entry now names another account, and nothing declares the
			// old one: the name passes to the new source.
			if err := fenceScan(tx, registeredSource); err != nil {
				return err
			}
			reassigned = &IngressReassignment{Name: name, From: registeredSource, To: source}
		}
		if nameErr != nil && !errors.Is(nameErr, storage.ErrNotFound) {
			return nameErr
		}
		if nameErr != nil || registeredSource != source {
			if err := putJSON(tx, "core.ingress.registration", identity(name), source); err != nil {
				return err
			}
		}
		var state ingressState
		err := getJSON(tx, sourceNamespace(source), "state", &state)
		if errors.Is(err, storage.ErrNotFound) {
			state = ingressState{Name: name, Source: source}
			if !pushOnly {
				state.NextDue = i.now()
			}
			return putJSON(tx, sourceNamespace(source), "state", state)
		}
		if err != nil {
			return err
		}
		if state.Source != source && (i.options.Declared == nil || state.Name != name && declared[state.Name] == source.Namespace) {
			return &IngressConflictError{Err: ErrIngressNamespaceOwned, Namespace: source.Namespace, Name: state.Name, ScopeID: state.Source.ScopeID}
		}
		changed := false
		if state.LeaseToken != "" && !i.registered[source.Namespace] {
			// The last host stopped, or was killed, with a scan of the source
			// in flight. It can publish nothing any more, so the source isn't
			// kept waiting for the lease to run out.
			state.LeaseToken, state.LeaseUntil = "", time.Time{}
			changed = true
		}
		if state.Name != name || state.Source != source {
			// The same namespace under a new name is a renamed entry, and
			// under another Scope one the active generation moved there: the
			// entry the store names is no longer declared. The namespace
			// passes to this registration with its stored source,
			// checkpoint and history, and the old name is released unless
			// another source has taken it since. A scan the old entry had in
			// flight loses its lease, so no page of it is accepted into the
			// old Scope after the move.
			move = &IngressMove{Namespace: source.Namespace, From: state.Name, To: name, FromScope: state.Source.ScopeID, ToScope: source.ScopeID}
			if state.Name != name {
				if err := releaseName(tx, state.Name, source.Namespace); err != nil {
					return err
				}
			}
			if state.Source != source {
				state.LeaseToken, state.LeaseUntil = "", time.Time{}
				state.LeftOut = nil // which items are out of reach depends on the Scope
			}
			state.Name, state.Source = name, source
			changed = true
		}
		switch {
		case pushOnly && !state.NextDue.IsZero():
			// Scheduled by a host that scanned every source, or before the
			// source's package stopped declaring a re-derivable family.
			state.NextDue = time.Time{}
			state.clearFailures()
			changed = true
		case !pushOnly && state.NextDue.IsZero():
			state.NextDue = i.now()
			changed = true
		default:
			changed = state.shorten(i.now(), interval) || changed
		}
		if !changed {
			return nil
		}
		return putJSON(tx, sourceNamespace(source), "state", state)
	}
	types := slices.Sorted(maps.Keys(families))
	err := i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		from, err := sourceScopeInTx(tx, source)
		if err != nil {
			return err
		}
		if err = register(tx); err != nil {
			return err
		}
		if left, err = endLeftBehindInTx(tx, i.now(), source); err != nil {
			return err
		}
		told, err := tellUnheardInTx(tx, i.now(), source, from, types, i.options.Standing)
		left = append(left, told...)
		return err
	})
	if err != nil {
		return err
	}
	every := new(atomic.Int64)
	every.Store(int64(interval))
	i.registrations[name] = ingressRegistration{name: name, source: source, adapter: adapter, every: every, families: families, pushOnly: pushOnly}
	i.registered[source.Namespace] = true
	if move != nil && i.options.Moved != nil {
		i.options.Moved(*move)
	}
	if reassigned != nil && i.options.Reassigned != nil {
		i.options.Reassigned(*reassigned)
	}
	if i.options.LeftBehind != nil {
		for _, w := range left {
			i.options.LeftBehind(w)
		}
	}
	return nil
}

func validInterval(d time.Duration) bool { return d >= time.Second && d <= 365*24*time.Hour }

// shorten makes the next scan due within interval from now, so that a
// shortened one takes effect now, not after a wait the longer one scheduled.
// A generation under way keeps the time its next page was given.
func (s *ingressState) shorten(now time.Time, interval time.Duration) bool {
	latest := now.Add(interval)
	if s.ScanID != "" || !s.NextDue.After(latest) {
		return false
	}
	s.NextDue = latest
	return true
}

// SetInterval changes how often a registered source is reconciled, its next
// scan included: a shorter interval brings that forward to one interval from
// now, and a longer one puts it off to one interval after the last complete
// scan. Only a scan that the old interval alone had scheduled is put off, not
// one an operator asked for, a lost delivery made due or a failure is retrying.
func (i *Ingress) SetInterval(ctx context.Context, name string, interval time.Duration) error {
	if !validInterval(interval) {
		return storage.ErrInvalid
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	r, ok := i.registrations[name]
	if !ok {
		return storage.ErrNotFound
	}
	was := r.interval()
	if was == interval {
		return nil
	}
	// Before the write, so that a scan that ends before it is rescheduled by
	// it, and one that ends after it goes by the new interval itself.
	r.every.Store(int64(interval))
	if r.pushOnly {
		return nil
	}
	err := i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		var state ingressState
		if err := getJSON(tx, sourceNamespace(r.source), "state", &state); err != nil {
			return err
		}
		scheduled := state.ScanID == "" && state.Failures == 0 && !state.Missed && !state.LastComplete.IsZero() && state.NextDue.Equal(state.LastComplete.Add(was))
		switch {
		case interval > was && scheduled:
			state.NextDue = state.LastComplete.Add(interval)
		case interval > was || !state.shorten(i.now(), interval):
			return nil
		}
		return putJSON(tx, sourceNamespace(r.source), "state", state)
	})
	if err != nil {
		r.every.Store(int64(was)) // so that asking again tries again
	}
	return err
}

func namespaceDeclared(declared map[string]string, namespace string) bool {
	for _, ns := range declared {
		if ns == namespace {
			return true
		}
	}
	return false
}

// fenceScan takes the lease from any scan the source has in flight, so none
// of its pages is accepted. Its checkpoint and history stay.
func fenceScan(tx storage.Tx, source extension.Source) error {
	var state ingressState
	err := getJSON(tx, sourceNamespace(source), "state", &state)
	if errors.Is(err, storage.ErrNotFound) || err == nil && state.LeaseToken == "" {
		return nil
	}
	if err != nil {
		return err
	}
	state.LeaseToken, state.LeaseUntil = "", time.Time{}
	return putJSON(tx, sourceNamespace(source), "state", state)
}

// releaseName frees a registration name the store holds for namespace. One
// that has since passed to another source is that source's, and stays.
func releaseName(tx storage.Tx, name, namespace string) error {
	var holder extension.Source
	err := getJSON(tx, "core.ingress.registration", identity(name), &holder)
	if errors.Is(err, storage.ErrNotFound) || err == nil && holder.Namespace != namespace {
		return nil
	}
	if err != nil {
		return err
	}
	return tx.Delete("core.ingress.registration", identity(name))
}
func validType(s string) bool {
	if !strings.Contains(s, ".") || strings.TrimSpace(s) != s || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	for _, p := range strings.Split(s, ".") {
		if p == "" {
			return false
		}
	}
	return true
}

// Unregister removes a source's registration from this runtime instance,
// as when the package that declared it stops. What the store holds for it
// (its source, checkpoint and history) stays, so registering the name
// again resumes where it left off. An unknown name is no error.
func (i *Ingress) Unregister(name string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.registrations, name)
}

func (i *Ingress) registration(name string) (ingressRegistration, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	r, ok := i.registrations[name]
	if !ok {
		return r, storage.ErrNotFound
	}
	return r, nil
}
func validateEvent(r ingressRegistration, event domain.Event, rederivable bool) error {
	family, ok := r.families[event.Type]
	if !ok || family.ReDerivable != rederivable || event.Source != r.source.Namespace || event.ID == "" || event.DeliveryID == "" || event.CausationID != "" || strings.HasPrefix(event.Type, "core.") {
		return extension.ErrInvalid
	}
	return nil
}

// AdmitsTrace checks a hypothetical Event against the registered source it
// names: known is false when no registered source has e.Source as its
// namespace, and an error says the source belongs to another scope, where
// every path accepts its Events. The type is not checked against the
// source's families: the same namespace also carries Events its extension
// derives or fires from timers (a schedule's slots).
func (i *Ingress) AdmitsTrace(scope domain.ID, e domain.Event) (known bool, err error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	for _, r := range i.registrations {
		if r.source.Namespace != e.Source {
			continue
		}
		if r.source.ScopeID != scope {
			return true, fmt.Errorf("source %s belongs to scope %s", e.Source, r.source.ScopeID)
		}
		return true, nil
	}
	return false, nil
}

// Push accepts one delivery to the named source and returns its Events. It
// claims their identities but touches neither the source's complete snapshot
// nor a scan's staged pages: versions are equality tokens, so a late push
// can't be told from a new one and must not rewind what a scan established.
func (i *Ingress) Push(ctx context.Context, name string, delivery extension.Delivery) ([]domain.AcceptedEvent, error) {
	accepted, _, err := i.Deliver(ctx, name, delivery)
	return accepted, err
}

// Deliver is Push that also reports, for each accepted Event, whether this
// delivery added it: false for one already accepted (the same source and
// delivery ID), such as a sender's retry.
//
// The page timeout bounds the adapter's call, as it bounds a reconcile
// page's, not the acceptance that follows: once the provider has answered,
// the delivery is accepted under the caller's context, however long the
// store takes, so a slow write is never cut off by the provider's budget.
//
// An observation whose Work is in another Scope is left out and the rest
// accepted, as in a scan, which reads it again and reports it on the source's
// status. An Event no scan can read again is refused with the whole delivery
// instead, so its sender knows it went nowhere.
//
// Many senders never send a delivery again, whatever they are answered, so
// one that fails for a reason that may pass is owed a scan (Missed).
func (i *Ingress) Deliver(ctx context.Context, name string, delivery extension.Delivery) ([]domain.AcceptedEvent, []bool, error) {
	r, err := i.registration(name)
	if err != nil {
		return nil, nil, err
	}
	accepted, added, unreadable, err := i.deliver(ctx, r, delivery)
	if err != nil && !unreadable && !errors.Is(err, extension.ErrInvalid) && !errors.Is(err, storage.ErrConflict) && !errors.Is(err, ErrScopeInactive) {
		i.Missed(name)
	}
	return accepted, added, err
}

// Missed notes that a delivery for each named source wasn't accepted, or that
// one was lost that may have been for it, so the source is owed a scan, and
// returns those a scan can read. It only remembers them: what lost a delivery
// may be the store being busy, so the host has SettleMissed make the scans
// due, as often as it takes. A source not registered now, as while its entry
// is being replaced, is owed its scan once it is.
func (i *Ingress) Missed(names ...string) (scans []string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, name := range names {
		r, ok := i.registrations[name]
		if ok && r.pushOnly {
			continue
		}
		i.missed[name]++
		if ok {
			scans = append(scans, name)
		}
	}
	return scans
}

// owed are the registered sources owed a scan, each with its count in missed.
// i.mu is held.
func (i *Ingress) owed() (sources map[string]extension.Source, counts map[string]uint64) {
	sources, counts = map[string]extension.Source{}, map[string]uint64{}
	for name, count := range i.missed {
		if r, ok := i.registrations[name]; ok {
			sources[name], counts[name] = r.source, count
		}
	}
	return sources, counts
}

// ScansOwed is how many sources are owed a scan the store hasn't taken yet
// (Missed). A host that stops before SettleMissed forgets them.
func (i *Ingress) ScansOwed() int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	sources, _ := i.owed()
	return len(sources)
}

// scanMissedEvery is the least time between a source's last scan and one a
// lost delivery brings forward, so a source whose deliveries keep failing
// isn't scanned without end.
const scanMissedEvery = time.Minute

// Scans brought forward together are due missedScanGap apart, so that those
// of every source, as at a host's start, are no burst of requests to one
// provider. The gap shrinks for more sources than fit in missedScansWithin.
const (
	missedScanGap     = 5 * time.Second
	missedScansWithin = 2 * time.Minute
)

// SettleMissed makes the scans owed (Missed) due, one after another, and
// returns the sources they are of. It does so in one transaction, and until
// that succeeds they stay owed. A source already failing or paced by its
// provider keeps the time it was given, and a scan under way is followed by
// another.
func (i *Ingress) SettleMissed(ctx context.Context) ([]string, error) {
	i.mu.RLock()
	sources, counts := i.owed()
	i.mu.RUnlock()
	if len(sources) == 0 {
		return nil, nil
	}
	names := slices.Sorted(maps.Keys(sources))
	gap := min(missedScanGap, missedScansWithin/time.Duration(len(names)))
	err := i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		for n, name := range names {
			if err := scanMissed(tx, sources[name], i.now(), time.Duration(n)*gap); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for name, count := range counts {
		// One lost since may be too late for the scan just made due.
		if i.missed[name] == count {
			delete(i.missed, name)
		}
	}
	return names, nil
}

// scanMissed makes source's scan due after, or once scanMissedEvery has passed
// since its last if that is later.
func scanMissed(tx storage.Tx, source extension.Source, now time.Time, after time.Duration) error {
	var state ingressState
	err := getJSON(tx, sourceNamespace(source), "state", &state)
	if errors.Is(err, storage.ErrNotFound) || err == nil && state.Missed {
		return nil
	}
	if err != nil {
		return err
	}
	state.Missed = true
	due := state.LastComplete.Add(scanMissedEvery)
	if due.Before(now) {
		due = now
	}
	due = due.Add(after)
	if state.Failures == 0 && state.PacedSince.IsZero() && state.NextDue.After(due) {
		state.NextDue = due
	}
	return putJSON(tx, sourceNamespace(source), "state", state)
}

// deliver is Deliver without what follows a failure. unreadable says the
// provider refused the delivery itself as invalid, which the error it returns
// only says in words.
func (i *Ingress) deliver(ctx context.Context, r ingressRegistration, delivery extension.Delivery) (accepted []domain.AcceptedEvent, added []bool, unreadable bool, err error) {
	asked := i.now()
	// An inactive scope's source takes nothing, so its provider isn't asked.
	if err = storage.View(ctx, i.patient, i.now(), func(tx storage.Tx) error { return requireScopeActive(tx, r.source.ScopeID) }); err != nil {
		return nil, nil, false, err
	}
	result, timedOut, err := i.push(ctx, r, delivery)
	if err != nil {
		// Said as a failed reconcile page says it: never an unauthored
		// error's own text.
		return nil, nil, errors.Is(err, extension.ErrInvalid), fmt.Errorf("%w: %s", ErrIngressProvider, classifyProviderFailure(ctx, timedOut, err, i.options.PageTimeout))
	}
	read := i.now()
	if len(result.Observations)+len(result.Events) > i.options.MaxPageItems {
		return nil, nil, false, extension.ErrInvalid
	}
	encoded, encodeErr := json.Marshal(result)
	if encodeErr != nil || len(encoded) > i.options.MaxPageBytes {
		return nil, nil, false, extension.ErrInvalid
	}
	var left []IngressLeftOut
	err = i.patient.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		accepted, added, left = []domain.AcceptedEvent{}, []bool{}, nil
		// Checked again here: a generation may have dropped the scope while
		// the provider was answering.
		if err := requireScopeActive(tx, r.source.ScopeID); err != nil {
			return err
		}
		for _, observation := range result.Observations {
			if err := validateObservation(tx, r, observation); err != nil {
				return err
			}
			event, new, elsewhere, err := acceptObservationInTx(tx, r, observation)
			if err != nil {
				return err
			}
			if elsewhere != nil {
				left = append(left, IngressLeftOut{Name: r.name, Source: r.source, EventType: observation.Event.Type, DeliveryID: observation.Event.DeliveryID, WorkID: elsewhere.ID, WorkScopeID: elsewhere.ScopeID})
				continue
			}
			accepted, added = append(accepted, event), append(added, new)
		}
		for _, event := range result.Events {
			if err := validateEvent(r, event, false); err != nil {
				return err
			}
			a, new, elsewhere, err := acceptSourceEventInTx(tx, r, event, nil)
			if err != nil {
				return err
			}
			if elsewhere != nil {
				return fmt.Errorf("%w: the event's work is in another scope", storage.ErrConflict)
			}
			accepted, added = append(accepted, a), append(added, new)
		}
		return nil
	})
	if errors.Is(err, storage.ErrInvalid) && !errors.Is(err, extension.ErrInvalid) {
		// The store can't take the delivery, now or later: the sender's
		// handler is told as it is of any other delivery that is invalid.
		err = fmt.Errorf("%w: %w", extension.ErrInvalid, err)
	}
	if err != nil {
		return nil, nil, false, err
	}
	if i.options.LeftOut != nil {
		for _, l := range left {
			i.options.LeftOut(l)
		}
	}
	came := delivery.ReceivedAt
	if came.IsZero() || came.After(asked) {
		came = asked
	}
	if done := i.now(); done.Sub(came) >= LateAfter {
		var fresh []domain.AcceptedEvent
		for n, a := range accepted {
			if added[n] {
				fresh = append(fresh, a)
			}
		}
		i.late(ctx, r, fresh, func(domain.Event) IngressLate {
			return IngressLate{After: done.Sub(came), Held: asked.Sub(came), Read: read.Sub(asked), Stored: done.Sub(read)}
		})
	}
	return accepted, added, false, nil
}

// push has the source's provider read a delivery within the page timeout.
func (i *Ingress) push(ctx context.Context, r ingressRegistration, delivery extension.Delivery) (result extension.PushResult, timedOut bool, err error) {
	if timed, ok := r.adapter.(TimedPusher); ok {
		result, err = timed.PushWithin(ctx, i.options.PageTimeout, r.source, delivery)
		return result, errors.Is(err, ErrPushTimeout), err
	}
	callCtx, cancel := context.WithTimeout(ctx, i.options.PageTimeout)
	defer cancel()
	result, err = r.adapter.Push(callCtx, r.source, delivery)
	return result, errors.Is(callCtx.Err(), context.DeadlineExceeded), err
}

// late tells the host of Events that were slow to be accepted, as why
// describes each, with the Work each is for.
func (i *Ingress) late(ctx context.Context, r ingressRegistration, events []domain.AcceptedEvent, why func(domain.Event) IngressLate) {
	if i.options.Late == nil || len(events) == 0 {
		return
	}
	owners := make([]domain.ID, len(events))
	// An Event whose Work can't be told is still worth hearing of.
	_ = storage.View(ctx, i.store, i.now(), func(tx storage.Tx) error {
		for n, a := range events {
			if w, err := routeOwner(tx, a.Event); err == nil {
				owners[n] = w.ID
			}
		}
		return nil
	})
	for n, a := range events {
		l := why(a.Event)
		l.Name, l.Source, l.EventID, l.EventType, l.DeliveryID, l.WorkID = r.name, r.source, a.Event.ID, a.Event.Type, a.Event.DeliveryID, owners[n]
		i.options.Late(l)
	}
}

// IngressStatus is safe configuration/health output. It contains declarations
// and progress only, never credentials, delivery bodies or opaque observations.
type IngressStatus struct {
	Name                       string
	Source                     extension.Source
	Families                   []extension.EventFamily
	Checkpoint, ScanID, Cursor string
	NextDue                    time.Time
	LastError                  string
	// Failure says more about LastError: the provider's failure behind
	// provider_failed, the limit behind scan_over_limit, or why a scan that
	// read every page is a partial_snapshot. Nil when there is no more to say.
	Failure         *IngressFailure
	LastComplete    time.Time
	LimitedRecovery bool
	Interval        time.Duration
	Failures        uint32
	// PacedSince is when the provider began deferring the current
	// generation's pages (a rate limit); zero when it isn't.
	PacedSince time.Time
	// LeftOut counts, by Scope, the changed items the last scan left out
	// because their Work is in another Scope than the source, as after the
	// source's entry moved.
	LeftOut []IngressScopeItems
	// Inactive is a source whose scope the active generation has disabled or
	// removed. It isn't scanned, so it is neither due nor behind.
	Inactive bool
	// PushOnly is a source with no re-derivable family. It is never scanned,
	// so the status has nothing of a scan: no due time, result or failure.
	PushOnly bool
}

func (i *Ingress) Inspect(ctx context.Context) ([]IngressStatus, error) {
	i.mu.RLock()
	regs := make([]ingressRegistration, 0, len(i.registrations))
	for _, r := range i.registrations {
		regs = append(regs, r)
	}
	i.mu.RUnlock()
	sort.Slice(regs, func(a, b int) bool { return regs[a].name < regs[b].name })
	var out []IngressStatus
	err := storage.View(ctx, i.store, i.now(), func(tx storage.Tx) error {
		out = []IngressStatus{}
		for _, r := range regs {
			var state ingressState
			if err := getJSON(tx, sourceNamespace(r.source), "state", &state); err != nil {
				return err
			}
			status := IngressStatus{Name: r.name, Source: r.source, PushOnly: true}
			if !r.pushOnly {
				status = IngressStatus{Name: r.name, Source: r.source, Checkpoint: state.Checkpoint, ScanID: state.ScanID, Cursor: state.Cursor, NextDue: state.NextDue, LastError: state.LastError, Failure: state.Failure, LastComplete: state.LastComplete, Interval: r.interval(), Failures: state.Failures, PacedSince: state.PacedSince, LeftOut: state.LeftOut}
				if state.Exceeded != nil && status.LastError == "" {
					status.LastError, status.Failure, status.Failures = errScanOverLimit, state.Exceeded, 1
				}
			}
			scopeState, err := ScopeStateInTx(tx, r.source.ScopeID)
			if err != nil {
				return err
			}
			status.Inactive = scopeState != ScopeActive
			for _, family := range r.families {
				status.Families = append(status.Families, family)
				if !family.ReDerivable {
					status.LimitedRecovery = true
				}
			}
			sort.Slice(status.Families, func(a, b int) bool { return status.Families[a].Type < status.Families[b].Type })
			out = append(out, status)
		}
		return nil
	})
	return out, err
}
func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
