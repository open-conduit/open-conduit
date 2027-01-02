package runtime

import (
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

// Operator controls added for engineering operation (03-05): binding
// repair, scheduling holds (used while an operator attaches to a session)
// and on-demand reconcile. Each commits one accepted core.manual.* control
// Event in the same transaction as its state change, so history and causal
// chains explain it; none launches an executor or forces a wake, except
// that releasing a hold the causal limits placed rearms the blocked wait.

const holdNamespace = "core.manual.hold"

// ErrHeld reports that Work is (or is not) held contrary to the request.
var ErrHeld = errors.New("operator hold state conflict")

// Hold is an operator scheduling hold: while it exists no attempt starts or
// resumes for the Work. Input keeps queueing and waits keep resolving, so
// the next attempt sees everything that arrived while held.
type Hold struct {
	EventID domain.ID `json:"event_id"`
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
	// Kind says what placed a hold the runtime placed itself: "budget"
	// (HoldKindBudget) for Work over a budget, "gate" (HoldKindGate) for
	// Work a start gate held, "admission" (HoldKindAdmission) for Work
	// beyond its scope's admission limit, "capacity" (HoldKindCapacity) for
	// Work whose container provider had no room, "usage_limit"
	// (HoldKindUsageLimit) for Work whose account is at its usage limit,
	// "outage" (HoldKindOutage) for Work a service it needs didn't answer,
	// "secret" (HoldKindSecret) for Work whose binding needs a secret that
	// isn't stored. "" is an operator's hold or a blocked wait's.
	Kind string `json:"kind,omitempty"`
	// Limit is what a usage-limit hold waits for, Outage what an outage hold
	// does and Secret what a secret hold does.
	Limit  *LimitHold  `json:"limit,omitempty"`
	Outage *OutageHold `json:"outage,omitempty"`
	Secret *SecretHold `json:"secret,omitempty"`
	// Person is, for a budget hold, the budget of the person who asked for the
	// Work that is used up; nil when only other budgets are.
	Person *PersonBudgetHold `json:"person,omitempty"`
	// Binding is, for a budget hold, the one that was to run the turn.
	Binding string `json:"binding,omitempty"`
	// Capacity is what a capacity hold waits for; nil on one an earlier
	// version placed.
	Capacity *CapacityHold `json:"capacity,omitempty"`
	// Holder is the registration whose start gate placed a gate hold.
	Holder string `json:"holder,omitempty"`
	// Provider is, for a capacity hold, the type of the container provider
	// whose containers in use left no room, so that the host removing one may
	// end the hold early (WakeCapacity). "" when it gave no such reason.
	Provider string `json:"provider,omitempty"`
}

// waitsFor reports whether h waits for a container of provider to be freed.
func (h Hold) waitsFor(provider string) bool {
	return h.Kind == HoldKindCapacity && h.Provider != "" && h.Provider == provider
}

// waitsOn reports whether h, a usage-limit or outage hold, waits on account a
// of executor. An outage is of everything the account does, whatever its class.
func (h Hold) waitsOn(executor string, a extension.Account) bool {
	if h.Outage != nil {
		return h.Outage.Executor == executor && h.Outage.AccountID == a.ID
	}
	return h.Limit != nil && h.Limit.Executor == executor && h.Limit.AccountID == a.ID && h.Limit.RunClass == a.Class
}

// endInTx ends h, the usage-limit, outage, secret or capacity hold on w, for
// reason, and reports whether h is one: those the runtime ends by itself when it
// next tries the Work, so an operator's hold takes their place.
func (h Hold) endInTx(tx storage.Tx, now time.Time, w domain.Work, reason string) (bool, error) {
	switch h.Kind {
	case HoldKindUsageLimit:
		return true, endLimitHoldInTx(tx, now, w, h, reason)
	case HoldKindOutage:
		return true, endOutageHoldInTx(tx, now, w, h, reason)
	case HoldKindSecret:
		return true, endSecretHoldInTx(tx, now, w, h, reason)
	case HoldKindCapacity:
		due, err := disarmCapacityTimerInTx(tx, w.ID)
		if err != nil {
			return true, err
		}
		return true, endCapacityHoldInTx(tx, now, w, due, reason)
	}
	return false, nil
}

// movesOn reports whether moving the Work to another binding ends h. A capacity
// hold stays: the launch is tried at its time, on the new binding.
func (h Hold) movesOn() bool {
	return h.Kind == HoldKindUsageLimit || h.Kind == HoldKindOutage || h.Kind == HoldKindSecret
}

// HoldInTx returns a Work's operator hold, if any.
func HoldInTx(tx storage.Tx, work domain.ID) (Hold, bool, error) {
	var h Hold
	err := getJSON(tx, holdNamespace, identity(string(work)), &h)
	if errors.Is(err, storage.ErrNotFound) {
		return Hold{}, false, nil
	}
	return h, err == nil, err
}

// ErrWorkHeld is a start refused because the Work is held, whatever placed
// the hold, or has an open terminal: it waits, and nothing is wrong. It
// matches ErrNotEligible.
var ErrWorkHeld = fmt.Errorf("%w: held", ErrNotEligible)

func heldInTx(tx storage.Tx, work domain.ID) error {
	_, held, err := HoldInTx(tx, work)
	if err != nil {
		return err
	}
	if held {
		return ErrWorkHeld
	}
	// An open terminal keeps the session to itself whichever hold is on the
	// Work, and whatever released it.
	if _, open, err := TerminalInTx(tx, work); err != nil {
		return err
	} else if open {
		return ErrWorkHeld
	}
	return nil
}

// heldKeysInTx is the identity of every Work heldInTx refuses, in two reads
// however much Work there is.
func heldKeysInTx(tx storage.Tx) (map[string]bool, error) {
	held := map[string]bool{}
	for _, namespace := range []string{holdNamespace, terminalNamespace} {
		rows, err := tx.List(namespace, "")
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			held[row.Key] = true
		}
	}
	return held, nil
}

