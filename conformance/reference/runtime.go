package reference

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Runtime is an executable specification over public storage. It has no daemon,
// process controls, throughput guarantees or crash durability. KV holds the
// reference scheduler's queue/eligibility, never executor-private metadata.
type Runtime struct {
	store   storage.Store
	clock   *conformance.Clock
	options conformance.RuntimeOptions
}

func NewRuntime(o conformance.RuntimeOptions) conformance.RuntimeFixture {
	s, c := New(), conformance.NewClock()
	return NewRuntimeWithStore(o, s, c)
}

// NewRuntimeWithStore runs the executable specification over supplied storage.
// Backend integration tests use it to prove persistence/reopen compatibility;
// it is still a reference coordinator, never a production runtime adapter.
func NewRuntimeWithStore(o conformance.RuntimeOptions, s storage.Store, c *conformance.Clock) conformance.RuntimeFixture {
	r := &Runtime{store: s, clock: c, options: o}
	if r.options.MaxAttempts == 0 {
		r.options.MaxAttempts = 3
	}
	if r.options.MaxDepth == 0 {
		r.options.MaxDepth = 32
	}
	if r.options.PerMinute == 0 {
		r.options.PerMinute = 128
	}
	if err := r.tx(nil, func(tx storage.Tx) error { return tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0) }); err != nil {
		panic(err)
	}
	return conformance.RuntimeFixture{Driver: r, Store: s, Clock: c, Restart: func() conformance.RuntimeDriver { return &Runtime{store: s, clock: c, options: r.options} }}
}
func (r *Runtime) tx(lease *domain.LeaseRef, fn func(storage.Tx) error) error {
	return r.store.Transact(context.Background(), storage.Guard{Now: r.clock.Now(), Lease: lease}, fn)
}
func (r *Runtime) Accept(e domain.Event) error {
	return r.tx(nil, func(tx storage.Tx) error {
		if err := agrees(tx, e); err != nil {
			return err
		}
		_, _, err := tx.AcceptEvent(e)
		return err
	})
}

