package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Erasing takes every word and file the daemon holds for one piece of ended
// Work, and leaves the rows: what the Work, its attempts, Waits and Events are,
// when they were and how they ended, and what they used. It is recorded before
// anything goes, with who asked (RequestErasure), and Erase then does it in
// steps that can each be done again, so one a crash, a running backup or an
// attempt that hasn't stopped held up is completed by a later pass
// (PendingErasures).

const (
	// erasureNamespace keeps each erased Work's record, by identity(work), for
	// good: it is what says the erasure is done.
	erasureNamespace = "core.erasure"
	// erasurePendingNamespace lists those not done yet, keyed the same.
	erasurePendingNamespace = "core.erasure.pending"
)

// What an erasure can be waiting for (Erasure.Waiting).
const (
	// ErasureAttempt: an attempt isn't known to have stopped, so its process
	// may still hold the words and write them.
	ErasureAttempt = "attempt_not_stopped"
	// ErasureEvent: an Event of the Work's has yet to be routed.
	ErasureEvent = "event_not_routed"
	// ErasureContent: a file couldn't be deleted, or a running backup holds it.
	ErasureContent = "content_held"
	// ErasureExecutor: an executor couldn't discard what it keeps.
	ErasureExecutor = "executor_failed"
	// ErasureOwn: something the host itself keeps couldn't be removed.
	ErasureOwn = "host_failed"
	// ErasureArchive: the event archive didn't take the erasure.
	ErasureArchive = "archive_failed"
	// ErasureDatabase: something still reads an older state of the database,
	// so its files can't be cut back yet.
	ErasureDatabase = "database_in_use"
	// erasurePackage and a package's name: it couldn't erase what it keeps.
	erasurePackage = "package_failed:"
)

// ErrWorkNotEnded refuses to erase Work that has not ended: a running agent
// holds the words in its own memory.
var ErrWorkNotEnded = errors.New("the work has not ended")

// ErasureSharedError refuses to erase Work while other Work holds some of its
// Events too and the caller didn't say to erase those as well.
type ErasureSharedError struct {
	// Works are the other Work, in ID order, and Events how many it holds.
	Works  []domain.ID
	Events int
}

func (e *ErasureSharedError) Error() string {
	return fmt.Sprintf("%d of its events are other work's too", e.Events)
}

// ErasureArchiveError refuses to erase Work because the event archive has no
// way to (storage.EventArchiveEraser).
type ErasureArchiveError struct{ Archive string }

func (e *ErasureArchiveError) Error() string {
	return "the event archive " + e.Archive + " can't erase what it holds"
}

// ErasurePackage is a running extension package. Erase is nil when it doesn't
// say it takes part (extension.WorkEraser).
type ErasurePackage struct {
	Name  string
	Erase func(context.Context, extension.WorkErasure) (eventsOn []domain.CorrelationKey, err error)
}

// ErasureHost is what the host does of an erasure beyond the runtime's own
// records. Each may be nil, and each may be called again for the same Work.
type ErasureHost struct {
	// Archive names the event archive to an operator.
	Archive string
	// Packages lists the running packages.
	Packages func() []ErasurePackage
	// Own removes what the host itself keeps of the Work: its container home,
	// the answers it keeps to replay.
	Own func(context.Context, extension.WorkErasure) error
	// Scrub leaves nothing deleted in the database's files
	// (storage.Scrubber).
	Scrub func(context.Context) error
}

// erasureRecord is the durable state of one Work's erasure.
type erasureRecord struct {
	WorkID domain.ID
	By     domain.Erasure
	// Shared says to erase Events that other Work holds too.
	Shared bool `json:",omitempty"`
	// Content is what the Work held beside its attempts' artifacts and is
	// still to be deleted: files sent through the toolbelt, saved homes.
	Content []domain.ArtifactRef `json:",omitempty"`
	// Waiting is what held the last pass up.
	Waiting []string  `json:",omitempty"`
	DoneAt  time.Time `json:",omitzero"`
}

// Erasure is how a Work's erasure stands.
type Erasure struct {
	WorkID domain.ID
	By     domain.Erasure
	// DoneAt is when it was completed, zero while it is still going, and
	// Waiting then what the last pass was held up by.
	DoneAt  time.Time
	Waiting []string
	// Absent are the running packages that don't say they erase what they
	// keep. It is as of the asking, and not recorded.
	Absent []string
}

func (r erasureRecord) status() Erasure {
	return Erasure{WorkID: r.WorkID, By: r.By, DoneAt: r.DoneAt, Waiting: r.Waiting}
}

func erasureKey(work domain.ID) string { return identity(string(work)) }

