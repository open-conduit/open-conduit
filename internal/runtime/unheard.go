package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Work that goes on without a source it heard from.
//
// A source whose entry moved to another scope leaves more than the Work it
// started (leftbehind.go). Other Work in the old scope may own a key of the
// source's, as a chat thread whose agent opened an item there does, and Work
// in any scope may wait on one there. Its own item is still heard, so it isn't
// ended, but it must know that this news won't come: it may be waiting for just
// that, and so may whoever it answers to. It is told once
// (domain.TypeSourceUnheard), and again only if it heard from the source in
// between, because the entry moved back.

// unheardNamespace records which Work was told of each source, as
// identity(namespace)/identity(work).
const unheardNamespace = "core.ingress.unheard"

// unheardRecord is one Work told that it doesn't hear from a source.
type unheardRecord struct {
	WorkID domain.ID
	// Times counts how often it was told, so that each telling is an Event of
	// its own.
	Times int
	// Told is false once the Work heard from the source again.
	Told bool
}

// follower is unfinished Work that followed items of a source it doesn't hear
// from: the external IDs of the source's keys.
type follower struct {
	work   domain.Work
	items  []string
	record unheardRecord
}

// toldOfLoss reports whether e tells its Work that something didn't reach it
// (domain.TypeInputFailed), or won't (domain.TypeSourceUnheard).
func toldOfLoss(e domain.Event) bool {
	_, unheard := domain.SourceUnheardOf(e)
	return unheard || toldFailed(e)
}

// sourceScopeInTx is the scope the store has the source with source's
// namespace in, "" when it knows no such source.
func sourceScopeInTx(tx storage.Tx, source extension.Source) (domain.ID, error) {
	var state ingressState
	err := getJSON(tx, sourceNamespace(source), "state", &state)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	return state.Source.ScopeID, err
}

// followersInTx lists the unfinished Work that followed something of source
// where source no longer is, and isn't ended for it (leftBehindInTx). from is
// the scope source was in before.
//
// Work in another scope than source follows what it owns a key for, or the Work
// it succeeds did, if the source gave its scope news of it or was in its scope
// until now. Any other key was never heard there. In the same way, Work in any
// scope follows what it waits for in a scope that source has left.
func followersInTx(tx storage.Tx, source extension.Source, from domain.ID) ([]follower, error) {
	var state ingressState
	if err := getJSON(tx, sourceNamespace(source), "state", &state); errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	pushOnly := state.NextDue.IsZero()
	works, err := tx.QueryWorks(storage.WorkQuery{States: storage.LiveWorkStates})
	if err != nil {
		return nil, err
	}
	waited, err := waitedInTx(tx, source, from)
	if err != nil {
		return nil, err
	}
	var out []follower
	for _, w := range works {
		if subject, ok := domain.SubjectKey(w.CorrelationKeys); ok && subject.Source == source.Namespace && !pushOnly {
			continue
		}
		f := follower{work: w}
		if w.ScopeID != source.ScopeID {
			inherited, err := inheritedKeysInTx(tx, w)
			if err != nil {
				return nil, err
			}
			for _, key := range slices.Concat(w.CorrelationKeys, inherited) {
				if left, err := leftScopeInTx(tx, source, from, key, w.ScopeID); err != nil {
					return nil, err
				} else if left {
					f.items = append(f.items, key.ExternalID)
				}
			}
		}
		f.items = append(f.items, waited[w.ID]...)
		if len(f.items) > 0 {
			slices.Sort(f.items)
			f.items = slices.Compact(f.items)
			out = append(out, f)
		}
	}
	return out, nil
}

// leftScopeInTx reports whether key is one of source's whose news scope had, and
// doesn't any more: source was in scope until now (from), or gave it news of key
// before.
func leftScopeInTx(tx storage.Tx, source extension.Source, from domain.ID, key domain.CorrelationKey, scope domain.ID) (bool, error) {
	if key.Source != source.Namespace || scope == source.ScopeID {
		return false, nil
	}
	if scope == from {
		return true, nil
	}
	return heardInTx(tx, source.Namespace, key, scope)
}

