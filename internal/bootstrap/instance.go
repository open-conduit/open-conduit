package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

const (
	// instanceTTL is how long a holder that stops renewing keeps others out.
	// It bounds a takeover's wait and has no bearing on safety, which rests
	// on the lease's epoch.
	instanceTTL = 30 * time.Second
	// instanceRenewEvery leaves two renewals to fail before the lease lapses.
	instanceRenewEvery = instanceTTL / 3
	// instanceRetry is how often a daemon waiting for the lease asks again.
	instanceRetry = instanceTTL / 6
	// instanceReleaseTimeout bounds giving the lease up on the way out. A
	// release that fails only makes a successor wait for the expiry.
	instanceReleaseTimeout = 5 * time.Second
)

// instanceFile keeps this state directory's identity under the lease.
const instanceFile = "instance.id"

// instanceIdentity is instanceFile. Host and Inode bind it to this copy of the
// file on this host, so a directory copied elsewhere gets an identity of its
// own rather than inheriting a tenure, whatever the hosts are called.
type instanceIdentity struct {
	ID    string `json:"id"`
	Host  string `json:"host"`
	Inode uint64 `json:"inode"`
}

// instanceOwner names this host's use of a state directory. It is the same
// across restarts, so a restarted daemon or an offline command takes over its
// own crashed tenure at once and the Execution leases stay for it to adopt.
// It rests on a random ID, because two hosts can share a hostname and a state
// path; the hostname is there for whoever reads the owner.
func instanceOwner(stateDir string) (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("instance identity: %w", err)
	}
	return ownerOn(stateDir, host)
}

// ownerOn is instanceOwner on the host named. The caller holds the state
// directory's lock, so nothing else writes the file.
func ownerOn(stateDir, host string) (string, error) {
	path := filepath.Join(stateDir, "private", instanceFile)
	if id, ok := readIdentity(path, host); ok {
		return host + "/" + id, nil
	}
	id, err := writeIdentity(path, host)
	if err != nil {
		return "", fmt.Errorf("instance identity: %w", err)
	}
	return host + "/" + id, nil
}

// readIdentity is the stored ID if the file is this host's own. Anything else
// (missing, damaged, copied) means a fresh identity, which is always safe: the
// worst it costs is waiting out a lease and retrying the attempts it held.
func readIdentity(path, host string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var i instanceIdentity
	if json.Unmarshal(data, &i) != nil || i.ID == "" || i.Host != host || i.Inode != uint64(stat.Ino) {
		return "", false
	}
	return i.ID, true
}

// writeIdentity publishes a new identity. The file is written under a
// temporary name first, because the rename keeps the inode it records.
func writeIdentity(path, host string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".instance-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("the filesystem reports no inode")
	}
	i := instanceIdentity{ID: hex.EncodeToString(random), Host: host, Inode: uint64(stat.Ino)}
	data, err := json.Marshal(i)
	if err != nil {
		return "", err
	}
	if _, err = f.Write(append(data, '\n')); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	return i.ID, os.Rename(f.Name(), path)
}

// heldDatabase is a Database held under the instance lease: every transaction
// names the tenure, and giving it up is part of closing. Only state at a
// shared location is held; any other keeps to Open's single owner.
type heldDatabase struct {
	storage.Database
	leaser storage.InstanceLeaser
	ref    storage.InstanceRef
	ttl    time.Duration
	lost   atomic.Pointer[func(error)]
}

func (h *heldDatabase) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	ref := h.ref
	g.Instance = &ref
	err := h.Database.Transact(ctx, g, fn)
	if errors.Is(err, storage.ErrInstanceFenced) {
		h.fenced(err)
	}
	return err
}

func (h *heldDatabase) fenced(err error) {
	if lost := h.lost.Load(); lost != nil {
		(*lost)(err)
	}
}

// onLost sets what hears that this tenure was superseded.
func (h *heldDatabase) onLost(fn func(error)) { h.lost.Store(&fn) }

func (h *heldDatabase) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), instanceReleaseTimeout)
	defer cancel()
	// Superseded is fine: the state has already moved on.
	err := h.leaser.ReleaseInstance(ctx, h.ref)
	if errors.Is(err, storage.ErrInstanceFenced) {
		err = nil
	}
	return errors.Join(err, h.Database.Close())
}

// keep renews the tenure on each tick until ctx ends. A failed renewal is
// retried on the next tick, since an expired lease nobody has taken can still
// be renewed. Only a superseded tenure ends it.
func (h *heldDatabase) keep(ctx context.Context, ticks <-chan time.Time, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		err := h.leaser.RenewInstance(ctx, h.ref, h.ttl)
		switch {
		case err == nil, ctx.Err() != nil:
		case errors.Is(err, storage.ErrInstanceFenced):
			h.fenced(err)
			return
		default:
			log.Warn("renewing the instance lease failed; trying again", "error", err)
		}
	}
}

// heldCompactor is a backend's Compactor under the instance lease. Compaction
// runs outside a transaction, so no epoch check covers it: Reclaim proves the
// tenure first, and a holder paused after that proof can only move free pages,
// which changes no record. Rebuild is refused, because it holds up every write
// including the renewal, so a long one would let the lease lapse and hand a
// healthy holder's state to a standby.
type heldCompactor struct {
	storage.Compactor
	held *heldDatabase
}

// errRebuildHeld is why a holder doesn't rebuild.
var errRebuildHeld = fmt.Errorf("a rebuild would stop the instance lease being renewed: %w", storage.ErrInvalid)