func erasureInTx(tx storage.Tx, work domain.ID) (r erasureRecord, ok bool, err error) {
	err = getJSON(tx, erasureNamespace, erasureKey(work), &r)
	if errors.Is(err, storage.ErrNotFound) {
		return erasureRecord{}, false, nil
	}
	return r, err == nil, err
}

// ErasureInTx is how the Work's erasure stands; ok is false when nobody asked
// for one.
func ErasureInTx(tx storage.Tx, work domain.ID) (e Erasure, ok bool, err error) {
	r, ok, err := erasureInTx(tx, work)
	return r.status(), ok, err
}

// PendingErasures lists the Work whose erasure isn't done, in no order.
func (s *Scheduler) PendingErasures(ctx context.Context) (works []domain.ID, err error) {
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		works = nil
		rows, err := tx.List(erasurePendingNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var id domain.ID
			if err = json.Unmarshal(row.Value, &id); err != nil {
				return err
			}
			works = append(works, id)
		}
		return nil
	})
	return works, err
}

// sharers are the Work other than work that a names or was routed to.
func sharers(work domain.ID, a domain.AcceptedEvent) (others []domain.ID) {
	for _, id := range []domain.ID{a.Event.WorkID, a.RoutedWorkID} {
		if id != "" && id != work && !slices.Contains(others, id) {
			others = append(others, id)
		}
	}
	return others
}

// erasePage is how many records one transaction of an erasure changes, and one
// read of it takes.
const erasePage = 50

// eraseEvents calls fn with each Event of w's, live and archived, those that
// told its parent of it, and those on its keys that no Work took, a page at a
// time. An archived one's live record is a tombstone.
func (s *Scheduler) eraseEvents(ctx context.Context, w domain.Work, fn func([]domain.AcceptedEvent) error) error {
	pages := func(read func(after uint64) ([]domain.AcceptedEvent, error)) error {
		for after := uint64(0); ; {
			page, err := read(after)
			if err != nil || len(page) == 0 {
				return err
			}
			after = page[len(page)-1].Sequence
			if err = fn(page); err != nil {
				return err
			}
			if len(page) < erasePage {
				return nil
			}
		}
	}
	live := func(list func(tx storage.Tx, after uint64) ([]domain.AcceptedEvent, error)) func(uint64) ([]domain.AcceptedEvent, error) {
		return func(after uint64) (page []domain.AcceptedEvent, err error) {
			err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (e error) {
				page, e = list(tx, after)
				return e
			})
			return page, err
		}
	}
	if err := pages(live(func(tx storage.Tx, after uint64) ([]domain.AcceptedEvent, error) {
		return tx.WorkEvents(w.ID, after, erasePage)
	})); err != nil {
		return err
	}
	if s.options.EventArchive != nil {
		if err := pages(func(after uint64) ([]domain.AcceptedEvent, error) {
			return s.options.EventArchive.WorkEvents(ctx, w.ID, after, erasePage)
		}); err != nil {
			return err
		}
	}
	// What came about the same thing and went to no Work, such as a comment
	// from somebody who isn't admitted or one made after w had ended.
	if err := s.unownedOn(ctx, w.ScopeID, w.CorrelationKeys, fn); err != nil || w.ParentID == "" {
		return err
	}
	// What a child handed back is in its parent's Events, in the child's words.
	return s.reportsOf(ctx, w, fn)
}

// unownedOn calls fn with the Events on keys that came to scope and that no
// Work has, a page at a time.
func (s *Scheduler) unownedOn(ctx context.Context, scope domain.ID, keys []domain.CorrelationKey, fn func([]domain.AcceptedEvent) error) error {
	history := storage.EventHistory{Archive: s.options.EventArchive}
	for _, key := range keys {
		for after := uint64(0); ; {
			var page, unowned []domain.AcceptedEvent
			if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (err error) {
				page, err = history.CorrelationEvents(ctx, tx, key, after, erasePage)
				return err
			}); err != nil {
				return err
			}
			for _, a := range page {
				after = a.Sequence
				if a.Event.WorkID == "" && a.RoutedWorkID == "" && a.ScopeID == scope {
					unowned = append(unowned, a)
				}
			}
			if len(unowned) > 0 {
				if err := fn(unowned); err != nil {
					return err
				}
			}
			if len(page) < erasePage {
				break
			}
		}
	}
	return nil
}

