package bootstrap

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

var quietKey = domain.CorrelationKey{Source: "fixture/account", ExternalID: "quiet"}

const quietWork domain.ID = "work/quiet"

// quietDaemon is a daemon over f's store and clock, as a fresh start finds it.
func quietDaemon(f conformance.RuntimeFixture) *daemon {
	d := &daemon{o: Options{RetentionInterval: 10 * time.Minute, SweepInterval: 6 * time.Hour, BackupInterval: -1}, coord: f.Store, now: f.Clock.Now,
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	d.openResources()
	return d
}

func quietFixture(t *testing.T) conformance.RuntimeFixture {
	t.Helper()
	return runtimetest.WaitFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
}

// parkWork leaves a Work parked on a Wait with a timeout after d.
func parkWork(t *testing.T, f conformance.RuntimeFixture, after time.Duration) {
	t.Helper()
	runtimetest.RequireAccept(t, f, "trigger/quiet", &quietKey)
	runtimetest.RequireRoute(t, f.Driver, "trigger/quiet")
	f.Driver.(*runtimetest.WaitDriver).ExecutorWithResume.Caps.Resume = true
	ref, err := f.Driver.Start(quietWork)
	if err != nil {
		t.Fatal(err)
	}
	e := runtimetest.Event(f, "timeout/quiet", nil)
	e.Type, e.Source, e.WorkID, e.CausationID = "core.wait.timeout", "core.timer", quietWork, "trigger/quiet"
	if err = f.Store.Transact(context.Background(), storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		return tx.PutTimer(domain.Timer{ID: "timeout/quiet", FireAt: f.Clock.Now().Add(after), Event: e}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	var after0 uint64
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		all, e := tx.Events(0, 0)
		if len(all) > 0 {
			after0 = all[len(all)-1].Sequence
		}
		return e
	})
	if err = f.Driver.Wait(ref, domain.Wait{ID: "wait/quiet", AfterSequence: after0, TimeoutTimerID: "timeout/quiet", Match: domain.EventMatch{Keys: []domain.CorrelationKey{quietKey}, Types: []string{"fixture.changed"}}}, true); err != nil {
		t.Fatal(err)
	}
}

// armJob arms a real schedule timer for a daily job at the given instant.
func armJob(t *testing.T, f conformance.RuntimeFixture, at time.Time) *runtime.Timers {
	t.Helper()
	timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{Recurrences: map[string]runtime.RecurrenceFunc{sc.RecurrenceKind: sc.Recurrence}})
	if err != nil {
		t.Fatal(err)
	}
	at = at.UTC()
	job := sc.Job{Name: "report", Cron: fmt.Sprintf("%d %d * * *", at.Minute(), at.Hour())}
	timer, spec, changed := sc.Desired("routing-scope", "schedule/demo", job, f.Clock.Now(), nil, false)
	if !changed || timer == nil {
		t.Fatal("no timer")
	}
	if !timer.FireAt.Equal(at) {
		t.Fatalf("job fires at %v, want %v", timer.FireAt, at)
	}
	if err = timers.ArmRecurrence(context.Background(), "routing-scope", *timer, 0, sc.RecurrenceKind, spec); err != nil {
		t.Fatal(err)
	}
	return timers
}

func slotEvents(t *testing.T, f conformance.RuntimeFixture) int {
	t.Helper()
	var n int
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		n = 0 // the callback may run again
		all, err := tx.Events(0, 0)
		for _, a := range all {
			if a.Event.Type == sc.TypeSlot {
				n++
			}
		}
		return err
	})
	return n
}

