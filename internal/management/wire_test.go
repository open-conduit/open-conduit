package management

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// The API shows a Work's display and a Wait's description as they were
// stored, with a timed Wait's due time.
func TestWireDisplayAndWaitDescription(t *testing.T) {
	w := domain.Work{ID: "work/1", Kind: "fixture.work", Display: &domain.WorkDisplay{Title: "Fix the example widget", Ref: "#1", Links: []domain.Link{{Label: "Issue #1", URL: "https://tracker.example/issues/1"}}}}
	b, _ := json.Marshal(toWork(w))
	var got map[string]json.RawMessage
	_ = json.Unmarshal(b, &got)
	if string(got["display"]) != `{"title":"Fix the example widget","ref":"#1","links":[{"label":"Issue #1","url":"https://tracker.example/issues/1"}]}` {
		t.Fatalf("work display %s", got["display"])
	}
	w.Display = nil
	b, _ = json.Marshal(toWork(w))
	got = nil
	_ = json.Unmarshal(b, &got)
	if _, ok := got["display"]; ok {
		t.Fatal("Work without a display shows one")
	}
	due := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	described := toWait(domain.Wait{ID: "wait/1", Description: "checks on PR #2", Progress: "3 of 7 checks finished", TimeoutTimerID: "t"}, due)
	if described.Description != "checks on PR #2" || described.Progress != "3 of 7 checks finished" || described.DueAt != "2026-10-25T09:00:00Z" {
		t.Fatalf("described wait %+v", described)
	}
	// Core describes a timed Wait when it is declared, not here.
	if timed := toWait(domain.Wait{ID: "wait/2", TimeoutTimerID: "t"}, due); timed.Description != "" || timed.DueAt != "2026-10-25T09:00:00Z" {
		t.Fatalf("timed wait %+v", timed)
	}
	if plain := toWait(domain.Wait{ID: "wait/3"}, time.Time{}); plain.Description != "" || plain.DueAt != "" {
		t.Fatalf("plain wait %+v", plain)
	}
}

// Work held for capacity says when it is next tried, and, when they are known,
// when the cause ends, whose capacity it is and what that said (#1848). A hold
// an earlier version placed says none of it, and a person's never does.
func TestWireCapacityHold(t *testing.T) {
	at := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	ends := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		hold runtime.Hold
		want string
	}{
		"a quota":            {runtime.Hold{Kind: runtime.HoldKindCapacity, Capacity: &runtime.CapacityHold{Of: "container", Refusal: "all used", ReasonCode: "runner_minutes", Detail: "all used", RetryAt: at.Add(time.Hour), EndsAt: &ends}}, `"kind":"capacity","until":"2026-12-27T10:00:00Z","capacity":"container","detail":"all used","ends_at":"2027-01-01T00:00:00Z"`},
		"without a code":     {runtime.Hold{Kind: runtime.HoldKindCapacity, Capacity: &runtime.CapacityHold{Of: "container", Refusal: "all busy", RetryAt: at.Add(time.Minute)}}, `"kind":"capacity","until":"2026-12-27T09:01:00Z","capacity":"container","detail":"all busy"`},
		"an executor's":      {runtime.Hold{Kind: runtime.HoldKindCapacity, Capacity: &runtime.CapacityHold{Of: "executor", RetryAt: at.Add(time.Minute)}}, `"kind":"capacity","until":"2026-12-27T09:01:00Z","capacity":"executor"`},
		"an earlier version": {runtime.Hold{Kind: runtime.HoldKindCapacity}, `"kind":"capacity"`},
		"a person's":         {runtime.Hold{}, ""},
	} {
		c.hold.EventID, c.hold.Reason, c.hold.At = "ev", "why", at
		want := `{"event_id":"ev","reason":"why","at":"2026-12-27T09:00:00Z"`
		if c.want != "" {
			want += "," + c.want
		}
		if got, _ := json.Marshal(toHold(c.hold)); string(got) != want+"}" {
			t.Errorf("%s: %s, want %s}", name, got, want)
		}
	}
}