// reportsOf calls fn with the Events that told w's parent of w.
func (s *Scheduler) reportsOf(ctx context.Context, w domain.Work, fn func([]domain.AcceptedEvent) error) error {
	history := storage.EventHistory{Archive: s.options.EventArchive}
	for after := uint64(0); ; {
		var page []domain.AcceptedEvent
		if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (e error) {
			page, e = history.CorrelationEvents(ctx, tx, domain.LineageKey(w.ParentID), after, erasePage)
			return e
		}); err != nil || len(page) == 0 {
			return err
		}
		after = page[len(page)-1].Sequence
		var reports []domain.AcceptedEvent
		for _, a := range page {
			var of struct {
				Work string `json:"work"`
			}
			if !domain.IsChildNews(a.Event.Type) || a.Erased != nil {
				continue
			}
			if json.Unmarshal(a.Event.Data.Data, &of) == nil && of.Work == string(w.ID) {
				reports = append(reports, a)
			}
		}
		if len(reports) > 0 {
			if err := fn(reports); err != nil {
				return err
			}
		}
		if len(page) < erasePage {
			return nil
		}
	}
}

// RequestErasure records that everything the Work holds is to be erased, for
// by, and marks the Work; Erase then does it. Nothing has been erased when it
// refuses: Work that hasn't ended is ErrWorkNotEnded, an archive that can't
// erase *ErasureArchiveError, and Events that other Work holds too
// *ErasureSharedError unless shared says to erase them as well. record commits
// with the request, to put it in the audit ledger.
//
// Asking again is no error. It goes on with an erasure that isn't done, and
// starts another when the Work has been sent more since the last.
func (s *Scheduler) RequestErasure(ctx context.Context, work domain.ID, by string, shared bool, record func(storage.Tx) error) (Erasure, error) {
	if by == "" {
		return Erasure{}, storage.ErrInvalid
	}
	var w domain.Work
	ended := func(tx storage.Tx) (e error) {
		if w, e = tx.Work(work); e == nil && !w.State.Terminal() {
			e = ErrWorkNotEnded
		}
		return e
	}
	if err := storage.View(ctx, s.store, s.now(), ended); err != nil {
		return Erasure{}, err
	}
	if s.options.EventArchive != nil {
		if _, ok := s.options.EventArchive.(storage.EventArchiveEraser); !ok {
			return Erasure{}, &ErasureArchiveError{s.options.Erasing.Archive}
		}
	}
	more, others := false, &ErasureSharedError{}
	seen := map[domain.ID]bool{}
	if err := s.eraseEvents(ctx, w, func(page []domain.AcceptedEvent) error {
		for _, a := range page {
			if a.Erased != nil || seen[a.Event.ID] {
				continue
			}
			seen[a.Event.ID], more = true, true
			with := sharers(work, a)
			if len(with) > 0 {
				others.Events++
			}
			for _, id := range with {
				if !slices.Contains(others.Works, id) {
					others.Works = append(others.Works, id)
				}
			}
		}
		return nil
	}); err != nil {
		return Erasure{}, err
	}
	if others.Events > 0 && !shared {
		slices.Sort(others.Works)
		return Erasure{}, others
	}
	var out erasureRecord
	err := s.transact(ctx, nil, func(tx storage.Tx) error {
		if err := ended(tx); err != nil {
			return err
		}
		old, had, err := erasureInTx(tx, work)
		if err != nil {
			return err
		}
		if out = old; !had || !old.DoneAt.IsZero() && more {
			out = erasureRecord{WorkID: work, By: domain.Erasure{By: by, At: s.now().UTC()}, Shared: shared}
			if err = putJSON(tx, erasurePendingNamespace, erasureKey(work), work); err != nil {
				return err
			}
		}
		out.Shared = out.Shared || shared
		if err = putJSON(tx, erasureNamespace, erasureKey(work), out); err != nil {
			return err
		}
		if err = forgetCountedInTx(tx, w.RequestedBy); err != nil {
			return err
		}
		if err = tx.EraseWork(work, out.By); err != nil {
			return err
		}
		if record != nil {
			return record(tx)
		}
		return nil
	})
	return out.status(), err
}

