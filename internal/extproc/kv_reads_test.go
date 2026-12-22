package extproc

import (
	"context"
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
