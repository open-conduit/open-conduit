package bootstrap

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

const passLimit = 100

// loop is the host driver. Every pass is idempotent and restart-safe: all
// progress is durable in coordination storage, so a crash at any point only
// repeats work that the runtime deduplicates or fences.
func (d *daemon) loop(ctx context.Context) error {
	//duty:host_loop
	ticker := time.NewTicker(d.o.PollInterval)
	defer ticker.Stop()
	if d.passTimes == nil {
		d.passTimes, _ = newPassTimes(nil)
	}
	// Events from before their scope was recorded get it, so a scope's
	// events are read from storage's index; a failure only leaves readers
	// resolving the rest one by one, as before.
	if n, err := d.current.Load().router.BackfillEventScopes(ctx); err != nil && ctx.Err() == nil {
		d.report("event_scope_backfill", "", errorCode(err))
	} else if n > 0 {
		d.log.Info("event scopes backfilled", "events", n)
	}
	// Attempts from before they recorded their executor get it, so Work is
	// selected by its executor from storage's index; a failure only leaves
	// those attempts out of an executor's Work.
	if n, err := d.current.Load().router.BackfillExecutors(ctx); err != nil && ctx.Err() == nil {
		d.report("executor_backfill", "", errorCode(err))
	} else if n > 0 {
		d.log.Info("attempt executors backfilled", "attempts", n)
	}
	// Open Work from before sources gave displays gets one from its
	// history, once per store; a failure only leaves it without.
	if n, err := d.current.Load().router.BackfillDisplays(ctx); err != nil && ctx.Err() == nil {
		d.report("display_backfill", "", errorCode(err))
	} else if n > 0 {
		d.log.Info("work displays backfilled from history", "work", n)
	}
	d.repairLostEvents(ctx)
	// The first pass reads storage whatever the gate says.
	nudged := true
	for {
		c := d.current.Load()
		// The pass keeps the phases that only read and write storage. Those
		// that wait on another process (a provider's page, an executor's
		// inject or interrupt, a package's task, a container runtime) only
		// hand their work to workers of their own here (workers.go), as
		// housekeeping does (housekeeping.go).
		pass := d.passTimes.begin()
		// The phases that read storage run only when it may hold something
		// for them (idle.go).
		reads := d.idle.open(d.now(), nudged)
		nudged = false
		if reads {
			pass.phase("route", func() { d.routePending(ctx, c) })
			pass.phase("poll", func() { d.pollPass(ctx, c) })
			pass.phase("settle", func() { d.settle(ctx, c) })
			pass.phase("admission", func() { d.admit(ctx, c) })
			pass.phase("start", func() { d.startReady(ctx) })
			pass.phase("controls", func() { d.dispatchControls(ctx, c) })
			pass.phase("subscriptions", func() {
				d.reconcileSubscriptions(ctx, c)
			})
			pass.phase("ingress", func() { d.reconcileIngress(ctx) })
		}
		pass.phase("packages", func() {
			d.reconfigureOnURLChange(ctx)
			d.runPackageTasks(ctx)
			d.reconcileContainers(ctx)
			d.reconcileResources(c)
			d.reconcileInstances()
			d.drainPackages(ctx)
			d.retryPackages(ctx)
			d.reapValidation()
			// A telemetry sink may be slow, so the report is a worker's.
			if due := d.takeOversized(false); len(due) > 0 {
				d.goSafe("oversized_report", func() { d.reportOversized(ctx, due) })
			}
			d.recordRefusals(ctx, false)
		})
		pass.phase("endpoints", func() {
			d.reconcileEndpoints(ctx)
			d.sweepResources(c)
			d.sweepExecutorState(ctx)
			d.recheckLimits(ctx, c)
		})
		pass.phase("retention", func() { d.retentionPass(ctx, c) })
		pass.phase("backup", func() { d.scheduleBackup(ctx) })
		pass.done(ctx, reads)
		d.passDone()
		d.recordStartup(ctx)
		if reads {
			d.idle.settle(ctx, d.idleAccount)
		}
		select {
		case <-ctx.Done():
			// watchInstall stops the loop with an error; any other stop is
			// an ordinary shutdown.
			if cause := context.Cause(ctx); errors.Is(cause, ErrInstallRemoved) {
				return cause
			}
			return nil
		case <-ticker.C:
		case <-d.nudge:
			nudged = true
		}
	}
}

// repairLostEvents arms again what an earlier release's router took from the
// scheduler (a retry, a capacity release, a turn's deadline, an operator's
// retry), which left its Work stuck (#1165). A failure leaves that Work as it
// was, for the next start.
func (d *daemon) repairLostEvents(ctx context.Context) {
	repaired, err := d.current.Load().scheduler.RepairLostEvents(ctx)
	if err != nil && ctx.Err() == nil {
		d.report("lost_event_repair", "", errorCode(err))
	}
	for _, r := range repaired {
		d.log.Warn("stuck work repaired: an event routing had taken is armed again", "work", string(r.WorkID), "event", string(r.EventID), "type", r.Type)
	}
}

// pollPass runs Scheduler.PollClaims: recovered attempts go to their
// holders, unconfirmed stops to their follow-ups, and Events from fired
// timers are routed in the same pass. Budgets are settled after it.
func (d *daemon) pollPass(ctx context.Context, c *components) {
	poll, err := c.scheduler.PollClaims(ctx, c.timers, passLimit)
	if ctx.Err() == nil {
		d.report("poll", "", errorCode(err))
	}
	for _, a := range poll.Recovered {
		d.attend(c, a, "", "")
	}
	for _, diag := range poll.Diagnostics {
		d.reportIn("poll", diag.ID, diagnosis{detail: diag.Detail}, diag.Code, diag.Detail)
		if diag.Code == "executor_recovery_failed" {
			d.confirmStopped(ctx, c, diag.ID, 0)
		}
	}
	for _, due := range poll.Stops {
		d.followUpStop(ctx, c, due)
	}
	if len(poll.Timers) > 0 {
		d.routePending(ctx, c)
	}
	if err = c.scheduler.SettleBudgets(ctx); ctx.Err() == nil {
		d.report("budgets", "", errorCode(err))
	}
}

// How the database's free space is given back. SQLite reuses free pages
// before growing, so a margin stays free rather than being returned and
// allocated again, and one pass moves a bounded amount so it never holds
// writes up for long.
const (
	compactKeepFree  = 16 << 20
	compactPassLimit = 64 << 20
	rebuildMinFree   = 64 << 20
	rebuildFreeShare = 4 // at least a quarter of the file
	compactKeepShare = 20
)

