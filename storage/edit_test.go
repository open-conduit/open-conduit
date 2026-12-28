package storage_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// kvStore is a store of records alone, which counts its transactions that
// write.
type kvStore struct {
	storage.Store
	kv     map[string]string
	writes int
	most   int // the records the largest wrote
}

type kvTx struct {
	storage.Tx
	s     *kvStore
	wrote int
}

func (s *kvStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	tx := &kvTx{s: s}
	err := fn(tx)
	if tx.wrote > 0 {
		s.writes, s.most = s.writes+1, max(s.most, tx.wrote)
	}
	return err
}

func (t *kvTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.s.kv[ns+"/"+key]; ok {
		return []byte(v), nil
	}
	return nil, storage.ErrNotFound
}

func (t *kvTx) Put(ns, key string, value []byte) error {
	t.wrote++
	t.s.kv[ns+"/"+key] = string(value)
	return nil
}

func (t *kvTx) Delete(ns, key string) error {
	t.wrote++
	delete(t.s.kv, ns+"/"+key)
	return nil
}

func (t *kvTx) List(ns, prefix string) (out []storage.Entry, err error) {
	for _, at := range slices.Sorted(maps.Keys(t.s.kv)) {
		if key := strings.TrimPrefix(at, ns+"/"); strings.HasPrefix(at, ns+"/"+prefix) {
			out = append(out, storage.Entry{Key: key, Value: []byte(t.s.kv[at])})
		}
	}
	return out, nil
}

// EditJSON writes the records edit changes and no other, a bounded number to a
// transaction, leaves alone what it can't read, and gives back an error of the
// store's.
func TestEditJSON(t *testing.T) {
	type record struct {
		Work string `json:"work"`
		Text string `json:"text,omitempty"`
	}
	s := &kvStore{kv: map[string]string{}}
	for i := range 240 {
		work := "mine"
		if i%2 == 1 {
			work = "other"
		}
		s.kv[fmt.Sprintf("ns/a/%03d", i)] = `{"work":"` + work + `","text":"word"}`
	}
	s.kv["ns/a/239"] = "not a record"
	edit := func(_ string, r *record) bool {
		if r.Work != "mine" || r.Text == "" {
			return false
		}
		r.Text = ""
		return true
	}
	for range 2 {
		if err := storage.EditJSON(context.Background(), s, time.Now, "ns", "a/", edit); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 240 {
		want := `{"work":"mine"}`
		if i%2 == 1 {
			want = `{"work":"other","text":"word"}`
		}
		if i == 239 {
			want = "not a record"
		}
		if got := s.kv[fmt.Sprintf("ns/a/%03d", i)]; got != want {
			t.Fatalf("record %d is %s, want %s", i, got, want)
		}
	}
	if s.writes != 3 || s.most > 50 {
		t.Fatalf("120 records were written in %d transactions, the largest of %d, and none a second time", s.writes, s.most)
	}
	if err := storage.EditJSONKeys(context.Background(), s, time.Now, "ns", []string{"a/000", "a/gone"}, func(_ string, r *record) bool { r.Text = "again"; return true }); err != nil {
		t.Fatal(err)
	}
	if got := s.kv["ns/a/000"]; got != `{"work":"mine","text":"again"}` {
		t.Fatalf("edited by key: %s", got)
	}
	failing := errors.New("store down")
	if err := storage.EditJSON(context.Background(), brokenStore{err: failing}, time.Now, "ns", "a/", edit); !errors.Is(err, failing) {
		t.Fatalf("a store that fails: %v", err)
	}
}

type brokenStore struct {
	storage.Store
	err error
}

func (s brokenStore) Transact(context.Context, storage.Guard, func(storage.Tx) error) error {
	return s.err
}
