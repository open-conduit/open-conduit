package extproc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

type retryStore struct {
	works map[domain.ID]domain.Work
	rows  map[string][]byte
}

func (s retryStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	return fn(retryTx{s: s})
}

type retryTx struct {
	storage.Tx
	s retryStore
}

func (t retryTx) Work(id domain.ID) (domain.Work, error) {
	if w, ok := t.s.works[id]; ok {
		return w, nil
	}
	return domain.Work{}, storage.ErrNotFound
}

func (t retryTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.s.rows[key]; ns == "core.scheduler.eligibility" && ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}

// state.retry answers what follows a Work's latest failure, null for one
// whose latest attempt didn't fail, and not another scope's (#1110).
func TestStateRetryReadsTheFailureInScope(t *testing.T) {
	due := time.Date(2026, 12, 21, 12, 5, 0, 0, time.UTC)
	key := func(work string) string {
		h := sha256.Sum256(fmt.Appendf(nil, "%d:%s", len(work), work))
		return hex.EncodeToString(h[:])
	}
	row := func(v map[string]any) []byte { b, _ := json.Marshal(v); return b }
	store := retryStore{
		works: map[domain.ID]domain.Work{"later": {ID: "later", ScopeID: "eng"}, "spent": {ID: "spent", ScopeID: "eng"}, "fine": {ID: "fine", ScopeID: "eng"}, "foreign": {ID: "foreign", ScopeID: "other"}},
		rows: map[string][]byte{
			key("later"):   row(map[string]any{"FailedExecutionID": "x1", "FailureCount": 1, "Blocked": true, "EligibleAt": due}),
			key("spent"):   row(map[string]any{"FailedExecutionID": "x2", "FailureCount": 3, "Blocked": true, "Exhausted": true}),
			key("foreign"): row(map[string]any{"FailedExecutionID": "x3", "FailureCount": 1}),
		},
	}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}}
	s, err := NewService(m, Deps{Store: store, Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"eng"} }})
	if err != nil {
		t.Fatal(err)
	}
	for work, want := range map[string]string{
		"later": `{"execution_id":"x1","failures":1,"blocked":true,"eligible_at":"2026-12-21T12:05:00Z"}`,
		"spent": `{"execution_id":"x2","failures":3,"blocked":true,"exhausted":true}`,
		"fine":  `null`,
	} {
		raw, _ := json.Marshal(protocol.StateParams{ID: work})
		out, err := s.Handle(context.Background(), "state.retry", raw)
		if got, _ := json.Marshal(out); err != nil || string(got) != want {
			t.Errorf("%s: %s %v, want %s", work, got, err, want)
		}
	}
	if _, err := s.Handle(context.Background(), "state.retry", []byte(`{"id":"foreign"}`)); protocol.ErrorCode(err) != protocol.CodeNotFound {
		t.Fatalf("another scope's Work: %v, want not_found", err)
	}
}