type operatorPayload struct {
	Reason     string          `json:"reason,omitempty"`
	Revision   domain.Revision `json:"revision"`
	Binding    string          `json:"binding,omitempty"`
	Previous   []string        `json:"previous,omitempty"`
	Generation string          `json:"generation,omitempty"`
	Sources    []string        `json:"sources,omitempty"`
	AheadOf    int             `json:"ahead_of,omitempty"`
}

func operatorData(schema string, p operatorPayload) domain.Payload {
	b, _ := json.Marshal(p)
	return domain.Payload{Schema: schema, Data: b}
}

// controlEvent accepts a core.manual.* control Event addressed to Work and
// marks it routed as control, so it never becomes runnable input.
func (c *Control) controlEvent(ctx context.Context, tx storage.Tx, w domain.Work, delivery, typ string, data domain.Payload) (domain.ID, error) {
	accepted, _, err := c.acceptInTx(ctx, tx, w.ScopeID, ManualEvent{WorkID: w.ID, DeliveryID: delivery, Data: data}, typ)
	if err != nil {
		return "", err
	}
	return accepted.Event.ID, tx.MarkRouted(accepted.Event.ID, "", "control")
}

// noLiveAttempt refuses Work with a pending or running attempt; parked
// attempts are allowed only when allowParked.
func noLiveAttempt(tx storage.Tx, work domain.ID, allowParked bool) error {
	x, err := unfinishedAttemptInTx(tx, work)
	if err != nil || x == nil || allowParked && x.State == domain.ExecutionParked {
		return err
	}
	return ErrNotEligible
}