// A daemon with a job in two hours and Work parked for one is quiescent until
// the hour. Stopped and started then, the timeout fires exactly once.
func TestQuiescentUntilTheEarliestObligation(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	start := f.Clock.Now().Truncate(time.Minute).Add(time.Minute)
	f.Clock.Advance(start.Sub(f.Clock.Now()))
	timers := armJob(t, f, start.Add(2*time.Hour))
	parkWork(t, f, time.Hour)
	d := quietDaemon(f)
	d.dutyRan(ctx, dutyRetention, f.Clock.Now().Add(d.o.RetentionInterval))
	s := f.Driver.(*runtimetest.WaitDriver).Scheduler
	if _, err := s.PollClaims(ctx, timers, passLimit); err != nil {
		t.Fatalf("poll: %+v", err)
	}
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Quiescent || q.Until == nil || !q.Until.Equal(start.Add(time.Hour)) || q.Next != "timer" {
		t.Fatalf("answer %+v, want quiescent until %v", q, start.Add(time.Hour))
	}

	f.Clock.Advance(time.Hour)
	restarted := quietDaemon(f)
	for range 2 {
		if _, err = s.PollClaims(ctx, timers, passLimit); err != nil {
			t.Fatal(err)
		}
	}
	var fired int
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		fired = 0 // the callback may run again
		all, e := tx.Events(0, 0)
		for _, a := range all {
			if a.Event.ID == "timeout/quiet" {
				fired++
			}
		}
		return e
	})
	if fired != 1 || slotEvents(t, f) != 0 {
		t.Fatalf("after the hour: %d timeouts, %d slots; want 1 and 0", fired, slotEvents(t, f))
	}
	if q, err = restarted.quiescence(ctx); err != nil {
		t.Fatal(err)
	}
	if q.Quiescent {
		t.Fatalf("woken Work with unread input reported quiescent: %+v", q)
	}
}

