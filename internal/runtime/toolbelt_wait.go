package runtime

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// declareTranslatedWait applies an extension wait translation. The handler
// runs outside storage after the fenced authority check; its plan is then
// declared under the fence exactly like the builtin wait, so it releases
// authority immediately and registers only when the trusted host observes the
// segment finish or suspend. Dependencies become subscription requests on the
// planned Wait, installed after registration with their own backscan.
//
// The wait of a call to extension.AcquireResource is also the Work's ask for
// its resource. It is the operation called, which the call was authorized for,
// that says so, and nothing in the plan: no other operation, and no gate, can
// have a resource made.
func (t *Toolbelt) declareTranslatedWait(ctx context.Context, record tokenRecord, digest, owner string, op extension.Operation, a extension.Authority, input domain.Payload) (out extension.ToolResult, err error) {
	plan, err := op.Wait(ctx, a, input)
	if err != nil {
		return out, err
	}
	return t.declarePlan(ctx, record, digest, owner, a, plan, op.Name == extension.AcquireResource)
}

// declarePlan declares a wait plan owner made (a translated wait, or a
// gate parking a call) under the fence. asks says that it is also the Work's
// ask for its resource, recorded with it.
func (t *Toolbelt) declarePlan(ctx context.Context, record tokenRecord, digest, owner string, a extension.Authority, plan extension.WaitPlan, asks bool) (out extension.ToolResult, err error) {
	seen := map[string]bool{}
	for _, d := range plan.Dependencies {
		if d.ID == "" || len(d.ID) > 256 || seen[d.ID] || d.SourceKey.Source == "" || d.SourceKey.ExternalID == "" || !validType(d.AliasType) || strings.HasPrefix(d.AliasType, "core.") || len(d.Label) > 200 {
			return out, extension.ErrInvalid
		}
		seen[d.ID] = true
		for _, typ := range d.Types {
			if !validType(typ) {
				return out, extension.ErrInvalid
			}
		}
		if d.SourceScopeID != "" && d.SourceScopeID != a.ScopeID {
			if t.options.AuthorizeAlias == nil {
				return out, extension.ErrUnauthorized
			}
			if e := t.options.AuthorizeAlias(ctx, AliasAuthorization{SourceScopeID: d.SourceScopeID, TargetScopeID: a.ScopeID, Generation: record.Generation}); e != nil {
				return out, extension.ErrUnauthorized
			}
		}
	}
	takenIn := t.takenIn(ctx, a.ExecutionID)
	ref := a.Lease
	now := t.now()
	var refusal error
	err = t.store.Transact(ctx, storage.Guard{Now: now, Lease: &ref}, func(tx storage.Tx) error {
		refusal = nil
		_, x, w, state, e := t.authorizedInTx(tx, digest)
		if e != nil {
			return e
		}
		trigger, e := executionTriggerInTx(tx, x)
		if e != nil {
			return e
		}
		request := plan.Wait
		if len(plan.Dependencies) > 0 && len(request.Match.Keys) == 0 {
			// Aliases arrive on one dependent-owned key; waiting on every key
			// the Work owns keeps own-key input (comments, checks) eligible too.
			request.Match.Keys = append([]domain.CorrelationKey(nil), w.CorrelationKeys...)
		}
		decl, e := t.declareWaitInTx(tx, x, w, state, trigger, request, now)
		if e != nil {
			return e
		}
		// The declaring operation's extension owns the Wait: it alone may
		// say how the wait is going (SetWaitProgressInTx).
		decl.Wait.Owner = owner
		latest, er := tx.LatestSequence()
		if er != nil {
			return er
		}
		for _, d := range plan.Dependencies {
			if len(decl.Wait.Match.Types) > 0 && !contains(decl.Wait.Match.Types, d.AliasType) {
				return extension.ErrInvalid
			}
			scope := d.SourceScopeID
			if scope == "" {
				scope = w.ScopeID
			}
			sub := SubscriptionRequest{Namespace: owner, ID: string(decl.Wait.ID) + "/" + d.ID, WaitID: decl.Wait.ID, SourceScopeID: scope,
				SourceKey: d.SourceKey, Types: append([]string(nil), d.Types...), TargetKey: decl.Wait.Match.Keys[0], AliasType: d.AliasType,
				Label: d.Label}
			if d.Filter.Schema != "" || len(d.Filter.Data) > 0 {
				filter := d.Filter
				sub.Filter = &filter
			}
			if d.FromNow {
				sub.After = latest
			}
			decl.Subscriptions = append(decl.Subscriptions, sub)
		}
		if asks {
			if e = t.askedInTx(tx, w, decl.Wait, trigger, now); errors.Is(e, ErrCausalRejected) {
				// Nothing would wake the run, so it isn't parked.
				refusal = e
				return nil
			} else if e != nil {
				return e
			}
		}
		decl.TakenIn = takenIn
		state.Declaration = decl
		if e = putAttemptState(tx, state); e != nil {
			return e
		}
		planned := *decl.Wait
		out.Wait = &planned
		return nil
	})
	if err = errors.Join(err, refusal); err != nil {
		return extension.ToolResult{}, err
	}
	out.Output = plan.Output
	return out, nil
}

