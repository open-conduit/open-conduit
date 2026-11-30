package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// The instance lease is one row, instance_lease, read and written under the
// writer lock like every other record. Safety rests on the epoch: every
// Transact compares its Guard's reference with the row inside its own
// transaction, after taking the writer lock and before running its callback,
// so a holder that was superseded while it paused commits nothing. Expiry is
// judged against the server's clock (clock_timestamp()), never a caller's, so
// the hosts sharing the state agree on it whatever their own clocks say; it
// only decides when a successor may acquire.

type instanceRow struct {
	owner string
	epoch uint64
	held  bool // an expiry is recorded, past or not
	live  bool // the expiry is still ahead by the server's clock
}

// instanceQuery reads the lease row. Every write transaction runs it as part
// of its opening query (run), whose result comes back as text
// (instanceText).
const instanceQuery = `SELECT owner, epoch, expires_at IS NOT NULL, coalesce(expires_at > clock_timestamp(), false) FROM instance_lease WHERE id=1`

// instance reads the lease row; ok is false when no instance has ever held
// the state.
func (t *transaction) instance() (r instanceRow, ok bool, err error) {
	var epoch int64
	err = t.queryRow(instanceQuery).Scan(&r.owner, &epoch, &r.held, &r.live)
	if errors.Is(err, storage.ErrNotFound) {
		return instanceRow{}, false, nil
	}
	if err != nil {
		return instanceRow{}, false, err
	}
	r.epoch = uint64(epoch)
	return r, true, nil
}

// instanceText is instanceQuery's row in the text a simple query returns.
func instanceText(row [][]byte) (r instanceRow, err error) {
	if len(row) != 4 || row[0] == nil || row[1] == nil {
		return r, fmt.Errorf("postgres: unreadable instance lease row")
	}
	r.owner = string(row[0])
	if r.epoch, err = strconv.ParseUint(string(row[1]), 10, 64); err != nil {
		return r, fmt.Errorf("postgres: unreadable instance lease epoch: %w", err)
	}
	r.held, r.live = string(row[2]) == "t", string(row[3]) == "t"
	return r, nil
}

// authorizeInstance is the check every write transaction makes under the
// writer lock: the epoch decides, and no clock is read.
func (t *transaction) authorizeInstance(ref *storage.InstanceRef) error {
	r, ok, err := t.instance()
	if err != nil {
		return err
	}
	return authorizeInstance(r, ok, ref)
}

// authorizeInstance compares ref with the lease row r (found when ok).
func authorizeInstance(r instanceRow, ok bool, ref *storage.InstanceRef) error {
	held := ok && r.held
	if ref == nil {
		if held {
			return storage.ErrInstanceFenced
		}
		return nil
	}
	if !held || r.owner != ref.Owner || r.epoch != ref.Epoch {
		return storage.ErrInstanceFenced
	}
	return nil
}

// lease runs fn in a write transaction that manages the lease itself, so it
// is not subject to the check above. The transaction's now is the server's
// clock, which stamps whatever Execution leases it fences.
func (s *Store) lease(ctx context.Context, fn func(*transaction) error) error {
	return s.run(ctx, storage.Guard{Now: time.Now()}, false, func(t *transaction) error {
		var now time.Time
		if err := t.queryRow(`SELECT clock_timestamp()`).Scan(&now); err != nil {
			return err
		}
		t.now = now.UTC()
		return fn(t)
	})
}

// micros is d as an interval argument, in whole microseconds (the server's
// resolution), rounded up so a lease is never shorter than asked.
func micros(d time.Duration) int64 {
	return int64((d + time.Microsecond - 1) / time.Microsecond)
}

