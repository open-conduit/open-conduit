package bootstrap

import (
	"context"
	"time"

	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Housekeeping (the retention sweep, event archiving, compaction, artifact
// collection and the credential sweeps) runs on a goroutine of its own, so
// routing, timers and starts never wait for it to end (#1188). It shares
// storage's one writer with them, so it works in small pieces, each its own
// transaction, and rests between them for as long as the last piece took: on
// a busy host, where its pieces run long, it is housekeeping that slows down.

const (
	// restMin and restMax bound the rest between two pieces.
	restMin = 5 * time.Millisecond
	restMax = time.Minute
)

// pacer spaces out the pieces of housekeeping. Only the one housekeeping
// goroutine uses it.
type pacer struct {
	resumed time.Time
	// now and rest are the clock and the wait; nil is real time.
	now  func() time.Time
	rest func(context.Context, time.Duration) error
}

func (p *pacer) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// begin marks the start of the first piece.
func (p *pacer) begin() { p.resumed = p.clock() }

// pause ends one piece and rests as long as it took, within restMin and
// restMax, or restMin when no piece was begun. Its error is ctx's.
func (p *pacer) pause(ctx context.Context) error {
	took := restMin
	if !p.resumed.IsZero() {
		took = min(max(p.clock().Sub(p.resumed), restMin), restMax)
	}
	rest := p.rest
	if rest == nil {
		rest = restFor
	}
	err := rest(ctx, took)
	p.resumed = p.clock()
	return err
}

func restFor(ctx context.Context, d time.Duration) error {
	//duty:retention
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retentionPass starts housekeeping, off the loop, once RetentionInterval has
// passed since the last sweep, by its durable due time (duties.go), so a
// daemon restarted more often still sweeps. One pass runs at a time. A daemon
// stopping while quiescent starts none: retaining is set first, so the stop
// either counts it or this sees the stop.
func (d *daemon) retentionPass(ctx context.Context, c *components) {
	if !d.dutyDue(dutyRetention) || !d.retaining.CompareAndSwap(false, true) {
		return
	}
	if d.health.stopped.Load() {
		d.retaining.Store(false)
		return
	}
	d.goSafe("housekeeping", func() {
		defer d.retaining.Store(false)
		began := time.Now()
		d.housekeep(storage.WithBackground(ctx), c)
		d.clear("housekeeping", "")
		d.passTimes.offLoop(time.Since(began))
	})
}

// housekeep runs the retention sweep, event archiving, compaction and
// artifact collection. It runs during a backup too: the backup's retention
// hold defers the sweep's deletes (runtime.HoldRetention), and collection
// never deletes content an attempt references.
func (d *daemon) housekeep(ctx context.Context, c *components) {
	d.pace.begin()
	if _, err := c.scheduler.SweepRetention(ctx, passLimit); err != nil && ctx.Err() == nil {
		d.report("retention", "", errorCode(err))
	} else {
		d.clear("retention", "")
		d.dutyRan(ctx, dutyRetention, d.now().Add(d.o.RetentionInterval))
	}
	steps := []func(){
		func() { d.tallyUsage(ctx, c) },
		func() { d.archiveEvents(ctx, c) },
		func() { d.compactDatabase(ctx) },
		func() { d.collectArtifacts(ctx, c) },
		d.pruneReported,
		func() { d.sweepCredentials(ctx, c) },
		func() { d.sweepIdempotency(ctx, c) },
		func() { d.forgetPlanUsage(ctx, c) },
	}
	for _, step := range steps {
		if d.pace.pause(ctx) != nil {
			return
		}
		step()
	}
}

// sweepCredentials deletes the toolbelt tokens and operator credentials that
// ended longer ago than toolbeltGrace.
func (d *daemon) sweepCredentials(ctx context.Context, c *components) {
	if c.toolbelt != nil {
		if _, err := c.toolbelt.SweepToolbelt(ctx, toolbeltGrace, passLimit); ctx.Err() == nil {
			d.report("toolbelt_sweep", "", errorCode(err))
		}
	}
	if c.server != nil {
		if _, err := c.server.SweepOperators(ctx, toolbeltGrace, passLimit); ctx.Err() == nil {
			d.report("operator_sweep", "", errorCode(err))
		}
	}
}

// sweepIdempotency deletes the management API's expired idempotency records.
func (d *daemon) sweepIdempotency(ctx context.Context, c *components) {
	if c.server == nil {
		return
	}
	if _, err := c.server.SweepIdempotency(ctx, passLimit, d.pace.pause); ctx.Err() == nil {
		d.report("idempotency_sweep", "", errorCode(err))
	}
}

// tallyUsage counts the usage records since the last pass into their days. The
// first pass after an upgrade has every record there is to count, a page to a
// transaction.
func (d *daemon) tallyUsage(ctx context.Context, c *components) {
	for {
		more, err := c.scheduler.TallyUsage(ctx, passLimit)
		if ctx.Err() == nil {
			d.report("usage_tally", "", errorCode(err))
		}
		if err != nil || !more || d.pace.pause(ctx) != nil {
			return
		}
	}
}

// forgetPlanUsage deletes the plan readings nobody is shown any more.
func (d *daemon) forgetPlanUsage(ctx context.Context, c *components) {
	if _, err := c.scheduler.ForgetPlanUsage(ctx); ctx.Err() == nil {
		d.report("plan_usage_sweep", "", errorCode(err))
	}
}

// archivePages bounds how many pages of the live log one retention pass
// looks at, so a long backlog moves over several passes.
const archivePages = 10

// archiveEvents moves finished history to the event archive when
// settings.archive_finished_days turns it on, and leaves a trail of what
// moved and what stayed.
func (d *daemon) archiveEvents(ctx context.Context, c *components) {
	if d.events == nil || d.configs == nil {
		return
	}
	if s, _ := d.configs.Current(); s != nil {
		d.runArchivePass(ctx, c.scheduler, s.Settings)
	}
}

// eventArchiver is the runtime's archive pass.
type eventArchiver interface {
	ArchiveEvents(context.Context, runtime.ArchivePolicy, int) (runtime.ArchivePass, error)
}

// archivePolicy is what the settings let leave the live log at now, and
// whether they turn archiving on.
func archivePolicy(s config.Settings, now time.Time) (runtime.ArchivePolicy, bool) {
	if s.ArchiveFinishedDays == 0 {
		return runtime.ArchivePolicy{}, false
	}
	unmatched := s.ArchiveUnmatchedDays
	if unmatched == 0 {
		unmatched = s.ArchiveFinishedDays
	}
	return runtime.ArchivePolicy{FinishedBefore: now.Add(-keptFinished(s.ArchiveFinishedDays)), UnmatchedBefore: now.Add(-keptFinished(unmatched))}, true
}

func (d *daemon) runArchivePass(ctx context.Context, archiver eventArchiver, s config.Settings) {
	policy, on := archivePolicy(s, d.now())
	if !on {
		return
	}
	// An archive on this host's disk, or one that can't say, would take
	// Events retired from the shared log out of reach of a successor on
	// another host and lose them with this one, so they stay live.
	if d.archiveOnThisHost() {
		return
	}
	var scanned, archived int
	kept := map[string]int{}
	for i := range archivePages {
		if i > 0 && d.pace.pause(ctx) != nil {
			break
		}
		pass, err := archiver.ArchiveEvents(ctx, policy, passLimit)
		if err != nil {
			if ctx.Err() == nil {
				d.report("event_archive", "", errorCode(err))
			}
			break
		}
		d.clear("event_archive", "")
		scanned += pass.Scanned
		archived += pass.Archived
		for why, n := range pass.Kept {
			kept[why] += n
		}
		if pass.Wrapped {
			break
		}
	}
	if scanned == 0 {
		return
	}
	d.log.Info("event archive pass", "scanned", scanned, "archived", archived, "kept", kept)
	d.capture(ctx, "events.archived", map[string]any{"scanned": scanned, "archived": archived, "kept": kept})
}

// compactPiece is the most one Reclaim moves: it holds the writer until it is
// done.
const compactPiece = 4 << 20

// compactDatabase returns free space to the disk once archiving is on.
func (d *daemon) compactDatabase(ctx context.Context) {
	if d.compactor == nil || d.configs == nil {
		return
	}
	if s, _ := d.configs.Current(); s == nil || s.Settings.ArchiveFinishedDays == 0 {
		return
	}
	d.runCompaction(ctx, d.compactor)
}

func (d *daemon) runCompaction(ctx context.Context, c storage.Compactor) {
	space, err := c.Space(ctx)
	if err == nil {
		var returned int64
		for want := reclaimBytes(space); err == nil && returned < want; {
			if returned > 0 && d.pace.pause(ctx) != nil {
				break
			}
			var n int64
			if n, err = c.Reclaim(ctx, min(want-returned, compactPiece)); n <= 0 {
				break
			}
			returned += n
		}
		if returned > 0 {
			d.log.Info("database space returned", "bytes", returned, "file_bytes", space.TotalBytes-returned)
			d.capture(ctx, "database.compacted", map[string]any{"kind": "incremental", "bytes": returned, "file_bytes": space.TotalBytes - returned})
		}
	}
	if err != nil {
		if ctx.Err() == nil {
			d.report("database_compaction", "", errorCode(err))
		}
		return
	}
	d.clear("database_compaction", "")
}

// collectArtifacts removes artifact content no attempt references once it
// is older than ArtifactGrace (Scheduler.CollectArtifacts).
func (d *daemon) collectArtifacts(ctx context.Context, c *components) {
	if d.artifacts == nil {
		return
	}
	if _, err := c.scheduler.CollectArtifacts(ctx, d.artifacts, d.now().Add(-d.o.ArtifactGrace)); err != nil && ctx.Err() == nil {
		d.report("artifacts", "", errorCode(err))
		return
	}
	d.clear("artifacts", "")
}
