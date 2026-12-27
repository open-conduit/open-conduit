package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Erasing a Work (runtime.Scheduler's RequestErasure and Erase) runs on a
// goroutine of its own, which the loop starts when one is asked for, on the
// first pass after a start, and again for one that something held up.

const (
	// eraseAnswer is how long the request that asks for an erasure waits for
	// it to be done, before it answers that it is still going.
	eraseAnswer = 10 * time.Second
	// eraseRetryMin and eraseRetryMax bound the wait before another try at an
	// erasure held up, which doubles from one to the other.
	eraseRetryMin = time.Second
	eraseRetryMax = time.Minute
)

// erasures is what the daemon does about the erasures still going, which
// storage lists.
type erasures struct {
	// running is set while a pass runs.
	running atomic.Bool

	mu sync.Mutex
	// looked is set once a pass has seen what an earlier process left.
	looked bool
	// asked is set when one was requested since the last pass began.
	asked bool
	// next is when to try those held up again, zero when there are none, and
	// tries how many passes in a row left some.
	next  time.Time
	tries int
	// waiters are told, once each, that a pass has tried their Work.
	waiters map[domain.ID][]chan struct{}
}

// workEraser is the daemon as the management API erases Work.
type workEraser struct {
	d *daemon
	c *components
}

// EraseWork implements management.WorkEraser.
func (w workEraser) EraseWork(ctx context.Context, work domain.ID, by string, shared bool, record func(storage.Tx) error) (runtime.Erasure, error) {
	d := w.d
	e, err := w.c.scheduler.RequestErasure(ctx, work, by, shared, record)
	if err == nil && e.DoneAt.IsZero() {
		// It is owed from here on, so a quiescent daemon isn't stopped with it.
		// The pass that then runs settles what is owed.
		d.setDuty(context.WithoutCancel(ctx), dutyErasure, dutyRecord{NextDue: d.now()})
		tried := d.erasures.ask(work)
		d.poke()
		wait, cancel := context.WithTimeout(ctx, eraseAnswer)
		defer cancel()
		select {
		case <-tried:
		case <-wait.Done():
		}
		err = storage.View(context.WithoutCancel(ctx), d.coord, d.now(), func(tx storage.Tx) (err error) {
			e, _, err = runtime.ErasureInTx(tx, work)
			return err
		})
	}
	for _, p := range d.erasurePackages() {
		if p.Erase == nil {
			e.Absent = append(e.Absent, p.Name)
		}
	}
	return e, err
}

// ask has the next pass begin at once; the channel is closed when it has tried
// the Work.
func (e *erasures) ask(work domain.ID) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.asked = true
	if e.waiters == nil {
		e.waiters = map[domain.ID][]chan struct{}{}
	}
	tried := make(chan struct{})
	e.waiters[work] = append(e.waiters[work], tried)
	return tried
}

// due reports whether a pass is to begin now, and takes the asking.
func (e *erasures) due(now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	//duty:erasure
	due := !e.looked || e.asked || !e.next.IsZero() && !now.Before(e.next)
	if due {
		e.looked, e.asked = true, false
	}
	return due
}

// tried tells whoever waits for the Work that a pass has tried it.
func (e *erasures) tried(work domain.ID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.waiters[work] {
		close(c)
	}
	delete(e.waiters, work)
}

// again is when to try next after a pass that left some or none.
func (e *erasures) again(left bool, now time.Time) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.next = (time.Time{}); !left {
		e.tries = 0
		return e.next
	}
	e.next = now.Add(min(eraseRetryMin<<min(e.tries, 10), eraseRetryMax))
	e.tries++
	return e.next
}

// erasePass starts a pass over the erasures not done, off the loop, when one
// is due. One runs at a time, and a daemon stopping while quiescent starts
// none, as retentionPass says.
func (d *daemon) erasePass(ctx context.Context, c *components) {
	if d.erasures.running.Load() {
		return
	}
	//duty:erasure
	if !d.erasures.due(d.now()) || !d.erasures.running.CompareAndSwap(false, true) {
		return
	}
	if d.health.stopped.Load() {
		d.erasures.running.Store(false)
		return
	}
	d.goSafe("erasure", func() {
		defer d.poke()
		defer d.erasures.running.Store(false)
		d.erasePending(ctx, c)
	})
}

