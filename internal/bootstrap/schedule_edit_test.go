package bootstrap

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// editedJob is a schedule entry with one job, on a store's own timers and a
// clock the test moves.
type editedJob struct {
	t      *testing.T
	store  storage.Store
	timers *runtime.Timers
	now    time.Time
	ran    []string
}

const editStamp = "2 15:04"

func newEditedJob(t *testing.T, store storage.Store, now time.Time) *editedJob {
	t.Helper()
	ctx := context.Background()
	e := &editedJob{t: t, store: store, now: now}
	var err error
	if e.timers, err = runtime.NewTimers(store, func() time.Time { return e.now }, runtime.TimerOptions{Recurrences: map[string]runtime.RecurrenceFunc{sc.RecurrenceKind: sc.Recurrence}}); err != nil {
		t.Fatal(err)
	}
	if err = store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: "demo", Name: "demo"}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

// apply makes timing the job's, as one configure's pass does.
func (e *editedJob) apply(timing string) {
	e.t.Helper()
	settings, err := sc.ParseExtension([]byte(`{"namespace":"schedule/demo","scope":"demo","jobs":[{"name":"report",`+timing+`}]}`), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	res, err := sc.Ensure(context.Background(), e.store, e.now, e.timers, []sc.Entry{{Scope: "demo", Enabled: true, Settings: settings}})
	if err != nil || len(res.Codes) > 0 {
		e.t.Fatalf("applying %s at %s: %v %q", timing, e.now.Format(editStamp), err, res.Codes)
	}
}

// next is when the job's timer fires.
func (e *editedJob) next() time.Time {
	e.t.Helper()
	var timer domain.Timer
	if err := storage.View(context.Background(), e.store, e.now, func(tx storage.Tx) (err error) {
		timer, err = tx.Timer(domain.ID(sc.TimerID("schedule/demo", "report")))
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
	return timer.FireAt
}

// until fires what falls due up to and including to, each at its time.
func (e *editedJob) until(to time.Time) {
	e.t.Helper()
	for at := e.next(); !at.After(to); at = e.next() {
		if at.After(e.now) {
			e.now = at
		}
		fired, err := e.timers.Due(context.Background(), passLimit)
		if err != nil || len(fired) != 1 {
			e.t.Fatalf("at %s fired %+v (%v), want the job's timer", e.now.Format(editStamp), fired, err)
		}
		if p, ok := sc.Payload(fired[0].Event.Event); ok && fired[0].Fired {
			e.ran = append(e.ran, p.At.Format(editStamp)+" at "+e.now.Format(editStamp))
		}
	}
	e.now = to
}

// editedJobFollowsItsNewTimes: a job whose timing is edited is on the new one
// from that apply. An instant it has already run counts as run, whatever the
// new timing calls it and however many slots ago it was, and one it hasn't
// run is still caught up (#1424).
func editedJobFollowsItsNewTimes(t *testing.T, open func(*testing.T) storage.Store) {
	// London is on UTC all December.
	at := func(day, hour, minute int) time.Time {
		return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC)
	}
	for _, c := range []struct {
		name, from, to string
		start, edit    time.Time
		// down is when the daemon stopped, if it did before the edit.
		down  time.Time
		until time.Time
		// before and after are the runs either side of the edit, each the
		// slot's instant and when it ran.
		before, after []string
	}{
		{
			name: "fewer times a day", from: `"cron":"0 * * * *"`, to: `"cron":"0 9 * * *"`,
			start: at(21, 8, 30), edit: at(21, 11, 30), until: at(22, 9, 0),
			before: []string{"21 09:00 at 21 09:00", "21 10:00 at 21 10:00", "21 11:00 at 21 11:00"},
			after:  []string{"22 09:00 at 22 09:00"},
		},
		{
			name: "fewer times in another zone", from: `"cron":"0 * * * *"`, to: `"cron":"0 */2 * * *","time_zone":"Europe/London"`,
			start: at(21, 8, 30), edit: at(21, 11, 30), until: at(21, 15, 0),
			before: []string{"21 09:00 at 21 09:00", "21 10:00 at 21 10:00", "21 11:00 at 21 11:00"},
			after:  []string{"21 12:00 at 21 12:00", "21 14:00 at 21 14:00"},
		},
		{
			name: "only the zone", from: `"cron":"0 9 * * *"`, to: `"cron":"0 9 * * *","time_zone":"Europe/London"`,
			start: at(21, 8, 30), edit: at(21, 9, 1), until: at(22, 9, 0),
			before: []string{"21 09:00 at 21 09:00"},
			after:  []string{"22 09:00 at 22 09:00"},
		},
		{
			name: "at rewritten as cron", from: `"at":["09:00"]`, to: `"cron":"0 9 * * *"`,
			start: at(21, 8, 30), edit: at(21, 9, 1), until: at(22, 9, 0),
			before: []string{"21 09:00 at 21 09:00"},
			after:  []string{"22 09:00 at 22 09:00"},
		},
		{
			name: "an earlier time that hasn't run", from: `"cron":"0 9 * * *"`, to: `"cron":"0 8 * * *"`,
			start: at(21, 8, 30), edit: at(21, 10, 0), until: at(22, 9, 0),
			before: []string{"21 09:00 at 21 09:00"},
			after:  []string{"21 08:00 at 21 10:00", "22 08:00 at 22 08:00"},
		},
		{
			name: "a slot missed while the daemon was down", from: `"cron":"0 * * * *"`, to: `"cron":"0 * * * *"`,
			start: at(21, 8, 30), down: at(21, 9, 30), edit: at(21, 14, 10), until: at(21, 15, 0),
			before: []string{"21 09:00 at 21 09:00"},
			after:  []string{"21 14:00 at 21 14:10", "21 15:00 at 21 15:00"},
		},
		{
			name: "a slot missed while the daemon was down, and an edit", from: `"cron":"0 * * * *"`, to: `"cron":"0 */2 * * *","time_zone":"Europe/London"`,
			start: at(21, 8, 30), down: at(21, 9, 30), edit: at(21, 14, 10), until: at(21, 16, 0),
			before: []string{"21 09:00 at 21 09:00"},
			after:  []string{"21 14:00 at 21 14:10", "21 16:00 at 21 16:00"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEditedJob(t, open(t), c.start)
			e.apply(c.from)
			if !c.down.IsZero() {
				e.until(c.down)
				e.now = c.edit
			} else {
				e.until(c.edit)
			}
			if !slices.Equal(e.ran, c.before) {
				t.Fatalf("before the edit ran %q, want %q", e.ran, c.before)
			}
			e.ran = nil
			e.apply(c.to)
			e.until(c.until)
			if !slices.Equal(e.ran, c.after) {
				t.Fatalf("after the edit ran %q, want %q", e.ran, c.after)
			}
		})
	}
}

func TestEditedJobFollowsItsNewTimes(t *testing.T) {
	editedJobFollowsItsNewTimes(t, func(t *testing.T) storage.Store { return runtimetest.Store(t, "direct") })
}

func TestPostgresEditedJobFollowsItsNewTimes(t *testing.T) {
	editedJobFollowsItsNewTimes(t, func(t *testing.T) storage.Store {
		store, err := postgres.Backend.Open(context.Background(), postgresLocation(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	})
}
