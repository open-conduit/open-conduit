package storage

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Unfinished finds the JSON records under Prefix of a namespace that something
// is still left to do for (Is), at the cost of those and not of every record
// ever kept there. It indexes them by key, beside the records: Put writes a
// record and its entry together, so every write that may leave a record
// unfinished goes through it. A write that only finishes records (EditJSON)
// need not, as List reads each record it names and drops the entry of one that
// is finished or gone.
//
// Records kept before the index was are found all the same: until Build has
// indexed them, List reads every record.
type Unfinished[T any] struct {
	Namespace, Prefix string
	Is                func(T) bool
}

// UnfinishedRecord is a record List found.
type UnfinishedRecord[T any] struct {
	Key    string
	Record T
}

// unfinishedEntries prefixes a record's key to make its entry's. The entry of
// Prefix itself, which is no record's key, says that Build is done.
const unfinishedEntries = "unfinished/"

// Put writes a record, and indexes it or drops its entry.
func (u Unfinished[T]) Put(tx Tx, key string, record T) error {
	value, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err = tx.Put(u.Namespace, key, value); err != nil {
		return err
	}
	if u.Is(record) {
		return tx.Put(u.Namespace, unfinishedEntries+key, []byte("true"))
	}
	return tx.Delete(u.Namespace, unfinishedEntries+key)
}

// Delete removes a record and its entry.
func (u Unfinished[T]) Delete(tx Tx, key string) error {
	if err := tx.Delete(u.Namespace, key); err != nil {
		return err
	}
	return tx.Delete(u.Namespace, unfinishedEntries+key)
}

// List returns the unfinished records in key order. A value that isn't a T's
// JSON is left out. It may drop entries, so tx must not be read-only.
func (u Unfinished[T]) List(tx Tx) ([]UnfinishedRecord[T], error) {
	entries, err := tx.List(u.Namespace, unfinishedEntries+u.Prefix)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(entries, func(e Entry) bool { return e.Key == unfinishedEntries+u.Prefix }) {
		return u.scan(tx)
	}
	var out []UnfinishedRecord[T]
	for _, e := range entries {
		key := strings.TrimPrefix(e.Key, unfinishedEntries)
		if key == u.Prefix {
			continue
		}
		record, ok, err := u.read(tx, key)
		if err != nil {
			return nil, err
		}
		if !ok {
			if err = tx.Delete(u.Namespace, e.Key); err != nil {
				return nil, err
			}
			continue
		}
		out = append(out, UnfinishedRecord[T]{key, record})
	}
	return out, nil
}

// Build indexes the records kept before the index was, once: after that it
// costs one read. Like EditJSON it reads them without the writer and writes a
// few to a transaction. One written meanwhile is indexed by its own Put.
func (u Unfinished[T]) Build(ctx context.Context, s Store, now func() time.Time) error {
	var built bool
	var old []UnfinishedRecord[T]
	if err := View(ctx, s, now(), func(tx Tx) error {
		built, old = false, nil
		_, err := tx.Get(u.Namespace, unfinishedEntries+u.Prefix)
		if built = err == nil; built || !errors.Is(err, ErrNotFound) {
			return err
		}
		old, err = u.scan(tx)
		return err
	}); err != nil || built {
		return err
	}
	for piece := range slices.Chunk(old, editPiece) {
		if err := s.Transact(ctx, Guard{Now: now()}, func(tx Tx) error {
			for _, r := range piece {
				_, ok, err := u.read(tx, r.Key)
				if err != nil {
					return err
				}
				if !ok {
					continue // finished meanwhile
				}
				if err = tx.Put(u.Namespace, unfinishedEntries+r.Key, []byte("true")); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return s.Transact(ctx, Guard{Now: now()}, func(tx Tx) error {
		return tx.Put(u.Namespace, unfinishedEntries+u.Prefix, []byte("true"))
	})
}

// scan is List from every record.
func (u Unfinished[T]) scan(tx Tx) ([]UnfinishedRecord[T], error) {
	rows, err := tx.List(u.Namespace, u.Prefix)
	if err != nil {
		return nil, err
	}
	var out []UnfinishedRecord[T]
	for _, row := range rows {
		var record T
		if json.Unmarshal(row.Value, &record) == nil && u.Is(record) {
			out = append(out, UnfinishedRecord[T]{row.Key, record})
		}
	}
	return out, nil
}

// read is the record at key, and ok false when it is finished or gone.
func (u Unfinished[T]) read(tx Tx, key string) (record T, ok bool, err error) {
	value, err := tx.Get(u.Namespace, key)
	if errors.Is(err, ErrNotFound) {
		return record, false, nil
	}
	if err != nil {
		return record, false, err
	}
	return record, json.Unmarshal(value, &record) == nil && u.Is(record), nil
}
