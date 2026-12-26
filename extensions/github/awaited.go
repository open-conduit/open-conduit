package github

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// awaitedNamespace keys, by Work, the issue generations whose close its latest
// wait is on. An issue closed and reopened between two scans ends a generation
// that only its history shows, and a scan observes such a close when something
// here is to hear it (Ingress.missedClose): the Work that has the issue, or a
// wait on it, which may be any Work's.
const awaitedNamespace = "github.tools.awaited"

// awaitCloses records the closes a Work's new wait plan is on, replacing its
// earlier plan's. The wait registers later, once its turn has ended; a scan
// before then leaves the close to the next, which finds it in the issue's
// history just the same.
func (t *Tools) awaitCloses(ctx context.Context, work domain.ID, plan extension.WaitPlan) error {
	var keys []domain.CorrelationKey
	for _, d := range plan.Dependencies {
		if slices.Contains(d.Types, TypeIssueClosed) && !slices.Contains(keys, d.SourceKey) {
			keys = append(keys, d.SourceKey)
		}
	}
	if len(keys) == 0 {
		return t.forget(ctx, awaitedNamespace, work)
	}
	return t.keepRecord(ctx, awaitedNamespace, work, keys)
}

// keepRecord keeps what a namespace has on a Work's latest wait, and drops what
// it has on Work that has ended.
func (t *Tools) keepRecord(ctx context.Context, namespace string, work domain.ID, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err = t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		return tx.Put(namespace, string(work), data)
	}); err != nil {
		return err
	}
	t.sweepEnded(ctx, namespace)
	return nil
}

func (t *Tools) forget(ctx context.Context, namespace string, work domain.ID) error {
	return t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		err := tx.Delete(namespace, string(work))
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	})
}

// sweepEnded drops the records of Work that has ended. It is apart from the
// write of a new one, which mustn't fail because another Work parked at the
// same time; what it can't drop now goes when a later wait is recorded.
func (t *Tools) sweepEnded(ctx context.Context, namespace string) {
	var ended []domain.ID
	if storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		ended = nil
		rows, err := tx.List(namespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			w, err := tx.Work(domain.ID(row.Key))
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			if err != nil || w.State.Terminal() {
				ended = append(ended, domain.ID(row.Key))
			}
		}
		return nil
	}) != nil {
		return
	}
	for _, id := range ended {
		_ = t.forget(ctx, namespace, id)
	}
}

// closeAwaitedInTx reports whether a wait is on the close of the issue
// generation with key. One that has ended isn't, whatever ended it.
func closeAwaitedInTx(tx storage.Tx, key domain.CorrelationKey) (bool, error) {
	rows, err := tx.List(awaitedNamespace, "")
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		var keys []domain.CorrelationKey
		if json.Unmarshal(row.Value, &keys) != nil || !slices.Contains(keys, key) {
			continue
		}
		w, err := tx.Work(domain.ID(row.Key))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
		if err == nil && w.State == domain.WorkWaiting {
			return true, nil
		}
	}
	return false, nil
}
