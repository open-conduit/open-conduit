package bootstrap

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	ghpkg "github.com/open-conduit/open-conduit/extensions/github/pkg"
	scpkg "github.com/open-conduit/open-conduit/extensions/schedule/pkg"
	slpkg "github.com/open-conduit/open-conduit/extensions/slack/pkg"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/inprocsdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
	"github.com/open-conduit/open-conduit/storage"
)

const clockTask = "acme/acme-sync"

// clockPackage is a package using the fixture's scope, with one task.
func clockPackage() *installed {
	return &installed{m: protocol.Manifest{Name: "acme", Provides: protocol.Provides{
		Extensions: []protocol.ExtensionDecl{{Type: "acme"}},
		Tasks:      []protocol.TaskDecl{{Name: "acme-sync", IntervalSeconds: 5}},
	}}}
}

// clockDaemon is a daemon over f, as a fresh start finds it, whose generation
// gives the package the fixture's scopes.
func clockDaemon(t *testing.T, f conformance.RuntimeFixture) *daemon {
	t.Helper()
	d := quietDaemon(f)
	s := &config.Snapshot{Scopes: map[domain.ID]*config.EffectiveScope{}}
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		scopes, err := tx.ListScopes()
		for _, sc := range scopes {
			s.Order = append(s.Order, sc.ID)
			s.Scopes[sc.ID] = &config.EffectiveScope{ID: sc.ID, Enabled: true, Extensions: []config.Extension{{Type: "acme"}}}
		}
		return err
	})
	d.external.current.Store(&generationSnapshot{s: s, gen: 1})
	return d
}

// taskPass is one host pass over the tasks, waited for.
func taskPass(d *daemon, x *installed, tasks map[string]task) {
	ctx := context.Background()
	d.loadTaskSleeps(ctx)
	d.wakeSleepingTasks(ctx, []*installed{x})
	for key, t := range tasks {
		d.runTask(ctx, x, key, t)
	}
	d.wg.Wait()
}

func countingTask(calls *atomic.Int64, result func() protocol.TaskRunResult) map[string]task {
	return map[string]task{clockTask: {Name: "acme-sync", Pace: 5 * time.Second, Run: func(context.Context) (protocol.TaskRunResult, error) {
		calls.Add(1)
		return result(), nil
	}}}
}

func TestTaskUntilTHoldsAcrossARestart(t *testing.T) {
	f := quietFixture(t)
	x := clockPackage()
	d := clockDaemon(t, f)
	at := f.Clock.Now().Add(20 * time.Minute)
	var calls atomic.Int64
	tasks := countingTask(&calls, func() protocol.TaskRunResult { return protocol.TaskRunResult{NextRunAt: &at} })
	taskPass(d, x, tasks)
	if calls.Load() != 1 {
		t.Fatalf("first pass made %d calls", calls.Load())
	}
	f.Clock.Advance(19 * time.Minute)
	taskPass(d, x, tasks)

	restarted := clockDaemon(t, f)
	taskPass(restarted, x, tasks)
	if calls.Load() != 1 {
		t.Fatalf("called %d times before T, across a restart", calls.Load())
	}
	f.Clock.Advance(time.Minute)
	taskPass(restarted, x, tasks)
	if calls.Load() != 2 {
		t.Fatalf("called %d times at T, want 2", calls.Load())
	}
}

func TestTaskCannotSleepPastTheBound(t *testing.T) {
	f := quietFixture(t)
	x := clockPackage()
	d := clockDaemon(t, f)
	far := f.Clock.Now().Add(24 * 365 * time.Hour)
	var calls atomic.Int64
	tasks := countingTask(&calls, func() protocol.TaskRunResult { return protocol.TaskRunResult{NextRunAt: &far} })
	taskPass(d, x, tasks)
	f.Clock.Advance(protocol.MaxTaskSleep - time.Second)
	taskPass(d, x, tasks)
	if calls.Load() != 1 {
		t.Fatalf("called %d times inside the bound", calls.Load())
	}
	f.Clock.Advance(time.Second)
	taskPass(d, x, tasks)
	if calls.Load() != 2 {
		t.Fatalf("a task asking for a year wasn't run at the bound: %d calls", calls.Load())
	}
}

