package extproc

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// kvStore answers KV reads only through View: a Transact fails the test, so
// a package reading its own keys is shown not to queue for the writer, nor
// to hold it while it reads (#1130).
type kvStore struct{ t *testing.T }

func (s kvStore) Transact(context.Context, storage.Guard, func(storage.Tx) error) error {
	s.t.Error("a KV read took the writer")
	return storage.ErrInvalid
}

func (s kvStore) View(_ context.Context, fn func(storage.Tx) error) error {
	return fn(storage.ReadOnly(kvTx{}))
}

type kvTx struct{ storage.Tx }

func (kvTx) Get(_, key string) ([]byte, error) {
	if key == "held" {
		return []byte(`1`), nil
	}
	return nil, storage.ErrNotFound
}

func (kvTx) List(_, _ string) ([]storage.Entry, error) {
	return []storage.Entry{{Key: "held", Value: []byte(`1`)}}, nil
}

func TestKVReadsLeaveTheWriterAlone(t *testing.T) {
	ctx := context.Background()
	s := &Service{name: "fixture", deps: Deps{Store: kvStore{t}, Now: time.Now}}
	got, err := s.kvGet(ctx, protocol.KVGetParams{Namespace: "fixture", Key: "held"})
	if err != nil || !got.Found || got.Entry.Version != Version([]byte(`1`)) {
		t.Fatalf("get: %+v, %v", got, err)
	}
	if got, err = s.kvGet(ctx, protocol.KVGetParams{Namespace: "fixture", Key: "absent"}); err != nil || got.Found {
		t.Fatalf("absent: %+v, %v", got, err)
	}
	if list, err := s.kvList(ctx, protocol.KVListParams{Namespace: "fixture"}); err != nil || len(list.Entries) != 1 {
		t.Fatalf("list: %+v, %v", list, err)
	}
}

// manyKV holds more under one namespace than a message does.
type manyKV struct{ kvStore }

func (s manyKV) View(_ context.Context, fn func(storage.Tx) error) error {
	return fn(storage.ReadOnly(manyTx{}))
}

type manyTx struct{ storage.Tx }

func (manyTx) List(_, _ string) ([]storage.Entry, error) {
	var out []storage.Entry
	for i := range 80 {
		out = append(out, storage.Entry{Key: fmt.Sprintf("k%02d", i), Value: make([]byte, 256<<10)})
	}
	return out, nil
}

// kv.list pages when asked to (#1178): each page fits a message with room to
// spare, and following next reads every entry once. A caller that predates
// pages gets them all in one answer and no next, never a part of them.
func TestKVListPages(t *testing.T) {
	ctx := context.Background()
	s := &Service{name: "fixture", deps: Deps{Store: manyKV{kvStore{t}}, Now: time.Now}}
	p := protocol.KVListParams{Namespace: "fixture", Paged: true}
	var keys []string
	pages := 0
	for {
		got, err := s.kvList(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if raw, err := json.Marshal(got); err != nil || len(raw) > protocol.MaxKVPageBytes {
			t.Fatalf("page %d is %d bytes, over %d: %v", pages, len(raw), protocol.MaxKVPageBytes, err)
		}
		pages++
		for _, e := range got.Entries {
			keys = append(keys, e.Key)
			if e.Version != Version(e.Value) {
				t.Fatalf("%s has version %q", e.Key, e.Version)
			}
		}
		if got.Next == "" {
			break
		}
		p.After = got.Next
	}
	if len(keys) != 80 || keys[0] != "k00" || keys[79] != "k79" || !slices.IsSorted(keys) || pages < 3 {
		t.Fatalf("%d pages listed %v", pages, keys)
	}
	if got, err := s.kvList(ctx, protocol.KVListParams{Namespace: "fixture"}); err != nil || len(got.Entries) != 80 || got.Next != "" {
		t.Fatalf("a list without pages: %d entries, next %q, %v", len(got.Entries), got.Next, err)
	}
}