// Rebind changes the binding of ready Work's queued input (and of its retry
// state) to another enabled binding of the Work's scope. It is the explicit
// repair for input whose pinned binding a reload removed or disabled. Only
// ready Work with no live or parked attempt may be rebound; Work never moves
// scope. The control Event records the binding, the previous bindings and the
// scheduler's current configuration generation.
//
// Work held at a usage limit, for an outage or for a secret is rebound to carry
// on elsewhere, so its hold ends with the move and it starts: the new binding's
// account and secrets are asked about as its own. A parked attempt of it that was
// about to resume ends, and what woke it starts the first attempt on the new
// binding.
func (c *Control) Rebind(ctx context.Context, workID domain.ID, expected domain.Revision, binding, reason, key string) (event domain.ID, err error) {
	if !validDelivery(key) || binding == "" {
		return "", storage.ErrInvalid
	}
	delivery := "rebind/" + key
	err = c.transact(ctx, func(tx storage.Tx) error {
		if old, dup, e := prior(tx, delivery); e != nil || dup {
			if e == nil && old.Event.WorkID != workID {
				return storage.ErrConflict
			}
			event = old.Event.ID
			return e
		}
		w, e := tx.Work(workID)
		if e != nil {
			return e
		}
		acted, ok := ActOnRevision(w.Revision, expected)
		if !ok {
			return ErrRevision
		}
		if w.State != domain.WorkReady {
			return storage.ErrConflict
		}
		h, held, e := HoldInTx(tx, w.ID)
		if e != nil {
			return e
		}
		carriesOn := held && h.movesOn()
		if e = noLiveAttempt(tx, w.ID, carriesOn); e != nil {
			return e
		}
		if _, e = effectiveBinding(tx, w.ScopeID, binding); e != nil {
			return boundInput(e)
		}
		inputs, e := pendingInputs(tx, w.ID)
		if e != nil {
			return e
		}
		seen := map[string]bool{}
		var previous []string
		for _, in := range inputs {
			if !seen[in.Binding] {
				seen[in.Binding] = true
				previous = append(previous, in.Binding)
			}
		}
		event, e = c.controlEvent(ctx, tx, w, delivery, "core.manual.rebind", operatorData("core.manual.rebind.v1", operatorPayload{Reason: reason, Revision: acted, Binding: binding, Previous: previous, Generation: c.scheduler.options.Generation}))
		if e != nil {
			return e
		}
		for _, in := range inputs {
			in.Binding = binding
			if e = putJSON(tx, queueNamespace, queueKey(w.ID, in.Sequence), in); e != nil {
				return e
			}
		}
		after := rebound{Binding: binding}
		if latest, er := latestAttemptInTx(tx, w.ID); er != nil {
			return er
		} else if latest != nil {
			after.After = latest.Attempt
		}
		if e = putJSON(tx, rebindNamespace, identity(string(w.ID)), after); e != nil {
			return e
		}
		if state, er := retryState(tx, w.ID); er == nil {
			state.Binding = binding
			if e = putJSON(tx, retryNamespace, identity(string(w.ID)), state); e != nil {
				return e
			}
		} else if !errors.Is(er, storage.ErrNotFound) {
			return er
		}
		if carriesOn {
			if e = retireParkedInTx(tx, w.ID, event); e != nil {
				return e
			}
			_, e = h.endInTx(tx, c.now(), w, "Moved to "+binding+".")
			return e
		}
		// Advance the revision so a concurrent control sees the change.
		return tx.PutWork(w, w.Revision)
	})
	return
}

// retireParkedInTx ends ready work's parked attempt, which moved carries on
// from in a new one. Its wait is over already, or the Work wouldn't be ready,
// and what ended that is queued.
func retireParkedInTx(tx storage.Tx, work, moved domain.ID) error {
	x, err := unfinishedAttemptInTx(tx, work)
	if err != nil {
		return err
	}
	if x != nil && x.State == domain.ExecutionParked {
		x.State, x.Outcome = domain.ExecutionCancelled, nil
		if err = tx.PutExecution(*x, x.Revision); err != nil {
			return err
		}
		state, err := attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		state.LaunchState, state.Declaration, state.Excluded, state.InterruptEventID = "cancelled", nil, true, moved
		if err = putAttemptState(tx, state); err != nil {
			return err
		}
	}
	return tx.Delete(wakeReadyNamespace, identity(string(work)))
}

