package storage

import (
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// EndedByMove lists the Work that came from the source with namespace and that
// the runtime ended because its entry moved to another scope
// (domain.TypeSourceMoved), of the Work that changed at or after since, in
// every scope. The entry that took the source over can say so where each
// Work's item is, since the scope it left can't. It reads only Work and
// Events, so it answers the same in process and over the protocol. A host that
// ends no such Work, or doesn't show its record, answers with none.
func EndedByMove(tx Tx, namespace string, since time.Time) ([]domain.Work, error) {
	works, err := tx.QueryWorks(WorkQuery{Sources: []string{namespace}, States: []domain.WorkState{domain.WorkCancelled}, UpdatedSince: since, Order: WorkUpdated})
	if err != nil {
		return nil, err
	}
	var out []domain.Work
	for _, w := range works {
		if WorkSource(w) != namespace || w.State != domain.WorkCancelled {
			continue // a host that predates the query's fields lists more
		}
		events, err := tx.WorkEvents(w.ID, 0, 0)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, a := range events {
			if m, ok := domain.SourceMovedOf(a.Event); ok && m.Source == namespace {
				out = append(out, w)
				break
			}
		}
	}
	return out, nil
}
