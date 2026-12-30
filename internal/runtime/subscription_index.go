package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// The active subscriptions, indexed by key, so a pass, a Wait's end and the
// retirement guard read what is still waiting rather than every
// subscription ever made: an ended one stays on record for its ID's replay,
// and there are soon thousands for each active one (#1130). Every write of a
// subscription goes through putSubscriptionInTx, which keeps the index;
// subscriptions from before it are added by indexSubscriptions.
const (
	activeSubscriptionNamespace = "core.waits.subscriptions.active"
	subscriptionsReady          = "subscriptions"
	// subscriptionSourceNamespace lists every subscription ever made, by the
	// keys it was for: identity(key)/<subscription>. It answers who waited for
	// a thing, which the subscriptions themselves can't be asked.
	subscriptionSourceNamespace = "core.waits.subscriptions.source"
)

// indexSourceInTx lists a subscription under what it is for.
func indexSourceInTx(tx storage.Tx, key string, sub subscription) error {
	a := sub.Request.awaited()
	for _, k := range slices.Compact([]domain.CorrelationKey{a.SourceKey, a.ItemKey}) {
		if err := putJSON(tx, subscriptionSourceNamespace, identity(k.Source, k.ExternalID)+"/"+key, sub.WorkID); err != nil {
			return err
		}
	}
	return nil
}

// WaitersInTx are the Work that ever waited for something on key, in no order.
// Whether it came is told by the Work's own Events (AliasInTx).
func WaitersInTx(tx storage.Tx, key domain.CorrelationKey) ([]domain.ID, error) {
	rows, err := tx.List(subscriptionSourceNamespace, identity(key.Source, key.ExternalID)+"/")
	if err != nil {
		return nil, err
	}
	var out []domain.ID
	for _, row := range rows {
		var work domain.ID
		if err = json.Unmarshal(row.Value, &work); err != nil {
			return nil, err
		}
		if !slices.Contains(out, work) {
			out = append(out, work)
		}
	}
	return out, nil
}

// sourcesPage is how many subscriptions one transaction lists by source.
const sourcesPage = 200

// indexSubscriptionSources lists the subscriptions that a daemon from before
// there was a list by source made.
func (s *Scheduler) indexSubscriptionSources(ctx context.Context) error {
	type made struct {
		key string
		sub subscription
	}
	var missing []made
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		missing = nil
		listed, err := tx.List(subscriptionSourceNamespace, "")
		if err != nil {
			return err
		}
		has := make(map[string]bool, len(listed))
		for _, row := range listed {
			has[row.Key] = true
		}
		rows, err := tx.List(subscriptionNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			m := made{key: row.Key}
			if err = json.Unmarshal(row.Value, &m.sub); err != nil {
				return err
			}
			if k := m.sub.Request.SourceKey; !has[identity(k.Source, k.ExternalID)+"/"+m.key] {
				missing = append(missing, m)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for page := range slices.Chunk(missing, sourcesPage) {
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			for _, m := range page {
				if err := indexSourceInTx(tx, m.key, m.sub); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// activeSubscription is one the index names, with its key.
type activeSubscription struct {
	key string
	sub subscription
}

// putSubscriptionInTx writes a subscription and its place in the index.
func putSubscriptionInTx(tx storage.Tx, key string, sub subscription) error {
	if err := putJSON(tx, subscriptionNamespace, key, sub); err != nil {
		return err
	}
	if sub.Active {
		return putJSON(tx, activeSubscriptionNamespace, key, true)
	}
	if err := tx.Delete(activeSubscriptionNamespace, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return nil
}

// activeSubscriptionsInTx reads the active subscriptions, in key order.
// Before the index is complete it reads them all.
func activeSubscriptionsInTx(tx storage.Tx) ([]activeSubscription, error) {
	if _, err := tx.Get(indexNamespace, subscriptionsReady); errors.Is(err, storage.ErrNotFound) {
		return scanActiveSubscriptions(tx)
	} else if err != nil {
		return nil, err
	}
	rows, err := tx.List(activeSubscriptionNamespace, "")
	if err != nil {
		return nil, err
	}
	var out []activeSubscription
	for _, row := range rows {
		a := activeSubscription{key: row.Key}
		if err = getJSON(tx, subscriptionNamespace, row.Key, &a.sub); errors.Is(err, storage.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		// A daemon from before the index ends one without taking it out.
		if a.sub.Active {
			out = append(out, a)
		}
	}
	return out, nil
}

// scanActiveSubscriptions finds the active subscriptions among all of them.
func scanActiveSubscriptions(tx storage.Tx) ([]activeSubscription, error) {
	rows, err := tx.List(subscriptionNamespace, "")
	if err != nil {
		return nil, err
	}
	var out []activeSubscription
	for _, row := range rows {
		a := activeSubscription{key: row.Key}
		if err = json.Unmarshal(row.Value, &a.sub); err != nil {
			return nil, err
		}
		if a.sub.Active {
			out = append(out, a)
		}
	}
	return out, nil
}

// indexSubscriptions completes the index, once per Scheduler rather than
// once per store: a daemon from before the index may have run on this state
// since it was built, and a subscription it made would otherwise never be
// scanned. The whole read is a View, so it never holds the writer; what it
// finds is read again in the transaction that indexes it.
func (s *Scheduler) indexSubscriptions(ctx context.Context) error {
	if s.subscriptionsIndexed.Load() {
		return nil
	}
	if err := s.indexSubscriptionSources(ctx); err != nil {
		return err
	}
	var missing []string
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		missing = nil
		active, err := scanActiveSubscriptions(tx)
		if err != nil {
			return err
		}
		for _, a := range active {
			if _, err = tx.Get(activeSubscriptionNamespace, a.key); errors.Is(err, storage.ErrNotFound) {
				missing = append(missing, a.key)
			} else if err != nil {
				return err
			}
		}
		if _, err = tx.Get(indexNamespace, subscriptionsReady); errors.Is(err, storage.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		if len(missing) == 0 {
			s.subscriptionsIndexed.Store(true)
		}
		return nil
	}); err != nil || s.subscriptionsIndexed.Load() {
		return err
	}
	if err := s.transact(ctx, nil, func(tx storage.Tx) error {
		for _, key := range missing {
			var sub subscription
			if err := getJSON(tx, subscriptionNamespace, key, &sub); err != nil {
				return err
			}
			if err := putSubscriptionInTx(tx, key, sub); err != nil {
				return err
			}
		}
		return putJSON(tx, indexNamespace, subscriptionsReady, true)
	}); err != nil {
		return err
	}
	s.subscriptionsIndexed.Store(true)
	return nil
}
