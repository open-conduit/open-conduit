package storage

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// editPiece is how many records one transaction of EditJSON writes.
const editPiece = 50

// EditJSON changes the records under prefix of a namespace whose values are
// JSON: edit is given each and says whether it changed it. It reads them
// without the writer, and writes those to change a few to a transaction, each
// read again there. A value that isn't a T's JSON is left alone.
func EditJSON[T any](ctx context.Context, s Store, now func() time.Time, namespace, prefix string, edit func(key string, record *T) (changed bool)) error {
	var keys []string
	if err := View(ctx, s, now(), func(tx Tx) error {
		keys = nil
		rows, err := tx.List(namespace, prefix)
		if err != nil {
			return err
		}
		for _, row := range rows {
			var record T
			if json.Unmarshal(row.Value, &record) == nil && edit(row.Key, &record) {
				keys = append(keys, row.Key)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return EditJSONKeys(ctx, s, now, namespace, keys, edit)
}

// EditJSONKeys is EditJSON on the records of keys. One that has gone is left
// out.
func EditJSONKeys[T any](ctx context.Context, s Store, now func() time.Time, namespace string, keys []string, edit func(key string, record *T) (changed bool)) error {
	for piece := range slices.Chunk(keys, editPiece) {
		if err := s.Transact(ctx, Guard{Now: now()}, func(tx Tx) error {
			for _, key := range piece {
				value, err := tx.Get(namespace, key)
				if errors.Is(err, ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				var record T
				if json.Unmarshal(value, &record) != nil || !edit(key, &record) {
					continue
				}
				if value, err = json.Marshal(record); err != nil {
					return err
				}
				if err = tx.Put(namespace, key, value); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
