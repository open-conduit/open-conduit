package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// renewals writes the lease renewals that arrive while one is being
// written in one transaction between them, rather than one transaction
// each (#1033). Every held attempt renews its lease a few times a lease
// duration, so a host holding many renews many times a second, and on a
// backend whose writes queue for one writer each renewal's transaction
// held the loop's transactions back. Each renewal is still authorized on
// its own: Renew checks its lease, and refusing one leaves the others in
// the transaction to commit.
type renewals struct {
	mu      sync.Mutex
	queue   []*renewal
	writing bool
}

type renewal struct {
	ref domain.LeaseRef
	// asked is when the holder asked, which decides whether it still had
	// the lease (renewInTx).
	asked time.Time
	done  chan error
}

// Renew extends ref's lease by the lease duration. It waits for the
// transaction that writes it, which also writes whichever other renewals
// arrived meanwhile; a renewal refused (its lease lost) fails only its own
// caller.
//
// The lease must be live when Renew is called, not when the store gets to
// it: renewals wait their turn with every other write, and a lease that ran
// out only in that queue is still its holder's until someone claims it.
func (s *Scheduler) Renew(ctx context.Context, ref domain.LeaseRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.renewals.mu.Lock()
	r := &renewal{ref: ref, asked: s.now(), done: make(chan error, 1)}
	s.renewals.queue = append(s.renewals.queue, r)
	start := !s.renewals.writing
	s.renewals.writing = true
	s.renewals.mu.Unlock()
	if start {
		// The writer outlives a caller that gives up waiting, so the
		// renewals queued behind it are still written; it stops once the
		// queue is empty.
		go s.writeRenewals(context.WithoutCancel(ctx))
	}
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// writeRenewals writes the queue in batches until it is empty.
func (s *Scheduler) writeRenewals(ctx context.Context) {
	for {
		s.renewals.mu.Lock()
		batch := s.renewals.queue
		s.renewals.queue = nil
		if len(batch) == 0 {
			s.renewals.writing = false
			s.renewals.mu.Unlock()
			return
		}
		s.renewals.mu.Unlock()
		errs := make([]error, len(batch))
		// The queue is in the order it was asked in, so the first is the
		// earliest: a transaction at that time reads no lease as lapsed
		// that its holder still had when it asked.
		err := s.store.Transact(ctx, storage.Guard{Now: batch[0].asked}, func(tx storage.Tx) error {
			clear(errs)
			for i, r := range batch {
				// A refusal is this lease's answer and writes nothing, so
				// the rest of the batch goes on; anything else is the
				// transaction's, and fails the batch.
				if errs[i] = s.renewInTx(tx, r, batch[0].asked); errs[i] != nil && !renewalRefused(errs[i]) {
					return errs[i]
				}
			}
			return nil
		})
		if err != nil && len(batch) > 1 {
			// The batch failed as a whole, which says nothing about most of
			// its leases: each is renewed again on its own, as it would
			// have been alone, so only a lease's own failure reaches it.
			for i, r := range batch {
				errs[i] = s.store.Transact(ctx, storage.Guard{Now: r.asked, Lease: &r.ref}, func(tx storage.Tx) error { return s.renewInTx(tx, r, r.asked) })
			}
			err = nil
		}
		for i, r := range batch {
			if err != nil {
				r.done <- err
			} else {
				r.done <- errs[i]
			}
		}
	}
}

// renewInTx renews r's lease in a transaction whose time is at. The lease
// then lasts the lease duration from now, when the store admitted the
// transaction, rather than from at: however long the write waited, the
// holder has a whole lease to ask again in. Extending a lease that ran out
// in the queue takes it from nobody: a claim since would have moved its
// epoch, which Renew refuses.
func (s *Scheduler) renewInTx(tx storage.Tx, r *renewal, at time.Time) error {
	if r.asked.After(at) {
		x, err := tx.Execution(r.ref.ExecutionID)
		if err != nil {
			return err
		}
		if !r.asked.Before(x.Lease.ExpiresAt) {
			return storage.ErrLeaseLost
		}
	}
	return tx.Renew(r.ref, s.options.LeaseDuration+max(s.now().Sub(at), 0))
}

// renewalRefused reports whether err is Renew refusing its lease (lost,
// unknown or invalid), as opposed to the transaction failing.
func renewalRefused(err error) bool {
	return errors.Is(err, storage.ErrLeaseLost) || errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrInvalid) || errors.Is(err, storage.ErrConflict)
}
