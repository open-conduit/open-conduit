package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

var _ storage.EventArchiveEraser = (*eventArchive)(nil)

// EraseEvents implements storage.EventArchiveEraser, in one transaction under
// the archive's lock.
func (a *eventArchive) EraseEvents(ctx context.Context, ids []domain.ID, by domain.Erasure) error {
	a.state.RLock()
	defer a.state.RUnlock()
	if a.closed || !storage.ValidErasure(by) {
		return storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		// The archive can't hold an ID the server can't store.
		if storage.ValidText(string(id)) {
			names = append(names, string(id))
		}
	}
	if len(names) == 0 {
		return nil
	}
	work := context.WithoutCancel(ctx)
	tx, err := a.db.BeginTx(work, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	if err = bounded(work, tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(work, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", archiveKey(a.loc.schema)); err != nil {
		return mapError(err)
	}
	rows, err := tx.QueryContext(work, `SELECT record FROM archived_events WHERE id = ANY($1)`, names)
	if err != nil {
		return mapError(err)
	}
	var held []domain.AcceptedEvent
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			rows.Close()
			return mapError(err)
		}
		e, err := decode[domain.AcceptedEvent](b)
		if err != nil {
			rows.Close()
			return err
		}
		if e.Erased == nil {
			held = append(held, e)
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return mapError(err)
	}
	for _, e := range held {
		b, err := encode(storage.ErasedEvent(e, by))
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(work, `UPDATE archived_events SET record=$2 WHERE sequence=$1`, int64(e.Sequence), b); err != nil {
			return mapError(err)
		}
	}
	return mapError(tx.Commit())
}