// A source with no re-derivable family gives a stopped daemon no time to be
// started by, whatever interval its package declares. Negative control: one
// that can be read back is due.
func TestPushOnlySourceIsNoObligation(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	d := quietDaemon(f)
	var err error
	if d.ingress, err = runtime.NewIngress(f.Store, f.Clock.Now, runtime.IngressOptions{}); err != nil {
		t.Fatal(err)
	}
	for name, family := range map[string]extension.EventFamily{
		"hook": {Type: "fixture.received", Loss: "one-shot"},
		"read": {Type: "fixture.changed", ReDerivable: true},
	} {
		in := declaredIngress{spec: extension.IngressSpec{Families: []extension.EventFamily{family}}}
		if err := d.registerSource("fixture", ingressSource{Name: name, Source: extension.Source{Namespace: "fixture/" + name, ScopeID: "routing-scope"}, Ingress: in, Interval: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var due []string
	for _, o := range q.Obligations {
		if strings.HasPrefix(o.Duty, "ingress:") {
			due = append(due, o.Duty)
		}
	}
	if !slices.Equal(due, []string{"ingress:read"}) {
		t.Fatalf("obligations %v, want only the source that can be read back", due)
	}
}

// declaredIngress is a source known only by what it declares.
type declaredIngress struct {
	extension.Ingress
	spec extension.IngressSpec
}

func (i declaredIngress) Spec() extension.IngressSpec { return i.spec }

// Each thing in flight is a reason, and clears once it is done.
func TestNotQuiescentWhileAnEventIsUnrouted(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	d := quietDaemon(f)
	d.dutyRan(ctx, dutyRetention, f.Clock.Now().Add(time.Hour))
	runtimetest.RequireAccept(t, f, "trigger/quiet", &quietKey)
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if q.Quiescent || !slices.ContainsFunc(q.Reasons, func(r runtime.QuiescenceReason) bool { return r.Code == runtime.QuiescentUnroutedEvent && r.Count == 1 }) {
		t.Fatalf("unrouted Event: %+v", q)
	}
	runtimetest.RequireRoute(t, f.Driver, "trigger/quiet")
	if q, err = d.quiescence(ctx); err != nil {
		t.Fatal(err)
	}
	if q.Quiescent || !slices.ContainsFunc(q.Reasons, func(r runtime.QuiescenceReason) bool { return r.Code == runtime.QuiescentUnreadInput }) {
		t.Fatalf("ready Work with unread input: %+v", q)
	}
}

// A slot 5h59m late still runs after a restart; one six hours late is skipped.
func TestScheduleCatchUpAcrossAStop(t *testing.T) {
	for _, c := range []struct {
		late  time.Duration
		slots int
	}{{5*time.Hour + 59*time.Minute, 1}, {6 * time.Hour, 0}} {
		t.Run(c.late.String(), func(t *testing.T) {
			f := quietFixture(t)
			at := f.Clock.Now().Truncate(time.Minute).Add(2 * time.Hour)
			armJob(t, f, at)
			f.Clock.Advance(at.Add(c.late).Sub(f.Clock.Now()))
			restarted, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{Recurrences: map[string]runtime.RecurrenceFunc{sc.RecurrenceKind: sc.Recurrence}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = restarted.Due(context.Background(), passLimit); err != nil {
				t.Fatal(err)
			}
			if got := slotEvents(t, f); got != c.slots {
				t.Fatalf("%v late: %d slots, want %d", c.late, got, c.slots)
			}
		})
	}
}

// countingProvider is a resource provider that counts its sweeps.
type countingProvider struct {
	extension.ResourceProvider
	sweeps *atomic.Int32
}

func (p countingProvider) Sweep(context.Context, extension.ResourceStatusFunc) (extension.ResourceSweepReport, error) {
	p.sweeps.Add(1)
	return extension.ResourceSweepReport{}, nil
}

// Restarts more often than the interval don't put the workspace sweep off,
// and the sweep that runs moves the next one out across the next restart.
func TestWorkspaceSweepSurvivesRestarts(t *testing.T) {
	f := quietFixture(t)
	var sweeps atomic.Int32
	start := func() *daemon {
		d := quietDaemon(f)
		d.ctx = context.Background()
		d.resources.providers.set(map[string]extension.ResourceProvider{"p": countingProvider{sweeps: &sweeps}})
		d.sweepResources(nil)
		d.wg.Wait()
		return d
	}
	start()
	for range 5 {
		f.Clock.Advance(time.Hour)
		start()
	}
	if n := sweeps.Load(); n != 0 {
		t.Fatalf("%d sweeps before six hours", n)
	}
	f.Clock.Advance(time.Hour)
	start()
	if n := sweeps.Load(); n != 1 {
		t.Fatalf("%d sweeps after six hours of short runs, want 1", n)
	}
	f.Clock.Advance(time.Hour)
	start()
	if n := sweeps.Load(); n != 1 {
		t.Fatalf("%d sweeps an hour after the last, want 1", n)
	}
}

// A daemon off for two days waits for its first request before the bundle,
// and a run of short starts can't put the bundle off for ever.
func TestOverdueBackupWaitsForTheFirstRequest(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	now := start
	d := backupDaemon(t, now)
	d.now = func() time.Time { return now }
	d.coord = d.backups.db.(storage.Store)
	d.scheduleBackup(ctx)
	d.wg.Wait()
	if len(bundleNames(t, d.o.BackupDir)) != 1 {
		t.Fatal("first backup not taken")
	}
	restart := func() *daemon {
		r := &daemon{o: d.o, log: d.log, now: func() time.Time { return now }, artifacts: d.artifacts, reported: map[string]string{}, reportedAt: map[string]time.Time{}, coord: d.coord}
		if err := r.startBackups(d.backups.name, d.backups.db); err != nil {
			t.Fatal(err)
		}
		return r
	}
	now = start.Add(48 * time.Hour)
	r := restart()
	r.scheduleBackup(ctx)
	r.wg.Wait()
	if n := len(bundleNames(t, d.o.BackupDir)); n != 1 {
		t.Fatalf("%d bundles before the first request", n)
	}
	r.requestServed()
	r.scheduleBackup(ctx)
	r.wg.Wait()
	if n := len(bundleNames(t, d.o.BackupDir)); n != 2 {
		t.Fatalf("%d bundles after the first request, want 2", n)
	}

	// No request ever comes: the grace, spent across starts, ends the wait.
	// A start part-way through it neither ends it nor begins it again.
	now = now.Add(48 * time.Hour)
	restart()
	now = now.Add(backupStartGrace / 2)
	r = restart()
	r.scheduleBackup(ctx)
	r.wg.Wait()
	if n := len(bundleNames(t, d.o.BackupDir)); n != 2 {
		t.Fatalf("%d bundles half-way through the grace, want 2", n)
	}
	now = now.Add(backupStartGrace / 2)
	r = restart()
	r.scheduleBackup(ctx)
	r.wg.Wait()
	want := bundlePrefix + now.UTC().Format(bundleLayout)
	if names := bundleNames(t, d.o.BackupDir); !slices.Contains(names, want) {
		t.Fatalf("bundles once the grace was spent: %v, want %s", names, want)
	}
}

// A backup that failed once its grace was spent doesn't wait out another,
// even when the daemon restarts before the retry.
func TestAFailedBackupsGraceStaysSpentAcrossARestart(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	now := start
	d := backupDaemon(t, now)
	d.now = func() time.Time { return now }
	d.coord = d.backups.db.(storage.Store)
	d.reportedAt = map[string]time.Time{}
	d.scheduleBackup(ctx)
	d.wg.Wait()
	dir := d.o.BackupDir
	restart := func() {
		r := &daemon{o: d.o, log: d.log, now: d.now, artifacts: d.artifacts, reported: map[string]string{}, reportedAt: map[string]time.Time{}, coord: d.coord}
		if err := r.startBackups(d.backups.name, d.backups.db); err != nil {
			t.Fatal(err)
		}
		d = r
	}
	now = start.Add(48 * time.Hour)
	restart()
	now = now.Add(backupStartGrace)
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.o.BackupDir = blocked
	d.scheduleBackup(ctx)
	d.wg.Wait()
	if d.reportedCode("backup", "") == "" {
		t.Fatal("the backup didn't fail")
	}
	d.o.BackupDir = dir
	now = now.Add(time.Minute)
	restart()
	now = now.Add(backupRetry)
	restart()
	d.scheduleBackup(ctx)
	d.wg.Wait()
	if names := bundleNames(t, dir); !slices.Contains(names, bundleName(now)) {
		t.Fatalf("bundles at the retry: %v, want %s", names, bundleName(now))
	}
}

// A daemon whose backup directory starts empty on every start (a container
// on ephemeral disk) keeps the stored schedule: a short wake takes no
// bundle, and an overdue one still waits for the first request.
func TestBackupScheduleSurvivesAnEmptyBackupDirectory(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	now := start
	d := backupDaemon(t, now)
	d.now = func() time.Time { return now }
	d.coord = d.backups.db.(storage.Store)
	d.scheduleBackup(ctx)
	d.wg.Wait()
	if len(bundleNames(t, d.o.BackupDir)) != 1 {
		t.Fatal("first backup not taken")
	}
	// The next pass settles the bundle's shipment, so none is owed when the
	// directory goes; TestALostBundleIsReplacedWithinTheStartGrace has one owed.
	d.scheduleBackup(ctx)
	d.wg.Wait()
	restart := func() *daemon {
		o := d.o
		o.BackupDir = filepath.Join(t.TempDir(), "backups")
		r := &daemon{o: o, log: d.log, now: func() time.Time { return now }, artifacts: d.artifacts, reported: map[string]string{}, reportedAt: map[string]time.Time{}, coord: d.coord}
		if err := r.startBackups(d.backups.name, d.backups.db); err != nil {
			t.Fatal(err)
		}
		return r
	}
	now = start.Add(10 * time.Minute)
	r := restart()
	if want := start.Add(time.Hour); !r.backups.next.Equal(want) {
		t.Fatalf("next backup on an empty disk %v, want the stored %v", r.backups.next, want)
	}
	r.scheduleBackup(ctx)
	r.wg.Wait()
	if n := len(bundleNames(t, r.o.BackupDir)); n != 0 {
		t.Fatalf("a short wake on an empty disk took %d bundles", n)
	}

	now = start.Add(48 * time.Hour)
	r = restart()
	r.scheduleBackup(ctx)
	r.wg.Wait()
	if n := len(bundleNames(t, r.o.BackupDir)); n != 0 {
		t.Fatalf("an overdue backup on an empty disk didn't wait for the first request: %d bundles", n)
	}
	r.requestServed()
	r.scheduleBackup(ctx)
	r.wg.Wait()
	if n := len(bundleNames(t, r.o.BackupDir)); n != 1 {
		t.Fatalf("%d bundles after the first request, want 1", n)
	}
}

// A shipment owed for a bundle the backup directory no longer holds is
// dropped and said so, not owed for ever.
func TestShipmentOwedForALostBundleIsDropped(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	start := func(dir string) *daemon {
		d := quietDaemon(f)
		d.o.BackupInterval, d.o.BackupDir = 24*time.Hour, dir
		if err := d.startBackups("test", fakeDatabase{}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, bundlePrefix+f.Clock.Now().UTC().Format(bundleLayout)), 0o700); err != nil {
		t.Fatal(err)
	}
	d := start(dir)
	owed := f.Clock.Now()
	if !d.backups.shipDue.Equal(owed) || !d.backups.lostShipment.IsZero() {
		t.Fatalf("with the bundle: due %v, lost %v", d.backups.shipDue, d.backups.lostShipment)
	}
	f.Clock.Advance(time.Minute)
	d = start(t.TempDir())
	if !d.backups.shipDue.IsZero() || !d.backups.lostShipment.Equal(owed) {
		t.Fatalf("on an empty disk: due %v, lost %v, want nothing due and lost since %v", d.backups.shipDue, d.backups.lostShipment, owed)
	}
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(q.Obligations, func(o management.QuiescenceObligation) bool { return o.Duty == dutyShipment }) {
		t.Fatalf("a lost bundle is still owed: %+v", q.Obligations)
	}
	// The loss outlives the next wake, which is the operator's only sign
	// that the destinations are behind.
	f.Clock.Advance(time.Minute)
	d = start(t.TempDir())
	if !d.backups.lostShipment.Equal(owed) {
		t.Fatalf("after another restart: lost %v, want %v", d.backups.lostShipment, owed)
	}
	// A shipment that lands everywhere clears it, across a restart too.
	d.backups.targets = func() []shipTarget { return nil }
	d.shipBundle(ctx, "conduit-none")
	d = start(t.TempDir())
	if !d.backups.lostShipment.IsZero() {
		t.Fatalf("a landed shipment left the loss: %v", d.backups.lostShipment)
	}
}

// A failed upload's retry is in the answer and survives a restart, so a
// waker can't hold the off-site copy back until the next backup.
func TestShipmentRetryIsAnObligation(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, bundlePrefix+f.Clock.Now().UTC().Format(bundleLayout)), 0o700); err != nil {
		t.Fatal(err)
	}
	start := func() *daemon {
		d := quietDaemon(f)
		d.o.BackupInterval, d.o.BackupDir = 24*time.Hour, dir
		if err := d.startBackups("test", fakeDatabase{}); err != nil {
			t.Fatal(err)
		}
		d.dutyRan(ctx, dutyRetention, f.Clock.Now().Add(time.Hour))
		return d
	}
	d := start()
	retry := f.Clock.Now().Add(backupRetry)
	d.backups.mu.Lock()
	d.backups.shipDue = retry
	d.backups.mu.Unlock()
	d.storeShipDue(ctx)
	check := func(d *daemon) {
		t.Helper()
		q, err := d.quiescence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !q.Quiescent || q.Until == nil || !q.Until.Equal(retry) || q.Next != dutyShipment {
			t.Fatalf("answer %+v, want quiescent until the retry at %v", q, retry)
		}
	}
	check(d)
	f.Clock.Advance(time.Minute)
	check(start())

	d.backups.mu.Lock()
	d.backups.shipDue = time.Time{}
	d.backups.mu.Unlock()
	d.storeShipDue(ctx)
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(q.Obligations, func(o management.QuiescenceObligation) bool { return o.Duty == dutyShipment }) {
		t.Fatalf("nothing is owed, yet: %+v", q.Obligations)
	}
}

// beforeTransact runs a function before the store's next transaction.
type beforeTransact struct {
	storage.Store
	next func()
}

func (s *beforeTransact) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if next := s.next; next != nil {
		s.next = nil
		next()
	}
	return s.Store.Transact(ctx, g, fn)
}

// A shipment with nowhere to go ends as soon as its bundle is published,
// while the bundle's own due time is still being stored. Stored after the
// shipment's, that time would be overdue for good, and the daemon never
// quiescent.
func TestShipmentEndingWhileItsDueTimeIsStoredIsNotOwed(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	d := quietDaemon(f)
	d.o.BackupInterval, d.o.BackupDir = 24*time.Hour, t.TempDir()
	if err := d.startBackups("test", fakeDatabase{}); err != nil {
		t.Fatal(err)
	}
	d.dutyRan(ctx, dutyRetention, f.Clock.Now().Add(time.Hour))
	d.dutyRan(ctx, dutyBackup, f.Clock.Now().Add(time.Hour))

	ended := make(chan struct{})
	end := func() {
		defer close(ended)
		d.backups.mu.Lock()
		d.backups.shipDue = time.Time{}
		d.backups.mu.Unlock()
		d.storeShipDue(ctx)
	}
	d.coord = &beforeTransact{Store: d.coord, next: func() {
		// Where the bundle's write doesn't keep the shipment's waiting,
		// the shipment's lands first.
		if d.backups.storingDue.TryLock() {
			d.backups.storingDue.Unlock()
			end()
			return
		}
		go end()
	}}
	d.backups.mu.Lock()
	d.backups.shipDue = f.Clock.Now()
	d.backups.mu.Unlock()
	d.storeShipDue(ctx)
	<-ended

	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Quiescent {
		t.Fatalf("a shipment that ended is still owed: %+v, %+v", q.Reasons, q.Obligations)
	}
}

// fakeDatabase stands for a store whose backups these tests don't take.
type fakeDatabase struct{ storage.Database }

// unlistedDuties are the pace sites in the Go source files of dir with no
// `//duty:<name>` comment naming a listed duty, and the listed duties no site
// names.
func unlistedDuties(t *testing.T, files map[string]string, listed []hostDuty) (unlisted, unused []string) {
	t.Helper()
	names := map[string]bool{}
	for _, duty := range listed {
		names[duty.Name] = true
	}
	used := map[string]bool{}
	for name, src := range files {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		tags := map[int]string{}
		for _, group := range file.Comments {
			for _, c := range group.List {
				if tag, ok := strings.CutPrefix(c.Text, "//duty:"); ok {
					tags[fset.Position(c.Pos()).Line] = strings.TrimSpace(tag)
					used[strings.TrimSpace(tag)] = true
				}
			}
		}
		check := func(pos token.Pos) {
			line := fset.Position(pos).Line
			tag, ok := tags[line-1]
			if !ok {
				tag, ok = tags[line]
			}
			if !ok || !names[tag] {
				unlisted = append(unlisted, fmt.Sprintf("%s:%d", filepath.Base(name), line))
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				if s, ok := x.Fun.(*ast.SelectorExpr); ok {
					if p, ok := s.X.(*ast.Ident); ok && p.Name == "time" && slices.Contains([]string{"NewTicker", "Tick", "NewTimer", "AfterFunc", "After"}, s.Sel.Name) {
						check(x.Pos())
					}
					// A deadline: the clock against a stored time, either way round.
					if (s.Sel.Name == "Before" || s.Sel.Name == "After") && len(x.Args) == 1 && (isClock(s.X) || isClock(x.Args[0])) {
						check(x.Pos())
					}
				}
			case *ast.BinaryExpr:
				if x.Op != token.LSS && x.Op != token.GEQ {
					return true
				}
				if call, ok := x.X.(*ast.CallExpr); ok {
					if s, ok := call.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Sub" {
						check(x.Pos())
					}
				}
			}
			return true
		})
	}
	for _, duty := range listed {
		if !used[duty.Name] && !duty.Durable {
			unused = append(unused, duty.Name)
		}
	}
	return unlisted, unused
}

