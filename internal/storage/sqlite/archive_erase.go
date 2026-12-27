package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

var _ storage.EventArchiveEraser = (*eventArchive)(nil)

// EraseEvents implements storage.EventArchiveEraser. Each month holding any of
// ids is rewritten whole after its records are changed, since SQLite can leave
// a copy of a record in a page it split when the record was archived. The
// index holds no words. A month is rewritten however often it is asked for, so
// a call cut short between the change and the rewrite is completed by the next.
func (a *eventArchive) EraseEvents(ctx context.Context, ids []domain.ID, by domain.Erasure) error {
	a.state.RLock()
	defer a.state.RUnlock()
	if a.closed || !storage.ValidErasure(by) {
		return storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.write.Lock()
	defer a.write.Unlock()
	named := make([]domain.AcceptedEvent, len(ids))
	for i, id := range ids {
		named[i].Event.ID = id
	}
	entries, err := a.located(context.WithoutCancel(ctx), named)
	if err != nil {
		return err
	}
	months := map[string][]uint64{}
	for _, e := range entries {
		months[e.period] = append(months[e.period], e.sequence)
	}
	periods := make([]string, 0, len(months))
	for period := range months {
		periods = append(periods, period)
	}
	slices.Sort(periods)
	for _, period := range periods {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = a.erasePeriod(context.WithoutCancel(ctx), period, months[period], by); err != nil {
			return fmt.Errorf("sqlite: archive %s: %w", period, err)
		}
	}
	return nil
}

func (a *eventArchive) erasePeriod(ctx context.Context, period string, sequences []uint64, by domain.Erasure) error {
	if !archivePeriod.MatchString(period) {
		return fmt.Errorf("invalid period %q", period)
	}
	db, err := openArchiveFile(filepath.Join(a.dir, "events-"+period+".db"), secureDelete)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	for _, sequence := range sequences {
		var b []byte
		if err = tx.QueryRowContext(ctx, "SELECT record FROM events WHERE sequence=?", sequence).Scan(&b); err != nil {
			return mapError(err)
		}
		var v domain.AcceptedEvent
		if err = json.Unmarshal(b, &v); err != nil {
			return err
		}
		if v.Erased != nil {
			continue
		}
		normalize(&v)
		if b, err = encode(storage.ErasedEvent(v, by)); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE events SET record=? WHERE sequence=?", b, sequence); err != nil {
			return mapError(err)
		}
	}
	if err = tx.Commit(); err != nil {
		return mapError(err)
	}
	_, err = db.ExecContext(ctx, "VACUUM")
	return mapError(err)
}