// HoldWork places an operator scheduling hold on nonterminal Work that has
// no pending or running attempt (a parked attempt stays parked and cannot
// resume while held).
func (c *Control) HoldWork(ctx context.Context, workID domain.ID, expected domain.Revision, reason, key string) (event domain.ID, err error) {
	if !validDelivery(key) {
		return "", storage.ErrInvalid
	}
	delivery := "hold/" + key
	err = c.transact(ctx, func(tx storage.Tx) error {
		if old, dup, e := prior(tx, delivery); e != nil || dup {
			if e == nil && old.Event.WorkID != workID {
				return storage.ErrConflict
			}
			event = old.Event.ID
			return e
		}
		w, e := tx.Work(workID)
		if e != nil {
			return e
		}
		acted, ok := ActOnRevision(w.Revision, expected)
		if !ok {
			return ErrRevision
		}
		if w.State.Terminal() || w.State == domain.WorkRunning {
			return storage.ErrConflict
		}
		if h, held, e := HoldInTx(tx, w.ID); e != nil {
			return e
		} else if held {
			// One that ends by itself gives way to this one, which must not.
			if ended, e := h.endInTx(tx, c.now(), w, "An operator holds it now."); e != nil {
				return e
			} else if !ended {
				return ErrHeld
			}
			if w, e = tx.Work(workID); e != nil {
				return e
			}
		}
		if e = noLiveAttempt(tx, w.ID, true); e != nil {
			return e
		}
		event, e = c.controlEvent(ctx, tx, w, delivery, "core.manual.hold", operatorData("core.manual.hold.v1", operatorPayload{Reason: reason, Revision: acted}))
		if e != nil {
			return e
		}
		if e = putJSON(tx, holdNamespace, identity(string(w.ID)), Hold{EventID: event, Reason: reason, At: c.now().UTC()}); e != nil {
			return e
		}
		return tx.PutWork(w, w.Revision)
	})
	return
}

// ClearContinuity discards what the Work's executor keeps for it between
// attempts, through clear, and records it as core.manual.clear_continuity,
// so the Work's history says why its next attempt starts as a first one.
// Work with a pending or running attempt is refused. clear must be safe to
// repeat: it runs outside a transaction and before the Event commits, so a
// request that failed in between runs it again.
func (c *Control) ClearContinuity(ctx context.Context, workID domain.ID, expected domain.Revision, reason, key string, clear func(context.Context) error) (event domain.ID, err error) {
	if !validDelivery(key) {
		return "", storage.ErrInvalid
	}
	delivery := "clear-continuity/" + key
	repeated := false
	if err = c.transact(ctx, func(tx storage.Tx) error {
		event = ""
		old, dup, e := prior(tx, delivery)
		repeated = dup
		if e != nil || dup {
			if e == nil && old.Event.WorkID != workID {
				return storage.ErrConflict
			}
			event = old.Event.ID
			return e
		}
		w, e := tx.Work(workID)
		if e != nil {
			return e
		}
		if _, ok := ActOnRevision(w.Revision, expected); !ok {
			return ErrRevision
		}
		return noLiveAttempt(tx, w.ID, true)
	}); err != nil || repeated {
		return event, err
	}
	if err = clear(ctx); err != nil {
		return "", err
	}
	err = c.transact(ctx, func(tx storage.Tx) error {
		// The clearing is done, so it is recorded whatever has happened to
		// the Work since: an attempt may have started, on nothing.
		event = ""
		old, dup, e := prior(tx, delivery)
		if e != nil || dup {
			// Another request may have taken the key while clear ran.
			if e == nil && old.Event.WorkID != workID {
				return storage.ErrConflict
			}
			event = old.Event.ID
			return e
		}
		w, e := tx.Work(workID)
		if e != nil {
			return e
		}
		event, e = c.controlEvent(ctx, tx, w, delivery, "core.manual.clear_continuity", operatorData("core.manual.clear_continuity.v1", operatorPayload{Reason: reason, Revision: w.Revision}))
		return e
	})
	return event, err
}

