package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Records is a store of nothing but an extension's own records, in memory, for
// testing how it takes a Work's words out of them (extension.WorkEraser).
// Of the core's records it knows Works, and Events by their delivery IDs.
type Records struct {
	storage.Store
	Works  map[domain.ID]domain.Work
	Events map[string]domain.AcceptedEvent

	mu sync.Mutex
	kv map[string][]byte
}

// Keep puts a record, as JSON.
func (r *Records) Keep(namespace, key string, record any) error {
	value, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return r.Transact(context.Background(), storage.Guard{}, func(tx storage.Tx) error { return tx.Put(namespace, key, value) })
}

// Record reads a record Keep put.
func (r *Records) Record(namespace, key string, record any) error {
	return r.Transact(context.Background(), storage.Guard{}, func(tx storage.Tx) error {
		value, err := tx.Get(namespace, key)
		if err != nil {
			return err
		}
		return json.Unmarshal(value, record)
	})
}

// Saying are the places that hold word, each a record's key and the fields to
// it ("intent/1: refused.detail"), in order.
func (r *Records) Saying(word string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for at, value := range r.kv {
		_, key, _ := strings.Cut(at, "\x00")
		if strings.Contains(key, word) {
			out = append(out, key)
		}
		var v any
		if json.Unmarshal(value, &v) != nil {
			if bytes.Contains(value, []byte(word)) {
				out = append(out, key)
			}
			continue
		}
		saying(v, word, "", func(path string) { out = append(out, key+": "+path) })
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func saying(v any, word, path string, found func(string)) {
	switch v := v.(type) {
	case string:
		if strings.Contains(v, word) {
			found(path)
		}
	case []any:
		for _, x := range v {
			saying(x, word, path, found)
		}
	case map[string]any:
		for name, x := range v {
			if strings.Contains(name, word) {
				found(path)
			}
			saying(x, word, strings.TrimPrefix(path+"."+name, "."), found)
		}
	}
}

func (r *Records) Transact(ctx context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	kv := maps.Clone(r.kv)
	if kv == nil {
		kv = map[string][]byte{}
	}
	if err := fn(recordsTx{r: r, kv: kv}); err != nil {
		return err
	}
	r.kv = kv
	return nil
}

type recordsTx struct {
	storage.Tx
	r  *Records
	kv map[string][]byte
}

func (t recordsTx) Get(namespace, key string) ([]byte, error) {
	if v, ok := t.kv[namespace+"\x00"+key]; ok {
		return bytes.Clone(v), nil
	}
	return nil, storage.ErrNotFound
}

func (t recordsTx) Put(namespace, key string, value []byte) error {
	t.kv[namespace+"\x00"+key] = bytes.Clone(value)
	return nil
}

func (t recordsTx) Delete(namespace, key string) error {
	delete(t.kv, namespace+"\x00"+key)
	return nil
}

func (t recordsTx) List(namespace, prefix string) ([]storage.Entry, error) {
	var out []storage.Entry
	for at, v := range t.kv {
		if key, ok := strings.CutPrefix(at, namespace+"\x00"); ok && strings.HasPrefix(key, prefix) {
			out = append(out, storage.Entry{Key: key, Value: bytes.Clone(v)})
		}
	}
	slices.SortFunc(out, func(a, b storage.Entry) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

func (t recordsTx) Work(id domain.ID) (domain.Work, error) {
	if w, ok := t.r.Works[id]; ok {
		return w, nil
	}
	return domain.Work{}, storage.ErrNotFound
}

func (t recordsTx) EventByDelivery(_, deliveryID string) (domain.AcceptedEvent, error) {
	if a, ok := t.r.Events[deliveryID]; ok {
		return a, nil
	}
	return domain.AcceptedEvent{}, storage.ErrNotFound
}

// Said is a T that says word everywhere it could: in each text field, in one
// item of each list, and in each part it may have. A test that keeps one,
// erases its Work and compares Records.Saying with the fields that are meant to
// stay fails when somebody adds a field and doesn't say which kind it is.
func Said[T any](word string) T {
	var record T
	say(reflect.ValueOf(&record).Elem(), word, 0)
	return record
}

func say(v reflect.Value, word string, depth int) {
	if depth > 8 || !v.CanSet() {
		return
	}
	switch v.Interface().(type) {
	case time.Time:
		v.Set(reflect.ValueOf(time.Unix(1, 0).UTC()))
		return
	case json.RawMessage:
		v.SetBytes(fmt.Appendf(nil, "%q", word))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(word)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		say(v.Elem(), word, depth+1)
	case reflect.Struct:
		for i := range v.NumField() {
			say(v.Field(i), word, depth+1)
		}
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte(word))
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		say(v.Index(0), word, depth+1)
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return
		}
		item := reflect.New(v.Type().Elem()).Elem()
		say(item, word, depth+1)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.ValueOf(word).Convert(v.Type().Key()), item)
	}
}
