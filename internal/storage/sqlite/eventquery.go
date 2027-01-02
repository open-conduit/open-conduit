package sqlite

import (
	"context"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// eventFields names what storage.EventQuery selects by in the live log
// (expressions over the record) and in the archive's index (columns).
type eventFields struct {
	table string
	// source is "" in the archive, whose index doesn't have it.
	source                                                 string
	keySource, keyID, work, routedWork, eventType, scopeID string
	// byKey and byType are indexes a query names, so that the planner
	// can't walk the log in sequence order instead; "" leaves it to choose.
	byKey, byType string
}

var (
	liveEventFields     = eventFields{"events", "source", eventKeySource, eventKeyID, eventWork, routedWork, eventType, eventScope, "events_key", "events_type"}
	archivedEventFields = eventFields{"records", "", "correlation_source", "correlation_id", "work_id", "routed_work_id", "event_type", "scope_id", "records_correlation", ""}
)

// query reads columns of the Events q selects, with its arguments, or is ""
// when no Event can be. The first of q's key, Work, type and scopes drives
// the read through its index; the rest are checked on what it finds, each
// behind a unary plus so that the planner can't drive it by one of them.
// A key's or a Work's Events lie in several ranges of an index, so their
// sequences are gathered from the index alone, and only the records the
// limit keeps are read.
func (f eventFields) query(columns string, q storage.EventQuery) (string, []any) {
	const last = 1<<63 - 1
	before := q.Before
	if before == 0 || before > last {
		before = last
	}
	if q.After >= before || q.Within != nil && len(q.Within) == 0 {
		return "", nil
	}
	const bounds = " AND sequence>? AND sequence<?"
	var conds []string
	var args []any
	if q.Key != "" {
		from, to := storage.KeysBeneath(q.Key)
		// The index leads with the source, which q doesn't name, so step
		// through the few there are.
		arm := "SELECT sequence FROM (" + distinct(f.table, f.keySource, "''", "1") + ") CROSS JOIN " + f.table + " INDEXED BY " + f.byKey + " WHERE " + f.keySource + "=v AND " + f.keyID
		conds = append(conds, "sequence IN ("+arm+"=?"+bounds+" UNION ALL "+arm+">=? AND "+f.keyID+"<?"+bounds+")")
		args = append(args, q.Key, q.After, before, from, to, q.After, before)
	}
	if q.WorkID != "" {
		arm := "SELECT sequence FROM " + f.table + " WHERE "
		conds = append(conds, "sequence IN ("+arm+f.work+"=?"+bounds+" UNION ALL "+arm+f.routedWork+"=?"+bounds+")")
		args = append(args, string(q.WorkID), q.After, before, string(q.WorkID), q.After, before)
	}
	driven, table := len(conds) > 0, f.table
	if !driven {
		conds, args = append(conds, "sequence>?", "sequence<?"), append(args, q.After, before)
	}
	field := func(expr string) string {
		if driven {
			return "+" + expr
		}
		driven = true
		return expr
	}
	if q.Type != "" {
		if !driven && f.byType != "" {
			table += " INDEXED BY " + f.byType
		}
		conds, args = append(conds, field(f.eventType)+"=?"), append(args, q.Type)
	}
	if q.Within != nil {
		marks, scopes := archiveScopes(q.Within)
		conds, args = append(conds, field(f.scopeID)+" IN ("+marks+")"), append(args, scopes...)
	}
	if q.Source != "" {
		// Never the one that drives: the index that leads with a source is
		// the deliveries', in no order of sequence.
		conds, args = append(conds, "+"+f.source+"=?"), append(args, q.Source)
	}
	order := " ORDER BY sequence"
	if q.Newest {
		order += " DESC"
	}
	return "SELECT " + columns + " FROM " + table + " WHERE " + strings.Join(conds, " AND ") + order + " LIMIT ?", append(args, archiveLimit(q.Limit))
}

func (t *transaction) QueryEvents(q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	query, args := liveEventFields.query("record", q)
	if query == "" {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, query, args...)
}

// QueryEvents implements storage.EventArchive.
func (a *eventArchive) QueryEvents(ctx context.Context, q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	if q.Source != "" {
		return storage.SelectSource(q, func(q storage.EventQuery) ([]domain.AcceptedEvent, error) { return a.QueryEvents(ctx, q) })
	}
	query, args := archivedEventFields.query("sequence,id,period", q)
	if query == "" {
		return a.empty()
	}
	return a.page(ctx, query, args...)
}