// isClock is an expression that reads the current time: now, now(), d.now()
// or time.Now().
func isClock(e ast.Expr) bool {
	if call, ok := e.(*ast.CallExpr); ok {
		e = call.Fun
	}
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "now"
	case *ast.SelectorExpr:
		return x.Sel.Name == "now" || x.Sel.Name == "Now"
	}
	return false
}

// Every ticker, timer, elapsed-time pace and deadline in this package names a listed duty, so
// a new in-memory clock can't hide from the quiescence answer.
func TestEveryPeriodicDutyIsListed(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, p := range paths {
		// duties.go is the mechanism: it compares every duty's time.
		if strings.HasSuffix(p, "_test.go") || p == "duties.go" {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		files[p] = string(b)
	}
	unlisted, unused := unlistedDuties(t, files, hostDuties)
	if len(unlisted) > 0 {
		t.Fatalf("periodic code with no listed duty (add it to hostDuties and tag it //duty:<name>): %v", unlisted)
	}
	if len(unused) > 0 {
		t.Fatalf("listed duties no code names: %v", unused)
	}
	for _, duty := range hostDuties {
		if !duty.Durable && duty.Why == "" {
			t.Fatalf("%s is process-bound and doesn't say why", duty.Name)
		}
	}

	// The negative control: each shape of in-memory pace.
	for _, body := range []string{
		"_ = time.NewTicker(time.Second)",
		"_ = time.NewTimer(time.Second)",
		"_ = time.AfterFunc(time.Second, func() {})",
		"<-time.After(time.Second)",
		"if time.Now().Sub(last) < time.Minute {\n}",
		"if time.Now().Before(last) {\n}",
		"if last.After(time.Now()) {\n}",
	} {
		src := "package p\nimport \"time\"\nvar last time.Time\nfunc f() {\n" + body + "\n}\n"
		if got, _ := unlistedDuties(t, map[string]string{"new.go": src}, hostDuties); len(got) != 1 {
			t.Fatalf("an unlisted duty went unnoticed: %q gave %v", body, got)
		}
		tagged := strings.Replace(src, "func f() {\n", "func f() {\n//duty:host_loop\n", 1)
		if got, _ := unlistedDuties(t, map[string]string{"new.go": tagged}, hostDuties); len(got) != 0 {
			t.Fatalf("a listed duty was refused: %v", got)
		}
	}
}