// reclaimBytes is how much of a database's free space one pass returns.
func reclaimBytes(s storage.Space) int64 {
	if !s.Incremental {
		return 0
	}
	return min(max(s.FreeBytes-max(compactKeepFree, s.TotalBytes/compactKeepShare), 0), compactPassLimit)
}

// rebuildDue says a database that can't return space while running holds
// enough free space to justify the one rewrite that lets it.
func rebuildDue(s storage.Space) bool {
	return !s.Incremental && s.FreeBytes >= rebuildMinFree && s.FreeBytes*rebuildFreeShare >= s.TotalBytes
}

// A rebuild's attempt is on record from before it starts until it succeeds, so
// one that failed, or took the process down with it, isn't repeated at every
// start: the usual causes (a disk without room for the copy) persist, and each
// try writes up to the whole database.
const (
	compactionNamespace = "core.host.compaction"
	rebuildKey          = "rebuild"
	rebuildRetryAfter   = 7 * 24 * time.Hour
	rebuildInterrupted  = "interrupted"
	// rebuildOnSharedState is a rebuild that is due on state held under the
	// instance lease, where none is attempted.
	rebuildOnSharedState = "rebuild_not_attempted_on_shared_state"
	// archiveOffOnSharedState is archiving turned on for state held under the
	// instance lease, where no pass runs.
	archiveOffOnSharedState = "archive_off_on_shared_state"
	// artifactsOnThisHost is a shared database whose artifacts are local to
	// the host holding it.
	artifactsOnThisHost = "artifacts_on_this_host"
)

// rebuildRecord is the last rebuild that didn't succeed. An empty Code means
// the process ended during it.
type rebuildRecord struct {
	Attempted time.Time `json:"attempted"`
	Code      string    `json:"code,omitempty"`
}

func (d *daemon) rebuildAttempt(ctx context.Context) (r rebuildRecord, found bool, err error) {
	err = storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) error {
		r, found = rebuildRecord{}, false
		raw, e := tx.Get(compactionNamespace, rebuildKey)
		if errors.Is(e, storage.ErrNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		found = true
		return json.Unmarshal(raw, &r)
	})
	return r, found, err
}

func (d *daemon) recordRebuild(ctx context.Context, r rebuildRecord) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		return tx.Put(compactionNamespace, rebuildKey, raw)
	})
}

func (d *daemon) forgetRebuild(ctx context.Context) error {
	return d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		err := tx.Delete(compactionNamespace, rebuildKey)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	})
}

// storedSettings are the settings of the generation this start will resume,
// read before any package runs. A database with no generation has archived
// nothing, so it has the zero settings.
func (d *daemon) storedSettings(ctx context.Context) config.Settings {
	generation, normalized, err := management.StoredGeneration(ctx, d.coord, d.now)
	if err != nil || generation == 0 {
		return config.Settings{}
	}
	doc, err := config.Parse(normalized)
	if err != nil {
		return config.Settings{}
	}
	return doc.Settings
}

// rebuildAtStart makes a database from before incremental compaction able to
// return space, when archiving has left enough free to be worth it. It runs
// before any package starts, because it holds the write lock until it is done
// and a package can write from its handshake. Free pages are reused meanwhile,
// so a failure costs only the space: the start goes on, doctor shows why, and
// the next attempt waits for rebuildRetryAfter.
func (d *daemon) rebuildAtStart(ctx context.Context, c storage.Compactor, s config.Settings) {
	if c == nil || s.ArchiveFinishedDays == 0 {
		return
	}
	fail := func(err error) {
		if ctx.Err() == nil {
			d.log.Warn("database not rebuilt: free space stays in the file and is reused", "error", err)
			d.report("database_rebuild", "", errorCode(err))
		}
	}
	space, err := c.Space(ctx)
	if err != nil {
		fail(err)
		return
	}
	last, attempted, err := d.rebuildAttempt(ctx)
	if err != nil {
		fail(err)
		return
	}
	if !rebuildDue(space) {
		if attempted {
			if err = d.forgetRebuild(ctx); err != nil {
				fail(err)
				return
			}
		}
		d.clear("database_rebuild", "")
		return
	}
	// A holder can't stop writing for as long as a rewrite takes: its lease
	// would lapse. Free pages stay in the file and are reused, and doctor says
	// why the file doesn't shrink.
	if _, leased := c.(heldCompactor); leased {
		d.log.Warn("database not rebuilt: a rewrite would stop the instance lease being renewed, so free space stays in the file and is reused", "file_bytes", space.TotalBytes, "free_bytes", space.FreeBytes)
		d.report("database_rebuild", "", rebuildOnSharedState)
		return
	}
	//duty:database_rebuild
	if attempted && d.now().Before(last.Attempted.Add(rebuildRetryAfter)) {
		code := last.Code
		if code == "" {
			code = rebuildInterrupted
		}
		d.report("database_rebuild", "", code)
		return
	}
	// On record first, so a process killed during the rewrite counts too.
	if err = d.recordRebuild(ctx, rebuildRecord{Attempted: d.now()}); err != nil {
		fail(err)
		return
	}
	d.log.Info("rebuilding the database to return free space; the start waits until it finishes", "file_bytes", space.TotalBytes, "free_bytes", space.FreeBytes)
	if err = c.Rebuild(ctx); err != nil {
		if ctx.Err() != nil {
			// A shutdown isn't a verdict on the rebuild.
			_ = d.forgetRebuild(context.WithoutCancel(ctx))
			return
		}
		code := errorCode(err)
		if recordErr := d.recordRebuild(ctx, rebuildRecord{Attempted: d.now(), Code: code}); recordErr != nil {
			d.log.Warn("database rebuild failure not recorded", "error", recordErr)
		}
		fail(err)
		d.capture(ctx, "database.compaction_failed", map[string]any{"kind": "rebuild", "code": code, "file_bytes": space.TotalBytes, "free_bytes": space.FreeBytes})
		return
	}
	if err = d.forgetRebuild(ctx); err != nil {
		d.log.Warn("finished database rebuild still on record", "error", err)
	}
	d.clear("database_rebuild", "")
	after, err := c.Space(ctx)
	if err != nil {
		d.log.Warn("database rebuilt; can't read its new size", "error", err)
		return
	}
	d.log.Info("database rebuilt", "file_bytes", after.TotalBytes)
	d.capture(ctx, "database.compacted", map[string]any{"kind": "rebuild", "bytes": space.TotalBytes - after.TotalBytes, "file_bytes": after.TotalBytes})
}

