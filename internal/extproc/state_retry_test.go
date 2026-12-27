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
// itself for one at a usage limit or refused for capacity, null for one nothing
// holds, and not another scope's (#1404). A refusal's code, text and whole end
// come with it (#1678), and a hold an earlier version placed has none of them.
// An outage comes with which service it is and never whose account (#1681), and
// a secret that isn't stored with its name in the config (#1823).
func TestStateHoldReadsTheHoldInScope(t *testing.T) {
	at, resets := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 5, 46, 0, 0, time.UTC)
	ends := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	key := func(work string) string {
		h := sha256.Sum256(fmt.Appendf(nil, "%d:%s", len(work), work))
		return hex.EncodeToString(h[:])
	}
	row := func(h runtime.Hold) []byte { b, _ := json.Marshal(h); return b }
	store := retryStore{
		works: map[domain.ID]domain.Work{"limited": {ID: "limited", ScopeID: "eng"}, "away": {ID: "away", ScopeID: "eng"}, "unset": {ID: "unset", ScopeID: "eng"}, "mine": {ID: "mine", ScopeID: "eng"}, "spent": {ID: "spent", ScopeID: "eng"}, "busy": {ID: "busy", ScopeID: "eng"}, "older": {ID: "older", ScopeID: "eng"}, "free": {ID: "free", ScopeID: "eng"}, "foreign": {ID: "foreign", ScopeID: "other"}},
		rows: map[string][]byte{
			key("limited"): row(runtime.Hold{EventID: "h1", Kind: runtime.HoldKindUsageLimit, Reason: "at its limit", At: at, Limit: &runtime.LimitHold{AccountID: "secret-id", Until: resets.Add(2 * time.Minute), ResetsAt: &resets}}),
			key("away"):    row(runtime.Hold{EventID: "h7", Kind: runtime.HoldKindOutage, Reason: "Waiting for Anthropic to answer.", At: at, Outage: &runtime.OutageHold{Key: "k", Service: "Anthropic", AccountID: "secret-id", Until: at.Add(5 * time.Minute)}}),
			key("unset"):   row(runtime.Hold{EventID: "h8", Kind: runtime.HoldKindSecret, Reason: "Waiting for it.", At: at, Secret: &runtime.SecretHold{Name: "openrouter"}}),
			key("mine"):    row(runtime.Hold{EventID: "h2", Reason: "later", At: at}),
			key("foreign"): row(runtime.Hold{EventID: "h3", At: at}),
			key("spent"):   row(runtime.Hold{EventID: "h4", Kind: runtime.HoldKindCapacity, Reason: "waiting", At: at, Capacity: &runtime.CapacityHold{ReasonCode: "runner_minutes", Detail: "all used", RetryAt: at.Add(time.Hour), EndsAt: &ends}}),
			key("busy"):    row(runtime.Hold{EventID: "h5", Kind: runtime.HoldKindCapacity, Reason: "waiting", At: at, Capacity: &runtime.CapacityHold{RetryAt: at.Add(time.Minute)}}),
			key("older"):   row(runtime.Hold{EventID: "h6", Kind: runtime.HoldKindCapacity, Reason: "waiting", At: at}),
		},
	}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}}
	s, err := NewService(m, Deps{Store: store, Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"eng"} }})
	if err != nil {
		t.Fatal(err)
	}
	for work, want := range map[string]string{
		"limited": `{"kind":"usage_limit","reason":"at its limit","at":"2026-12-25T03:00:00Z","until":"2026-12-25T05:48:00Z","resets_at":"2026-12-25T05:46:00Z"}`,
		"away":    `{"kind":"outage","reason":"Waiting for Anthropic to answer.","at":"2026-12-25T03:00:00Z","until":"2026-12-25T03:05:00Z","reason_code":"provider_unavailable","detail":"Anthropic isn't answering"}`,
		"unset":   "{\"kind\":\"secret\",\"reason\":\"Waiting for it.\",\"at\":\"2026-12-25T03:00:00Z\",\"reason_code\":\"secret_unavailable\",\"detail\":\"the secret `openrouter` isn't stored\"}",
		"mine":    `{"reason":"later","at":"2026-12-25T03:00:00Z"}`,
		"free":    `null`,
		"spent":   `{"kind":"capacity","reason":"waiting","at":"2026-12-25T03:00:00Z","until":"2026-12-25T04:00:00Z","resets_at":"2027-01-01T00:00:00Z","reason_code":"runner_minutes","detail":"all used"}`,
		"busy":    `{"kind":"capacity","reason":"waiting","at":"2026-12-25T03:00:00Z","until":"2026-12-25T03:01:00Z"}`,
		"older":   `{"kind":"capacity","reason":"waiting","at":"2026-12-25T03:00:00Z"}`,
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

// state.start_delay answers why ready Work hasn't started and whether it only
// waits its turn, null for Work nothing is known to keep back and for held
// Work, which state.hold answers, and not another scope's (#1707).
func TestStateStartDelayReadsWhyInScope(t *testing.T) {
	held := sha256.Sum256([]byte("4:held"))
	hold, _ := json.Marshal(runtime.Hold{EventID: "h1", Reason: "later", At: time.Unix(0, 0)})
	work := func(id, scope domain.ID) domain.Work {
		return domain.Work{ID: id, ScopeID: scope, State: domain.WorkReady}
	}
	deps := Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"eng"} }, Store: retryStore{
		works: map[domain.ID]domain.Work{"queued": work("queued", "eng"), "off": work("off", "eng"), "next": work("next", "eng"), "held": work("held", "eng"), "foreign": work("foreign", "other")},
		rows:  map[string][]byte{hex.EncodeToString(held[:]): hold},
	}, StartDelay: func(_ context.Context, w domain.Work) (string, bool, error) {
		switch w.ID {
		case "off":
			return "scope_inactive", false, nil
		case "next":
			return "", false, nil
		}
		return "capacity_scope", true, nil
	}}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}}
	ask := func(deps Deps, id string) (string, error) {
		t.Helper()
		s, err := NewService(m, deps)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(protocol.StateParams{ID: id})
		out, err := s.Handle(context.Background(), "state.start_delay", raw)
		got, _ := json.Marshal(out)
		return string(got), err
	}
	for id, want := range map[string]string{"queued": `{"code":"capacity_scope","queued":true}`, "off": `{"code":"scope_inactive"}`, "next": `null`, "held": `null`} {
		if got, err := ask(deps, id); err != nil || got != want {
			t.Errorf("%s: %s %v, want %s", id, got, err, want)
		}
	}
	if _, err := ask(deps, "foreign"); protocol.ErrorCode(err) != protocol.CodeNotFound {
		t.Fatalf("another scope's Work: %v, want not_found", err)
	}
	deps.StartDelay = nil
	if _, err := ask(deps, "queued"); protocol.ErrorCode(err) != protocol.CodeUnsupported {
		t.Fatalf("a host that can't say: %v, want unsupported", err)
	}
}
