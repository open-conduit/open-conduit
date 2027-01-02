package postgres

import (
	"context"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// eventFields names what storage.EventQuery selects by: columns of the live
// log, or of the archive, which has none for the source.
type eventFields struct {
	table, source, keySource, keyID, work, routedWork, eventType, scopeID string
}

var (
	liveEventFields = eventFields{"events", "source", "key_source", "key_id", "work_id", "routed_work_id", "type", "scope_id"}
	// The archive's columns have the database's collation, and a range of
	// keys needs the bytes' order, which archived_events_key indexes.
	archivedEventFields = eventFields{"archived_events", "", `correlation_source COLLATE "C"`, `correlation_id COLLATE "C"`, "work_id", "routed_work_id", "event_type", "scope_id"}
)

// query reads the records of the Events q selects, with its arguments, or
// is "" when no Event can be.
func (f eventFields) query(q storage.EventQuery) (string, args) {
	before := q.Before
	if before == 0 {
		before = maxSequence
	}
	if q.After >= before || q.Within != nil && len(q.Within) == 0 {
		return "", nil
	}
	var a args
	conds := []string{"sequence>" + a.add(bigint(q.After)), "sequence<" + a.add(bigint(before))}
	if q.Key != "" {
		conds = append(conds, underKey(f.table, f.keySource, f.keyID, q.Key, &a))
	}
	if q.WorkID != "" {
		work := a.add(string(q.WorkID))
		conds = append(conds, "("+f.work+"="+work+" OR "+f.routedWork+"="+work+")")
	}
	if q.Type != "" {
		conds = append(conds, f.eventType+"="+a.add(q.Type))
	}
	if q.Source != "" {
		conds = append(conds, f.source+"="+a.add(q.Source))
	}
	if q.Within != nil {
		conds = append(conds, f.scopeID+"=ANY("+a.add(ids(q.Within))+")")
	}
	order := " ORDER BY sequence"
	if q.Newest {
		order += " DESC"
	}
	return "SELECT record FROM " + f.table + " WHERE " + strings.Join(conds, " AND ") + order + " LIMIT " + a.add(limitArg(q.Limit)), a
}

// underKey is storage.UnderKey(id, key) as a condition on table, whose index
// leads with the key's source. key doesn't name one, so the condition does:
// each source there is, found by stepping through the index from one to the
// next.
func underKey(table, source, id, key string, a *args) string {
	from, to := storage.KeysBeneath(key)
	return source + "=ANY(ARRAY(WITH RECURSIVE d(v) AS ((SELECT min(" + source + ") FROM " + table + ") UNION ALL " +
		"SELECT (SELECT min(" + source + ") FROM " + table + " WHERE " + source + ">d.v) FROM d WHERE d.v IS NOT NULL) SELECT v FROM d WHERE v IS NOT NULL)) " +
		"AND (" + id + "=" + a.add(key) + " OR " + id + ">=" + a.add(from) + " AND " + id + "<" + a.add(to) + ")"
}

func (t *transaction) QueryEvents(q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	query, a := liveEventFields.query(q)
	if query == "" {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, query, a...)
}

// QueryEvents implements storage.EventArchive.
func (a *eventArchive) QueryEvents(ctx context.Context, q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	if q.Source != "" {
		return storage.SelectSource(q, func(q storage.EventQuery) ([]domain.AcceptedEvent, error) { return a.QueryEvents(ctx, q) })
	}
	query, arguments := archivedEventFields.query(q)
	if query == "" {
		return a.empty()
	}
	return a.page(ctx, query, arguments...)
}
