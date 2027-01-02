package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Work left behind by its source.
//
// An entry can move to another scope, and its source with it. Work can't, so
// unfinished Work the source started in the old scope would wait for ever: its
// item's news goes to a scope the Work isn't in (workElsewhere). Giving it the
// news anyway wouldn't help. Its scope no longer has the entry its agent reads
// and answers through, and lending it the new scope's would give the Work
// authority its own scope doesn't have. So it is ended, with the reason on it,
// and the entry says so where the item is.
//
// Only Work that came from the source is ended. Work another source started
// that also hears from this one, because its agent follows an item here too,
// still has the item it was made for, and goes on. So does a push-only source's
// Work: all it loses is a later delivery, and its agent never answered through
// the source. Both are told instead (unheard.go).

// WorkLeftBehind is unfinished Work that no longer hears from a source, whose
// entry moved to another scope.
type WorkLeftBehind struct {
	WorkID, ScopeID domain.ID
	// Source is the namespace of the source: the one it came from when it is
	// ended, and one it also followed something of when it goes on.
	Source string
	// GoesOn says that the Work isn't ended, only told.
	GoesOn bool
}

// leftBehindInTx lists the unfinished Work that came from the source with
// source's namespace and is in another scope than source. The source must have
// given that scope an Event of the Work's item: Work keyed to an item its
// scope never heard of was made so on purpose, and no move left it there.
//
// A push-only source has none. Its Work follows no item that could be read
// again, a sender is told of a delivery that is refused (Deliver), and a job's
// Work stands for the job, which stays in its scope for good.
func leftBehindInTx(tx storage.Tx, source extension.Source) ([]domain.Work, error) {
	var state ingressState
	err := getJSON(tx, sourceNamespace(source), "state", &state)
	if errors.Is(err, storage.ErrNotFound) || err == nil && state.NextDue.IsZero() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	works, err := tx.QueryWorks(storage.WorkQuery{Sources: []string{source.Namespace}, States: storage.LiveWorkStates})
	if err != nil {
		return nil, err
	}
	var left []domain.Work
	for _, w := range works {
		if w.ScopeID == source.ScopeID {
			continue
		}
		key, ok := domain.SubjectKey(w.CorrelationKeys)
		if !ok {
			continue
		}
		heard, err := heardInTx(tx, source.Namespace, key, w.ScopeID)
		if err != nil {
			return nil, err
		}
		if heard {
			left = append(left, w)
		}
	}
	return left, nil
}

// heardInTx reports whether an Event the source sent on key was accepted into
// scope. Unfinished Work's Events are never archived, so the live log has it.
func heardInTx(tx storage.Tx, namespace string, key domain.CorrelationKey, scope domain.ID) (bool, error) {
	const page = 100
	for after := uint64(0); ; {
		events, err := tx.CorrelationEvents(key, after, page)
		if err != nil {
			return false, err
		}
		for _, a := range events {
			after = a.Sequence
			if a.Event.Source != namespace {
				continue
			}
			in, err := acceptedScope(tx, a)
			if err != nil {
				return false, err
			}
			if in == scope {
				return true, nil
			}
		}
		if len(events) < page {
			return false, nil
		}
	}
}

// endLeftBehindInTx ends the Work source left behind (leftBehindInTx), each
// with a domain.TypeSourceMoved Event in its own scope that says why.
func endLeftBehindInTx(tx storage.Tx, now time.Time, source extension.Source) ([]WorkLeftBehind, error) {
	left, err := leftBehindInTx(tx, source)
	if err != nil {
		return nil, err
	}
	var ended []WorkLeftBehind
	for _, w := range left {
		data, err := json.Marshal(domain.SourceMoved{Source: source.Namespace,
			Reason: fmt.Sprintf("The entry that reads %s moved to another scope, so nothing that happens there would reach this Work any more, and its agent couldn't answer.", source.Namespace)})
		if err != nil {
			return nil, err
		}
		accepted, added, err := AcceptInTx(tx, w.ScopeID, domain.Event{ID: domain.ID("source-moved/" + identity(string(w.ID))), Type: domain.TypeSourceMoved, Source: domain.LineageSource,
			DeliveryID: "source-moved/" + string(w.ID), WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: domain.SchemaSourceMoved, Data: data}})
		if err != nil {
			return nil, err
		}
		if !added {
			// Only this ends Work so, and unfinished Work hasn't been.
			return nil, storage.ErrConflict
		}
		if err = tx.MarkRouted(accepted.Event.ID, "", "control"); err != nil {
			return nil, err
		}
		if err = cancelWorkInTx(tx, now, CausalLimits{}, w.ID); err != nil {
			return nil, err
		}
		ended = append(ended, WorkLeftBehind{WorkID: w.ID, ScopeID: w.ScopeID, Source: source.Namespace})
	}
	return ended, nil
}

// WouldLeaveBehind lists the Work that registering sources, each a namespace in
// the scope a configuration would give it, would end, or would tell that it no
// longer hears from one (GoesOn). Work that one source's move ends is listed as
// that alone.
func WouldLeaveBehind(ctx context.Context, store storage.Store, now time.Time, sources []extension.Source) ([]WorkLeftBehind, error) {
	var out []WorkLeftBehind
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		out = nil
		ended := map[domain.ID]bool{}
		for _, source := range sources {
			left, err := leftBehindInTx(tx, source)
			if err != nil {
				return err
			}
			for _, w := range left {
				ended[w.ID] = true
				out = append(out, WorkLeftBehind{WorkID: w.ID, ScopeID: w.ScopeID, Source: source.Namespace})
			}
		}
		for _, source := range sources {
			from, err := sourceScopeInTx(tx, source)
			if err != nil {
				return err
			}
			untold, _, err := untoldInTx(tx, source, from)
			if err != nil {
				return err
			}
			for _, f := range untold {
				if !ended[f.work.ID] {
					out = append(out, WorkLeftBehind{WorkID: f.work.ID, ScopeID: f.work.ScopeID, Source: source.Namespace, GoesOn: true})
				}
			}
		}
		return nil
	})
	return out, err
}
