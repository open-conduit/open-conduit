package schedule_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	scpkg "github.com/open-conduit/open-conduit/extensions/schedule/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// TestRunsAreAnnouncedFromTheCheckpoint: the package announces each run that
// ended since the one it announced last, once and in order, passing over one
// that ended waiting and stopping at one still going; and the host sends it
// those runs alone, not the thousands before them (#1700). A host that
// predates pages sends it every run, and it announces the same: that is the
// control.
func TestRunsAreAnnouncedFromTheCheckpoint(t *testing.T) {
	const ns, scope, announced = "schedule/eng", "eng", 3000
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	work := domain.ID(sc.WorkID(ns, "report"))
	key := domain.CorrelationKey{Source: ns, ExternalID: sc.JobKey("report")}
	for _, unpaged := range []bool{false, true} {
		var runs []domain.Execution
		add := func(state domain.ExecutionState) {
			n := uint32(len(runs) + 1)
			x := domain.Execution{ID: domain.ID(fmt.Sprintf("%s/attempt/%d", work, n)), WorkID: work, Attempt: n, State: state, TriggerID: "slot", UpdatedAt: now}
			if state.Terminal() {
				x.FinishedAt = &now
			}
			runs = append(runs, x)
		}
		for range announced {
			add(domain.ExecutionCompleted)
		}
		// While the daemon was stopped, say.
		add(domain.ExecutionCompleted)
		add(domain.ExecutionWaiting)
		add(domain.ExecutionFailed)
		add(domain.ExecutionCompleted)
		add(domain.ExecutionRunning)

		b, err := scpkg.New()
		if err != nil {
			t.Fatal(err)
		}
		checkpoint, _ := json.Marshal(announced)
		opts := []sdktest.Option{sdktest.WithScopes(domain.Scope{ID: scope, Name: scope}), sdktest.WithExecutions(runs...), sdktest.WithKV(sc.RunsNamespace, sc.CheckpointKey(work), checkpoint),
			sdktest.WithWorks(domain.Work{ID: work, Kind: sc.WorkKind, ScopeID: scope, State: domain.WorkRunning, CorrelationKeys: []domain.CorrelationKey{key}}),
			sdktest.WithEvents(scope, domain.Event{ID: "slot", Type: sc.TypeSlot, Source: ns, DeliveryID: "slot", CorrelationKey: &key})}
		if unpaged {
			opts = append(opts, sdktest.WithUnpagedExecutions())
		}
		h := sdktest.New(t, b.Extension(), opts...)
		b.Attach(h.Server())
		if _, err := h.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: scope, Type: sc.Type, Name: "jobs",
			Config: json.RawMessage(`{"namespace":"schedule/eng","scope":"eng","jobs":[{"name":"report"}]}`)}}}); err != nil {
			t.Fatal(err)
		}
		before := h.RecordsRead()
		for range 2 { // The second pass has nothing left to announce.
			if err := h.RunTask(context.Background(), "schedule-runs"); err != nil {
				t.Fatal(err)
			}
		}
		read := h.RecordsRead() - before
		var got []string
		for _, a := range h.Events() {
			if slices.Contains(sc.RunTypes, a.Event.Type) {
				var p sc.RunPayload
				if err := json.Unmarshal(a.Event.Data.Data, &p); err != nil {
					t.Fatal(err)
				}
				got = append(got, fmt.Sprintf("%d %s", p.Attempt, p.Outcome))
			}
		}
		if want := []string{"3001 completed", "3003 failed", "3004 completed"}; !slices.Equal(got, want) {
			t.Errorf("unpaged %v: announced %v, want %v", unpaged, got, want)
		}
		// Each pass reads the job's Work, and the runs after its checkpoint:
		// all five, then the one still going.
		if most := 2 + 5 + 1; !unpaged && read > most {
			t.Errorf("the host sent %d records, want at most %d", read, most)
		} else if unpaged && read <= announced {
			t.Errorf("negative control: a host without pages sent only %d records; the bound catches nothing", read)
		}
	}
}
