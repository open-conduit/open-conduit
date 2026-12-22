package runtime

import (
	"context"
	"encoding/json"
	"errors"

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
)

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