func TestTaskNamingAFamilyRunsOnceAfterItsEvent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		family string
		want   int64
	}{{"its family", "fixture.changed", 1}, {"another family", "fixture.other", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f := quietFixture(t)
			x := clockPackage()
			d := clockDaemon(t, f)
			var calls atomic.Int64
			tasks := countingTask(&calls, func() protocol.TaskRunResult {
				return protocol.TaskRunResult{Wake: &protocol.TaskWake{Families: []string{tc.family}}}
			})
			// The first run has no baseline, so a second takes one.
			taskPass(d, x, tasks)
			taskPass(d, x, tasks)
			settled := calls.Load()
			f.Clock.Advance(time.Minute)
			taskPass(d, x, tasks)
			if calls.Load() != settled {
				t.Fatalf("ran with nothing accepted: %d calls after %d", calls.Load(), settled)
			}
			runtimetest.RequireAccept(t, f, "trigger/clock", &quietKey)
			if err := f.Store.Transact(context.Background(), storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
				scopes, err := tx.ListScopes()
				if err != nil || len(scopes) == 0 {
					return err
				}
				return tx.SetEventScope("trigger/clock", scopes[0].ID)
			}); err != nil {
				t.Fatal(err)
			}
			taskPass(d, x, tasks)
			taskPass(d, x, tasks)
			if got := calls.Load() - settled; got != tc.want {
				t.Fatalf("ran %d times after the Event, want %d", got, tc.want)
			}
		})
	}
}

func TestTaskOnlyOnItsIntervalBehavesAsBefore(t *testing.T) {
	f := quietFixture(t)
	x := clockPackage()
	d := clockDaemon(t, f)
	var calls atomic.Int64
	tasks := countingTask(&calls, func() protocol.TaskRunResult { return protocol.TaskRunResult{} })
	taskPass(d, x, tasks)
	f.Clock.Advance(4 * time.Second)
	taskPass(d, x, tasks)
	if calls.Load() != 1 {
		t.Fatalf("called %d times inside the interval", calls.Load())
	}
	f.Clock.Advance(time.Second)
	taskPass(d, x, tasks)
	if calls.Load() != 2 {
		t.Fatalf("called %d times at the interval", calls.Load())
	}
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		rows, err := tx.List(taskNamespace, "")
		if len(rows) != 0 {
			t.Fatalf("an interval task stored a wait: %v", rows)
		}
		return err
	})
}

func TestTaskWakeRunsASleepingTask(t *testing.T) {
	f := quietFixture(t)
	x := clockPackage()
	d := clockDaemon(t, f)
	d.nudge = make(chan struct{}, 1)
	at := f.Clock.Now().Add(30 * time.Minute)
	var calls atomic.Int64
	tasks := countingTask(&calls, func() protocol.TaskRunResult { return protocol.TaskRunResult{NextRunAt: &at} })
	taskPass(d, x, tasks)
	d.wakeTask(clockTask)
	taskPass(d, x, tasks)
	taskPass(d, x, tasks)
	if calls.Load() != 2 {
		t.Fatalf("called %d times, want one more after the wake", calls.Load())
	}
}

// A configuration or secret that changes runs a sleeping task again, and one
// that changes while a task's first run is under way isn't lost: that run may
// have read what was there before, and the task has no wait yet to cut short.
func TestAChangeRunsTasksAgain(t *testing.T) {
	f := quietFixture(t)
	x := clockPackage()
	d := clockDaemon(t, f)
	var calls atomic.Int64
	changing := true
	tasks := countingTask(&calls, func() protocol.TaskRunResult {
		if changing {
			d.wakePackageTasks()
		}
		return protocol.TaskRunResult{Idle: true}
	})
	taskPass(d, x, tasks) // changes under it
	changing = false
	taskPass(d, x, tasks)
	taskPass(d, x, tasks)
	if calls.Load() != 2 {
		t.Fatalf("called %d times, want one more after the change during the first run", calls.Load())
	}
	d.wakePackageTasks()
	taskPass(d, x, tasks)
	taskPass(d, x, tasks)
	if calls.Load() != 3 {
		t.Fatalf("called %d times, want one more after the change while it slept", calls.Load())
	}
}