// agrees refuses an Event whose Work doesn't own its key.
func agrees(tx storage.Tx, e domain.Event) error {
	if e.WorkID == "" || e.CorrelationKey == nil {
		return nil
	}
	w, err := tx.WorkByCorrelation(*e.CorrelationKey)
	if errors.Is(err, storage.ErrNotFound) || err == nil && w.ID != e.WorkID {
		return storage.ErrConflict
	}
	return err
}
func owner(tx storage.Tx, e domain.Event) (domain.Work, error) {
	if e.WorkID != "" {
		return tx.Work(e.WorkID)
	}
	if e.CorrelationKey != nil {
		w, err := tx.WorkByCorrelation(*e.CorrelationKey)
		// A key alone routes to the last successor of its finished owner.
		for err == nil && w.State.Terminal() {
			next, e := tx.Get("runtime.successor", string(w.ID))
			if errors.Is(e, storage.ErrNotFound) {
				break
			}
			if e != nil {
				return w, e
			}
			w, err = tx.Work(domain.ID(next))
		}
		return w, err
	}
	return domain.Work{}, storage.ErrNotFound
}
func (r *Runtime) Route(id domain.ID) error {
	var input extension.RouteInput
	var again bool
	if err := r.tx(nil, func(tx storage.Tx) error {
		input = extension.RouteInput{}
		a, err := tx.Event(id)
		if err != nil {
			return err
		}
		_, err = tx.Get("runtime.unanswered", string(id))
		if again = err == nil; err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if !a.Routed {
			if err = agrees(tx, a.Event); errors.Is(err, storage.ErrConflict) {
				// It is input to no Work, so it must hold none up.
				a.Routed, err = true, tx.MarkRouted(id, "", "failed")
			}
			if err != nil {
				return err
			}
		}
		input.Event = a
		input.Scope, err = tx.Scope("scope")
		if err != nil {
			return err
		}
		w, err := owner(tx, a.Event)
		if err == nil {
			input.Work = &w
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	if input.Event.Routed && !again {
		return nil
	}
	var decision extension.RouteDecision
	var selected *conformance.RuntimeRoute
	// Deliberately outside Tx: blocked evaluation of one key cannot hold storage
	// or a global routing lock. Runtime adapters must retain this property.
	for i := range r.options.Routes {
		candidate := &r.options.Routes[i]
		d, err := candidate.Handler.Match(context.Background(), input)
		if err != nil {
			if !again && input.Work != nil && input.Work.State == domain.WorkWaiting {
				return errors.Join(err, r.takeIn(id, input.Work.ID))
			}
			return err
		}
		if d.Match {
			decision = d
			selected = candidate
			break
		}
	}
	if again {
		return r.answer(id, input.Event.RoutedWorkID, decision)
	}
	return r.tx(nil, func(tx storage.Tx) error {
		a, err := tx.Event(id)
		if err != nil {
			return err
		}
		if a.Routed {
			return nil
		}
		if selected == nil {
			return tx.MarkRouted(id, "", "unmatched")
		}
		if !decision.Deliver.Valid() {
			return extension.ErrInvalid
		}
		w, err := owner(tx, a.Event)
		if errors.Is(err, storage.ErrNotFound) {
			if a.Event.WorkID != "" {
				return err
			}
			// Attaching needs Work to attach to; it creates none.
			if decision.Deliver == extension.DeliverNone {
				return tx.MarkRouted(id, "", "unmatched")
			}
			if a.Event.CorrelationKey == nil && decision.CreateID == "" {
				return tx.MarkRouted(id, "", "unmatched")
			}
			w = domain.Work{ID: decision.CreateID, Kind: decision.Kind, ScopeID: "scope", State: domain.WorkReady, Route: selected.Route.Name}
			if a.Event.CorrelationKey != nil {
				w.CorrelationKeys = append(w.CorrelationKeys, *a.Event.CorrelationKey)
			}
		} else if err != nil {
			return err
		}
		if w.State.Terminal() {
			if !decision.Successor || input.Work == nil || input.Work.ID != w.ID {
				return tx.MarkRouted(id, w.ID, "terminal")
			}
			// A route asked for a successor: new Work, linked to w, that
			// w's keys route to from now on; w itself stays as it was.
			next := domain.Work{ID: decision.CreateID, Kind: decision.Kind, ScopeID: w.ScopeID, State: domain.WorkReady, Route: selected.Route.Name, CorrelationKeys: append([]domain.CorrelationKey(nil), decision.AttachKeys...)}
			if next.ID == "" || next.Kind == "" || next.ID == w.ID || len(decision.AttachKeys) == 0 {
				return extension.ErrInvalid
			}
			if err := tx.PutWork(next, 0); err != nil {
				return err
			}
			if err := tx.Put("runtime.successor", string(w.ID), []byte(next.ID)); err != nil {
				return err
			}
			data, _ := json.Marshal(struct{ WorkID, ParentID, PredecessorID domain.ID }{next.ID, "", w.ID})
			now := r.clock.Now()
			if err := r.derive(tx, domain.Event{ID: domain.ID("work-created/" + string(next.ID)), Type: "core.work.created", Source: "core.work", DeliveryID: "created/" + string(next.ID),
				OccurredAt: now, ReceivedAt: now, CausationID: id, WorkID: next.ID, Data: domain.Payload{Schema: "core.work.created.v1", Data: data}}); err != nil {
				return err
			}
			if err := tx.Put("runtime.queue", string(next.ID)+"/"+string(id), []byte(id)); err != nil {
				return err
			}
			return tx.MarkRouted(id, next.ID, "queue")
		}
		for _, key := range decision.AttachKeys {
			found := false
			for _, old := range w.CorrelationKeys {
				if old == key {
					found = true
				}
			}
			if !found {
				w.CorrelationKeys = append(w.CorrelationKeys, key)
			}
		}
		if err := tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		// Only the keys were for the Work: the Event is in its history but
		// is not its input. This double has one binding, so DeliverCurrent
		// queues as DeliverRoute does.
		if decision.Deliver == extension.DeliverNone {
			return tx.MarkRouted(id, w.ID, extension.DispositionAttach)
		}
		policy := selected.Route.ActivePolicy
		if policy == "" {
			policy = "queue"
		}
		if policy != "queue" && policy != "inject" && policy != "interrupt" && policy != "drop" {
			return extension.ErrInvalid
		}
		supported := policy != "inject" || r.options.Capabilities.Inject
		supported = supported && (policy != "interrupt" || r.options.Capabilities.Interrupt)
		if !supported {
			policy = r.options.Fallback
			if policy != "queue" && policy != "drop" {
				return extension.ErrUnsupported
			}
		}
		// Active policies apply only to a running attempt, not to parked waits.
		if w.State != domain.WorkRunning {
			policy = "queue"
		}
		if policy != "drop" {
			if err := tx.Put("runtime.queue", string(w.ID)+"/"+string(id), []byte(id)); err != nil {
				return err
			}
		}
		if policy != "drop" && decision.Wake {
			if err := tx.Put("runtime.wakes", string(w.ID)+"/"+string(id), []byte(id)); err != nil {
				return err
			}
		}
		if policy != "drop" && decision.Renew {
			if err := r.renew(tx, w.ID); err != nil {
				return err
			}
		}
		// inject/interrupt are durable delivery intents here. This double does not
		// pretend that committing intent has called or interrupted a real process.
		if err := tx.MarkRouted(id, w.ID, policy); err != nil || !decision.Wake || w.State != domain.WorkWaiting {
			return err
		}
		return r.wakeAll(tx, w.ID)
	})
}

// takeIn makes id waiting Work's input though its route failed, so it holds
// nothing up, and leaves the route to be asked again (answer).
func (r *Runtime) takeIn(id, work domain.ID) error {
	return r.tx(nil, func(tx storage.Tx) error {
		if err := tx.MarkRouted(id, work, "wait_context"); err != nil {
			return err
		}
		if err := tx.Put("runtime.queue", string(work)+"/"+string(id), []byte(id)); err != nil {
			return err
		}
		if err := tx.Put("runtime.unanswered", string(id), []byte(work)); err != nil {
			return err
		}
		return r.wakeAll(tx, work)
	})
}

// answer applies what a route says at last about input taken in without it.
// Only a wake matters to this double's cases.
func (r *Runtime) answer(id, work domain.ID, d extension.RouteDecision) error {
	return r.tx(nil, func(tx storage.Tx) error {
		if err := tx.Delete("runtime.unanswered", string(id)); err != nil || !d.Match || !d.Wake || d.Deliver == extension.DeliverNone {
			return err
		}
		if _, err := tx.Get("runtime.queue", string(work)+"/"+string(id)); errors.Is(err, storage.ErrNotFound) {
			return nil // already read
		} else if err != nil {
			return err
		}
		if err := tx.Put("runtime.wakes", string(work)+"/"+string(id), []byte(id)); err != nil {
			return err
		}
		return r.wakeAll(tx, work)
	})
}

func (r *Runtime) wakeAll(tx storage.Tx, work domain.ID) error {
	waits, err := tx.ListWaits(work)
	if err != nil {
		return err
	}
	for _, wait := range waits {
		if err := r.wake(tx, wait.ID); err != nil {
			return err
		}
	}
	return nil
}
func queue(tx storage.Tx, id domain.ID) ([]storage.Entry, error) {
	return tx.List("runtime.queue", string(id)+"/")
}
func (r *Runtime) Start(id domain.ID) (domain.LeaseRef, error) {
	var ref domain.LeaseRef
	err := r.tx(nil, func(tx storage.Tx) error {
		w, err := tx.Work(id)
		if err != nil {
			return err
		}
		if w.State != domain.WorkReady {
			return storage.ErrInvalid
		}
		if _, err := tx.Get("runtime.blocked", string(id)); err == nil {
			return storage.ErrInvalid
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		entries, err := queue(tx, id)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return storage.ErrInvalid
		}
		events, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		var trigger domain.ID
		for _, e := range events {
			for _, entry := range entries {
				if string(e.Event.ID) == string(entry.Value) {
					trigger = e.Event.ID
					break
				}
			}
			if trigger != "" {
				break
			}
		}
		attempts, err := tx.ListExecutions(id)
		if err != nil {
			return err
		}
		var latest uint32
		var parked domain.ID
		for _, x := range attempts {
			if x.Attempt > latest {
				latest = x.Attempt
			}
			if x.State == domain.ExecutionParked {
				parked = x.ID
			}
		}
		executionID := parked
		if executionID == "" {
			executionID = domain.ID(fmt.Sprintf("%s/attempt/%d", id, latest+1))
			if err := tx.PutExecution(domain.Execution{ID: executionID, WorkID: id, Attempt: latest + 1, State: domain.ExecutionPending, ExecutorBinding: "fixture", TriggerID: trigger, TraceID: string(id)}, 0); err != nil {
				return err
			}
		}
		ref, err = tx.Claim(executionID, "fixture", conformance.RuntimeLease)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := tx.Delete("runtime.queue", entry.Key); err != nil {
				return err
			}
		}
		// A new attempt decides the Work's completion afresh.
		return tx.Delete("runtime.settlement", string(id))
	})
	return ref, err
}
func matches(w domain.Wait, a domain.AcceptedEvent) bool {
	if a.Sequence <= w.AfterSequence || a.Event.CorrelationKey == nil {
		return false
	}
	found := false
	for _, key := range w.Match.Keys {
		if key == *a.Event.CorrelationKey {
			found = true
		}
	}
	if !found {
		return false
	}
	if len(w.Match.Types) == 0 {
		return true
	}
	for _, typ := range w.Match.Types {
		if typ == a.Event.Type {
			return true
		}
	}
	return false
}
func (r *Runtime) Wait(ref domain.LeaseRef, w domain.Wait, resume bool) error {
	return r.tx(&ref, func(tx storage.Tx) error {
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		work, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		w.WorkID, w.ExecutionID, w.State = work.ID, x.ID, domain.WaitActive
		x.State = domain.ExecutionWaiting
		if resume {
			x.State = domain.ExecutionParked
		}
		x.Outcome = &domain.Outcome{Kind: domain.OutcomeWaiting}
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		work.State = domain.WorkWaiting
		if err := tx.PutWork(work, work.Revision); err != nil {
			return err
		}
		if resume && !r.options.Capabilities.Resume {
			return extension.ErrUnsupported
		}
		if w.TimeoutTimerID != "" {
			timer, err := tx.Timer(w.TimeoutTimerID)
			if err != nil {
				return err
			}
			var encoded bytes.Buffer
			if err := gob.NewEncoder(&encoded).Encode(timer); err != nil {
				return err
			}
			if err := tx.Put("runtime.timeout", string(w.ID), encoded.Bytes()); err != nil {
				return err
			}
		}
		if err := tx.PutWait(w, 0); err != nil {
			return err
		}
		return r.wake(tx, w.ID)
	})
}
func (r *Runtime) Wake(id domain.ID) error {
	return r.tx(nil, func(tx storage.Tx) error { return r.wake(tx, id) })
}
func (r *Runtime) wake(tx storage.Tx, id domain.ID) error {
	w, err := tx.Wait(id)
	if err != nil {
		return err
	}
	if w.State != domain.WaitActive {
		return nil
	}
	events, err := tx.Events(0, 0)
	if err != nil {
		return err
	}
	var timer domain.Timer
	if w.TimeoutTimerID != "" {
		data, err := tx.Get("runtime.timeout", string(w.ID))
		if err != nil {
			return err
		}
		if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&timer); err != nil {
			return err
		}
	}
	var winner domain.ID
	// Lowest acceptance sequence wins, including already accepted timeouts and
	// queued input whose route wakes the Work from any Wait.
	waking := map[domain.ID]bool{}
	marked, err := tx.List("runtime.wakes", string(w.WorkID)+"/")
	if err != nil {
		return err
	}
	for _, entry := range marked {
		waking[domain.ID(entry.Value)] = true
	}
	for _, a := range events {
		// A match that only attached the Event (DeliverNone) made it no input.
		// Nor is one whose Work and key disagree (failed).
		if a.Disposition == extension.DispositionAttach || a.Disposition == "failed" {
			continue
		}
		if matches(w, a) || waking[a.Event.ID] && a.Sequence > w.AfterSequence || timer.ID != "" && a.Event.ID == timer.Event.ID {
			winner = a.Event.ID
			break
		}
	}
	if winner == "" && timer.ID != "" && !r.clock.Now().Before(timer.FireAt) {
		if err := r.fire(tx, timer); err != nil {
			return err
		}
		winner = timer.Event.ID
		// The accepted firing remains identifiable after one-shot timer deletion.
	}
	if winner == "" {
		return nil
	}
	// See B04: a fired timer may already be absent. Preserve its immutable ID on
	// historical waits; storage validates presence at registration, not wake.
	a, err := tx.Event(winner)
	if err != nil {
		return err
	}
	// Only routing says whether an Event is input or was merely attached, so
	// the wake holds until the winner (unless it is the timeout, which no
	// route decides) and the Work's earlier input are routed.
	for _, e := range events {
		if e.Routed || e.Sequence > a.Sequence || timer.ID != "" && e.Event.ID == timer.Event.ID {
			continue
		}
		target, err := owner(tx, e.Event)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if err == nil && target.ID == w.WorkID {
			return nil
		}
	}
	if !a.Routed {
		if err := tx.MarkRouted(winner, w.WorkID, "wake"); err != nil {
			return err
		}
	}
	w.State, w.WakeEventID = domain.WaitWoken, winner
	if err := tx.PutWait(w, w.Revision); err != nil {
		return err
	}
	if timer.ID != "" {
		if current, err := tx.Timer(timer.ID); err == nil {
			if err := tx.DeleteTimer(current.ID, current.Revision); err != nil {
				return err
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	work, err := tx.Work(w.WorkID)
	if err != nil {
		return err
	}
	work.State = domain.WorkReady
	if err := tx.PutWork(work, work.Revision); err != nil {
		return err
	}
	return tx.Put("runtime.queue", string(work.ID)+"/"+string(winner), []byte(winner))
}
func (r *Runtime) Complete(ref domain.LeaseRef) error {
	return r.tx(&ref, func(tx storage.Tx) error {
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		unrouted, err := unroutedFor(tx, x.WorkID)
		if err != nil {
			return err
		}
		x.State = domain.ExecutionCompleted
		x.Outcome = &domain.Outcome{Kind: domain.OutcomeCompleted}
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		w, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		pending, err := queue(tx, w.ID)
		if err != nil {
			return err
		}
		w.State = domain.WorkCompleted
		if unrouted || len(pending) > 0 {
			w.State = domain.WorkReady
		}
		if unrouted {
			if err := tx.Put("runtime.settlement", string(w.ID), []byte(w.ID)); err != nil {
				return err
			}
		}
		if err := tx.Delete("runtime.failures", string(w.ID)); err != nil {
			return err
		}
		return tx.PutWork(w, w.Revision)
	})
}

// unroutedFor says whether accepted input that resolves to the Work is
// still unrouted.
func unroutedFor(tx storage.Tx, id domain.ID) (bool, error) {
	all, err := tx.Events(0, 0)
	if err != nil {
		return false, err
	}
	for _, a := range all {
		if a.Routed {
			continue
		}
		target, err := owner(tx, a.Event)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
		if err == nil && target.ID == id {
			return true, nil
		}
	}
	return false, nil
}

// Settle completes Work that Complete left ready for unrouted input, once
// that input is routed and none of it queued.
func (r *Runtime) Settle() error {
	return r.tx(nil, func(tx storage.Tx) error {
		settlements, err := tx.List("runtime.settlement", "")
		if err != nil {
			return err
		}
		for _, s := range settlements {
			w, err := tx.Work(domain.ID(s.Value))
			if err != nil {
				return err
			}
			unrouted, err := unroutedFor(tx, w.ID)
			if err != nil {
				return err
			}
			if unrouted && w.State == domain.WorkReady {
				continue
			}
			if err := tx.Delete("runtime.settlement", s.Key); err != nil {
				return err
			}
			pending, err := queue(tx, w.ID)
			if err != nil {
				return err
			}
			if w.State != domain.WorkReady || len(pending) > 0 {
				continue
			}
			w.State = domain.WorkCompleted
			if err := tx.PutWork(w, w.Revision); err != nil {
				return err
			}
		}
		return nil
	})
}
func (r *Runtime) fail(tx storage.Tx, x domain.Execution) error {
	x.State = domain.ExecutionFailed
	x.Outcome = &domain.Outcome{Kind: domain.OutcomeFailed}
	if err := tx.PutExecution(x, x.Revision); err != nil {
		return err
	}
	w, err := tx.Work(x.WorkID)
	if err != nil {
		return err
	}
	w.State = domain.WorkReady
	if err := tx.PutWork(w, w.Revision); err != nil {
		return err
	}
	// Failure-budget state is independent of monotonic attempt numbers.
	failures := 0
	if data, err := tx.Get("runtime.failures", string(w.ID)); err == nil {
		failures, err = strconv.Atoi(string(data))
		if err != nil {
			return err
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	failures++
	if err := tx.Put("runtime.failures", string(w.ID), []byte(strconv.Itoa(failures))); err != nil {
		return err
	}
	if err := tx.Put("runtime.blocked", string(w.ID), []byte("exhausted")); err != nil {
		return err
	}
	if failures >= r.options.MaxAttempts {
		return nil
	}
	e := domain.Event{ID: domain.ID(fmt.Sprintf("%s/retry/%d", w.ID, x.Attempt)), Type: "core.retry.due", Source: "core.retry", DeliveryID: fmt.Sprintf("%s/%d", w.ID, x.Attempt), CausationID: x.TriggerID, WorkID: w.ID, OccurredAt: r.clock.Now(), ReceivedAt: r.clock.Now()}
	return tx.PutTimer(domain.Timer{ID: domain.ID("retry/" + string(w.ID)), FireAt: r.clock.Now().Add(time.Duration(failures) * 5 * time.Minute), Event: e}, 0)
}

// renew gives Work whose failure budget is spent a fresh one.
func (r *Runtime) renew(tx storage.Tx, id domain.ID) error {
	data, err := tx.Get("runtime.failures", string(id))
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	failures, err := strconv.Atoi(string(data))
	if err != nil || failures < r.options.MaxAttempts {
		return err
	}
	if err := tx.Delete("runtime.failures", string(id)); err != nil {
		return err
	}
	return tx.Delete("runtime.blocked", string(id))
}
func (r *Runtime) Fail(ref domain.LeaseRef) error {
	return r.tx(&ref, func(tx storage.Tx) error {
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		return r.fail(tx, x)
	})
}
func (r *Runtime) Retry(id, eventID domain.ID, manual bool) error {
	return r.tx(nil, func(tx storage.Tx) error {
		w, err := tx.Work(id)
		if err != nil {
			return err
		}
		if w.State != domain.WorkReady {
			return storage.ErrInvalid
		}
		if manual {
			a, err := tx.Event(eventID)
			if err != nil {
				return err
			}
			if a.Event.WorkID != id || a.Event.Type != "core.retry.requested" {
				return storage.ErrInvalid
			}
			if a.Routed {
				return nil
			}
			if err := tx.Delete("runtime.failures", string(id)); err != nil {
				return err
			}
			if err := tx.MarkRouted(eventID, id, "retry"); err != nil {
				return err
			}
			if t, err := tx.Timer(domain.ID("retry/" + string(id))); err == nil {
				if err := tx.DeleteTimer(t.ID, t.Revision); err != nil {
					return err
				}
			} else if !errors.Is(err, storage.ErrNotFound) {
				return err
			}
		} else {
			timer, err := tx.Timer(domain.ID("retry/" + string(id)))
			if err != nil {
				return err
			}
			if err := r.fire(tx, timer); err != nil {
				return err
			}
			eventID = timer.Event.ID
			if err := tx.MarkRouted(eventID, id, "retry"); err != nil {
				return err
			}
		}
		if err := tx.Delete("runtime.blocked", string(id)); err != nil {
			return err
		}
		return tx.Put("runtime.queue", string(id)+"/"+string(eventID), []byte(eventID))
	})
}
func (r *Runtime) Cancel(id domain.ID) error {
	return r.tx(nil, func(tx storage.Tx) error {
		w, err := tx.Work(id)
		if err != nil {
			return err
		}
		if w.State.Terminal() {
			return nil
		}
		waits, err := tx.ListWaits(id)
		if err != nil {
			return err
		}
		for _, wait := range waits {
			if wait.State == domain.WaitActive {
				wait.State = domain.WaitCancelled
				if err := tx.PutWait(wait, wait.Revision); err != nil {
					return err
				}
			}
		}
		attempts, err := tx.ListExecutions(id)
		if err != nil {
			return err
		}
		for _, x := range attempts {
			if !x.State.Terminal() {
				x.State = domain.ExecutionCancelled
				x.Outcome = nil
				if err := tx.PutExecution(x, x.Revision); err != nil {
					return err
				}
			}
		}
		timers, err := tx.ListTimers()
		if err != nil {
			return err
		}
		for _, t := range timers {
			if t.Event.WorkID == id {
				if err := tx.DeleteTimer(t.ID, t.Revision); err != nil {
					return err
				}
			}
		}
		entries, err := queue(tx, id)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := tx.Delete("runtime.queue", e.Key); err != nil {
				return err
			}
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	})
}
func (r *Runtime) Recover(id domain.ID, adoptable bool) (domain.LeaseRef, error) {
	var ref domain.LeaseRef
	err := r.tx(nil, func(tx storage.Tx) error {
		var err error
		ref, err = tx.Claim(id, "recovery", conformance.RuntimeLease)
		return err
	})
	if err != nil {
		return ref, err
	}
	// Represents Recover outside the claim transaction; never calls Run. A real
	// adapter replaces credentials before accepting the old process's writes.
	if !adoptable {
		return ref, r.Fail(ref)
	}
	return ref, nil
}
func (r *Runtime) Derive(e domain.Event) error {
	err := r.tx(nil, func(tx storage.Tx) error { return r.derive(tx, e) })
	if err != nil {
		auditErr := r.tx(nil, func(tx storage.Tx) error {
			data, _ := json.Marshal(struct {
				Event, Parent domain.ID
				Reason        string
			}{e.ID, e.CausationID, "derived event rejected"})
			return tx.Put("runtime.rejections", string(e.ID), data)
		})
		return errors.Join(err, auditErr)
	}
	return nil
}
func (r *Runtime) derive(tx storage.Tx, e domain.Event) error {
	// Dedup before quota checks: a replay never spends another chain token.
	all, err := tx.Events(0, 0)
	if err != nil {
		return err
	}
	for _, old := range all {
		if old.Event.Source == e.Source && old.Event.DeliveryID == e.DeliveryID {
			return nil
		}
	}
	if e.CausationID == "" {
		return extension.ErrInvalid
	}
	root := e.CausationID
	depth := 1
	for {
		a, err := tx.Event(root)
		if err != nil {
			return err
		}
		if a.Event.CausationID == "" {
			break
		}
		root = a.Event.CausationID
		depth++
	}
	if depth > r.options.MaxDepth {
		return extension.ErrInvalid
	}
	bucket := fmt.Sprintf("%s/%d", root, r.clock.Now().Unix()/60)
	count := 0
	if data, err := tx.Get("runtime.chains", bucket); err == nil {
		count, err = strconv.Atoi(string(data))
		if err != nil {
			return err
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if count >= r.options.PerMinute {
		return extension.ErrInvalid
	}
	if _, _, err := tx.AcceptEvent(e); err != nil {
		return err
	}
	return tx.Put("runtime.chains", bucket, []byte(strconv.Itoa(count+1)))
}

func (r *Runtime) fire(tx storage.Tx, timer domain.Timer) error {
	if r.clock.Now().Before(timer.FireAt) {
		return storage.ErrInvalid
	}
	e := timer.Event
	e.OccurredAt = timer.FireAt
	e.ReceivedAt = r.clock.Now()
	if err := r.derive(tx, e); err != nil {
		return err
	}
	return tx.FireTimer(timer.ID, timer.Revision, nil)
}
