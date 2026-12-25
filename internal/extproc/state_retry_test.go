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
	"github.com/open-conduit/open-conduit/internal/runtime"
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
	if v, ok := t.s.rows[key]; (ns == "core.scheduler.eligibility" || ns == "core.manual.hold") && ok {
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

// state.hold answers what keeps a Work from starting, with when it is tried by
// itself for one at a usage limit, null for one nothing holds, and not another
// scope's (#1404).
func TestStateHoldReadsTheHoldInScope(t *testing.T) {
	at, resets := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 5, 46, 0, 0, time.UTC)
	key := func(work string) string {
		h := sha256.Sum256(fmt.Appendf(nil, "%d:%s", len(work), work))
		return hex.EncodeToString(h[:])
	}
	row := func(h runtime.Hold) []byte { b, _ := json.Marshal(h); return b }
	store := retryStore{
		works: map[domain.ID]domain.Work{"limited": {ID: "limited", ScopeID: "eng"}, "mine": {ID: "mine", ScopeID: "eng"}, "free": {ID: "free", ScopeID: "eng"}, "foreign": {ID: "foreign", ScopeID: "other"}},
		rows: map[string][]byte{
			key("limited"): row(runtime.Hold{EventID: "h1", Kind: runtime.HoldKindUsageLimit, Reason: "at its limit", At: at, Limit: &runtime.LimitHold{AccountID: "secret-id", Until: resets.Add(2 * time.Minute), ResetsAt: &resets}}),
			key("mine"):    row(runtime.Hold{EventID: "h2", Reason: "later", At: at}),
			key("foreign"): row(runtime.Hold{EventID: "h3", At: at}),
		},
	}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}}
	s, err := NewService(m, Deps{Store: store, Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"eng"} }})
	if err != nil {
		t.Fatal(err)
	}
	for work, want := range map[string]string{
		"limited": `{"kind":"usage_limit","reason":"at its limit","at":"2026-12-25T03:00:00Z","until":"2026-12-25T05:48:00Z","resets_at":"2026-12-25T05:46:00Z"}`,
		"mine":    `{"reason":"later","at":"2026-12-25T03:00:00Z"}`,
		"free":    `null`,
	} {
		raw, _ := json.Marshal(protocol.StateParams{ID: work})
		out, err := s.Handle(context.Background(), "state.hold", raw)
		if got, _ := json.Marshal(out); err != nil || string(got) != want {
			t.Errorf("%s: %s %v, want %s", work, got, err, want)
		}
	}
	if _, err := s.Handle(context.Background(), "state.hold", []byte(`{"id":"foreign"}`)); protocol.ErrorCode(err) != protocol.CodeNotFound {
		t.Fatalf("another scope's Work: %v, want not_found", err)
	}
}
