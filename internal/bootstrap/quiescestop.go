package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/storage"
)

// A daemon asked to stop while quiescent (POST /quiescence/stop) has to
// decide on an answer nothing can change before it exits. Every write the
// daemon makes goes through one store, so the stop closes that store: it
// takes the fence exclusively, once no transaction is in flight, reads
// quiescence and records the stop with nothing else able to commit, and,
// if it stops, leaves the fence closed. A package task, a timer or a delivery
// that comes after is refused, as it would be by a superseded holder, and
// stays where it came from (the provider, the forwarder, the Timer) for the
// next start. Reads are left alone: they change nothing.

// stopNamespace holds the record of the latest stop while quiescent, under
// stopKey.
// startKey holds a startMarker, written as each start opens the store.
// releaseKey holds a stopRelease, written by `quiescence release` or by a
// start told to release the stop (Options.ReleaseStop).
const (
	stopNamespace = "core.host.stop"
	stopKey       = "latest"
	startKey      = "started"
	releaseKey    = "released"
)

// stopRelease is an operator's word that the stop it names is over: a start
// under AfterStopPark that finds it goes on to run.
type stopRelease struct {
	At        time.Time `json:"at"`
	StoppedAt time.Time `json:"stopped_at"`
	Instance  string    `json:"instance"`
}

// releaseInTx records the release of stop.
func releaseInTx(tx storage.Tx, stop *management.QuiescenceStopRecord, at time.Time) error {
	raw, err := json.Marshal(stopRelease{At: at, StoppedAt: stop.StoppedAt, Instance: stop.Instance})
	if err != nil {
		return err
	}
	return tx.Put(stopNamespace, releaseKey, raw)
}

// releasedInTx is when stop was released, if it was.
func releasedInTx(tx storage.Tx, stop *management.QuiescenceStopRecord) (*time.Time, error) {
	if stop == nil {
		return nil, nil
	}
	raw, err := tx.Get(stopNamespace, releaseKey)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r stopRelease
	if err = json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.Instance != stop.Instance || !r.StoppedAt.Equal(stop.StoppedAt) {
		return nil, nil
	}
	return &r.At, nil
}

// stopStillHeld is the stop a start under AfterStopPark keeps to: the
// latest stop while quiescent, when nothing has started or released it
// since.
func stopStillHeld(tx storage.Tx) (*management.QuiescenceStopRecord, error) {
	stop, err := lastStopInTx(tx)
	if err != nil || stop == nil {
		return nil, err
	}
	if started, err := startedSince(tx, stop); err != nil || started != nil {
		return nil, err
	}
	if released, err := releasedInTx(tx, stop); err != nil || released != nil {
		return nil, err
	}
	return stop, nil
}

// stopHeldInPlace is stopStillHeld read from shared state where it stands,
// before a start opens the store or takes the instance lease: a start that
// is to park writes nothing, not even the lease, and doesn't wait as a
// standby for a lapsed holder first. It is nil for state that isn't shared,
// doesn't exist yet or this binary can't read in place; the start then opens
// the store and reads the stop under the lease instead.
func stopHeldInPlace(ctx context.Context, stateDir string) (*management.QuiescenceStopRecord, error) {
	var held *management.QuiescenceStopRecord
	err := viewSharedState(ctx, stateDir, func(tx storage.Tx) error {
		var e error
		held, e = stopStillHeld(tx)
		return e
	})
	return held, err
}

// parksOn reports whether this start parks on held, the stop it found still
// held, and readies the daemon to park if so. It goes on to run when there is
// none, or when it is the one Options.ReleaseStop names: an instance stops
// once, so its name is one stop's.
func (d *daemon) parksOn(held *management.QuiescenceStopRecord) bool {
	if held == nil || d.o.ReleaseStop != "" && held.Instance == d.o.ReleaseStop {
		return false
	}
	d.lastStop.Store(held)
	about := []any{"stopped_at", held.StoppedAt.Format(time.RFC3339), "instance", held.Instance}
	if d.o.ReleaseStop != "" {
		about = append(about, "release_stop", d.o.ReleaseStop)
	}
	d.log.Info("the last stop while quiescent has not been released; parking", about...)
	return true
}

