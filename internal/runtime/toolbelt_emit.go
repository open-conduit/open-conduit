package runtime

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// translatedEmit applies an extension emit translation (03-08). The handler
// runs outside storage after the fenced authority check; its Event is then
// accepted under the fence exactly like the builtin emit: a family the same
// registration declared and the token allows, trusted execution source and
// trigger causation, and AcceptDerivedInTx's chain-depth and per-chain rate
// limits. The registration's own records join that transaction. Nothing in
// the plan can select a root, another Work's identity or a namespace the
// registration does not own; a plan may cite one of the registration's own
// Events in the scope as its cause (05-03), which the trigger still floors.
func (t *Toolbelt) translatedEmit(ctx context.Context, digest, owner string, op extension.Operation, a extension.Authority, input domain.Payload, replayKey, hash string) (out extension.ToolResult, err error) {
	plan, err := op.Emit(ctx, a, input)
	if err != nil {
		return out, extensionError{err}
	}
	ev := plan.Event
	t.mu.RLock()
	family := t.events[ev.Type]
	t.mu.RUnlock()
	if family == "" || family != owner || !contains(a.EventTypes, ev.Type) {
		return out, extension.ErrUndeclared
	}
	if ev.ID != "" || ev.Source != "" || ev.CausationID != "" || ev.WorkID != "" || ev.ExecutionID != "" || !ev.ReceivedAt.IsZero() {
		return out, extension.ErrUnauthorized
	}
	if ev.DeliveryID == "" || len(ev.DeliveryID) > 256 || strings.HasPrefix(ev.Type, "core.") {
		return out, extension.ErrInvalid
	}
	if k := ev.CorrelationKey; k != nil && (k.Source == "" || k.ExternalID == "") {
		return out, extension.ErrInvalid
	}
	if len(plan.Once) > extension.MaxOnce {
		return out, extension.ErrInvalid
	}
	ref := a.Lease
	now := t.now()
	var refusal error
	// Commit is pure and deterministic, so a rerun of the transaction over
	// the same emission reuses its answer rather than asking again: for an
	// out-of-process extension each ask is an emit.commit call.
	var asked *extension.Emitted
	var answer extension.EmitCommit
	err = t.store.Transact(ctx, storage.Guard{Now: now, Lease: &ref}, func(tx storage.Tx) error {
		out, refusal = extension.ToolResult{}, nil
		_, x, w, _, e := t.authorizedInTx(tx, digest)
		if e != nil {
			return e
		}
		replay, e := t.replayInTx(tx, replayKey, hash)
		if e != nil || replay != nil {
			if replay != nil {
				out = replay.Result
			}
			return e
		}
		trigger, e := executionTriggerInTx(tx, x)
		if e != nil {
			return e
		}
		e2 := ev
		if ev.CorrelationKey != nil {
			k := *ev.CorrelationKey
			e2.CorrelationKey = &k
		}
		if e2.CorrelationKey == nil || containsKey(w, *e2.CorrelationKey) {
			e2.WorkID, e2.ExecutionID = w.ID, x.ID
		} else if !ownedNamespace(e2.CorrelationKey.Source, owner, "/") {
			return extension.ErrUnauthorized
		}
		e2.Source = "execution/" + string(x.ID)
		e2.ID = domain.ID("emit/" + identity(string(x.ID), e2.DeliveryID))
		e2.ReceivedAt = now
		if e2.OccurredAt.IsZero() {
			e2.OccurredAt = now
		}
		// A cited cause (05-03) must be one of the registration's own Events
		// in this scope; the trigger then floors the chain position.
		parent, floor := trigger, domain.ID("")
		if plan.Cause != "" && plan.Cause != trigger {
			cause, er := tx.Event(plan.Cause)
			if errors.Is(er, storage.ErrNotFound) {
				return extension.ErrUnauthorized
			}
			if er != nil {
				return er
			}
			scope, er := scopeForEvent(tx, cause)
			if er != nil {
				return er
			}
			if k := cause.Event.CorrelationKey; scope != w.ScopeID || k == nil || !ownedNamespace(k.Source, owner, "/") {
				return extension.ErrUnauthorized
			}
			parent, floor = plan.Cause, trigger
		}
		// Once: the registration's at-most-once emission per scope, across
		// executions, checked before any budget is spent. A repeat with the
		// same Event is the first one again; a different Event is refused.
		var accepted domain.AcceptedEvent
		var added bool
		var er error
		onceKey := ""
		if plan.Once != "" {
			onceKey = identity(owner, string(w.ScopeID), plan.Once)
			first, ge := tx.Get(onceNamespace, onceKey)
			switch {
			case ge == nil:
				if accepted, er = tx.Event(domain.ID(first)); er != nil {
					return er
				}
				if !sameEmission(accepted.Event, e2) {
					refusal = ErrOnceConflict
					return nil
				}
			case !errors.Is(ge, storage.ErrNotFound):
				return ge
			}
		}
		if accepted.Event.ID == "" {
			accepted, added, er = acceptCausalInTx(tx, now, t.options.CausalLimits, w.ScopeID, parent, floor, causedStep, e2)
			if errors.Is(er, ErrCausalRejected) {
				refusal = er
				return nil
			}
			if er != nil {
				return er
			}
			if onceKey != "" && added {
				if er = tx.Put(onceNamespace, onceKey, []byte(accepted.Event.ID)); er != nil {
					return er
				}
			}
		}
		var info CausalInfo
		if er = getJSON(tx, causalNamespace, causalKey(accepted.Event.ID), &info); er != nil && !errors.Is(er, storage.ErrNotFound) {
			return er
		}
		// A plan without Commit accepts its Event and writes nothing.
		var commit extension.EmitCommit
		if plan.Commit != nil {
			em := extension.Emitted{Event: accepted, Added: added, Root: info.Root, Depth: info.Depth}
			if asked == nil || !reflect.DeepEqual(*asked, em) {
				if answer, er = plan.Commit(em); er != nil {
					return extensionError{er}
				}
				asked = &em
			}
			commit = answer
		}
		for _, r := range commit.Records {
			if !ownedNamespace(r.Namespace, owner, ".") || r.Key == "" || len(r.Key) > 512 {
				return extension.ErrUnauthorized
			}
		}
		if added {
			for _, r := range commit.Records {
				if er = tx.Put(r.Namespace, r.Key, r.Value); er != nil {
					return er
				}
			}
		}
		out.Event, out.Output = &accepted, commit.Output
		if replayKey != "" {
			return putJSON(tx, requestNamespace, replayKey, toolbeltReplay{Hash: hash, Result: out, Execution: a.ExecutionID, At: t.now()})
		}
		return nil
	})
	if err == nil && refusal != nil {
		// The refusal diagnostic committed without any associated effects.
		return extension.ToolResult{}, refusal
	}
	if err != nil {
		return extension.ToolResult{}, err
	}
	return out, nil
}

// onceNamespace records, per registration, scope and EmitPlan.Once, the
// Event first accepted under it.
const onceNamespace = "core.toolbelt.once"

// ErrOnceConflict refuses an emission whose Once was already used for a
// different Event (type, correlation key or payload).
var ErrOnceConflict = &extension.OperationError{Code: "once_conflict", Message: "this identity was already recorded with different content"}

// sameEmission reports whether a repeat under the same Once carries the
// Event first accepted under it.
func sameEmission(first, next domain.Event) bool {
	a, b := first.CorrelationKey, next.CorrelationKey
	if first.Type != next.Type || (a == nil) != (b == nil) || a != nil && *a != *b {
		return false
	}
	return first.Data.Schema == next.Data.Schema && bytes.Equal(first.Data.Data, next.Data.Data)
}

// ownedNamespace reports whether name is the registration's own name or lies
// beneath it after sep.
func ownedNamespace(name, owner, sep string) bool {
	return name == owner || strings.HasPrefix(name, owner+sep) && len(name) > len(owner)+len(sep)
}