// eventArchiveCheck is doctor's view of the archive pass, from the record the
// live database keeps. It says what the last full pass over the log left
// live and why, which is how a Wait pinning old Events shows up.
func (d *daemon) eventArchiveCheck(ctx context.Context) runtime.Check {
	const name = "event_archive"
	if d.configs == nil || d.coord == nil {
		return runtime.Check{Name: name, Status: runtime.CheckInfo, Code: "off", Detail: "the event archive isn't in use"}
	}
	s, _ := d.configs.Current()
	if s == nil || s.Settings.ArchiveFinishedDays == 0 {
		return runtime.Check{Name: name, Status: runtime.CheckInfo, Code: "off", Detail: "settings.archive_finished_days is unset, so Events stay in the live database"}
	}
	var r runtime.ArchiveRecord
	if err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) error {
		var err error
		r, err = runtime.ArchiveRecordInTx(tx)
		return err
	}); err != nil {
		return runtime.Check{Name: name, Status: runtime.CheckWarn, Code: errorCode(err), Detail: "can't read the archive record"}
	}
	if code := d.reportedCode("event_archive", ""); code != "" {
		return runtime.Check{Name: name, Status: runtime.CheckWarn, Code: code, Detail: fmt.Sprintf("the last archive pass failed; %d Events archived so far", r.Archived)}
	}
	// A failure outranks the account of what shared state doesn't do, and a
	// rebuild it won't attempt is part of that account.
	rebuild := d.reportedCode("database_rebuild", "")
	if rebuild != "" && rebuild != rebuildOnSharedState {
		return rebuildCheck(name, rebuild)
	}
	if code := d.reportedCode("database_compaction", ""); code != "" {
		return runtime.Check{Name: name, Status: runtime.CheckWarn, Code: code, Detail: "the last pass couldn't return free space to the disk"}
	}
	if d.archiveOnThisHost() {
		return sharedArchiveCheck(name, r.Archived, rebuild == rebuildOnSharedState)
	}
	items := make([]string, 0, len(r.LastLap))
	for why, n := range r.LastLap {
		items = append(items, fmt.Sprintf("%s: %d", why, n))
	}
	slices.Sort(items)
	if rebuild == rebuildOnSharedState {
		items = append(items, rebuildNotAttemptedItem)
	}
	return runtime.Check{Name: name, Status: runtime.CheckOK, Code: "archiving", Detail: fmt.Sprintf("%d Events archived; the last full pass left these live", r.Archived), Items: items}
}

// rebuildNotAttemptedItem is doctor's note of a rebuild due on shared state.
const rebuildNotAttemptedItem = rebuildOnSharedState + ": this database predates incremental compaction, and a rewrite would stop the instance lease being renewed, so none is attempted; its free space stays in the file and is reused"

// archiveOnThisHost reports whether this daemon holds shared state over an
// event archive that hasn't stated another host can reach it, where no
// archive pass runs.
func (d *daemon) archiveOnThisHost() bool {
	return d.sharedState && !d.archiveShared
}

// sharedArchiveCheck is doctor's account of an archive setting that shared
// state doesn't act on. Events archived before the state became shared are on
// the disk of the host that archived them, so it counts them, and it names a
// rebuild that is due and won't be attempted.
func sharedArchiveCheck(name string, archived uint64, rebuildDue bool) runtime.Check {
	detail := "settings.archive_finished_days is set, but the event archive doesn't state that another host can reach it, so a successor there couldn't read it and Events stay in the shared database; choose an event archive backend other hosts can reach"
	if archived > 0 {
		detail += fmt.Sprintf("; %d Events archived earlier are readable only on the host that holds their archive directory", archived)
	}
	c := runtime.Check{Name: name, Status: runtime.CheckWarn, Code: archiveOffOnSharedState, Detail: detail}
	if rebuildDue {
		c.Items = []string{rebuildNotAttemptedItem}
	}
	return c
}

// artifactReachCheck is doctor's account, on shared state, of whether a
// successor on another host could read the artifacts. Records survive a
// takeover either way; what it reports is the content they refer to.
func (d *daemon) artifactReachCheck(context.Context) runtime.Check {
	return artifactReach(d.artifacts)
}

func artifactReach(store storage.ArtifactStore) runtime.Check {
	c := runtime.Check{Name: "artifact_reach", Status: runtime.CheckInfo, Code: "unstated", Detail: "the artifact store doesn't say whether another host can reach it; a successor there can read artifacts only if it can"}
	r, ok := store.(storage.ArtifactReach)
	if !ok {
		return c
	}
	switch shared, stated := r.SharesLocation(); {
	case !stated:
	case shared:
		c.Status, c.Code, c.Detail = runtime.CheckOK, "shared", "another host can reach the artifact store, so a successor there can read artifacts"
	default:
		c.Status, c.Code, c.Detail = runtime.CheckWarn, artifactsOnThisHost, "the database is shared but the artifact store is on this host's disk, so a successor on another host can't read the artifacts its records refer to; choose an artifact backend other hosts can reach"
	}
	return c
}

// rebuildCheck is doctor's account of a rebuild that is due and hasn't
// happened.
func rebuildCheck(name, code string) runtime.Check {
	return runtime.Check{Name: name, Status: runtime.CheckWarn, Code: code, Detail: fmt.Sprintf("the database couldn't be rebuilt to return free space, so it stays in the file for reuse; a start tries again %d days after the last attempt", int(rebuildRetryAfter/(24*time.Hour)))}
}

// toolbeltGrace is how long a revoked or expired token, a finished
// execution's replay record and an expired operator credential are kept
// before the retention pass deletes them.
const toolbeltGrace = 24 * time.Hour