// parksOnceOpen is parksOn for a start whose store is open, which releases
// the stop it was told to. The open has raised an older store's format by
// then, which is why a start can release a stop that `quiescence release`
// can't (releaseAt).
func (d *daemon) parksOnceOpen(ctx context.Context, store storage.Store) (bool, error) {
	var held *management.QuiescenceStopRecord
	if err := storage.View(ctx, store, d.now(), func(tx storage.Tx) error {
		var e error
		held, e = stopStillHeld(tx)
		return e
	}); err != nil {
		return false, fmt.Errorf("reading the last stop while quiescent: %w", err)
	}
	if held == nil || d.parksOn(held) {
		return held != nil, nil
	}
	now := d.now().UTC()
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error { return releaseInTx(tx, held, now) }); err != nil {
		return false, fmt.Errorf("releasing the last stop while quiescent: %w", err)
	}
	d.log.Info("released the last stop while quiescent", "stopped_at", held.StoppedAt.Format(time.RFC3339), "instance", held.Instance)
	return false, nil
}

// startMarker is the latest start: written before the start can change
// anything, so a stop record from another instance is known to be out of
// date even if this start never finished a pass.
type startMarker struct {
	At       time.Time `json:"at"`
	Instance string    `json:"instance"`
}

// markStart records this start, before anything else writes. A start that
// can't record it doesn't go on: a waker would otherwise read the last
// stop's time as current.
func (d *daemon) markStart(ctx context.Context) error {
	raw, err := json.Marshal(startMarker{At: d.now().UTC(), Instance: d.owner})
	if err != nil {
		return err
	}
	return d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		return tx.Put(stopNamespace, startKey, raw)
	})
}

// startedSince is the start after stop, if one came: the latest start is
// another instance than the one that stopped.
func startedSince(tx storage.Tx, stop *management.QuiescenceStopRecord) (*time.Time, error) {
	if stop == nil {
		return nil, nil
	}
	raw, err := tx.Get(stopNamespace, startKey)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m startMarker
	if err = json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m.Instance == stop.Instance {
		return nil, nil
	}
	return &m.At, nil
}

// errStopped refuses a write once the daemon has decided to stop: its
// tenure is over, as a superseded holder's is.
var errStopped = fmt.Errorf("this daemon stopped while quiescent and takes no more writes: %w", storage.ErrInstanceFenced)

// stopFence closes the daemon's store when it stops while quiescent.
type stopFence struct {
	mu     sync.RWMutex
	closed bool
	// stopping serialises stop requests.
	stopping sync.Mutex
}

// fenceHolder marks the context of the stop holding the fence, whose own
// reads and record pass it.
type fenceHolder struct{}

// wrap is s with every transaction behind the fence. It keeps s a Viewer
// when it is one.
func (f *stopFence) wrap(s storage.Store) storage.Store {
	fs := fencedStore{inner: s, f: f}
	if v, ok := s.(storage.Viewer); ok {
		return fencedViewer{fs, v}
	}
	return fs
}

type fencedStore struct {
	inner storage.Store
	f     *stopFence
}

func (s fencedStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if h, _ := ctx.Value(fenceHolder{}).(*stopFence); h == s.f {
		return s.inner.Transact(ctx, g, fn)
	}
	s.f.mu.RLock()
	defer s.f.mu.RUnlock()
	if s.f.closed {
		return errStopped
	}
	return s.inner.Transact(ctx, g, fn)
}

type fencedViewer struct {
	fencedStore
	v storage.Viewer
}

func (s fencedViewer) View(ctx context.Context, fn func(storage.Tx) error) error {
	return s.v.View(ctx, fn)
}