// Only a running extension's tasks have a pass to run them, so a change leaves
// a daemon owing nothing for one that isn't running, whether it stopped before
// the change or by it, and after a restart, which reads its wait back (#1718).
// Added back, it still runs on the configuration it comes back to.
func TestAStoppedExtensionsTasksOweNothing(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	x := clockPackage()
	d := clockDaemon(t, f)
	d.dutyRan(ctx, dutyRetention, f.Clock.Now().Add(d.o.RetentionInterval))
	var calls atomic.Int64
	tasks := countingTask(&calls, func() protocol.TaskRunResult {
		return protocol.TaskRunResult{Wake: &protocol.TaskWake{Families: []string{"fixture.changed"}}}
	})
	owes := func(when string, want int) {
		t.Helper()
		q, err := d.quiescence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		woken := 0
		for _, r := range q.Reasons {
			if r.Code == "package_task_woken" {
				woken = r.Count
			}
		}
		if woken != want || q.Quiescent != (want == 0) {
			t.Fatalf("%s: quiescent %t for %+v, want %d woken", when, q.Quiescent, q.Reasons, want)
		}
	}
	ran := func(when string, want int64) {
		t.Helper()
		before := calls.Load()
		taskPass(d, x, tasks)
		taskPass(d, x, tasks)
		if got := calls.Load() - before; got != want {
			t.Fatalf("%s: ran %d times, want %d", when, got, want)
		}
	}
	d.external.packages = []*installed{x}
	ran("first run, and one with a baseline", 2)
	owes("settled", 0)
	d.wakePackageTasks()
	owes("a change while it runs", 1)
	ran("a change while it runs", 1)
	owes("run on the change", 0)

	d.wakePackageTasks()
	d.external.packages = nil
	owes("stopped by the change", 0)
	d.wakePackageTasks()
	owes("a later change", 0)
	d.external.packages = []*installed{x}
	owes("added back", 1)
	ran("added back", 1)
	owes("run once added back", 0)

	d.external.packages = nil
	d = clockDaemon(t, f)
	d.runPackageTasks(ctx)
	owes("restarted without it", 0)
	d.wakePackageTasks()
	owes("a change after the restart", 0)
	d.external.packages = []*installed{x}
	d.wakePackageTasks()
	ran("added back after the restart", 1)
	owes("run once added back after the restart", 0)

	// A new version of it may have dropped the task.
	upgraded := clockPackage()
	upgraded.m.Provides.Tasks = nil
	d.external.packages = []*installed{upgraded}
	d.wakePackageTasks()
	owes("a change once it has no such task", 0)
}

// What a task's wait names may happen while its extension isn't running, or
// the daemon isn't. The wait stands, so the task runs once it is added back.
func TestAnExtensionAddedBackMissesNothingItWaitedFor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		happened bool
		want     int64
	}{{"an Event it waited for", true, 1}, {"nothing", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f := quietFixture(t)
			x := clockPackage()
			d := clockDaemon(t, f)
			var calls atomic.Int64
			tasks := countingTask(&calls, func() protocol.TaskRunResult {
				return protocol.TaskRunResult{Wake: &protocol.TaskWake{Families: []string{"fixture.changed"}}}
			})
			taskPass(d, x, tasks)
			taskPass(d, x, tasks)
			settled := calls.Load()

			// Restarted without it: no pass sees the package.
			d = clockDaemon(t, f)
			d.runPackageTasks(context.Background())
			d.wakePackageTasks()
			if tc.happened {
				runtimetest.RequireAccept(t, f, "trigger/clock", &quietKey)
				if err := f.Store.Transact(context.Background(), storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
					scopes, err := tx.ListScopes()
					if err != nil || len(scopes) == 0 {
						return err
					}
					return tx.SetEventScope("trigger/clock", scopes[0].ID)
				}); err != nil {
					t.Fatal(err)
				}
			}
			d.runPackageTasks(context.Background())

			// Started with it, so no change marks it: the wait alone tells.
			d = clockDaemon(t, f)
			taskPass(d, x, tasks)
			taskPass(d, x, tasks)
			if got := calls.Load() - settled; got != tc.want {
				t.Fatalf("ran %d times once added back, want %d", got, tc.want)
			}
		})
	}
}