// routePending routes every accepted but unrouted Event in acceptance order,
// including Events accepted by a timer fire or an execution's emission. The
// scheduler's own Events are left for its Poll (runtime.SchedulerEvent). It
// then asks again about input a Wait took in while its route was failing.
func (d *daemon) routePending(ctx context.Context, c *components) {
	var after uint64
	for ctx.Err() == nil {
		page, err := d.ingress.Pending(ctx, after, 200)
		if err != nil {
			d.report("route", "", errorCode(err))
			return
		}
		d.clear("route", "")
		for _, p := range page.Items {
			scheduled := runtime.SchedulerEvent(p.Event.Event)
			// Routing settles an Event whose names disagree, so it doesn't
			// hold the Work it names.
			if p.Diagnostic != "" && (scheduled || p.Diagnostic != runtime.DiagnosticIdentityConflict) {
				d.report("route", p.Event.Event.ID, p.Diagnostic)
				continue
			}
			if scheduled {
				continue
			}
			d.routeEvent(ctx, c, p.Event.Event.ID)
		}
		if !page.More {
			break
		}
		after = page.NextSequence
	}
	unanswered, err := c.router.Unanswered(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.report("route", "", errorCode(err))
		}
		return
	}
	for _, id := range unanswered {
		d.routeEvent(ctx, c, id)
	}
}

// routeEvent routes one accepted Event and reports how it went.
func (d *daemon) routeEvent(ctx context.Context, c *components, id domain.ID) {
	began := d.now()
	err := c.router.Route(ctx, id)
	if took := d.now().Sub(began); err == nil && took >= runtime.LateAfter {
		decision, _ := c.router.Decision(ctx, id)
		d.log.Warn("an event was slow to be routed", "event", string(id), "work", string(decision.WorkID), "route", decision.Route, "took", round(took))
	}
	var re *runtime.RouteError
	switch {
	case err == nil, errors.Is(err, runtime.ErrScopeInactive):
		// A disabled scope's input waits until it is enabled again.
		d.clear("route", id)
	case errors.As(err, &re) && re.DeadLettered && re.TakenIn:
		// Its Work has it as input already, but never heard from the route,
		// which may have woken it.
		d.log.Warn("route given up on for input its waiting work took in", "event", string(re.EventID), "work", string(re.WorkID), "route", re.Route, "code", re.Code, "attempts", re.Attempts, "error", re.Err)
		d.clear("route", id)
	case errors.As(err, &re) && re.DeadLettered:
		// Routing gave up: the Event is routed as failed, in its Work's
		// history, and holds nothing any more.
		d.log.Warn("event routed as failed", "event", string(re.EventID), "work", string(re.WorkID), "route", re.Route, "code", re.Code, "attempts", re.Attempts, "error", re.Err)
		d.clear("route", id)
	default:
		d.report("route", id, errorCode(err), routeCause(id, re))
	}
}

// routeCause is why Event id's route hasn't answered, for the log: the route
// that failed, the Work its Event is for and the error (#1361). re is nil when
// no route failed.
func routeCause(id domain.ID, re *runtime.RouteError) string {
	if re == nil {
		return ""
	}
	cause := "route " + re.Route
	if re.EventID != id {
		cause += ", for earlier event " + string(re.EventID)
	}
	if re.WorkID != "" {
		cause += ", for " + string(re.WorkID)
	}
	if re.Err != nil {
		cause += ": " + extension.Clip(re.Err.Error(), runtime.MaxRefusalReason)
	}
	return cause
}

// settle completes Work whose attempt completed it before its last input was
// routed (Scheduler.SettleCompleted), now routing has had its turn.
func (d *daemon) settle(ctx context.Context, c *components) {
	if err := c.scheduler.SettleCompleted(ctx); ctx.Err() == nil {
		d.report("settle", "", errorCode(err))
	}
}

// admit runs the admission pass (Scheduler.Admit): open Work beyond its
// scope's admission_limit is held, and held Work is let in as places free.
func (d *daemon) admit(ctx context.Context, c *components) {
	r, err := c.scheduler.Admit(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.report("admission", "", errorCode(err))
		}
		return
	}
	d.clear("admission", "")
	if len(r.Held) > 0 || len(r.Released) > 0 {
		d.log.Info("admission", "held", len(r.Held), "released", len(r.Released))
	}
}

func (d *daemon) startReady(ctx context.Context) {
	// First, so Work woken for a freed container is claimed in its place in
	// the order, ahead of what has waited for less long.
	d.wakeForFreed(ctx)
	order := &runtime.StartOrder{}
	var live map[domain.ID]bool
	timed := map[string]bool{}
	if d.o.DryRun {
		timed = d.timedKinds()
	}
	// Choosing what to start only reads: each Claim checks its Work again
	// under the writer, so the choice reads a View, off the writer lock,
	// and the queue once rather than once per Work (#1033).
	err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) error {
		order, live = &runtime.StartOrder{}, nil
		// A drain starts nothing. Input stays queued for whichever daemon
		// next runs on this state.
		if _, draining, err := runtime.DrainInTx(tx); err != nil || draining {
			return err
		}
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		live = make(map[domain.ID]bool, len(works))
		for _, w := range works {
			live[w.ID] = true
		}
		if d.o.DryRun {
			// A dry run starts no scheduled job; its triggers wait.
			works = slices.DeleteFunc(works, func(w domain.Work) bool { return timed[w.Kind] })
		}
		// The longest waiting comes first (after what settings.start_first
		// names), so a slot goes to it and newer Work never passes it over.
		// Idle Work (handed back with no input yet) waits quietly for its
		// next event instead of reporting invalid_state every pass.
		order, err = d.current.Load().scheduler.StartOrderInTx(tx, works)
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			d.report("start", "", errorCode(err))
		}
		return
	}
	d.clear("start", "")
	if live != nil {
		d.clearFinished(live)
	}
	// Idle and held Work, Work in a scope that isn't active and Work with
	// nothing new since it failed, is not waiting for a slot: drop whatever its last
	// start left, so capacity stops counting it and doctor stops listing it.
	for _, id := range slices.Concat(order.Idle, order.Held, order.Inactive, order.Failed) {
		d.clear("start", id)
	}
	// The pass reads capacity once, so Work waiting for a slot is held
	// back without a transaction of its own (#1033). Without the plan each
	// Claim reads capacity itself.
	var plan *runtime.CapacityPlan
	if len(order.Ready) > 0 {
		if p, err := d.current.Load().scheduler.PlanCapacity(ctx); err == nil {
			plan = p
		}
	}
	waking := d.containers.waking
	start := func(id domain.ID) {
		// Load the generation immediately before each claim, so an attempt
		// claimed after a reload returned pins the new generation.
		c := d.current.Load()
		a, err := c.scheduler.ClaimWithin(ctx, id, plan)
		order.Settle(id, err)
		if err != nil {
			waiting := runtime.WaitingFor(err)
			d.reportIn("start", id, diagnosis{detail: waiting}, errorCode(err), cmp.Or(waiting, heldBy(err)))
			// With every slot taken no other Work could use a freed container
			// either, so Work woken for one keeps its wake until it has a slot.
			var full *runtime.CapacityError
			if !errors.As(err, &full) || full.Scope != "" {
				d.passWake(id)
			}
			return
		}
		d.clear("start", id)
		provider := waking[id]
		delete(waking, id)
		d.attend(c, a, id, provider)
	}
	// New Work in a finish_first scope waits until the rest has been tried:
	// by then the started Work still counted is what a limit held back.
	var later []domain.ID
	for _, id := range order.Ready {
		if ctx.Err() != nil {
			return
		}
		if order.Behind(id) > 0 {
			later = append(later, id)
			continue
		}
		start(id)
	}
	behind := map[domain.ID]int{}
	for _, id := range later {
		if ctx.Err() != nil {
			return
		}
		if n := order.Behind(id); n > 0 {
			behind[id] = n
			d.report("start", id, finishFirstCode)
			continue
		}
		start(id)
	}
	// Work that stopped being ready since it was woken.
	for id := range waking {
		if !slices.Contains(order.Ready, id) {
			d.passWake(id)
		}
	}
	d.mu.Lock()
	d.behind = behind
	d.mu.Unlock()
}