// AcquireInstance implements storage.InstanceLeaser. An acquisition that
// fails closes the store's unused connections before it returns: the caller
// is a standby, or a start about to give up, and a standby asks again only
// after a wait, so a connection kept between its attempts would hold a
// server process for nothing. A standby therefore holds a connection only
// while it asks.
func (s *Store) AcquireInstance(ctx context.Context, owner string, ttl time.Duration) (ref storage.InstanceRef, err error) {
	if owner == "" || ttl <= 0 {
		return storage.InstanceRef{}, storage.ErrInvalid
	}
	defer func() {
		if err != nil {
			s.loc.releaseIdle(s.db)
		}
	}()
	err = s.lease(ctx, func(t *transaction) error {
		// A standby that opened the state before a newer binary raised it
		// can't take it over.
		if err := t.usable(); err != nil {
			return err
		}
		stored, err := storedVersions(t.ctx, t.tx)
		if err != nil {
			t.failed = err
			return err
		}
		if err = refuseNewer(stored); err != nil {
			return err
		}
		r, ok, err := t.instance()
		if err != nil {
			return err
		}
		if ok && r.owner != owner && r.live {
			return storage.ErrInstanceHeld
		}
		if ok && r.owner != owner {
			// What proved the previous owner's attempts went with its host.
			if err = t.fenceExecutions(t.now); err != nil {
				return err
			}
		}
		ref = storage.InstanceRef{Owner: owner, Epoch: r.epoch + 1}
		_, err = t.exec(`INSERT INTO instance_lease(id, owner, epoch, expires_at) VALUES (1, $1, $2, clock_timestamp() + $3 * interval '1 microsecond')
			ON CONFLICT(id) DO UPDATE SET owner=excluded.owner, epoch=excluded.epoch, expires_at=excluded.expires_at`,
			ref.Owner, int64(ref.Epoch), micros(ttl))
		return err
	})
	if err != nil {
		return storage.InstanceRef{}, err
	}
	return ref, nil
}

// RenewInstance implements storage.InstanceLeaser.
func (s *Store) RenewInstance(ctx context.Context, ref storage.InstanceRef, ttl time.Duration) error {
	if ref.Owner == "" || ttl <= 0 {
		return storage.ErrInvalid
	}
	return s.lease(ctx, func(t *transaction) error {
		if err := t.authorizeInstance(&ref); err != nil {
			return err
		}
		_, err := t.exec(`UPDATE instance_lease SET expires_at=greatest(expires_at, clock_timestamp() + $1 * interval '1 microsecond') WHERE id=1`, micros(ttl))
		return err
	})
}

// ReleaseInstance implements storage.InstanceLeaser.
func (s *Store) ReleaseInstance(ctx context.Context, ref storage.InstanceRef) error {
	if ref.Owner == "" {
		return storage.ErrInvalid
	}
	return s.lease(ctx, func(t *transaction) error {
		r, ok, err := t.instance()
		if err != nil {
			return err
		}
		if !ok || r.owner != ref.Owner || r.epoch != ref.Epoch {
			return storage.ErrInstanceFenced
		}
		if !r.held {
			return nil
		}
		_, err = t.exec(`UPDATE instance_lease SET expires_at=NULL WHERE id=1`)
		return err
	})
}

// Fence clears every Execution lease's owner and expiry in one transaction,
// keeping epochs. It is an ordinary write naming no holder, so it is refused
// with storage.ErrInstanceFenced while an instance holds the state.
func (s *Store) Fence(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		return storage.ErrInvalid
	}
	// Fenced like any write, so a recorded holder refuses it.
	return s.run(ctx, storage.Guard{Now: now}, true, func(t *transaction) error {
		return t.fenceExecutions(now)
	})
}

// fenceExecutions clears every Execution lease's owner and expiry, keeping
// epochs, so no earlier holder can commit and the next Claim advances the
// epoch.
func (t *transaction) fenceExecutions(now time.Time) error {
	xs, err := t.ListExecutions("")
	if err != nil {
		return err
	}
	for _, x := range xs {
		if x.Lease.Owner == "" && x.Lease.ExpiresAt.IsZero() {
			continue
		}
		x.Lease.Owner = ""
		x.Lease.ExpiresAt = time.Time{}
		x.Revision++
		x.UpdatedAt = now
		if err = t.writeExecution(x, true); err != nil {
			return err
		}
	}
	return nil
}

// endTenure ends whatever tenure the state records, keeping the owner and
// epoch, so that holder commits nothing and the next acquisition advances the
// epoch.
func endTenure(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE instance_lease SET expires_at=NULL WHERE id=1`)
	return mapError(err)
}
