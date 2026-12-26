package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Usage by day (#1801). Every landed result that used something leaves a usage
// record in the feed (usage.go), and an operator asking what a month used would
// have every one of them read. TallyUsage adds the records up as they come into
// a row for each UTC day, scope, binding, executor and attribution, so that a
// year costs its rows, not its turns.
//
// The feed is the fact and the rows follow it, from a cursor that commits with
// them: a record is added once however often a pass is cut short, and the first
// pass after an upgrade starts at the oldest record, archived ones included.
// UsageDays adds the few records past the cursor itself, so it never waits for a
// pass.
//
// The amounts are added by unit and the attribution is kept as the executor gave
// it. What a unit or an attribution means is the reader's to say.

const (
	// usageDayNamespace holds the rows, by day and then what tells them apart.
	usageDayNamespace = "core.usage.day"
	// usageCursorNamespace holds the last sequence the rows have counted.
	usageCursorNamespace = "core.usage.cursor"
	usageCursorKey       = "day"

	// usageTail is the most records UsageDays reads past the cursor.
	usageTail = 5000
	// usageDayLayout is a row's day.
	usageDayLayout = time.DateOnly
)

// UsageDay is what the turns of one binding used in one UTC day, for one
// attribution.
type UsageDay struct {
	Day         string            `json:"day"`
	ScopeID     domain.ID         `json:"scope_id"`
	Binding     string            `json:"binding,omitempty"`
	Executor    string            `json:"executor,omitempty"`
	Attribution map[string]string `json:"attribution,omitempty"`
	// Turns is how many landed results are in it.
	Turns   int                `json:"turns"`
	Amounts map[string]float64 `json:"amounts"`
}

func (u UsageDay) key() (string, error) {
	// A map's keys are encoded in order, so one attribution is one row.
	attribution, err := json.Marshal(u.Attribution)
	if err != nil {
		return "", err
	}
	return u.Day + "/" + identity(string(u.ScopeID), u.Binding, u.Executor, string(attribution)), nil
}

// usageRows are rows by their key.
type usageRows map[string]UsageDay

func (rows usageRows) add(key string, u UsageDay) {
	row, ok := rows[key]
	if !ok {
		row = u
		row.Turns, row.Amounts = 0, map[string]float64{}
	}
	row.Turns += u.Turns
	for unit, v := range u.Amounts {
		row.Amounts[unit] += v
	}
	rows[key] = row
}

// record adds a usage record. One that can't be read is left out: it would
// otherwise stop every record after it from being counted.
func (rows usageRows) record(a domain.AcceptedEvent) error {
	var r domain.UsageRecord
	if a.Event.Data.Schema != domain.SchemaExecutionUsage || json.Unmarshal(a.Event.Data.Data, &r) != nil {
		return nil
	}
	at := a.Event.OccurredAt
	if r.EndedAt != nil {
		at = *r.EndedAt
	}
	u := UsageDay{Day: at.UTC().Format(usageDayLayout), ScopeID: domain.ID(r.Scope), Binding: r.Binding, Executor: r.Executor, Attribution: r.Attribution, Turns: 1, Amounts: r.Amounts}
	key, err := u.key()
	if err != nil {
		return err
	}
	rows.add(key, u)
	return nil
}

func usageCursorInTx(tx storage.Tx) (uint64, error) {
	var after uint64
	if err := getJSON(tx, usageCursorNamespace, usageCursorKey, &after); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return 0, err
	}
	return after, nil
}

// uncountedInTx adds up to limit of the records past the cursor. through is what
// has been counted with them, and more says that there are others.
func (s *Scheduler) uncountedInTx(ctx context.Context, tx storage.Tx, after uint64, limit int) (rows usageRows, through uint64, more bool, err error) {
	latest, err := tx.LatestSequence()
	if err != nil || latest <= after {
		return usageRows{}, after, false, err
	}
	events, err := storage.EventHistory{Archive: s.options.EventArchive}.TypeEvents(ctx, tx, domain.TypeExecutionUsage, nil, after, limit)
	if err != nil {
		return nil, 0, false, err
	}
	rows = usageRows{}
	for _, a := range events {
		if err = rows.record(a); err != nil {
			return nil, 0, false, err
		}
	}
	if len(events) == limit {
		return rows, events[limit-1].Sequence, true, nil
	}
	return rows, latest, false, nil
}

// TallyUsage adds up to limit of the usage records not counted yet to their
// days' rows, and says whether more are left.
func (s *Scheduler) TallyUsage(ctx context.Context, limit int) (more bool, err error) {
	if limit < 1 {
		return false, storage.ErrInvalid
	}
	// The records are read outside the write, which never waits on an archive.
	var after, through uint64
	var rows usageRows
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		var e error
		if after, e = usageCursorInTx(tx); e != nil {
			return e
		}
		rows, through, more, e = s.uncountedInTx(ctx, tx, after, limit)
		return e
	})
	if err != nil || through == after {
		return false, err
	}
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		if now, e := usageCursorInTx(tx); e != nil || now != after {
			// Another pass has counted them.
			return e
		}
		for key, u := range rows {
			var row UsageDay
			switch e := getJSON(tx, usageDayNamespace, key, &row); {
			case errors.Is(e, storage.ErrNotFound):
				row = u
			case e != nil:
				return e
			default:
				sum := usageRows{}
				sum.add(key, row)
				sum.add(key, u)
				row = sum[key]
			}
			if e := putJSON(tx, usageDayNamespace, key, row); e != nil {
				return e
			}
		}
		return putJSON(tx, usageCursorNamespace, usageCursorKey, through)
	})
	return more && err == nil, err
}

// UsageDays is what was used on each day from one to another (YYYY-MM-DD, both
// included) in the scopes sees allows, the earliest day first. behind says that
// older records are still being counted, as after an upgrade, so there may be
// more to come.
func (s *Scheduler) UsageDays(ctx context.Context, from, to string, sees func(domain.ID) bool) (days []UsageDay, behind bool, err error) {
	first, err := time.Parse(usageDayLayout, from)
	if err != nil {
		return nil, false, storage.ErrInvalid
	}
	last, err := time.Parse(usageDayLayout, to)
	if err != nil || last.Before(first) {
		return nil, false, storage.ErrInvalid
	}
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		after, e := usageCursorInTx(tx)
		if e != nil {
			return e
		}
		rows, _, more, e := s.uncountedInTx(ctx, tx, after, usageTail)
		if e != nil {
			return e
		}
		behind = more
		for month := first.AddDate(0, 0, 1-first.Day()); !month.After(last); month = month.AddDate(0, 1, 0) {
			entries, e := tx.List(usageDayNamespace, month.Format("2006-01-"))
			if e != nil {
				return e
			}
			for _, entry := range entries {
				var u UsageDay
				if e = json.Unmarshal(entry.Value, &u); e != nil {
					return e
				}
				rows.add(entry.Key, u)
			}
		}
		days = make([]UsageDay, 0, len(rows))
		for _, u := range rows {
			if u.Day >= from && u.Day <= to && sees(u.ScopeID) {
				days = append(days, u)
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	slices.SortFunc(days, func(a, b UsageDay) int {
		x, _ := a.key()
		y, _ := b.key()
		return cmp.Or(strings.Compare(a.Day, b.Day), strings.Compare(string(a.ScopeID), string(b.ScopeID)), strings.Compare(a.Binding, b.Binding), strings.Compare(x, y))
	})
	return days, behind, nil
}