func (c heldCompactor) Reclaim(ctx context.Context, bytes int64) (int64, error) {
	if err := c.held.leaser.RenewInstance(ctx, c.held.ref, c.held.ttl); err != nil {
		if errors.Is(err, storage.ErrInstanceFenced) {
			c.held.fenced(err)
		}
		return 0, err
	}
	return c.Compactor.Reclaim(ctx, bytes)
}

func (c heldCompactor) Rebuild(context.Context) error { return errRebuildHeld }

// compactorOf is db's Compactor, under its lease when it is held, and nil when
// its backend has none.
func compactorOf(db storage.Database) storage.Compactor {
	c, ok := rawDatabase(db).(storage.Compactor)
	if !ok {
		return nil
	}
	if h, ok := db.(*heldDatabase); ok {
		return heldCompactor{Compactor: c, held: h}
	}
	return c
}

// rawDatabase is the backend's own Database under any lease, for the optional
// interfaces a backend implements beside it.
func rawDatabase(db storage.Database) storage.Database {
	if h, ok := db.(*heldDatabase); ok {
		return h.Database
	}
	return db
}

// shared reports whether c's location is state other hosts can reach, which
// is when the instance lease, not Open, guarantees one writer.
func (c coordination) shared() bool {
	b, ok := c.backend.(storage.SharedBackend)
	return ok && b.SharesLocation(c.location)
}

// holdInstance takes the lease on an open database at a shared location. wait
// decides what a live holder or a transient failure means: nil refuses, and
// otherwise it hears which one it was and returns once it is worth asking again. A shared database with no lease is refused, since
// nothing would keep two instances from writing to it.
func holdInstance(ctx context.Context, db storage.Database, owner string, ttl time.Duration, wait func(context.Context, error) error) (storage.Database, error) {
	leaser, ok := db.(storage.InstanceLeaser)
	if !ok {
		return nil, fmt.Errorf("a shared storage location needs a backend with an instance lease: %w", storage.ErrInvalid)
	}
	for {
		ref, err := leaser.AcquireInstance(ctx, owner, ttl)
		if err == nil {
			return &heldDatabase{Database: db, leaser: leaser, ref: ref, ttl: ttl}, nil
		}
		// A transient failure says nothing about who holds the state, and a
		// standby that gave up on one would be gone when it is needed.
		transient := errors.Is(err, storage.ErrTransient)
		if !transient && !errors.Is(err, storage.ErrInstanceHeld) || transient && wait == nil {
			return nil, fmt.Errorf("instance lease: %w", err)
		}
		if wait == nil {
			return nil, fmt.Errorf("another instance is running on this state: %w", err)
		}
		if err := wait(ctx, err); err != nil {
			return nil, err
		}
	}
}

// standby is the wait of a daemon that found the state held: it stays out
// until the holder releases the lease or lets it expire. A storage failure is
// logged apart from a live holder, at its first occurrence and whenever it
// changes, so a standby that can't reach the state doesn't look like a healthy
// one.
func standby(log *slog.Logger, every time.Duration) func(context.Context, error) error {
	held, failure := false, ""
	return func(ctx context.Context, cause error) error {
		if errors.Is(cause, storage.ErrInstanceHeld) {
			if !held {
				held = true
				log.Info("another instance holds this state; waiting to take over")
			}
		} else if text := cause.Error(); text != failure {
			failure = text
			log.Warn("could not take the state yet; trying again", "error", cause)
		}
		//duty:instance_standby
		t := time.NewTimer(every)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
}

// openServing is openState for the daemon, which waits for a live holder
// instead of refusing.
//
// prepare runs before each Open. It is how the pre-upgrade bundle is taken only
// once no other instance is live, and taken again if anything committed before
// the state could be raised, so the bundle is of what is raised. waiting is
// called each time the daemon has to wait as a standby.
func openServing(ctx context.Context, stateDir string, log *slog.Logger, ttl, retry time.Duration, prepare func(context.Context) error, waiting func()) (coordination, storage.Database, error) {
	wait := standby(log, retry)
	return openHeld(ctx, stateDir, ttl, prepare, func(ctx context.Context, cause error) error {
		waiting()
		return wait(ctx, cause)
	})
}

func openHeld(ctx context.Context, stateDir string, ttl time.Duration, prepare func(context.Context) error, wait func(context.Context, error) error) (coordination, storage.Database, error) {
	c, err := coordinationOf(stateDir)
	if err != nil {
		return c, nil, err
	}
	var db storage.Database
	for {
		if prepare != nil {
			err = prepare(ctx)
		}
		if err == nil {
			db, err = c.open(ctx)
		}
		if err == nil {
			break
		}
		retry := errors.Is(err, storage.ErrInstanceHeld) || errors.Is(err, storage.ErrTransient) || errors.Is(err, storage.ErrStateMoved)
		if wait == nil || !c.shared() || !retry {
			return c, nil, err
		}
		if err = wait(ctx, err); err != nil {
			return c, nil, err
		}
	}
	db, err = c.hold(ctx, db, func() (string, error) { return instanceOwner(stateDir) }, ttl, wait)
	return c, db, err
}

// hold takes c's instance lease on the open db when its location is shared,
// and closes db if it can't.
func (c coordination) hold(ctx context.Context, db storage.Database, owner func() (string, error), ttl time.Duration, wait func(context.Context, error) error) (storage.Database, error) {
	if !c.shared() {
		return db, nil
	}
	name, err := owner()
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	held, err := holdInstance(ctx, db, name, ttl, wait)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return held, nil
}
