package mcp

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// KeysNamespace holds the keys the bridge accepts Events on for a Work: those
// of its event waits and of its tasks. No Work owns them, and the records that
// say whose they were go when the Work ends, so this is how its Events are
// found when it is erased (EraseWork).
const KeysNamespace = Name + ".keys"

func workKeys(work domain.ID) string { return hashParts(string(work))[:32] + "/" }

// noteKey records that Events on key are work's.
func (b *Bridge) noteKey(ctx context.Context, h Host, work domain.ID, key domain.CorrelationKey) error {
	if work == "" {
		return nil
	}
	return h.Update(ctx, KeysNamespace, workKeys(work)+hashParts(key.Source, key.ExternalID)[:32], func([]byte, bool) ([]byte, error) {
		return json.Marshal(key)
	})
}

// EraseWork takes what the servers answered the Work out of what the bridge
// keeps: its calls' results, which a repeat is answered with, and its tasks. A
// call that isn't safe to send again keeps its mark, so it isn't. It returns
// the keys of the Events its waits and tasks brought.
func (b *Bridge) EraseWork(ctx context.Context, h EventHost, work domain.ID) ([]domain.CorrelationKey, error) {
	if err := eraseEach(ctx, h, CallsNamespace, func(m *callMark) bool {
		if m.Work != work {
			return false
		}
		m.Message, m.Output, m.Kept, m.Input = "", nil, false, ""
		return true
	}); err != nil {
		return nil, err
	}
	if err := eraseEach(ctx, h, TasksNamespace, func(r *taskRecord) bool {
		if r.Work != work || r.StatusMessage == "" {
			return false
		}
		r.StatusMessage = ""
		return true
	}); err != nil {
		return nil, err
	}
	rows, err := h.List(ctx, KeysNamespace, workKeys(work))
	if err != nil {
		return nil, err
	}
	var keys []domain.CorrelationKey
	for _, row := range rows {
		var k domain.CorrelationKey
		if json.Unmarshal(row.Value, &k) == nil {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// eraseEach edits the records of a namespace that edit says it changes.
func eraseEach[T any](ctx context.Context, h EventHost, namespace string, edit func(*T) bool) error {
	rows, err := h.List(ctx, namespace, "")
	if err != nil {
		return err
	}
	errSame := errors.New("nothing to erase")
	for _, row := range rows {
		var record T
		if json.Unmarshal(row.Value, &record) != nil || !edit(&record) {
			continue
		}
		if err := h.Update(ctx, namespace, row.Key, func(old []byte, found bool) ([]byte, error) {
			var record T
			if !found || json.Unmarshal(old, &record) != nil || !edit(&record) {
				return nil, errSame
			}
			return json.Marshal(record)
		}); err != nil && !errors.Is(err, errSame) && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	return nil
}