// Release is what ReleaseWork did: the Event that records it, and how much
// started Work the released Work now comes ahead of (passedByInTx).
type Release struct {
	EventID domain.ID
	AheadOf int
}

// ReleaseWork removes an operator hold; queued input then starts normally.
// New Work that waits for its scope's started Work (finish first) has no
// hold: releasing it lets its first attempt start past that. It keeps its
// place in the order of starts, by its oldest unread input, so it may take a
// slot started Work is waiting for: AheadOf says how much.
func (c *Control) ReleaseWork(ctx context.Context, workID domain.ID, expected domain.Revision, reason, key string) (out Release, err error) {
	if !validDelivery(key) {
		return out, storage.ErrInvalid
	}
	delivery := "release/" + key
	var event domain.ID
	err = c.transact(ctx, func(tx storage.Tx) error {
		out = Release{}
		if old, dup, e := prior(tx, delivery); e != nil || dup {
			if e == nil && old.Event.WorkID != workID {
				return storage.ErrConflict
			}
			// The same request again answers as it did.
			var p operatorPayload
			if e == nil {
				e = json.Unmarshal(old.Event.Data.Data, &p)
			}
			out = Release{EventID: old.Event.ID, AheadOf: p.AheadOf}
			return e
		}
		w, e := tx.Work(workID)
		if e != nil {
			return e
		}
		acted, ok := ActOnRevision(w.Revision, expected)
		if !ok {
			return ErrRevision
		}
		h, held, e := HoldInTx(tx, w.ID)
		if e != nil {
			return e
		} else if !held {
			waits, e := c.scheduler.finishFirstWaitsInTx(tx, w)
			if e != nil {
				return e
			} else if !waits {
				return ErrHeld
			}
			ahead, e := c.scheduler.passedByInTx(tx, w)
			if e != nil {
				return e
			}
			event, e = c.controlEvent(ctx, tx, w, delivery, domain.EventManualRelease, operatorData("core.manual.release.v1", operatorPayload{Reason: reason, Revision: acted, AheadOf: ahead}))
			if e != nil {
				return e
			}
			out = Release{EventID: event, AheadOf: ahead}
			if e = passFinishFirstInTx(tx, w.ID, event); e != nil {
				return e
			}
			return tx.PutWork(w, w.Revision)
		} else if h.Kind == HoldKindGate {
			return ErrGateHold
		}
		if h.Kind == HoldKindBudget {
			if over, e := overPinnedInTx(tx, c.now(), c.scheduler.options.Budgets, w, h.Binding); e != nil {
				return e
			} else if over {
				return ErrBudgetPinned
			}
		}
		// A release under an open terminal would start an attempt on the
		// session the operator is typing into.
		if _, open, e := TerminalInTx(tx, w.ID); e != nil {
			return e
		} else if open {
			return ErrTerminalOpen
		}
		// Releasing an admission hold admits the Work now, past the
		// limit that held it, and past finish first, which would only make
		// the operator release it again.
		var past bool
		var ahead int
		if h.Kind == HoldKindAdmission {
			if past, e = c.scheduler.finishFirstWaitsInTx(tx, w); e != nil {
				return e
			}
			if past {
				if ahead, e = c.scheduler.passedByInTx(tx, w); e != nil {
					return e
				}
			}
		}
		event, e = c.controlEvent(ctx, tx, w, delivery, domain.EventManualRelease, operatorData("core.manual.release.v1", operatorPayload{Reason: reason, Revision: acted, AheadOf: ahead}))
		if e != nil {
			return e
		}
		out = Release{EventID: event, AheadOf: ahead}
		// Releasing a budget hold lets the next turn start past the limits
		// that held it; the one after is checked again.
		if h.Kind == HoldKindBudget {
			if e = passBudgetInTx(tx, w.ID, event); e != nil {
				return e
			}
		}
		if h.Kind == HoldKindAdmission {
			if e = admitInTx(tx, c.now(), w.ID, event); e != nil {
				return e
			}
			if past {
				if e = passFinishFirstInTx(tx, w.ID, event); e != nil {
					return e
				}
			}
		}
		// Releasing a usage-limit hold has the Work tried whatever the
		// limit says: only that tells whether it still stands.
		if h.Kind == HoldKindUsageLimit {
			if e = disarmLimitTimerInTx(tx, w.ID); e != nil {
				return e
			}
			if e = putJSON(tx, limitPassNamespace, identity(string(w.ID)), event); e != nil {
				return e
			}
		}
		// So has releasing an outage hold. The outage's own tries go on as
		// they were for the other Work held for it.
		if h.Kind == HoldKindOutage && h.Outage != nil {
			if e = putJSON(tx, outagePassNamespace, identity(string(w.ID)), h.Outage.Key); e != nil {
				return e
			}
		}
		if e = tx.Delete(holdNamespace, identity(string(w.ID))); e != nil {
			return e
		}
		if w.State.Terminal() {
			return nil
		}
		if e = tx.PutWork(w, w.Revision); e != nil {
			return e
		}
		// A wait the causal limits blocked held the Work; releasing it lets
		// that wait wake again (on what has already arrived, if anything).
		return resumeRefusedInTx(tx, c.now(), c.limits, w.ID, event)
	})
	return
}