// waitedInTx is what Work waits for of source in a scope source has left, by
// Work: the items of its active Waits' dependencies, installed yet or not.
func waitedInTx(tx storage.Tx, source extension.Source, from domain.ID) (map[domain.ID][]string, error) {
	out := map[domain.ID][]string{}
	add := func(work domain.ID, a Awaited) error {
		left, err := leftScopeInTx(tx, source, from, a.SourceKey, a.ScopeID)
		if left {
			out[work] = append(out[work], a.ItemKey.ExternalID)
		}
		return err
	}
	active, err := activeSubscriptionsInTx(tx)
	if err != nil {
		return nil, err
	}
	for _, a := range active {
		if err = add(a.sub.WorkID, a.sub.Request.awaited()); err != nil {
			return nil, err
		}
	}
	rows, err := tx.List(pendingSubscriptionNamespace, "")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var p pendingSubscriptions
		if err = json.Unmarshal(row.Value, &p); err != nil {
			return nil, err
		}
		wait, err := tx.Wait(p.WaitID)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if wait.State != domain.WaitActive {
			continue
		}
		for _, r := range p.Requests {
			if err = add(wait.WorkID, r.awaited()); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// untoldInTx is the followers of source (followersInTx) that haven't been told,
// and the records of Work that isn't one any more, by key.
func untoldInTx(tx storage.Tx, source extension.Source, from domain.ID) (untold []follower, over map[string]unheardRecord, err error) {
	followers, err := followersInTx(tx, source, from)
	if err != nil {
		return nil, nil, err
	}
	rows, err := tx.List(unheardNamespace, identity(source.Namespace)+"/")
	if err != nil {
		return nil, nil, err
	}
	over = map[string]unheardRecord{}
	for _, row := range rows {
		var r unheardRecord
		if err = json.Unmarshal(row.Value, &r); err != nil {
			return nil, nil, err
		}
		over[row.Key] = r
	}
	for _, f := range followers {
		key := unheardKey(source, f.work.ID)
		f.record = over[key]
		delete(over, key)
		if !f.record.Told {
			untold = append(untold, f)
		}
	}
	return untold, over, nil
}

func unheardKey(source extension.Source, work domain.ID) string {
	return identity(source.Namespace) + "/" + identity(string(work))
}

// tellUnheardInTx tells each follower of source (followersInTx) that hasn't been
// told. types are the types of Event source gives. Like news that an Event was
// given up on, it is a fact, recorded whatever the causal limits say, and no
// route is asked about it.
//
// Standing Work (standing) that isn't waiting for what it lost only has it in
// its history. Its next input is its next run, and nothing asked for one.
func tellUnheardInTx(tx storage.Tx, now time.Time, source extension.Source, from domain.ID, types []string, standing func(kind string) bool) ([]WorkLeftBehind, error) {
	untold, over, err := untoldInTx(tx, source, from)
	if err != nil {
		return nil, err
	}
	for key, r := range over {
		w, err := tx.Work(r.WorkID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
		if err != nil || w.State.Terminal() {
			err = tx.Delete(unheardNamespace, key)
		} else if r.Told {
			r.Told = false
			err = putJSON(tx, unheardNamespace, key, r)
		}
		if err != nil {
			return nil, err
		}
	}
	var told []WorkLeftBehind
	for _, f := range untold {
		w := f.work
		u := domain.SourceUnheard{Source: source.Namespace, Items: f.items, Types: types,
			Reason: fmt.Sprintf("The entry that reads %s moved to another scope, so nothing that happens there reaches this Work any more.", source.Namespace)}
		data, err := json.Marshal(u)
		if err != nil {
			return nil, err
		}
		f.record = unheardRecord{WorkID: w.ID, Times: f.record.Times + 1, Told: true}
		id := "source-unheard/" + identity(source.Namespace, string(w.ID), fmt.Sprint(f.record.Times))
		accepted, _, err := AcceptInTx(tx, w.ScopeID, domain.Event{ID: domain.ID(id), Type: domain.TypeSourceUnheard, Source: domain.LineageSource, DeliveryID: id,
			WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: domain.SchemaSourceUnheard, Data: data}})
		if err != nil {
			return nil, err
		}
		if standing != nil && standing(w.Kind) {
			waits, err := waitsForInTx(tx, w, u)
			if err != nil {
				return nil, err
			}
			if !waits {
				if err = tx.MarkRouted(accepted.Event.ID, "", "control"); err != nil {
					return nil, err
				}
			}
		}
		if err = putJSON(tx, unheardNamespace, unheardKey(source, w.ID), f.record); err != nil {
			return nil, err
		}
		told = append(told, WorkLeftBehind{WorkID: w.ID, ScopeID: w.ScopeID, Source: source.Namespace, GoesOn: true})
	}
	return told, nil
}

// waitsForInTx reports whether w is parked on a Wait that u ends.
func waitsForInTx(tx storage.Tx, w domain.Work, u domain.SourceUnheard) (bool, error) {
	if w.State != domain.WorkWaiting {
		return false, nil
	}
	wait, err := activeWaitInTx(tx, w.ID)
	if err != nil {
		return false, err
	}
	inherited, err := inheritedKeysInTx(tx, w)
	if err != nil {
		return false, err
	}
	return unheardEndsInTx(tx, wait, w, inherited, u)
}

// unheardEndsInTx reports whether wait, of work's, asks for news that u says
// won't come: some type of Event the source gives, on a key of the source's that
// work follows, or a dependency on one. A Wait for anything else goes on, and its
// Work reads u when that ends.
func unheardEndsInTx(tx storage.Tx, wait domain.Wait, work domain.Work, inherited []domain.CorrelationKey, u domain.SourceUnheard) (bool, error) {
	for _, item := range u.Items {
		for _, typ := range u.Types {
			news := domain.AcceptedEvent{Event: domain.Event{Type: typ, Source: u.Source, CorrelationKey: &domain.CorrelationKey{Source: u.Source, ExternalID: item}}}
			if waitSelects(wait, asSuccessorInput(inherited, work, news)) {
				return true, nil
			}
		}
	}
	awaiting, err := AwaitingInTx(tx, wait)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(awaiting, func(a Awaited) bool {
		return a.SourceKey.Source == u.Source && slices.Contains(u.Items, a.ItemKey.ExternalID)
	}), nil
}