// Erase does what is left of the Work's erasure and says how it stands. It
// waits for nothing: what can't be done now is named in Waiting, for a later
// call. One erasure runs at a time.
func (s *Scheduler) Erase(ctx context.Context, work domain.ID) (Erasure, error) {
	s.erasing.Lock()
	defer s.erasing.Unlock()
	ctx = storage.WithBackground(ctx)
	var r erasureRecord
	var w domain.Work
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (err error) {
		var ok bool
		if r, ok, err = erasureInTx(tx, work); err == nil && !ok {
			err = storage.ErrNotFound
		}
		if err == nil {
			w, err = tx.Work(work)
		}
		return err
	}); err != nil || !r.DoneAt.IsZero() {
		return r.status(), err
	}
	var waiting []string
	wait := func(why string, held bool) {
		if held && !slices.Contains(waiting, why) {
			waiting = append(waiting, why)
		}
	}
	attempts, running, err := s.eraseAttempts(ctx, r)
	if err != nil {
		return r.status(), err
	}
	wait(ErasureAttempt, running)
	if err = s.eraseWaits(ctx, r, attempts); err != nil {
		return r.status(), err
	}
	if err = s.eraseOpened(ctx, r, w); err != nil {
		return r.status(), err
	}
	if err = s.eraseCalls(ctx, &r, attempts); err != nil {
		return r.status(), err
	}
	unrouted, archiveErr, err := s.eraseLog(ctx, r, w)
	if err != nil {
		return r.status(), err
	}
	wait(ErasureEvent, unrouted)
	wait(ErasureArchive, archiveErr != nil)
	erasure := extension.WorkErasure{Work: work, Scope: w.ScopeID, Keys: w.CorrelationKeys, Executions: attempts.ids()}
	wait(ErasureExecutor, s.eraseContinuity(ctx, work, attempts))
	content, err := s.eraseContent(ctx, &r, attempts)
	if err != nil {
		return r.status(), err
	}
	wait(ErasureContent, content)
	if own := s.options.Erasing.Own; own != nil {
		wait(ErasureOwn, own(ctx, erasure) != nil)
	}
	if packages := s.options.Erasing.Packages; packages != nil {
		var eventsOn []domain.CorrelationKey
		for _, p := range packages() {
			if p.Erase != nil {
				on, err := p.Erase(ctx, erasure)
				wait(erasurePackage+p.Name, err != nil && !errors.Is(err, extension.ErrUnsupported))
				eventsOn = append(eventsOn, on...)
			}
		}
		unrouted, archiveErr, err := s.eraseUnowned(ctx, r, w, eventsOn)
		if err != nil {
			return r.status(), err
		}
		wait(ErasureEvent, unrouted)
		wait(ErasureArchive, archiveErr != nil)
	}
	// Last, so that it takes what the steps before it deleted.
	if scrub := s.options.Erasing.Scrub; scrub != nil {
		err := scrub(ctx)
		if err != nil && !errors.Is(err, storage.ErrTransient) {
			return r.status(), err
		}
		wait(ErasureDatabase, err != nil)
	}
	if err = ctx.Err(); err != nil {
		return r.status(), err
	}
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		// A request made meanwhile may have added to it.
		current, _, err := erasureInTx(tx, work)
		if err != nil {
			return err
		}
		again := current.Shared && !r.Shared
		if r = current; again {
			return nil
		}
		r.Waiting, r.DoneAt = waiting, time.Time{}
		if len(waiting) == 0 {
			r.DoneAt = s.now().UTC()
			if err = tx.Delete(erasurePendingNamespace, erasureKey(work)); err != nil {
				return err
			}
		}
		return putJSON(tx, erasureNamespace, erasureKey(work), r)
	})
	return r.status(), err
}

// erasedAttempts are the Work's attempts, with who ran each.
type erasedAttempts struct {
	order []domain.ID
	ran   map[domain.ID]AttemptState
}

func (a erasedAttempts) ids() []domain.ID { return a.order }
func (a erasedAttempts) has(id domain.ID) bool {
	_, ok := a.ran[id]
	return ok
}

// erased is state without what people, agents and services said in it: what
// the attempt used, when it ran, where and as whom stays.
func (state AttemptState) erased() AttemptState {
	state = state.clone()
	state.Recovery, state.Declaration = domain.Payload{}, nil
	if r := state.Result; r != nil {
		r.Outcome = *domain.ErasedOutcome(&r.Outcome)
		r.OutputError = ""
		if r.Workspace != nil {
			space := *r.Workspace
			space.Summary, space.Data = "", domain.ErasedPayload(space.Data)
			r.Workspace = &space
		}
	}
	if state.NoCapacity != nil {
		refused := *state.NoCapacity
		refused.Reason = ""
		state.NoCapacity = &refused
	}
	for i := range state.Segments {
		state.Segments[i].OutputError = ""
	}
	state.Losses = slices.Clone(state.Losses)
	for i := range state.Losses {
		state.Losses[i].Reason, state.Losses[i].Summary = "", ""
	}
	return state
}