// RequestReconcile accepts an operator core.manual.reconcile Event in the
// scope and makes every ingress source registered for that scope due now,
// except one that takes only pushes and so has nothing to scan.
// The scan itself is the normal asynchronous reconcile; the returned source
// names are those made due. A generation already under way when the request
// commits completes and leaves the source due, so a fresh generation always
// starts after the request.
func (c *Control) RequestReconcile(ctx context.Context, scopeID domain.ID, expected domain.Revision, key string) (event domain.ID, sources []string, err error) {
	if !validDelivery(key) || scopeID == "" {
		return "", nil, storage.ErrInvalid
	}
	delivery := "reconcile/" + key
	err = c.transact(ctx, func(tx storage.Tx) error {
		sources = nil
		if old, dup, e := prior(tx, delivery); e != nil || dup {
			if e != nil {
				return e
			}
			if s, er := scopeForEvent(tx, old); er != nil || s != scopeID {
				return storage.ErrConflict
			}
			event = old.Event.ID
			var p operatorPayload
			_ = json.Unmarshal(old.Event.Data.Data, &p)
			sources = p.Sources
			return nil
		}
		scope, e := tx.Scope(scopeID)
		if e != nil {
			return e
		}
		acted, ok := ActOnRevision(scope.Revision, expected)
		if !ok {
			return ErrRevision
		}
		rows, e := tx.List("core.ingress.registration", "")
		if e != nil {
			return e
		}
		now := c.now()
		var states []ingressState
		for _, row := range rows {
			var source extension.Source
			if e = getJSON(tx, "core.ingress.registration", row.Key, &source); e != nil {
				return e
			}
			if source.ScopeID != scopeID {
				continue
			}
			var state ingressState
			if e = getJSON(tx, sourceNamespace(source), "state", &state); e != nil {
				if errors.Is(e, storage.ErrNotFound) {
					continue
				}
				return e
			}
			if state.NextDue.IsZero() {
				continue // push only
			}
			sources = append(sources, state.Name)
			states = append(states, state)
		}
		accepted, _, e := c.acceptInTx(ctx, tx, scopeID, ManualEvent{DeliveryID: delivery, Data: operatorData("core.manual.reconcile.v1", operatorPayload{Revision: acted, Sources: sources})}, "core.manual.reconcile")
		if e != nil {
			return e
		}
		event = accepted.Event.ID
		if e = tx.MarkRouted(event, "", "control"); e != nil {
			return e
		}
		for _, state := range states {
			// Counting the request lets a scan already under way finish and
			// then run again, so the request sees state at least as new as
			// itself.
			state.Requests++
			if state.NextDue.After(now) {
				state.NextDue = now
			}
			if e = putJSON(tx, sourceNamespace(state.Source), "state", state); e != nil {
				return e
			}
		}
		return nil
	})
	return
}