// TestIdleComposedTasksMakeNoCalls serves the real GitHub, Slack and schedule
// packages over the protocol: once settled, an idle minute on the host's fake
// clock calls none of their tasks, each has a next due time, and none is an
// obligation of a stopped daemon. A package
// reads its own clock, so its answer is carried across as an offset.
func TestIdleComposedTasksMakeNoCalls(t *testing.T) {
	f := quietFixture(t)
	d := clockDaemon(t, f)
	ctx := context.Background()
	const scope = "eng"
	github, err := ghpkg.New()
	if err != nil {
		t.Fatal(err)
	}
	slack, err := slpkg.New()
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := scpkg.New()
	if err != nil {
		t.Fatal(err)
	}
	engaged := sdktest.WithScopes(domain.Scope{ID: scope, Name: scope})
	serve := func(b *inprocsdk.Bridge, entry protocol.ConfigEntry) *sdktest.Host {
		h := sdktest.New(t, b.Extension(), engaged, sdktest.WithSecrets(scope, map[string]string{"hook": "secret"}))
		b.Attach(h.Server())
		if _, err := h.Configure(ctx, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{entry}}); err != nil {
			t.Fatal(err)
		}
		return h
	}
	hosts := []*sdktest.Host{
		serve(github, protocol.ConfigEntry{ScopeID: scope, Type: "github", Name: "main",
			Config:     json.RawMessage(`{"namespace":"github/octo/widgets","scope":"eng","repo":"octo/widgets"}`),
			Connection: &protocol.ConnectionEntry{ID: "github", Type: "github", Config: json.RawMessage(`{"api_url":"http://127.0.0.1:1"}`)}}),
		serve(slack, protocol.ConfigEntry{ScopeID: scope, Type: "slack", Name: "help",
			Config:     json.RawMessage(`{"namespace":"slack/T1","scope":"eng","team":"T1","channels":["C1"],"bot_user_id":"UBOT","receiver":"none","claim_from":"all"}`),
			Connection: &protocol.ConnectionEntry{ID: "slack", Type: "slack", Config: json.RawMessage(`{"api_url":"http://127.0.0.1:1"}`)}}),
		serve(schedule, protocol.ConfigEntry{ScopeID: scope, Type: "schedule", Name: "jobs",
			Config: json.RawMessage(`{"namespace":"schedule/eng","scope":"eng","jobs":[{"name":"report","cron":"0 3 * * *"}]}`)}),
	}
	var calls atomic.Int64
	x := &installed{m: protocol.Manifest{Name: "composed", Provides: protocol.Provides{Extensions: []protocol.ExtensionDecl{{Type: "acme"}}}}}
	tasks := map[string]task{}
	for _, h := range hosts {
		for _, decl := range h.Manifest().Provides.Tasks {
			x.m.Provides.Tasks = append(x.m.Provides.Tasks, protocol.TaskDecl{Name: decl.Name, IntervalSeconds: decl.IntervalSeconds})
			tasks["composed/"+decl.Name] = task{Name: decl.Name, Pace: time.Duration(decl.IntervalSeconds) * time.Second, Run: func(ctx context.Context) (protocol.TaskRunResult, error) {
				calls.Add(1)
				res, err := h.RunPlannedTask(ctx, decl.Name)
				if res.NextRunAt != nil {
					at := f.Clock.Now().Add(time.Until(*res.NextRunAt))
					res.NextRunAt = &at
				}
				return res, err
			}}
		}
	}
	if len(tasks) != 10 {
		t.Fatalf("composed %d tasks, want GitHub's 5, Slack's 2 and schedule's 3", len(tasks))
	}
	// Settle: the first runs take their baselines.
	for range 3 {
		f.Clock.Advance(time.Second)
		taskPass(d, x, tasks)
	}
	settled := calls.Load()
	for range 60 {
		f.Clock.Advance(time.Second)
		taskPass(d, x, tasks)
	}
	if got := calls.Load() - settled; got != 0 {
		t.Fatalf("an idle minute made %d task calls", got)
	}
	// None of them has anything timed to do, so a stopped daemon owes them
	// nothing: the host's hourly bound is no obligation (#1093).
	d.external.packages = []*installed{x}
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range q.Obligations {
		if strings.HasPrefix(o.Duty, "task:") {
			t.Errorf("owes %s by %v, want no task obligation", o.Duty, o.Latest)
		}
	}
	d.external.clock.mu.Lock()
	defer d.external.clock.mu.Unlock()
	for key := range tasks {
		r, ok := d.external.clock.sleeps[key]
		if !ok {
			t.Errorf("%s isn't sleeping", key)
		} else if !r.NextDue.After(f.Clock.Now()) {
			t.Errorf("%s next due %v isn't after now %v", key, r.NextDue, f.Clock.Now())
		}
	}
}