// eraseAttempts takes the words out of the Work's attempts and expires what
// they published, for retention's release to delete. running says an attempt
// isn't known to have stopped, which is left for when it has.
func (s *Scheduler) eraseAttempts(ctx context.Context, r erasureRecord) (all erasedAttempts, running bool, err error) {
	all.ran = map[domain.ID]AttemptState{}
	for after := uint32(0); ; {
		var page []domain.Execution
		var states []AttemptState
		if err = s.transact(ctx, nil, func(tx storage.Tx) (err error) {
			states = nil
			if page, err = tx.QueryExecutions(storage.ExecutionQuery{WorkID: r.WorkID, Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: after}, Limit: erasePage}); err != nil {
				return err
			}
			for _, x := range page {
				state, err := attemptState(tx, x.ID)
				if errors.Is(err, storage.ErrNotFound) {
					state, err = AttemptState{ExecutionID: x.ID, Excluded: true, Executor: x.Executor}, nil
				} else if err == nil && state.Excluded {
					state = state.erased()
					err = putJSON(tx, attemptNamespace, identity(string(x.ID)), state)
				}
				if err != nil {
					return err
				}
				states = append(states, state)
				if !state.Excluded {
					continue
				}
				if err = tx.EraseExecution(x.ID, r.By); err != nil {
					return err
				}
				if err = s.expireErasedInTx(tx, x, state); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return all, running, err
		}
		for i, x := range page {
			after = x.Attempt
			all.order, all.ran[x.ID] = append(all.order, x.ID), states[i]
			running = running || !states[i].Excluded
		}
		if len(page) < erasePage {
			return all, running, nil
		}
	}
}

// expireErasedInTx puts the attempt in the expiration ledger, whatever its age,
// unless it is there already.
func (s *Scheduler) expireErasedInTx(tx storage.Tx, x domain.Execution, state AttemptState) error {
	key := retentionKey(x.ID)
	if had, err := hasKey(tx, retentionNamespace, key); err != nil || had {
		return err
	}
	if err := putJSON(tx, retentionNamespace, key, retentionRecord{ExecutionID: x.ID, WorkID: x.WorkID, Generation: state.Generation, Executor: state.Executor, Artifacts: slices.Clone(x.AllArtifacts()), Kept: s.options.KeptExecutions, Reason: RetentionErased, ExpiredAt: s.now()}); err != nil {
		return err
	}
	return putJSON(tx, retentionPendingNamespace, key, true)
}

// eraseWaits takes the words out of the Work's Waits, timers and hold.
func (s *Scheduler) eraseWaits(ctx context.Context, r erasureRecord, attempts erasedAttempts) error {
	if err := s.transact(ctx, nil, func(tx storage.Tx) error {
		waits, err := tx.ListWaits(r.WorkID)
		if err != nil {
			return err
		}
		for _, w := range waits {
			key := identity(string(w.ID))
			if err = tx.EraseWait(w.ID, r.By); err != nil {
				return err
			}
			if err = tx.Delete(pendingSubscriptionNamespace, key); err != nil {
				return err
			}
			var m waitMetadata
			if err = getJSON(tx, waitNamespace, key, &m); errors.Is(err, storage.ErrNotFound) {
				continue
			} else if err != nil {
				return err
			}
			m.Timer.Event = domain.ErasedEvent(m.Timer.Event)
			m.Reason, m.Refused, m.Dependencies = "", nil, nil
			if err = putJSON(tx, waitNamespace, key, m); err != nil {
				return err
			}
		}
		timers, err := tx.ListTimers()
		if err != nil {
			return err
		}
		for _, t := range timers {
			if t.Event.WorkID != r.WorkID && !attempts.has(t.Event.ExecutionID) {
				continue
			}
			if err = tx.DeleteTimer(t.ID, t.Revision); err != nil {
				return err
			}
			if err = tx.Delete(timerNamespace, identity(string(t.ID))); err != nil {
				return err
			}
		}
		work := identity(string(r.WorkID))
		if err = tx.Delete(continuationNamespace, work); err != nil {
			return err
		}
		var h Hold
		if err = getJSON(tx, holdNamespace, work, &h); err == nil {
			if h.Reason = ""; h.Capacity != nil {
				h.Capacity.Refusal, h.Capacity.Detail = "", ""
			}
			err = putJSON(tx, holdNamespace, work, h)
		}
		if errors.Is(err, storage.ErrNotFound) {
			err = nil
		}
		return err
	}); err != nil {
		return err
	}
	// A dependency's filter is the asker's own words.
	return s.editListed(ctx, subscriptionNamespace, func(value []byte) (listedEdit, error) {
		var sub subscription
		if err := json.Unmarshal(value, &sub); err != nil || sub.WorkID != r.WorkID {
			return listedEdit{}, err
		}
		if sub.Request.Label = ""; sub.Request.Filter != nil {
			filter := domain.ErasedPayload(*sub.Request.Filter)
			sub.Request.Filter = &filter
		}
		for _, u := range []*unansweredEvent{sub.Unanswered, sub.PassedBy} {
			if u != nil {
				u.Error = ""
			}
		}
		next, err := json.Marshal(sub)
		return listedEdit{next: next}, err
	})
}

// listedEdit is what to do with an entry editListed read: nothing, replace it
// with next, or delete it, with the other entries that go with it.
type listedEdit struct {
	next   []byte
	delete bool
	also   []recordKey
}

// editListed applies edit to every entry of a namespace whose keys are hex
// digests. It looks for those to change without the writer, a sixteenth at a
// time, and each transaction decides again.
func (s *Scheduler) editListed(ctx context.Context, namespace string, edit func(value []byte) (listedEdit, error)) error {
	for _, prefix := range "0123456789abcdef" {
		var keys []string
		if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
			keys = nil
			rows, err := tx.List(namespace, string(prefix))
			if err != nil {
				return err
			}
			for _, row := range rows {
				e, err := edit(row.Value)
				if err != nil {
					return err
				}
				if e.delete || e.next != nil && string(e.next) != string(row.Value) {
					keys = append(keys, row.Key)
				}
			}
			return nil
		}); err != nil {
			return err
		}
		for piece := range slices.Chunk(keys, erasePage) {
			if err := s.transact(ctx, nil, func(tx storage.Tx) error {
				for _, key := range piece {
					value, err := tx.Get(namespace, key)
					if errors.Is(err, storage.ErrNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					e, err := edit(value)
					switch {
					case err != nil:
						return err
					case e.delete:
						err = tx.Delete(namespace, key)
					case e.next != nil:
						err = tx.Put(namespace, key, e.next)
					}
					for _, row := range e.also {
						err = errors.Join(err, tx.Delete(row.namespace, row.key))
					}
					if err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// eraseCalls deletes what the toolbelt keeps to answer the attempts' calls
// again, and the files they hold, whose content goes to r.Content first. A
// record of another Work's call keeps its answer without this Work's words.
func (s *Scheduler) eraseCalls(ctx context.Context, r *erasureRecord, attempts erasedAttempts) error {
	if err := s.editListed(ctx, requestNamespace, func(value []byte) (listedEdit, error) {
		var replay toolbeltReplay
		if err := json.Unmarshal(value, &replay); err != nil {
			return listedEdit{}, err
		}
		if attempts.has(replay.Execution) {
			return listedEdit{delete: true}, nil
		}
		w, e := replay.Result.Work, replay.Result.Event
		if (w == nil || w.ID != r.WorkID) && (e == nil || e.Event.WorkID != r.WorkID) {
			return listedEdit{}, nil
		}
		if w != nil && w.ID == r.WorkID {
			erased := storage.ErasedWork(*w, r.By)
			replay.Result.Work = &erased
		}
		if e != nil && e.Event.WorkID == r.WorkID {
			erased := storage.ErasedEvent(*e, r.By)
			replay.Result.Event = &erased
		}
		next, err := json.Marshal(replay)
		return listedEdit{next: next}, err
	}); err != nil {
		return err
	}
	var held []domain.ArtifactRef
	files := func(value []byte) (listedEdit, error) {
		var f toolbeltFile
		if err := json.Unmarshal(value, &f); err != nil || !attempts.has(f.Execution) {
			return listedEdit{}, err
		}
		if ref := f.File.Ref(); !slices.Contains(held, ref) {
			held = append(held, ref)
		}
		return listedEdit{delete: true, also: []recordKey{
			{fileNamespace + ".content", contentKey(f.Execution, f.File)},
			{fileRefNamespace, fileRefKey(f.File.ID, f.Execution)},
		}}, nil
	}
	// The content is recorded as the erasure's to delete before the records
	// that name it go.
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		held = nil
		rows, err := tx.List(fileNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			if _, err = files(row.Value); err != nil {
				return err
			}
		}
		left, err := tx.List(leftContentNamespace, leftContentPrefix(r.WorkID))
		if err != nil {
			return err
		}
		for _, row := range left {
			var l leftContent
			if err = json.Unmarshal(row.Value, &l); err != nil {
				return err
			}
			held = append(held, l.Ref)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(held) > 0 {
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			current, _, err := erasureInTx(tx, r.WorkID)
			if err != nil {
				return err
			}
			for _, ref := range held {
				if !slices.Contains(current.Content, ref) {
					current.Content = append(current.Content, ref)
				}
			}
			r.Content = current.Content
			return putJSON(tx, erasureNamespace, erasureKey(r.WorkID), current)
		}); err != nil {
			return err
		}
	}
	return s.editListed(ctx, fileNamespace, files)
}

// eraseLog takes the words out of the Work's Events, and of an Event nobody
// owns that one of them came from (a webhook's raw delivery), in the live log
// and the archive, with what routing recorded of each. unrouted says one has
// yet to be routed. An archive pass copying the same Events waits for it.
func (s *Scheduler) eraseLog(ctx context.Context, r erasureRecord, w domain.Work) (unrouted bool, archive, err error) {
	return s.erasePages(ctx, r, func(fn func([]domain.AcceptedEvent) error) error { return s.eraseEvents(ctx, w, fn) })
}

// eraseUnowned takes the words out of the Events on keys that no Work has and
// that are in w's scope: those a package says are about it.
func (s *Scheduler) eraseUnowned(ctx context.Context, r erasureRecord, w domain.Work, keys []domain.CorrelationKey) (unrouted bool, archive, err error) {
	if len(keys) == 0 {
		return false, nil, nil
	}
	return s.erasePages(ctx, r, func(fn func([]domain.AcceptedEvent) error) error { return s.unownedOn(ctx, w.ScopeID, keys, fn) })
}

// erasePages is eraseLog on the Events events calls its argument with.
func (s *Scheduler) erasePages(ctx context.Context, r erasureRecord, events func(func([]domain.AcceptedEvent) error) error) (unrouted bool, archive, err error) {
	s.archiving.Lock()
	defer s.archiving.Unlock()
	var ids []domain.ID
	sources := map[string]bool{}
	if err = events(func(page []domain.AcceptedEvent) error {
		var done []domain.ID
		held := false
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			done, held = nil, false
			for _, a := range page {
				// Its own, then what it came from while nobody owns that.
				for id, own := a.Event.ID, true; id != ""; own = false {
					e, err := tx.Event(id)
					if err != nil {
						return err
					}
					if !own && (e.Event.WorkID != "" || e.RoutedWorkID != "" || e.Event.ExecutionID != "") {
						break
					}
					if !e.Routed {
						held = true
						break
					}
					if err = tx.EraseEvent(id, r.By); err != nil {
						return err
					}
					if err = eraseRouteInTx(tx, id); err != nil {
						return err
					}
					done = append(done, id)
					sources[e.Event.Source] = true
					id = e.Event.CausationID
				}
			}
			return nil
		}); err != nil {
			return err
		}
		ids, unrouted = append(ids, done...), unrouted || held
		return nil
	}); err != nil {
		return unrouted, nil, err
	}
	for source := range sources {
		if err = s.eraseStaged(ctx, source); err != nil {
			return unrouted, nil, err
		}
	}
	if eraser, ok := s.options.EventArchive.(storage.EventArchiveEraser); ok && len(ids) > 0 {
		slices.Sort(ids)
		archive = eraser.EraseEvents(ctx, slices.Compact(ids), r.By)
	} else if s.options.EventArchive != nil && !ok {
		archive = storage.ErrUnsupported
	}
	return unrouted, archive, nil
}

// eraseStaged takes the content out of the items a scan of source staged before
// their Events were erased, as staging one now leaves it out (contentSpent). A
// scan that was cut off leaves them until the next one.
func (s *Scheduler) eraseStaged(ctx context.Context, source string) error {
	ns := sourceNamespace(extension.Source{Namespace: source})
	erased := func(tx storage.Tx, value []byte) ([]byte, error) {
		var o extension.Observation
		if err := decodeStagedObservation(value, &o); err != nil {
			return nil, err
		}
		if spent, err := contentSpent(tx, ns, o); err != nil || !spent {
			return nil, err
		}
		o.Event = domain.ErasedEvent(o.Event)
		next, err := json.Marshal(o)
		if err != nil || bytes.Equal(next, value) {
			return nil, err
		}
		return next, nil
	}
	var keys []string
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		keys = nil
		rows, err := tx.List(ns, "stage/")
		if err != nil {
			return err
		}
		for _, row := range rows {
			if next, err := erased(tx, row.Value); err != nil {
				return err
			} else if next != nil {
				keys = append(keys, row.Key)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for piece := range slices.Chunk(keys, erasePage) {
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			for _, key := range piece {
				value, err := tx.Get(ns, key)
				if errors.Is(err, storage.ErrNotFound) {
					continue // the scan is done with it
				}
				if err != nil {
					return err
				}
				if next, err := erased(tx, value); err != nil {
					return err
				} else if next != nil {
					if err = tx.Put(ns, key, next); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// eraseRouteInTx takes what a route's handler said of an Event out of the
// records routing keeps of it. A reason that is a code stays.
func eraseRouteInTx(tx storage.Tx, event domain.ID) error {
	key := identity(string(event))
	var route RouteRecord
	err := getJSON(tx, routeNamespace, key, &route)
	if err == nil {
		if !domain.ValidTurnStatus(route.Reason) {
			route.Reason = ""
		}
		if !domain.ValidTurnStatus(route.HandlerReason) {
			route.HandlerReason = ""
		}
		route.Error, route.DisplayRefused = "", ""
		for i := range route.Refusals {
			if !domain.ValidTurnStatus(route.Refusals[i].Reason) {
				route.Refusals[i].Reason = ""
			}
		}
		err = putJSON(tx, routeNamespace, key, route)
	}
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	var failure RouteFailure
	if err = getJSON(tx, routeFailureNamespace, routeFailureKey(event), &failure); errors.Is(err, storage.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	failure.Error = ""
	return putJSON(tx, routeFailureNamespace, routeFailureKey(event), failure)
}

// eraseContinuity has each executor that ran the Work discard what it keeps
// for it between attempts, and says whether one couldn't.
func (s *Scheduler) eraseContinuity(ctx context.Context, work domain.ID, attempts erasedAttempts) (failed bool) {
	asked := map[[2]string]bool{}
	for _, id := range attempts.order {
		state := attempts.ran[id]
		by := [2]string{state.Generation, state.Executor}
		if asked[by] {
			continue
		}
		asked[by] = true
		executor, err := s.executorFor(state)
		if err != nil {
			continue // It isn't installed any more, so there is nobody to ask.
		}
		if c, ok := executor.(extension.ContinuityExecutor); ok {
			if err = c.ClearContinuity(ctx, work); err != nil && !errors.Is(err, extension.ErrUnsupported) && !errors.Is(err, extension.ErrNoContinuity) {
				failed = true
			}
		}
	}
	return failed
}

// eraseContent deletes the content of the attempts' artifacts, with what their
// executors keep of each attempt, and the content r lists. held says some is
// left, because a backup is copying or a delete failed.
func (s *Scheduler) eraseContent(ctx context.Context, r *erasureRecord, attempts erasedAttempts) (held bool, err error) {
	for _, id := range attempts.order {
		if !attempts.ran[id].Excluded {
			continue
		}
		if err = ctx.Err(); err != nil {
			return held, err
		}
		var record retentionRecord
		if err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
			return getJSON(tx, retentionNamespace, retentionKey(id), &record)
		}); err != nil {
			return held, err
		}
		if record.ArtifactsReleased && record.Forgotten {
			continue
		}
		released, _, err := s.releaseAttempt(ctx, record, false)
		if err != nil {
			return held, err
		}
		held = held || !released
	}
	if len(r.Content) == 0 {
		return held, nil
	}
	left := r.Content
	if s.options.Artifacts != nil {
		free, err := s.claimOrphans(ctx, r.Content)
		if err != nil {
			return held, err
		}
		left = nil
		for _, ref := range free {
			if err = s.deleteClaimed(ctx, s.options.Artifacts, ref); err != nil && !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrInvalid) {
				left = append(left, ref)
			}
		}
	}
	held = held || len(left) > 0
	return held, s.transact(ctx, nil, func(tx storage.Tx) error {
		current, _, err := erasureInTx(tx, r.WorkID)
		if err != nil {
			return err
		}
		for _, ref := range r.Content {
			if !slices.Contains(left, ref) {
				if err = tx.Delete(leftContentNamespace, leftContentKey(r.WorkID, ref.ID)); err != nil {
					return err
				}
			}
		}
		current.Content = left
		return putJSON(tx, erasureNamespace, erasureKey(r.WorkID), current)
	})
}

// leftContentNamespace remembers whose the content was that a Work's last
// record of has gone: a home saved over by a later one or dropped as the Work
// ended, a file whose record was swept. Collection deletes that content after
// its grace, and until then only this says an erasure is to. Keyed by Work,
// then artifact.
const leftContentNamespace = "core.content.left"

type leftContent struct {
	WorkID domain.ID
	Ref    domain.ArtifactRef
	At     time.Time
}

func leftContentPrefix(work domain.ID) string { return identity(string(work)) + "/" }
func leftContentKey(work domain.ID, artifact string) string {
	return leftContentPrefix(work) + identity(artifact)
}

// leaveContentInTx records that ref was work's and nothing names it now.
func leaveContentInTx(tx storage.Tx, work domain.ID, ref domain.ArtifactRef, now time.Time) error {
	return putJSON(tx, leftContentNamespace, leftContentKey(work, ref.ID), leftContent{WorkID: work, Ref: ref, At: now.UTC()})
}

// leftContentKept is how long an entry stands: well past the grace after which
// collection has deleted the content.
const leftContentKept = 7 * 24 * time.Hour

// pruneLeftContent deletes the entries older than leftContentKept.
func (s *Scheduler) pruneLeftContent(ctx context.Context) error {
	cutoff := s.now().Add(-leftContentKept)
	return s.editListed(ctx, leftContentNamespace, func(value []byte) (listedEdit, error) {
		var l leftContent
		err := json.Unmarshal(value, &l)
		return listedEdit{delete: err == nil && l.At.Before(cutoff)}, err
	})
}