// MaxAttaches bounds the attach containers an attempt's history keeps.
const MaxAttaches = 20

// RecordAttachInTx records an operator's attach container with the
// attempt it attached to, for history, before the container starts.
func RecordAttachInTx(tx storage.Tx, execution domain.ID, pin extension.ContainerPin) error {
	state, err := attemptState(tx, execution)
	if err != nil {
		return err
	}
	state.Attaches = append(state.Attaches, pin)
	if n := len(state.Attaches); n > MaxAttaches {
		state.Attaches = state.Attaches[n-MaxAttaches:]
	}
	return putAttemptState(tx, state)
}

// MaxLosses bounds the losses an attempt's history keeps, and
// maxLossSummary the length of what a provider says of each.
const (
	MaxLosses      = 20
	maxLossSummary = 500
)

// WorkspaceLoss is work that went with an attempt's resource, and when the
// host learned of it.
type WorkspaceLoss struct {
	At              time.Time
	Ref, Site       string
	Reason, Summary string
}

// SiteProvider is a resource provider and a site it was given.
type SiteProvider struct{ Provider, Site string }

// ServedAtSiteInTx records that the host gives an attempt a resource
// provider at a site, before the provider makes anything there.
func ServedAtSiteInTx(tx storage.Tx, execution domain.ID, by SiteProvider) error {
	state, err := attemptState(tx, execution)
	if err != nil || slices.Contains(state.Served, by) {
		return err
	}
	state.Served = append(state.Served, by)
	if n := len(state.Served); n > MaxLosses {
		state.Served = state.Served[n-MaxLosses:]
	}
	return putAttemptState(tx, state)
}

// RecordLossInTx records what an attempt lost with its resource's site, for
// history, on the word of provider. A loss whose owner names another Work
// or scope than the attempt's, or that comes from a provider the attempt
// didn't have at that site, is storage.ErrNotFound: a provider can't write
// on a run it never served. bound is the provider the attempt's binding
// names, which answers for an attempt with no record of the ones it had
// (one from before the host kept it).
func RecordLossInTx(tx storage.Tx, now time.Time, provider string, loss extension.ResourceLoss, bound string) error {
	state, err := attemptState(tx, loss.Owner.ExecutionID)
	if err != nil {
		return err
	}
	if state.WorkID != loss.Owner.WorkID || state.ScopeID != loss.Owner.ScopeID {
		return storage.ErrNotFound
	}
	if len(state.Served) == 0 {
		if provider == "" || bound != provider {
			return storage.ErrNotFound
		}
	} else if !slices.Contains(state.Served, SiteProvider{Provider: provider, Site: loss.Site}) {
		return storage.ErrNotFound
	}
	state.Losses = append(state.Losses, WorkspaceLoss{At: now.UTC(), Ref: loss.Ref, Site: loss.Site, Reason: loss.Reason, Summary: extension.Clip(loss.Summary, maxLossSummary)})
	if n := len(state.Losses); n > MaxLosses {
		state.Losses = state.Losses[n-MaxLosses:]
	}
	return putAttemptState(tx, state)
}

// AttemptStateInTx exposes an attempt's trusted scheduling record (executor
// registration, binding and generation) to composition and management.
func AttemptStateInTx(tx storage.Tx, execution domain.ID) (AttemptState, error) {
	return attemptState(tx, execution)
}

