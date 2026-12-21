package chatcompletions_test

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// memStore is a small serializable public-contract store: namespaced KV
// and the state reads the executor makes. Only what is in works, scopes and
// executions is visible, as over the protocol: Work of a scope that doesn't
// use the executor now is not found.
type memStore struct {
	mu         sync.Mutex
	kv         map[string][]byte
	works      map[domain.ID]domain.Work
	scopes     map[domain.ID]bool
	executions map[domain.ID]domain.Execution
	// puts counts the commits that wrote each key, and most is the most
	// bytes one commit wrote.
	puts map[string]int
	most int
	// workReads counts the reads of one Work by its ID.
	workReads int
}

func newMemStore() *memStore {
	return &memStore{kv: map[string][]byte{}, works: map[domain.ID]domain.Work{}, scopes: map[domain.ID]bool{}, executions: map[domain.ID]domain.Execution{}, puts: map[string]int{}}
}

func (s *memStore) Transact(ctx context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := &memTx{s: s, kv: maps.Clone(s.kv), puts: map[string]int{}}
	if err := fn(tx); err != nil {
		return err
	}
	s.kv = tx.kv
	size := 0
	for k, n := range tx.puts {
		s.puts[k]++
		size += n
	}
	s.most = max(s.most, size)
	return nil
}

type memTx struct {
	storage.Tx
	s    *memStore
	kv   map[string][]byte
	puts map[string]int
}

func (t *memTx) Get(ns, key string) ([]byte, error) {
	v, ok := t.kv[ns+"\x00"+key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return bytes.Clone(v), nil
}

func (t *memTx) List(ns, prefix string) ([]storage.Entry, error) {
	var out []storage.Entry
	for k, v := range t.kv {
		if key, ok := strings.CutPrefix(k, ns+"\x00"); ok && strings.HasPrefix(key, prefix) {
			out = append(out, storage.Entry{Key: key, Value: bytes.Clone(v)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (t *memTx) Put(ns, key string, value []byte) error {
	t.kv[ns+"\x00"+key] = bytes.Clone(value)
	t.puts[key] = len(value)
	return nil
}

func (t *memTx) Delete(ns, key string) error {
	delete(t.kv, ns+"\x00"+key)
	return nil
}

func (t *memTx) Work(id domain.ID) (domain.Work, error) {
	t.s.workReads++
	if w, ok := t.s.works[id]; ok && t.s.scopes[w.ScopeID] {
		return w, nil
	}
	return domain.Work{}, storage.ErrNotFound
}

func (t *memTx) ListWorks() ([]domain.Work, error) {
	var out []domain.Work
	for _, w := range t.s.works {
		if t.s.scopes[w.ScopeID] {
			out = append(out, w)
		}
	}
	return out, nil
}

func (t *memTx) LiveWorks() ([]domain.Work, error) {
	works, err := t.ListWorks()
	return slices.DeleteFunc(works, func(w domain.Work) bool { return w.State.Terminal() }), err
}

func (t *memTx) Scope(id domain.ID) (domain.Scope, error) {
	if t.s.scopes[id] {
		return domain.Scope{ID: id, Name: string(id)}, nil
	}
	return domain.Scope{}, storage.ErrNotFound
}

func (t *memTx) Execution(id domain.ID) (domain.Execution, error) {
	if x, ok := t.s.executions[id]; ok {
		return x, nil
	}
	return domain.Execution{}, storage.ErrNotFound
}