// askedInTx accepts the Event of a Work's asking for its resource and records
// the ask. The Event is the Work's, not its execution's, so it wakes the wait
// declared with it once that registers. No route decides it, and it is never
// input to the turn that asked. Should that turn end without parking, the ask
// stands, and the Work's next launch settles it.
func (t *Toolbelt) askedInTx(tx storage.Tx, w domain.Work, wait *domain.Wait, trigger domain.ID, now time.Time) error {
	key := wait.Match.Keys[0]
	id := domain.ID("resource-asked/" + identity(string(wait.ID)))
	accepted, _, err := AcceptDerivedInTx(tx, now, t.options.CausalLimits, w.ScopeID, trigger, domain.Event{ID: id, Type: domain.TypeResourceAsked, Source: "core.resource", DeliveryID: string(id),
		CorrelationKey: &key, WorkID: w.ID, OccurredAt: now, ReceivedAt: now})
	if err != nil {
		return err
	}
	if !accepted.Routed {
		if err = tx.MarkRouted(accepted.Event.ID, w.ID, "asked"); err != nil {
			return err
		}
	}
	return AskResourceInTx(tx, w.ID, now)
}

// gate asks every registered gate but the operation owner's, in
// registration-name order, whether the call may proceed. It returns the
// first gate's plan to park the caller, with the gate's name, or its
// refusal wrapped in extension.GateRefusal. A gate that panics refuses.
func (t *Toolbelt) gate(ctx context.Context, owner string, call extension.GateCall, a extension.Authority) (*extension.WaitPlan, string, error) {
	t.mu.RLock()
	names := make([]string, 0, len(t.gates))
	gates := make(map[string]extension.Gate, len(t.gates))
	for name, g := range t.gates {
		if name != owner {
			names = append(names, name)
			gates[name] = g
		}
	}
	t.mu.RUnlock()
	sort.Strings(names)
	for _, name := range names {
		plan, err := callGate(ctx, gates[name], a, call)
		if err != nil {
			return nil, name, &extension.GateRefusal{Gate: name, Err: err}
		}
		if plan != nil {
			return plan, name, nil
		}
	}
	return nil, "", nil
}

func callGate(ctx context.Context, g extension.Gate, a extension.Authority, call extension.GateCall) (plan *extension.WaitPlan, err error) {
	defer func() {
		if recover() != nil {
			plan, err = nil, &extension.OperationError{Code: "gate_failed", Message: "the host could not decide whether this call may proceed, so it was refused"}
		}
	}()
	a.Operations = append([]string(nil), a.Operations...)
	a.EventTypes = append([]string(nil), a.EventTypes...)
	return g(ctx, a, call)
}

// AdmitStart asks every registered start gate, in registration-name order,
// whether Work's first attempt may start. It returns the first hold with
// the name of the gate that placed it, or the first gate's error (a gate
// that panics errs). Nil, "" and nil lets the start through.
func (t *Toolbelt) AdmitStart(ctx context.Context, call extension.StartCall) (*extension.StartHold, string, error) {
	t.mu.RLock()
	names := make([]string, 0, len(t.startGates))
	gates := make(map[string]extension.StartGate, len(t.startGates))
	for name, g := range t.startGates {
		names = append(names, name)
		gates[name] = g
	}
	t.mu.RUnlock()
	sort.Strings(names)
	for _, name := range names {
		hold, err := callStartGate(ctx, gates[name], call)
		if err != nil {
			return nil, name, err
		}
		if hold != nil {
			return hold, name, nil
		}
	}
	return nil, "", nil
}

// StartGated reports whether any start gate is registered.
func (t *Toolbelt) StartGated() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.startGates) > 0
}

func callStartGate(ctx context.Context, g extension.StartGate, call extension.StartCall) (hold *extension.StartHold, err error) {
	defer func() {
		if recover() != nil {
			hold, err = nil, errors.New("start gate panicked")
		}
	}()
	return g(ctx, call)
}