// erasePending tries each erasure that isn't done, once.
func (d *daemon) erasePending(ctx context.Context, c *components) {
	works, err := c.scheduler.PendingErasures(ctx)
	left := err != nil
	for _, work := range works {
		began := time.Now()
		var e runtime.Erasure
		if e, err = c.scheduler.Erase(ctx, work); ctx.Err() != nil {
			return
		}
		cause := ""
		if err != nil {
			cause = err.Error() // the log's alone: that the disk is full, say
		}
		d.report("erasure", work, errorCode(err), cause)
		if done := err == nil && !e.DoneAt.IsZero(); !done {
			left = true
			d.log.Info("work not erased yet", "work", string(work), "waiting", strings.Join(e.Waiting, ","), "error", errorCode(err))
		} else {
			took := time.Since(began).Milliseconds()
			d.log.Info("work erased", "work", string(work), "by", e.By.By, "took_ms", took)
			d.capture(ctx, "work.erased", map[string]any{"took_ms": took, "since_asked_ms": e.DoneAt.Sub(e.By.At).Milliseconds()})
		}
		d.erasures.tried(work)
	}
	next := d.erasures.again(left, d.now())
	if owed, err := d.loadDuty(ctx, dutyErasure, time.Time{}, 0); err == nil && !owed.NextDue.Equal(next) {
		d.setDuty(ctx, dutyErasure, dutyRecord{NextDue: next, LastRun: d.now()})
	}
}

// errPackageDown is why a package that keeps words couldn't be told.
var errPackageDown = errors.New("the package isn't running")

// erasurePackages are the packages an erasure tells: each that says it takes
// part, and each that runs and doesn't. One that takes part and isn't running
// can't be told yet, which holds the erasure up until it is.
func (d *daemon) erasurePackages() []runtime.ErasurePackage {
	var out []runtime.ErasurePackage
	for _, x := range d.extensionPackages() {
		p := runtime.ErasurePackage{Name: x.Name()}
		switch {
		case x.m.Provides.WorkErased && x.r != nil:
			p.Erase = x.r.EraseWork
		case x.m.Provides.WorkErased:
			p.Erase = func(context.Context, extension.WorkErasure) ([]domain.CorrelationKey, error) {
				return nil, errPackageDown
			}
		case x.r == nil:
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b runtime.ErasurePackage) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// eraseFlush bounds the wait for the telemetry of a Work that has only just
// ended to reach the logs.
const eraseFlush = 30 * time.Second

// eraseLogs takes the words out of the lines of the daemon's own logs, and of
// what its packages printed, that name the Work, an attempt of it or an Event.
func (d *daemon) eraseLogs(ctx context.Context, ids []string) error {
	if d.pipeline != nil {
		flush, cancel := context.WithTimeout(ctx, eraseFlush)
		err := d.pipeline.Flush(flush)
		cancel()
		if err != nil {
			return err
		}
	}
	edit := func(line []byte) []byte { return sdk.EraseLine(line, ids) }
	var errs []error
	for _, l := range []*rotatingLog{d.lifecycleFile, d.telemetryFile} {
		if l != nil {
			errs = append(errs, l.Rewrite(edit))
		}
	}
	printed, err := filepath.Glob(filepath.Join(d.o.StateDir, "logs", "extensions", "*.log"))
	errs = append(errs, err)
	for _, path := range printed {
		errs = append(errs, editInPlace(path, edit))
	}
	return errors.Join(errs...)
}

// editInPlace edits the lines of a log its writer keeps open to append to. A
// line printed while it does may be lost.
func editInPlace(path string, edit func([]byte) []byte) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return ignoreMissing(err)
	}
	var out []byte
	for line := range bytes.Lines(b) {
		out = append(out, edit(line)...)
	}
	if bytes.Equal(out, b) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(out)
	return errors.Join(err, f.Close())
}

// workRecords are the IDs of the Work, its attempts and its Events.
func (d *daemon) workRecords(ctx context.Context, e extension.WorkErasure) ([]string, error) {
	ids := []string{string(e.Work)}
	for _, x := range e.Executions {
		ids = append(ids, string(x))
	}
	for after := uint64(0); ; {
		var page []domain.AcceptedEvent
		if err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) (err error) {
			page, err = tx.WorkEvents(e.Work, after, passLimit)
			return err
		}); err != nil {
			return nil, err
		}
		for _, a := range page {
			ids, after = append(ids, string(a.Event.ID)), a.Sequence
		}
		if len(page) < passLimit {
			return ids, nil
		}
	}
}

// erasing is the host's part of an erasure.
func (d *daemon) erasing(c *components) runtime.ErasureHost {
	h := runtime.ErasureHost{Archive: d.archiveName, Packages: d.erasurePackages, Own: func(ctx context.Context, e extension.WorkErasure) error {
		ids, err := d.workRecords(ctx, e)
		if err != nil {
			return err
		}
		return errors.Join(d.sweepHomes(ctx), c.server.EraseReplays(ctx, e.Work, ids), d.eraseLogs(ctx, ids))
	}}
	if d.scrubber != nil {
		h.Scrub = d.scrubber.Scrub
	}
	return h
}

var _ management.WorkEraser = workEraser{}