// stopIfQuiescent is POST /quiescence/stop. It stops new deliveries, task
// runs and ingress reads, closes the fence, and reads quiescence. Quiescent,
// it records the stop, with inTx, and the daemon exits with the fence still
// closed; otherwise it opens everything again and answers with the reasons.
func (d *daemon) stopIfQuiescent(ctx context.Context, inTx func(storage.Tx) error) (management.QuiescenceStop, error) {
	f := d.fence
	if f == nil {
		return management.QuiescenceStop{}, fmt.Errorf("this daemon can't stop on request: %w", storage.ErrInvalid)
	}
	if !f.stopping.TryLock() {
		return management.QuiescenceStop{}, fmt.Errorf("a stop is already under way: %w", storage.ErrConflict)
	}
	defer f.stopping.Unlock()
	if d.health.stopped.Load() {
		return management.QuiescenceStop{}, fmt.Errorf("this daemon is already stopping: %w", storage.ErrConflict)
	}
	// Deliveries, task runs and ingress reads that start from here are
	// turned away; those already started are counted below.
	d.health.stopped.Store(true)
	resume := func() { d.health.stopped.Store(false) }
	if d.beforeFence != nil {
		d.beforeFence()
	}
	// The fence would refuse this record at the shutdown that follows.
	d.recordRefusals(ctx, true)
	// The transactions in flight finish first. A transaction's callback
	// does nothing outside it (storage.Store), so none opens another and
	// waits on this.
	f.mu.Lock()
	held := context.WithValue(ctx, fenceHolder{}, f)
	q, err := d.quiescence(held)
	if err != nil || !q.Quiescent {
		f.mu.Unlock()
		resume()
		return management.QuiescenceStop{Quiescence: q}, err
	}
	record := management.QuiescenceStopRecord{StoppedAt: d.now().UTC(), Instance: d.owner, Until: q.Until, Next: q.Next, Obligations: q.Obligations, PackageTasks: []management.QuiescenceTask{}}
	for _, t := range q.PackageTasks {
		if !t.Sleeping {
			record.PackageTasks = append(record.PackageTasks, t)
		}
	}
	raw, err := json.Marshal(record)
	if err == nil {
		err = d.coord.Transact(held, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
			if e := tx.Put(stopNamespace, stopKey, raw); e != nil {
				return e
			}
			if inTx != nil {
				return inTx(tx)
			}
			return nil
		})
	}
	if err != nil {
		f.mu.Unlock()
		resume()
		return management.QuiescenceStop{Quiescence: q}, err
	}
	f.closed = true
	f.mu.Unlock()
	q.LastStop = &record
	d.lastStop.Store(&record)
	d.health.phase.Store(management.PhaseStopping)
	until := "nothing due"
	if record.Until != nil {
		until = record.Until.Format(time.RFC3339)
	}
	d.log.Info("stopping: quiescent", "until", until, "next", record.Next, "obligations", len(record.Obligations))
	if d.requestStop != nil {
		d.requestStop()
	}
	return management.QuiescenceStop{Stopped: true, Quiescence: q, Record: &record}, nil
}

// What a daemon does once it has stopped while quiescent (Options.AfterStop).
const (
	// AfterStopExit exits 0: a service manager that restarts the daemon
	// only on a failure (the launchd and systemd units Open Conduit
	// installs) leaves it stopped.
	AfterStopExit = "exit"
	// AfterStopPark lets go of everything a running daemon holds (the
	// instance lease, the database, the state directory's lock, the
	// management socket and every listener but the probe listener) and
	// parks until the process is ended, then exits 0. The stop is in the
	// store, so a start under it that finds the stop neither started nor
	// released since parks too, holding nothing: a manager that replaces
	// any copy that exits, for any reason, starts nothing until an
	// operator releases the stop (`quiescence release`, or a start that
	// names it in Options.ReleaseStop).
	AfterStopPark = "park"
)

// park is a stopped daemon holding nothing until ctx ends: the probe
// listener answers alive, not ready (parked), and /stopped carries the
// record of the stop. It never reads the store while parked; a release
// takes effect at the next start.
func (d *daemon) park(ctx context.Context) {
	d.health.phase.Store(management.PhaseParked)
	until := "nothing due"
	if r := d.lastStop.Load(); r.Until != nil {
		until = r.Until.Format(time.RFC3339)
	}
	d.log.Info("parked after stopping while quiescent: holding no lease, database or lock; release the stop (open-conduit quiescence release) and end the process to start again", "until", until)
	<-ctx.Done()
	d.log.Info("parked daemon ended")
}

// LastStopSchema names the version of the stop-record document
// `open-conduit quiescence last-stop` prints and a parked daemon serves on
// its probe listener's /stopped. A change that would break a reader of it
// takes a new version.
const LastStopSchema = "open-conduit.last-stop.v1"

// lastStopDocument is LastStopSchema's document.
type lastStopDocument struct {
	Schema       string                           `json:"schema"`
	Stop         *management.QuiescenceStopRecord `json:"stop"`
	StartedAfter *time.Time                       `json:"started_after,omitempty"`
	ReleasedAt   *time.Time                       `json:"released_at,omitempty"`
}

// lastStopInTx is the record of the latest stop while quiescent, nil when
// there is none.
func lastStopInTx(tx storage.Tx) (*management.QuiescenceStopRecord, error) {
	raw, err := tx.Get(stopNamespace, stopKey)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r management.QuiescenceStopRecord
	if err = json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	return &r, nil
}