// clearFinished drops the start reports of Work that isn't in live, the Work
// that hasn't finished: nothing starts it again, which would clear them.
func (d *daemon) clearFinished(live map[domain.ID]bool) {
	d.mu.Lock()
	var finished []domain.ID
	for key := range d.reported {
		if id, ok := strings.CutPrefix(key, "start\x00"); ok && id != "" && !live[domain.ID(id)] {
			finished = append(finished, domain.ID(id))
		}
	}
	d.mu.Unlock()
	for _, id := range finished {
		d.clear("start", id)
	}
}

// attend holds a claimed attempt from its claim to its end, off the
// host's pass: it renews the lease from the claim (Scheduler.Hold), so a
// launch that takes many lease durations keeps it, launches the attempt
// (a start's Run or Resume, a recovery's adoption or relaunch) and then
// observes it. work is the Work a start claimed for ("" for a recovery),
// which a failed launch is reported against. woken is the container provider
// a freed container of which the Work was woken for, "" for none.
//
// A lost lease ends the hold's context, which stops a launch at once.
// Losing authority to an end (cancel, deadline, a failed observation)
// leads to a trusted physical stop and ConfirmStopped. A lease that merely
// lapsed, with the attempt still running, is left for Poll's recovery to
// adopt or, when its launch had started nothing, to relaunch, as is one a
// newer epoch already holds; daemon shutdown likewise only stops, leaving
// the detached process for the next daemon to adopt, or for stopHosted when
// another instance has taken over. A run that couldn't be adopted yet, by a
// recovery or once its extension had restarted under it, goes back to recovery
// the same way, a moment later (awaitAdoption).
func (d *daemon) attend(c *components, a runtime.Attempt, work domain.ID, woken string) {
	key := attemptKey{a.Lease.ExecutionID, a.Lease.Epoch}
	d.mu.Lock()
	if _, ok := d.inflight[key]; ok {
		d.mu.Unlock()
		return
	}
	d.inflight[key] = a.Lease
	d.mu.Unlock()
	d.hosted.add(a.Claimed())
	since := d.containers.freed.removals()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			d.settleWake(c, a.Lease.ExecutionID, woken, since)
			d.mu.Lock()
			delete(d.inflight, key)
			// Attendance that ended with the shutdown leaves the attempt
			// running for the next daemon; releaseAll releases its lease
			// once every attendance has ended. One that had already
			// finished is refused by the lease fence, harmlessly.
			if d.ctx.Err() != nil {
				d.leftForNext = append(d.leftForNext, a.Lease)
			}
			d.mu.Unlock()
			d.releaseSoon()
		}()
		//duty:lease_renewal
		ticker := time.NewTicker(d.o.LeaseDuration / 3)
		defer ticker.Stop()
		ctx, lost, stop := c.scheduler.Hold(d.ctx, a.Lease, ticker.C, func(err error) {
			d.report("renew", a.Lease.ExecutionID, errorCode(err))
		})
		defer stop()
		if !a.Launched() {
			launched, err := c.scheduler.Launch(ctx, a)
			if err != nil {
				if !d.awaitAdoption(ctx, c, a, lost, stop, err) {
					d.launchFailed(c, a, work, lost, err)
				}
				return
			}
			d.clear("poll", a.Lease.ExecutionID)
			a = launched
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.keepDeadline(ctx, c, a.Lease)
		}()
		if err := d.observe(ctx, c, a, lost); err != nil {
			d.awaitAdoption(ctx, c, a, lost, stop, err)
		}
	}()
}

// awaitAdoption takes on a run that couldn't be adopted yet, and reports
// whether err says it is one (runtime.ErrAdoptionPending). It keeps the lease
// until the next try is due, so the run's toolbelt goes on answering it if
// that much was looked up, and then releases it. Each try is a recovery of its
// own, claimed with the components current by then: an extension that had not
// started, or a config that has been put right, may be what it waits for. ctx
// is the attempt's hold, which stop ends. What goes wrong meanwhile is
// launchFailed's: the attempt ended, or the release failed, which only leaves
// the lease to lapse.
func (d *daemon) awaitAdoption(ctx context.Context, c *components, a runtime.Attempt, lost <-chan struct{}, stop func(), err error) bool {
	var pending *runtime.AdoptionPendingError
	if !errors.As(err, &pending) {
		return false
	}
	if ctx.Err() == nil {
		d.report("poll", a.Lease.ExecutionID, pending.Missing, runtime.FailureCause(err))
	}
	//duty:adoption_retry
	timer := time.NewTimer(pending.RetryAfter)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		d.launchFailed(c, a, "", lost, errors.Join(err, context.Cause(ctx)))
		return true
	case <-timer.C:
	}
	stop()
	if released := c.scheduler.Release(d.ctx, a.Lease); released != nil {
		d.launchFailed(c, a, "", lost, errors.Join(err, released))
	}
	return true
}

// deadlineRetry is how long after a turn's deadline couldn't be applied it is
// tried again.
const deadlineRetry = 5 * time.Second