// ErrInterruptUnsupported reports that the running attempt's executor does
// not advertise interrupt, so an operator's interrupt is refused rather
// than turned into a cancel.
var ErrInterruptUnsupported = errors.New("the running attempt's executor does not support interrupt")

// InterruptWork stops running Work's current attempt without ending the
// Work, through the same interrupt dispatch a route with policy interrupt
// uses. It commits a core.manual.interrupt control Event and an interrupt
// intent against the running attempt and its lease epoch; dispatch fences
// the attempt (cancelled, with the Event recorded as its InterruptEventID),
// leaves the Work ready with its queued input kept, and calls the
// executor's Interrupt. The next attempt starts with that input; with none
// queued, the Work stays ready for its next input. It fails closed: Work
// whose running attempt was not pinned with interrupt, or whose executor
// does not implement it, is refused with ErrInterruptUnsupported, and a
// failed dispatch never takes the binding's control_error_fallback.
// Replaying the same key returns the original Event and attempt.
func (c *Control) InterruptWork(ctx context.Context, workID domain.ID, expected domain.Revision, reason, key string) (event, execution domain.ID, err error) {
	if !validDelivery(key) {
		return "", "", storage.ErrInvalid
	}
	delivery := "interrupt/" + key
	var intentID string
	err = c.transact(ctx, func(tx storage.Tx) error {
		intentID = ""
		if old, dup, e := prior(tx, delivery); e != nil || dup {
			if e != nil {
				return e
			}
			if old.Event.WorkID != workID {
				return storage.ErrConflict
			}
			var p controlPayload
			_ = json.Unmarshal(old.Event.Data.Data, &p)
			event, execution = old.Event.ID, p.ExecutionID
			return nil
		}
		w, e := tx.Work(workID)
		if e != nil {
			return e
		}
		acted, ok := ActOnRevision(w.Revision, expected)
		if !ok {
			return ErrRevision
		}
		if w.State != domain.WorkRunning {
			return storage.ErrConflict
		}
		target, e := unfinishedAttemptInTx(tx, w.ID)
		if e != nil {
			return e
		}
		if target == nil || target.State != domain.ExecutionRunning {
			return storage.ErrConflict
		}
		attempt, e := attemptState(tx, target.ID)
		if errors.Is(e, storage.ErrNotFound) {
			return storage.ErrConflict
		} else if e != nil {
			return e
		}
		executor, e := c.scheduler.executorFor(attempt)
		if e != nil {
			return ErrInterruptUnsupported
		}
		if _, ok := executor.(extension.InterruptExecutor); !ok || !attempt.Capabilities.Interrupt {
			return ErrInterruptUnsupported
		}
		accepted, _, e := c.acceptInTx(ctx, tx, w.ScopeID, ManualEvent{WorkID: w.ID, DeliveryID: delivery, Data: controlData("core.manual.interrupt.v1", reason, target.ID, acted)}, "core.manual.interrupt")
		if e != nil {
			return e
		}
		event, execution = accepted.Event.ID, target.ID
		if e = tx.MarkRouted(event, "", "control"); e != nil {
			return e
		}
		intent := ControlIntent{ID: identity(string(event), string(target.ID), fmt.Sprint(target.Lease.Epoch), "interrupt"), EventID: event, WorkID: w.ID, ExecutionID: target.ID, Epoch: target.Lease.Epoch, Policy: "interrupt", Binding: target.ExecutorBinding, Operator: true}
		intentID = intent.ID
		return putJSON(tx, intentNamespace, intent.ID, intent)
	})
	if err == nil && intentID != "" {
		// Dispatch now rather than on the host's next pass; a failure
		// leaves the intent for that pass, and a fenced attempt is stopped
		// by its holder either way.
		_ = c.scheduler.DispatchControl(ctx, intentID)
	}
	return
}