// A daemon whose only job is due in two hours is quiescent until that slot:
// the schedule package's tasks wait on Events and Work, not on a time, so
// the host's bound on how long they sleep is no obligation of a stopped
// daemon (#1063).
func TestScheduleTasksLeaveADaemonQuiescentUntilItsSlot(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	start := f.Clock.Now().Truncate(time.Minute).Add(time.Minute)
	f.Clock.Advance(start.Sub(f.Clock.Now()))
	slot := start.Add(2 * time.Hour)
	armJob(t, f, slot)
	d := clockDaemon(t, f)
	d.dutyRan(ctx, dutyRetention, f.Clock.Now().Add(d.o.RetentionInterval))
	b, err := scpkg.New()
	if err != nil {
		t.Fatal(err)
	}
	const scope = "eng"
	h := sdktest.New(t, b.Extension(), sdktest.WithScopes(domain.Scope{ID: scope, Name: scope}))
	b.Attach(h.Server())
	if _, err := h.Configure(ctx, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: scope, Type: "schedule", Name: "jobs",
		Config: json.RawMessage(`{"namespace":"schedule/eng","scope":"eng","jobs":[{"name":"report","cron":"0 3 * * *"}]}`)}}}); err != nil {
		t.Fatal(err)
	}
	x := &installed{m: protocol.Manifest{Name: "schedule", Provides: protocol.Provides{Extensions: []protocol.ExtensionDecl{{Type: "acme"}}}}}
	tasks := map[string]task{}
	for _, decl := range h.Manifest().Provides.Tasks {
		x.m.Provides.Tasks = append(x.m.Provides.Tasks, protocol.TaskDecl{Name: decl.Name, IntervalSeconds: decl.IntervalSeconds})
		tasks["schedule/"+decl.Name] = task{Name: decl.Name, Pace: time.Duration(decl.IntervalSeconds) * time.Second, Run: func(ctx context.Context) (protocol.TaskRunResult, error) {
			res, err := h.RunPlannedTask(ctx, decl.Name)
			if res.NextRunAt != nil {
				at := f.Clock.Now().Add(time.Until(*res.NextRunAt))
				res.NextRunAt = &at
			}
			return res, err
		}}
	}
	d.external.packages = []*installed{x}
	for range 3 {
		f.Clock.Advance(time.Second)
		taskPass(d, x, tasks)
	}
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Quiescent || q.Until == nil || !q.Until.Equal(slot) || q.Next != "timer" {
		t.Fatalf("answer until %v next %q (%+v), want quiescent until the slot %v", q.Until, q.Next, q.Obligations, slot)
	}
	for _, task := range q.PackageTasks {
		if !task.Sleeping {
			t.Errorf("%s isn't sleeping", task.Task)
		}
	}
}

// A task that asks for a time beyond the bound still runs by the bound while
// the daemon is up, but a stopped daemon owes it only the time it asked for;
// one that waits only on what wakes it, or is idle, owes nothing, except the
// run again a wake needs at once when its run had no baseline.
func TestQuiescenceReadsTheTimeATaskAskedFor(t *testing.T) {
	wake := func(time.Time) protocol.TaskRunResult {
		return protocol.TaskRunResult{Wake: &protocol.TaskWake{Families: []string{"fixture.changed"}}}
	}
	for _, tc := range []struct {
		name   string
		result func(far time.Time) protocol.TaskRunResult
		passes int
		// owed is when the task is owed: the far time, now, or never.
		owed string
	}{
		{"a far time", func(far time.Time) protocol.TaskRunResult { return protocol.TaskRunResult{NextRunAt: &far} }, 2, "far"},
		{"only a wake", wake, 2, ""},
		{"a wake without a baseline", wake, 1, "now"},
		{"idle", func(time.Time) protocol.TaskRunResult { return protocol.TaskRunResult{Idle: true} }, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := quietFixture(t)
			x := clockPackage()
			d := clockDaemon(t, f)
			d.external.packages = []*installed{x}
			far := f.Clock.Now().Add(7 * 24 * time.Hour).UTC()
			var calls atomic.Int64
			tasks := countingTask(&calls, func() protocol.TaskRunResult { return tc.result(far) })
			for range tc.passes {
				taskPass(d, x, tasks)
			}
			q, err := d.quiescence(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var got *management.QuiescenceObligation
			for i, o := range q.Obligations {
				if o.Duty == "task:"+clockTask {
					got = &q.Obligations[i]
				}
			}
			switch tc.owed {
			case "":
				if got != nil {
					t.Fatalf("owed %+v, want nothing", *got)
				}
			case "far":
				if got == nil || !got.Latest.Equal(far) || !got.Due.Before(far) {
					t.Fatalf("obligation %+v, want due by the bound and latest %v", got, far)
				}
			case "now":
				if got == nil || got.Latest.After(f.Clock.Now()) || q.Quiescent {
					t.Fatalf("obligation %+v, quiescent %t: want owed now and not quiescent", got, q.Quiescent)
				}
			}
			if len(q.PackageTasks) != 1 || !q.PackageTasks[0].Sleeping {
				t.Fatalf("package tasks %+v, want the task sleeping", q.PackageTasks)
			}
		})
	}
}