// keepDeadline applies the deadline of the turn ref holds as it falls due.
// The deadline's Timer does the same from the loop, but a loop held up by a
// long pass comes to it minutes late, and the run's toolbelt authority ends at
// the deadline: until it was applied the run worked on with every call
// refused (#1191). ctx is the attempt's hold, which ends with it.
func (d *daemon) keepDeadline(ctx context.Context, c *components, ref domain.LeaseRef) {
	for {
		wait := deadlineRetry
		state, err := c.scheduler.InspectAttempt(ctx, ref.ExecutionID)
		if err == nil {
			if state.Epoch != ref.Epoch || state.Deadline.IsZero() {
				return
			}
			if left := state.Deadline.Sub(d.now()); left > 0 {
				wait = left
			} else {
				err = c.scheduler.Timeout(ctx, ref)
				if err == nil || errors.Is(err, storage.ErrLeaseLost) || errors.Is(err, storage.ErrConflict) {
					return // Applied, here or by the Timer, or the turn is over.
				}
			}
		}
		//duty:turn_deadline
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// launchFailed handles an attempt whose launch returned an error, or whose run
// was never adopted (awaitAdoption). Shutdown leaves it for the next daemon.
// An attempt ended while it launched (its Work was cancelled, say) lost its
// authority to that, which is no failure to report. Any other lost lease leaves it to recovery: with nothing pinned it
// is relaunched, with a process pinned that process is adopted. Otherwise the
// failure is reported. A launch failure after the claim leaves an uncertain
// hold until the executor proves the attempt is not running.
func (d *daemon) launchFailed(c *components, a runtime.Attempt, work domain.ID, lost <-chan struct{}, err error) {
	if d.ctx.Err() != nil {
		return
	}
	// A write the launch makes can find the lease gone before a renewal does.
	leaseLost := errors.Is(err, storage.ErrLeaseLost)
	select {
	case <-lost:
		leaseLost = true
	default:
	}
	if leaseLost {
		// A run that was still to be adopted has been going all along.
		unadopted, when := errors.Is(err, runtime.ErrAdoptionPending), "while it launched"
		if unadopted {
			when = "before its run was adopted"
		}
		if c.scheduler.Adoptable(d.ctx, a.Lease) {
			d.log.Warn("the attempt's lease was lost "+when+"; leaving it for recovery", "execution", string(a.Lease.ExecutionID), "epoch", a.Lease.Epoch)
			return
		}
		d.log.Info("the attempt ended "+when, "execution", string(a.Lease.ExecutionID), "epoch", a.Lease.Epoch)
		if unadopted {
			d.clear("poll", a.Lease.ExecutionID)
		}
		if unadopted || stopUncertain(errorCode(err)) {
			d.confirmStopped(d.ctx, c, a.Lease.ExecutionID, a.Lease.Epoch)
		}
		return
	}
	if work != "" {
		code := errorCode(err)
		cause := heldBy(err)
		if cause == "" {
			cause = runtime.FailureCause(err)
		}
		d.report("start", work, code, cause)
		if stopUncertain(code) {
			d.confirmStopped(d.ctx, c, a.Lease.ExecutionID, a.Lease.Epoch)
		}
		return
	}
	code := runtime.RecoveryDiagnostic(err)
	if code == "" {
		code = errorCode(err)
	}
	d.report("poll", a.Lease.ExecutionID, code)
	if code == "executor_recovery_failed" {
		d.confirmStopped(d.ctx, c, a.Lease.ExecutionID, 0)
	}
}

// stopUncertain reports whether a launch that failed with code may have
// left something running.
func stopUncertain(code string) bool { return code == "executor_failed" || code == "invalid_state" }

// observe waits for a launched attempt's result under its hold (ctx ends
// when the lease is lost, and lost is closed then), and sees to how the
// attempt ended. Only a run that is to be recovered instead
// (runtime.ErrAdoptionPending) is left to the caller, as the error returned.
func (d *daemon) observe(ctx context.Context, c *components, a runtime.Attempt, lost <-chan struct{}) error {
	result, err := c.scheduler.Await(ctx, a)
	if errors.Is(err, runtime.ErrAdoptionPending) {
		return err
	}
	// The handle answers once. Whether it has (with a result or an
	// executor error) decides how a stop collects the stopped turn: with
	// the result already in hand, or by waiting for it after the stop
	// when the hold ended before any answer (#647).
	stopped := &stoppedTurn{attempt: a}
	if err == nil {
		stopped.result = &result
	} else {
		stopped.answered = ctx.Err() == nil || !errors.Is(err, ctx.Err())
	}
	if err == nil {
		// Input that arrived while the attempt ran (its own emission, say)
		// is routed first if it can be. What can't be yet doesn't hold the
		// result: the Work stays ready for it. A failure to look only
		// leaves it to the next routing pass.
		if ids, e := c.scheduler.InputBeforeCompletion(ctx, a.Lease, result); e == nil {
			current := d.current.Load()
			for _, id := range ids {
				d.routeEvent(ctx, current, id)
			}
		}
		err = c.scheduler.Complete(ctx, a.Lease, result)
	}
	if err != nil {
		select {
		case <-lost:
			err = storage.ErrLeaseLost
		default:
		}
	}
	if err == nil {
		d.hosted.ended(a.Lease.ExecutionID, a.Lease.Epoch)
		d.clear("observe", a.Lease.ExecutionID)
		return nil
	}
	if d.ctx.Err() != nil {
		return nil // shutdown: keep the process for adoption, or for stopHosted
	}
	switch {
	case !errors.Is(err, storage.ErrLeaseLost):
		d.report("observe", a.Lease.ExecutionID, errorCode(err), runtime.FailureCause(err))
	case c.scheduler.Adoptable(d.ctx, a.Lease):
		// The lease lapsed (the host slept or stalled past it) but the
		// attempt still runs and nothing has ended it: Poll's recovery
		// adopts the process, or already has, so it is left running.
		d.log.Warn("lease lost; leaving the running attempt for recovery to adopt", "execution", string(a.Lease.ExecutionID), "epoch", a.Lease.Epoch)
		return nil
	default:
		// Something ended it (a cancel, its deadline), and says so in its
		// history. Only a stop that fails is a problem, reported as one.
		d.log.Info("the attempt ended while it ran; stopping it", "execution", string(a.Lease.ExecutionID), "epoch", a.Lease.Epoch)
	}
	d.stopAttempt(d.ctx, c, a.Lease.ExecutionID, a.Lease.Epoch, stopped)
	return nil
}

// followUpStop stops and confirms a finished attempt whose stop the
// runtime's follow-up found unconfirmed (SchedulerPoll.Stops), off the
// loop: a follow-up comes back exactly when stopping is failing (a wedged
// container runtime, say), which must not hold routing, timers and starts.
// It is skipped while a holder of this daemon still has the attempt at that
// epoch, whose own end stops it, or while an earlier follow-up for it is
// still stopping. The stop is bounded by stopFollowupTimeout. A failure is
// reported as a stop diagnostic, and the runtime hands the attempt over
// again after its backoff.
func (d *daemon) followUpStop(ctx context.Context, c *components, due runtime.StopDue) {
	key := attemptKey{due.ExecutionID, due.Epoch}
	d.mu.Lock()
	_, held := d.inflight[key]
	if held || d.stopping[key] {
		d.mu.Unlock()
		return
	}
	if d.stopping == nil {
		d.stopping = map[attemptKey]bool{}
	}
	d.stopping[key] = true
	d.mu.Unlock()
	d.goSafe("stop", func() {
		defer func() {
			d.mu.Lock()
			delete(d.stopping, key)
			d.mu.Unlock()
		}()
		stopCtx, cancel := context.WithTimeout(ctx, stopFollowupTimeout)
		defer cancel()
		d.confirmStopped(stopCtx, c, due.ExecutionID, due.Epoch)
	})
}

// stopFollowupTimeout bounds one follow-up's stop, and an executor's part and
// the host's part of any stop; one that takes longer is reported and tried
// again at the runtime's next follow-up.
const stopFollowupTimeout = 2 * time.Minute

// heldBy is the cause a refused start reports when an unconfirmed stop
// holds its Work: the attempt holding it.
func heldBy(err error) string {
	var held *runtime.ResourceHeldError
	if errors.As(err, &held) {
		return "held by " + string(held.ExecutionID)
	}
	return ""
}

// confirmStopped proves an attempt is not running before releasing its
// resource hold. An epoch of zero uses the attempt's current epoch. A
// superseded epoch is refused by the executor and confirms nothing; the
// runtime's follow-up (followUpStop) asks again at the current one.
func (d *daemon) confirmStopped(ctx context.Context, c *components, id domain.ID, epoch uint64) {
	d.stopAttempt(ctx, c, id, epoch, nil)
}

// collectStoppedTimeout bounds the wait for a stopped turn's result once
// its process is verified stopped; the executor has nothing left to wait
// for by then, so it is only a guard against one that hangs.
const collectStoppedTimeout = 30 * time.Second

// stoppedTurn is what an observer knows of its attempt's turn when it
// goes to stop it: the attempt, and the handle's one answer if it gave
// one (result, or answered with an executor error).
type stoppedTurn struct {
	attempt  runtime.Attempt
	result   *extension.Result
	answered bool
}

// stopAttempt is confirmStopped for an attempt this daemon observed.
// Between the verified stop and the confirmation it records what the
// stopped turn wrote, so a run ended while its turn ran keeps that turn's
// transcript (#647): the result the handle already gave, kept again in
// case Complete's own record failed, or, when the hold ended before the
// handle answered, the result it gives now the process has stopped
// (Scheduler.CollectStopped). A handle that answered with an error is not
// waited on again.
func (d *daemon) stopAttempt(ctx context.Context, c *components, id domain.ID, epoch uint64, turn *stoppedTurn) {
	state, err := c.scheduler.InspectAttempt(ctx, id)
	if err != nil || state.Excluded {
		return
	}
	if epoch == 0 {
		epoch = state.Epoch
	}
	if epoch != state.Epoch {
		return
	}
	d.hosted.add(state)
	// unproven is the code of what the executor couldn't show, "" when it has
	// shown its own process is stopped.
	unproven, cause := "", ""
	if s, ok := d.executorMap()[state.Executor].(extension.StopExecutor); !ok {
		unproven = "executor_cannot_prove_stop"
	} else {
		// The executor's stop reaches its container as a TERM the host sent.
		d.containerSignalled(ctx, id, "stop")
		stopCtx, cancel := context.WithTimeout(ctx, stopFollowupTimeout)
		err = s.Stop(stopCtx, id, epoch)
		cancel()
		if err != nil {
			unproven, cause = "stop_unverified", runtime.ExecutorCause(err)
		}
	}
	// The host stops what it made for the run itself, whatever the executor
	// could show: one that is wedged or gone leaves the run going in it. It
	// has time of its own for that, since a stop that hung used up ctx's.
	hostCtx, cancel := context.WithTimeout(d.ctx, stopFollowupTimeout)
	defer cancel()
	stands, err := c.scheduler.StopStands(hostCtx, id, epoch)
	switch {
	case unproven != "":
		if err == nil && stands {
			if err = d.stopConfined(hostCtx, state); err != nil {
				d.log.Warn("the executor couldn't show that the run stopped, and neither could the host", "execution", string(id), "epoch", epoch, "error", err.Error())
			}
		}
		d.report("stop", id, unproven, cause)
		return
	case err != nil:
		d.report("stop", id, errorCode(err))
		return
	case !stands:
		return
	}
	// The executor's wrapper is stopped; its container must be too.
	if err = d.stopContainer(hostCtx, state); err != nil {
		d.report("stop", id, "container_stop_unverified")
		return
	}
	if turn != nil && turn.attempt.Lease.Epoch == epoch {
		switch {
		case turn.result != nil:
			_, err = c.scheduler.RecordStopped(ctx, turn.attempt.Lease, *turn.result)
		case !turn.answered:
			collect, cancel := context.WithTimeout(ctx, collectStoppedTimeout)
			err = c.scheduler.CollectStopped(collect, turn.attempt)
			cancel()
		}
		if err != nil {
			d.log.Warn("the stopped turn's result was not recorded", "execution", string(id), "epoch", epoch, "error", errorCode(err))
		}
	}
	if err = c.scheduler.ConfirmStopped(ctx, id, epoch); err != nil && !errors.Is(err, storage.ErrConflict) {
		d.report("stop", id, errorCode(err))
		return
	}
	d.clear("stop", id)
	d.releaseSoon()
}

// releaseAll releases, at shutdown and once every attendance has ended, the
// leases of the attempts left running, so the next daemon recovers them at
// once instead of when they would have expired.
func (d *daemon) releaseAll(ctx context.Context) {
	d.mu.Lock()
	refs := append([]domain.LeaseRef(nil), d.leftForNext...)
	d.leftForNext = nil
	for _, ref := range d.inflight {
		refs = append(refs, ref)
	}
	d.mu.Unlock()
	c := d.current.Load()
	for _, ref := range refs {
		_ = c.scheduler.Release(ctx, ref)
	}
}

// subscriptionBudget is how long one pass goes on scanning subscriptions,
// so many of them, or slow storage, hold up routing, timers and starts no
// longer. The next pass carries on from where it stopped.
const subscriptionBudget = time.Second

func (d *daemon) reconcileSubscriptions(ctx context.Context, c *components) {
	began := time.Now()
	pass, err := c.scheduler.ReconcileSubscriptionsWhile(ctx, passLimit, func() bool { return time.Since(began) < subscriptionBudget })
	if ctx.Err() != nil {
		return
	}
	d.reportSubscriptions(pass, err)
}

// reportSubscriptions reports a subscription pass. Each dependency a filter
// couldn't answer about is its own diagnostic, with its Wait as the subject
// and the namespace, dependency and Event as the cause, so the held Work can
// be found; one that answers again, or whose dependency has ended, is
// cleared, and one this pass didn't reach stands. Any other failure is the
// pass's own.
func (d *daemon) reportSubscriptions(pass runtime.SubscriptionPass, err error) {
	held := map[domain.ID]bool{}
	var rest []error
	for _, e := range joined(err) {
		var f *runtime.DependencyFilterError
		if !errors.As(e, &f) {
			rest = append(rest, e)
			continue
		}
		code := "dependency_filter_unavailable"
		if !f.Held {
			code = "dependency_filter_passed_by"
		} else {
			held[f.WaitID] = true
		}
		d.report("subscription", f.WaitID, code, f.Error())
	}
	d.mu.Lock()
	var cleared []domain.ID
	for key, code := range d.reported {
		id, ok := strings.CutPrefix(key, "subscription\x00")
		if !ok || code != "dependency_filter_unavailable" || held[domain.ID(id)] {
			continue
		}
		if wait := domain.ID(id); pass.Scanned[wait] || !pass.Active[wait] {
			cleared = append(cleared, wait)
		}
	}
	d.mu.Unlock()
	for _, id := range cleared {
		d.report("subscription", id, "")
	}
	d.report("subscriptions", "", errorCode(errors.Join(rest...)))
}

// joined is err's parts when it is an errors.Join, else err alone.
func joined(err error) []error {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		if _, typed := err.(*runtime.DependencyFilterError); !typed {
			return j.Unwrap()
		}
	}
	return []error{err}
}

// errorCode maps runtime errors to safe stable diagnostic codes.
func errorCode(err error) string {
	var capacity *runtime.CapacityError
	var route *runtime.RouteError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &route):
		// A retry still in its backoff reports the failure it follows,
		// so each failure is logged once.
		return "route_" + route.Code
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	case errors.As(err, &capacity):
		return capacityCode(capacity)
	case errors.Is(err, runtime.ErrCapacity):
		return "capacity"
	case errors.Is(err, runtime.ErrDraining):
		return "draining"
	case errors.Is(err, runtime.ErrScopeInactive):
		return "scope_inactive"
	case errors.Is(err, runtime.ErrNotAdmitted):
		return "not_admitted"
	case errors.Is(err, runtime.ErrBudgetHeld):
		return "over_budget"
	case errors.Is(err, runtime.ErrContainerCapacity):
		return "container_capacity"
	case errors.Is(err, runtime.ErrExecutorCapacity):
		return "executor_capacity"
	case errors.Is(err, runtime.ErrResourceHeld):
		return "resource_held"
	case errors.Is(err, runtime.ErrWorkHeld):
		return "held"
	case errors.Is(err, runtime.ErrNotEligible):
		return "not_eligible"
	case errors.Is(err, runtime.ErrSecretUnavailable):
		return "secret_unavailable"
	case errors.Is(err, runtime.ErrNoToolbelt):
		return noToolbeltCode
	case errors.Is(err, runtime.ErrExtensionNotRunning):
		return runtime.DiagnosticExtensionNotRunning
	case errors.Is(err, runtime.ErrCausalRejected):
		return "causal_rejected"
	case errors.Is(err, runtime.ErrDependencyFilterUnavailable):
		return "dependency_filter_unavailable"
	case errors.Is(err, runtime.ErrDependencyArchiveUnavailable):
		return "dependency_archive_unavailable"
	case errors.Is(err, extension.ErrNotAdoptable), errors.Is(err, runtime.ErrExecutorCall):
		return "executor_failed"
	case errors.Is(err, extension.ErrUnsupported):
		return "executor_unavailable"
	case errors.Is(err, extension.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, runtime.ErrIngressNamespaceOwned):
		return "ingress_namespace_owned"
	case errors.Is(err, runtime.ErrIngressNameTaken):
		return "ingress_name_taken"
	case errors.Is(err, storage.ErrClaimed), errors.Is(err, storage.ErrLeaseLost):
		return "authority_unavailable"
	case errors.Is(err, storage.ErrConflict):
		return "conflict"
	case errors.Is(err, storage.ErrNotFound):
		return "not_found"
	case errors.Is(err, storage.ErrInvalid), errors.Is(err, extension.ErrInvalid):
		return "invalid_state"
	}
	return "internal"
}

// reconcileEndpoints stops serving the toolbelt socket of every execution
// that is terminal (or gone) and whose process is confirmed stopped, and
// removes its run directory, including those a previous daemon left behind.
// A parked execution keeps its run directory: its resume serves the socket
// again with a fresh token. So does one that timed out or was cancelled
// until its stop is confirmed: its token is revoked already, so a call the
// process makes meanwhile is refused by the host and recorded, rather than
// failing in the process for want of a token file.
func (d *daemon) reconcileEndpoints(ctx context.Context) {
	scheduler := d.current.Load().scheduler
	holding := func(ids []domain.ID) (map[domain.ID]bool, error) { return scheduler.Holding(ctx, ids) }
	open := func(ids []domain.ID) (map[domain.ID]bool, error) { return scheduler.OpenWorks(ctx, ids) }
	err := errors.Join(d.endpoints.Reconcile(holding), d.git.Reconcile(holding), d.served.Reconcile(holding, open), d.hosted.Reconcile(holding))
	if err != nil && ctx.Err() == nil {
		d.report("endpoints", "", errorCode(err))
		return
	}
	d.clear("endpoints", "")
}
