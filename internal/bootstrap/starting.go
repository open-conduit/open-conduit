package bootstrap

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/internal/management"
)

// A start can take minutes: a first start on a new record format bundles and
// verifies the whole state before it opens it. The daemon says so meanwhile,
// in its log and to anyone who asks on its management socket, because a silent
// one looks like a failed upgrade, and restarting it begins the work again.

// startReportEvery is how often a long step of the start is logged.
const startReportEvery = 30 * time.Second

// snapshotStages matches the directories a bundle is composed or checked in,
// which a start that holds the state clears when a stopped one left them.
const snapshotStages = localfs.StageScratch + "*"

// startProgress is what the start is doing now.
type startProgress struct {
	mu   sync.Mutex
	step string
	// since is when step began, and written, when set, how many bytes of
	// about total it has written.
	since   time.Time
	written func() int64
	total   int64
}

// starting notes the step the start is on, in words that follow "the daemon is
// starting: ". An empty one is a standby's wait, which isn't progress.
func (d *daemon) starting(step string, total int64, written func() int64) {
	p := &d.progress
	p.mu.Lock()
	defer p.mu.Unlock()
	p.step, p.since, p.total, p.written = step, d.now(), total, written
}

// read is the step, how long it has run and what it has written of how much,
// written below zero when it doesn't say.
func (p *startProgress) read(now time.Time) (step string, took time.Duration, written, total int64) {
	p.mu.Lock()
	step, since, total, measure := p.step, p.since, p.total, p.written
	p.mu.Unlock()
	written = -1
	if measure != nil {
		written = measure()
	}
	return step, now.Sub(since).Round(time.Second), written, total
}

// startingMessage is the answer to every request until the daemon serves.
func (d *daemon) startingMessage() string {
	step, took, written, total := d.progress.read(d.now())
	if step == "" {
		return "the daemon is standing by: another instance holds the state"
	}
	copied := ""
	if written >= 0 && total > 0 {
		copied = fmt.Sprintf(" (%s of about %s)", cli.FormatSize(written), cli.FormatSize(total))
	}
	return fmt.Sprintf("the daemon is starting: %s%s, for %s so far. It answers once it has started; don't restart it, which would begin this again", step, copied, took)
}

// reportStart logs a step still under way at each tick, until ctx ends.
func (d *daemon) reportStart(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		step, took, written, total := d.progress.read(d.now())
		if step == "" {
			continue
		}
		args := []any{"step", step, "for", took}
		if written >= 0 {
			args = append(args, "bytes", written, "of_about", total)
		}
		d.log.Info("still starting", args...)
	}
}

// reportingStart runs reportStart beside the start until the returned stop.
func (d *daemon) reportingStart(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	ticks, stopTicks := d.o.startTicks, func() {}
	if ticks == nil {
		//duty:start_report
		t := time.NewTicker(startReportEvery)
		ticks, stopTicks = t.C, t.Stop
	}
	done := make(chan struct{})
	go func() { defer close(done); d.reportStart(ctx, ticks) }()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
			stopTicks()
		})
	}
}

// frontDoor is the management socket's server. It opens as soon as the state
// is this daemon's to start on, answering that the daemon is starting, and
// passes requests to the API once that serves. A standby has none: it isn't
// starting, and what it would answer belongs to the holder.
type frontDoor struct {
	listen  func() (net.Listener, error)
	handler http.Handler
	srv     *http.Server
	served  chan error
}

// open starts answering, if it hasn't.
func (f *frontDoor) open() error {
	if f == nil || f.srv != nil {
		return nil
	}
	l, err := f.listen()
	if err != nil {
		return err
	}
	f.srv, f.served = &http.Server{Handler: f.handler, ReadHeaderTimeout: 5 * time.Second}, make(chan error, 1)
	go func() { f.served <- f.srv.Serve(l) }()
	return nil
}

// close stops answering at once, for a start that failed. It does nothing to
// a server already shut down.
func (f *frontDoor) close() {
	if f.srv != nil {
		_ = f.srv.Close()
	}
}

// answering is the front door's handler.
func (d *daemon) answering(api http.Handler) http.Handler {
	starting := management.StartingHandler(d.startingMessage)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.serving.Load() {
			api.ServeHTTP(w, r)
			return
		}
		starting.ServeHTTP(w, r)
	})
}

// clearStages removes the staging directories a bundle interrupted by a crash
// left in dir. The caller holds the state, so it is writing no bundle; a command
// that needs no state, such as a fetch, may be.
func clearStages(dir string) {
	if stale, err := filepath.Glob(filepath.Join(dir, snapshotStages)); err == nil {
		for _, p := range stale {
			if !localfs.InUse(p) {
				_ = os.RemoveAll(p)
			}
		}
	}
}

// stagedSize is how much of a bundle being composed in dir is written.
func stagedSize(dir string) int64 {
	var total int64
	if stages, err := filepath.Glob(filepath.Join(dir, snapshotStages)); err == nil {
		for _, p := range stages {
			total += localfs.TreeSize(p)
		}
	}
	return total
}

// bundleSize is about what a bundle of the state in stateDir copies: its
// database and its artifacts, as far as they are files on this host. whole is
// whether the database is.
func bundleSize(stateDir string, c coordination) (size int64, whole bool) {
	if filepath.IsAbs(c.location) {
		if info, err := os.Stat(c.location); err == nil && info.Mode().IsRegular() {
			size, whole = info.Size(), true
		}
	}
	return size + localfs.TreeSize(filepath.Join(stateDir, "artifacts")), whole
}
