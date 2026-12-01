package postgres

import (
	"database/sql"
	"errors"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

func (t *transaction) Timer(id domain.ID) (domain.Timer, error) {
	return read[domain.Timer](t, timerByID, string(id))
}

// timerByID is Timer's lookup, which a write of the timer remembers
// (execRow).
const timerByID = "SELECT record FROM timers WHERE id=$1"

func (t *transaction) ListTimers() ([]domain.Timer, error) {
	return list[domain.Timer](t, "SELECT record FROM timers ORDER BY id")
}

func (t *transaction) PutTimer(v domain.Timer, expected domain.Revision) error {
	old, err := t.Timer(v.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err = revision(exists, old.Revision, expected); err != nil {
		return err
	}
	if v.ID == "" || v.FireAt.IsZero() || v.Event.ID == "" || !namespaced(v.Event.Type) || v.Event.Source == "" || v.Event.DeliveryID == "" || !payload(v.Event.Data) {
		return storage.ErrInvalid
	}
	if v.Event.CorrelationKey != nil && !keyOK(*v.Event.CorrelationKey) {
		return storage.ErrInvalid
	}
	if v.Event.CausationID != "" {
		if _, err = t.Event(v.Event.CausationID); err != nil {
			return err
		}
	}
	var taken bool
	// A retired Event's identity stays taken: arming over it would leave a
	// timer that can never fire, or whose Event is lost as a duplicate.
	if err = t.queryRow("SELECT EXISTS(SELECT 1 FROM events WHERE id=$1 OR (source=$2 AND delivery_id=$3)) OR EXISTS(SELECT 1 FROM event_tombstones WHERE id=$1 OR (source=$2 AND delivery_id=$3))",
		string(v.Event.ID), v.Event.Source, v.Event.DeliveryID).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return storage.ErrConflict
	}
	v.Revision = expected + 1
	if !exists {
		var previous int64
		err = t.queryRow("SELECT revision FROM timer_versions WHERE id=$1", string(v.ID)).Scan(&previous)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if previous >= 1<<63-1 {
			return storage.ErrInvalid
		}
		v.Revision = domain.Revision(previous) + 1
	}
	v.CreatedAt = old.CreatedAt
	if !exists {
		v.CreatedAt = t.now
	}
	v.UpdatedAt = t.now
	b, err := encode(v)
	if err != nil {
		return err
	}
	if _, err = t.exec("INSERT INTO timer_versions(id,revision) VALUES($1,$2) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision", string(v.ID), int64(v.Revision)); err != nil {
		return err
	}
	row := []remembered{{timerByID, []any{string(v.ID)}, b}}
	if exists {
		return t.execRow("UPDATE timers SET record=$2 WHERE id=$1", row, string(v.ID), b)
	}
	return t.execRow("INSERT INTO timers(id,record) VALUES($1,$2)", row, string(v.ID), b)
}

func (t *transaction) DeleteTimer(id domain.ID, expected domain.Revision) error {
	v, err := t.Timer(id)
	if err != nil {
		return err
	}
	if v.Revision != expected {
		return storage.ErrConflict
	}
	return t.execRow("DELETE FROM timers WHERE id=$1", []remembered{{timerByID, []any{string(id)}, nil}}, string(id))
}

func (t *transaction) FireTimer(id domain.ID, expected domain.Revision, next *domain.Timer) error {
	v, err := t.Timer(id)
	if err != nil {
		return err
	}
	if v.Revision != expected {
		return storage.ErrConflict
	}
	if t.now.Before(v.FireAt) {
		return storage.ErrInvalid
	}
	if next != nil && (next.ID != id || !next.FireAt.After(v.FireAt) || next.Event.ID == v.Event.ID || next.Event.Source == v.Event.Source && next.Event.DeliveryID == v.Event.DeliveryID) {
		return storage.ErrInvalid
	}
	e := v.Event
	if next == nil {
		// The runtime accepts a firing's Event through its scoped boundary
		// before it fires the timer. The delete is then the whole of the
		// firing: one statement, with nothing to undo should it fail, so it
		// needs no savepoint, and the check is of an Event this transaction
		// wrote, which it remembers (#1037).
		if _, err = t.EventByDelivery(e.Source, e.DeliveryID); err == nil {
			return t.DeleteTimer(id, expected)
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	return t.savepoint("fire_timer", func() error {
		if next != nil {
			if err := t.PutTimer(*next, expected); err != nil {
				return err
			}
		} else if err := t.DeleteTimer(id, expected); err != nil {
			return err
		}
		e.OccurredAt = v.FireAt
		e.ReceivedAt = t.now
		_, _, err := t.AcceptEvent(e)
		return err
	})
}

func kvOK(ns, key string) bool { return ns != "" && key != "" }

// kvGet is Get's lookup, which execKV keeps for the entries a write leaves.
const kvGet = "SELECT value FROM kv WHERE namespace=$1 AND key=$2"

func (t *transaction) Get(ns, key string) ([]byte, error) {
	if !kvOK(ns, key) || !t.live {
		return nil, storage.ErrInvalid
	}
	b, err := t.lookup(kvGet, ns, []byte(key))
	if err != nil {
		return nil, err
	}
	if b == nil {
		b = []byte{}
	}
	return b, nil
}

func (t *transaction) Put(ns, key string, value []byte) error {
	if !kvOK(ns, key) {
		return storage.ErrInvalid
	}
	if value == nil {
		value = []byte{}
	}
	return t.execKV("INSERT INTO kv(namespace,key,value) VALUES($1,$2,$3) ON CONFLICT(namespace,key) DO UPDATE SET value=excluded.value", ns, key, value, ns, []byte(key), value)
}

func (t *transaction) Delete(ns, key string) error {
	if !kvOK(ns, key) {
		return storage.ErrInvalid
	}
	return t.execKV("DELETE FROM kv WHERE namespace=$1 AND key=$2", ns, key, nil, ns, []byte(key))
}

// List reads the keys from prefix up to the first key past every key that
// begins with it, a range of the primary key compared as bytes.
func (t *transaction) List(ns, prefix string) ([]storage.Entry, error) {
	if ns == "" || !t.live {
		return nil, storage.ErrInvalid
	}
	query, a := "SELECT key,value FROM kv WHERE namespace=$1 AND key>=$2", []any{ns, []byte(prefix)}
	if end, ok := prefixEnd([]byte(prefix)); ok {
		query, a = query+" AND key<$3", append(a, end)
	}
	out := []storage.Entry{}
	err := t.each(query+" ORDER BY key", a, func(rows *sql.Rows) error {
		var key, value []byte
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		if value == nil {
			value = []byte{}
		}
		out = append(out, storage.Entry{Key: string(key), Value: value})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// prefixEnd is the least byte string greater than every one that begins
// with prefix, and false when there is none (prefix is empty or all 0xff).
func prefixEnd(prefix []byte) ([]byte, bool) {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] < 0xff {
			end[i]++
			return end[:i+1], true
		}
	}
	return nil, false
}
