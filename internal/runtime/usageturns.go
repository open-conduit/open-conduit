package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// UsageRunTurns is one run of a Work and what each of its turns used over some
// days (#1934): the figures of the usage records, and from the run's own record
// only what kind of news woke it and how it ended.
type UsageRunTurns struct {
	UsageOf
	// Execution is the run, with no more than its ID when its record has gone.
	Execution   domain.Execution
	LaunchState string
	// Trigger is the type of the Event that started the run, "" when unknown.
	Trigger string
	// Turns are in the order they ran, with LeftOut earlier ones not listed.
	Turns   []UsageTurn
	LeftOut int
}

// UsageTurn is what one turn of a run used.
type UsageTurn struct {
	// Turn is its number in the run, from 1.
	Turn               int
	StartedAt, EndedAt time.Time
	// WokenBy is the type of the Event that started or woke it, "" when unknown.
	WokenBy     string
	Attribution map[string]string
	Amounts     map[string]float64
}

// UsageTurns is what the turns of one Work used from one day to another
// (YYYY-MM-DD, both included) in the scopes sees allows, run by run in the order
// the runs were made. only, when set, is the one run to give. It lists the
// latest maxRuns runs and, over them all, the latest maxTurns turns; leftOut is
// how many earlier runs used something too. behind is as UsageDays has it.
func (s *Scheduler) UsageTurns(ctx context.Context, work, only domain.ID, from, to string, maxRuns, maxTurns int, sees func(domain.ID) bool) (runs []UsageRunTurns, leftOut int, behind bool, err error) {
	if work == "" || maxRuns < 1 || maxTurns < 1 {
		return nil, 0, false, storage.ErrInvalid
	}
	days, behind, err := s.usageRowsOf(ctx, usageByRun, from, to, sees)
	if err != nil {
		return nil, 0, false, err
	}
	byRun, turns := map[domain.ID]usageRows{}, map[domain.ID]int{}
	for _, u := range days {
		if u.WorkID != work || only != "" && u.ExecutionID != only {
			continue
		}
		if byRun[u.ExecutionID] == nil {
			byRun[u.ExecutionID] = usageRows{}
		}
		u.Day = ""
		key, err := u.key()
		if err != nil {
			return nil, 0, false, err
		}
		byRun[u.ExecutionID].add(key, u)
		turns[u.ExecutionID] += u.Turns
	}
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		runs, leftOut = nil, 0
		for id, rows := range byRun {
			r := UsageRunTurns{UsageOf: usageOf(rows, []string{"usd", "tokens"}, 1), Execution: domain.Execution{ID: id, WorkID: work}}
			x, err := tx.Execution(id)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			if err == nil {
				r.Execution = x
			}
			runs = append(runs, r)
		}
		slices.SortFunc(runs, func(a, b UsageRunTurns) int {
			return cmp.Or(cmp.Compare(a.Execution.Attempt, b.Execution.Attempt), strings.Compare(string(a.Execution.ID), string(b.Execution.ID)))
		})
		leftOut = max(0, len(runs)-maxRuns)
		runs = runs[leftOut:]
		// The latest turns are kept, so the last run is read first.
		room := maxTurns
		for i := range slices.Backward(runs) {
			r := &runs[i]
			if err := s.turnsInTx(ctx, tx, r, from, to, room, turns[r.Execution.ID]); err != nil {
				return err
			}
			room -= len(r.Turns)
		}
		return nil
	})
	if err != nil {
		return nil, 0, false, err
	}
	return runs, leftOut, behind, nil
}

// turnsInTx adds to r the latest room of its turns that ended from one day to
// another. counted is how many turns the days' rows have for it.
func (s *Scheduler) turnsInTx(ctx context.Context, tx storage.Tx, r *UsageRunTurns, from, to string, room, counted int) error {
	state, err := attemptState(tx, r.Execution.ID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	r.LaunchState = state.LaunchState
	typeOf := func(id domain.ID) string {
		if e := envelope(tx, id); e != nil {
			return e.Type
		}
		return ""
	}
	r.Trigger = typeOf(r.Execution.TriggerID)
	history := storage.EventHistory{Archive: s.options.EventArchive}
	for n := max(state.UsageRecords, counted); n > 0; n-- {
		a, err := history.EventByDelivery(ctx, tx, usageSource, usageDelivery(r.Execution.ID, n))
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		var u domain.UsageRecord
		if a.Event.Data.Schema != domain.SchemaExecutionUsage || json.Unmarshal(a.Event.Data.Data, &u) != nil {
			continue
		}
		t := UsageTurn{Turn: u.Segment, EndedAt: a.Event.OccurredAt, Attribution: u.Attribution, Amounts: u.Amounts}
		if u.StartedAt != nil {
			t.StartedAt = *u.StartedAt
		}
		if u.EndedAt != nil {
			t.EndedAt = *u.EndedAt
		}
		if day := t.EndedAt.UTC().Format(usageDayLayout); day < from || day > to {
			continue
		}
		if len(r.Turns) == room {
			r.LeftOut++
			continue
		}
		if t.Turn == 1 {
			t.WokenBy = r.Trigger
		}
		if i := u.Segment - 1 - state.DroppedSegments; i >= 0 && i < len(state.Segments) {
			if woke := typeOf(state.Segments[i].WakeEventID); woke != "" {
				t.WokenBy = woke
			}
		}
		r.Turns = append(r.Turns, t)
	}
	slices.Reverse(r.Turns)
	return nil
}

// usageSource is the source of the usage records, and usageDelivery the delivery
// ID of a run's nth.
const usageSource = "core.execution"

func usageDelivery(run domain.ID, n int) string {
	return "usage/" + string(run) + "/" + strconv.Itoa(n)
}
