package bootstrap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// A parked daemon is alive and not ready and serves the record of its stop
// on /stopped. A daemon that hasn't parked serves no /stopped.
func TestParkedDaemonServesItsStop(t *testing.T) {
	until := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	d := &daemon{o: Options{StallAfter: time.Minute}, now: time.Now, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	d.health.phase.Store(management.PhaseRunning)
	d.health.lastPass.Store(time.Now().UnixNano())
	h := d.probeHandler()
	if code, _ := probe(t, h, "/stopped"); code != http.StatusNotFound {
		t.Fatalf("running /stopped: %d", code)
	}
	d.lastStop.Store(&management.QuiescenceStopRecord{StoppedAt: until.Add(-time.Hour), Instance: "open-conduit/test", Until: &until, Next: "timer", Obligations: []management.QuiescenceObligation{}, PackageTasks: []management.QuiescenceTask{}})
	// Ended at once, as a scale-down would end it, it has still parked.
	ended, end := context.WithCancel(context.Background())
	end()
	d.park(ended)
	if code, body := probe(t, h, "/livez"); code != http.StatusOK || body != "ok\n" {
		t.Fatalf("parked /livez: %d %q", code, body)
	}
	if code, body := probe(t, h, "/readyz"); code != http.StatusServiceUnavailable || body != "parked\n" {
		t.Fatalf("parked /readyz: %d %q", code, body)
	}
	code, body := probe(t, h, "/stopped")
	var doc struct {
		Schema string                           `json:"schema"`
		Stop   *management.QuiescenceStopRecord `json:"stop"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &doc) != nil || doc.Schema != LastStopSchema || doc.Stop == nil || doc.Stop.Until == nil || !doc.Stop.Until.Equal(until) {
		t.Fatalf("parked /stopped: %d %s", code, body)
	}
}

// The record of the last stop, and whether a start has come since, read
// with the store's location alone: no state directory, no lock.
func TestLastStopReadsFromTheStoreAlone(t *testing.T) {
	ctx := context.Background()
	at := filepath.Join(t.TempDir(), "elsewhere", "conduit.db")
	db, err := sqlite.Backend.Open(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	until := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	put := func(key string, v any) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if err := db.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error { return tx.Put(stopNamespace, key, raw) }); err != nil {
			t.Fatal(err)
		}
	}
	put(startKey, startMarker{At: until.Add(-2 * time.Hour), Instance: "open-conduit/a"})
	put(stopKey, management.QuiescenceStopRecord{StoppedAt: until.Add(-time.Hour), Instance: "open-conduit/a", Until: &until, Next: "timer"})
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	read := func() cli.LastStop {
		t.Helper()
		out, err := LastStopIn(ctx, cli.StoreLocation{Location: at})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := read()
	if out.Schema != LastStopSchema || out.StateDir != "" || out.Stop == nil || out.Stop.Until == nil || !out.Stop.Until.Equal(until) || out.StartedAfter != nil {
		t.Fatalf("last stop from the store: %+v", out)
	}
	if db, err = sqlite.Backend.Open(ctx, at); err != nil {
		t.Fatal(err)
	}
	put(startKey, startMarker{At: until.Add(-30 * time.Minute), Instance: "open-conduit/b"})
	_ = db.Close()
	if out = read(); out.StartedAfter == nil {
		t.Fatalf("a later start left the record current: %+v", out)
	}
	if _, err = LastStopIn(ctx, cli.StoreLocation{}); err == nil {
		t.Fatal("read with no location")
	}
	if _, err = LastStopIn(ctx, cli.StoreLocation{Location: at, Password: &cli.PasswordSource{File: "/run/secret"}}); err == nil {
		t.Fatal("sqlite took a password")
	}
}

// A stop holds a start under --after-stop park until it is released or a
// start has come since; a release names the stop it releases, and with no
// state or no stop there is nothing to release, which is not a failure.
func TestAReleaseEndsTheStopAStartKeepsTo(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	at := cli.StoreLocation{Location: filepath.Join(state, "conduit.db")}
	// stillStopped is what a start under --after-stop park reads from the
	// store it has opened.
	stillStopped := func() (*management.QuiescenceStopRecord, error) {
		db, err := sqlite.Backend.Open(ctx, at.Location)
		if err != nil {
			return nil, err
		}
		defer db.Close()
		var held *management.QuiescenceStopRecord
		err = storage.View(ctx, db, time.Now(), func(tx storage.Tx) error {
			var e error
			held, e = stopStillHeld(tx)
			return e
		})
		return held, err
	}
	// With no state yet there is nothing to release, which is no failure;
	// neither the read nor the release creates the store.
	for name, read := range map[string]func(context.Context, cli.StoreLocation) (cli.LastStop, error){"last-stop": LastStopIn, "release": ReleaseStopIn} {
		if out, err := read(ctx, at); err != nil || !out.NoState || out.Stop != nil || out.ReleasedAt != nil {
			t.Fatalf("%s with no state: %+v, %v", name, out, err)
		}
	}
	if present, err := sqlite.Backend.Present(ctx, at.Location); err != nil || present {
		t.Fatalf("reading an absent store created it: %v, %v", present, err)
	}
	if held, err := stillStopped(); err != nil || held != nil {
		t.Fatalf("no stop: %+v, %v", held, err)
	}
	// With state and no stop, there is still nothing to release.
	if out, err := ReleaseStopIn(ctx, at); err != nil || out.NoState || out.Stop != nil || out.ReleasedAt != nil {
		t.Fatalf("release with no stop: %+v, %v", out, err)
	}
	db, err := sqlite.Backend.Open(ctx, at.Location)
	if err != nil {
		t.Fatal(err)
	}
	until := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	stop := management.QuiescenceStopRecord{StoppedAt: until.Add(-time.Hour), Instance: "open-conduit/a", Until: &until}
	for key, v := range map[string]any{startKey: startMarker{At: until.Add(-2 * time.Hour), Instance: "open-conduit/a"}, stopKey: stop, releaseKey: stopRelease{At: until.Add(-3 * time.Hour), StoppedAt: until.Add(-4 * time.Hour), Instance: "open-conduit/a"}} {
		raw, _ := json.Marshal(v)
		if err := db.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error { return tx.Put(stopNamespace, key, raw) }); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	// An earlier stop's release doesn't release this one.
	if held, err := stillStopped(); err != nil || held == nil || !held.StoppedAt.Equal(stop.StoppedAt) {
		t.Fatalf("held stop: %+v, %v", held, err)
	}
	out, err := ReleaseStopIn(ctx, at)
	if err != nil || out.ReleasedAt == nil || out.Stop == nil {
		t.Fatalf("release: %+v, %v", out, err)
	}
	if held, err := stillStopped(); err != nil || held != nil {
		t.Fatalf("released stop still held: %+v, %v", held, err)
	}
	if out, err = LastStopIn(ctx, at); err != nil || out.ReleasedAt == nil || out.StartedAfter != nil {
		t.Fatalf("last stop after the release: %+v, %v", out, err)
	}
}

// recordStop records a stop while quiescent of the daemon that last started
// on the state at location, which has exited, and returns its instance.
func recordStop(t *testing.T, backend storage.Backend, location string) string {
	t.Helper()
	ctx := context.Background()
	db, err := backend.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var started startMarker
	if err = db.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		raw, err := tx.Get(stopNamespace, startKey)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &started); err != nil {
			return err
		}
		if raw, err = json.Marshal(management.QuiescenceStopRecord{StoppedAt: started.At.Add(time.Second), Instance: started.Instance}); err != nil {
			return err
		}
		return tx.Put(stopNamespace, stopKey, raw)
	}); err != nil {
		t.Fatalf("recording the stop: %v", err)
	}
	return started.Instance
}

// A daemon that stopped while quiescent on shared state at an older format
// is woken by a newer binary: `quiescence release` refuses to raise the
// format and names the start that releases the stop, and that start keeps a
// bundle, raises the format, records the release and runs. Any other start
// parks and changes nothing, one that names another stop included, so the
// flag left in place releases no later stop.
func TestAStartReleasesTheStopItNamesOnOlderState(t *testing.T) {
	root, err := os.MkdirTemp("", "oc-release-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	ctx := context.Background()
	location := filepath.Join(root, "shared.db")
	backend := sharedSQLite{sqlite.Backend}
	end := func(d *servedDaemon) {
		t.Helper()
		d.cancel()
		if err := <-d.done; err != nil {
			t.Fatalf("a daemon's clean stop: %v\n%s", err, d.log.text())
		}
	}
	start := func(release string) *servedDaemon {
		return serveShared(t, root, "a", location, nil, func(o *Options) { o.AfterStop, o.ReleaseStop = AfterStopPark, release })
	}
	parks := func(release string) {
		t.Helper()
		log := &signalWriter{want: "has not been released; parking", seen: make(chan struct{})}
		d := serveShared(t, root, "a", location, nil, func(o *Options) { o.AfterStop, o.ReleaseStop, o.Log = AfterStopPark, release, log })
		d.log = log
		await(t, d, log.seen, "a start told to release "+fmt.Sprintf("%q", release)+" parking")
		end(d)
	}

	first := start("")
	await(t, first, first.ready, "the first daemon serving")
	end(first)
	stopped := recordStop(t, backend, location)
	db, err := sql.Open("sqlite", location+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	older := sqlite.RecordFormat - 1
	if _, err := db.Exec(`UPDATE metadata SET value=? WHERE key='record_format'`, fmt.Sprint(older)); err != nil {
		t.Fatal(err)
	}
	// untouched fails unless the state is as the older binary left it.
	untouched := func(after string) {
		t.Helper()
		var format uint32
		if err := db.QueryRow(`SELECT CAST(value AS INTEGER) FROM metadata WHERE key='record_format'`).Scan(&format); err != nil {
			t.Fatal(err)
		}
		if names, _ := upgradeBundles(filepath.Join(first.state, "backups")); format != older || len(names) != 0 {
			t.Fatalf("%s left format %d (was %d) and bundles %v", after, format, older, names)
		}
	}

	if out, err := ReleaseStop(ctx, first.state); !errors.Is(err, storage.ErrInvalid) || !strings.Contains(err.Error(), "--release-stop "+stopped) || out.ReleasedAt != nil {
		t.Fatalf("release on an older format: %+v, %v", out, err)
	}
	untouched("a refused release")
	parks("")
	untouched("a start with no --release-stop")
	parks("open-conduit/another/1/00")
	untouched("a start naming another stop")

	second := start(stopped)
	await(t, second, second.ready, "the start told to release the stop serving")
	var format uint32
	if err := db.QueryRow(`SELECT CAST(value AS INTEGER) FROM metadata WHERE key='record_format'`).Scan(&format); err != nil || format != sqlite.RecordFormat {
		t.Fatalf("format %d after the start, want %d: %v", format, sqlite.RecordFormat, err)
	}
	if names, _ := upgradeBundles(filepath.Join(second.state, "backups")); len(names) != 1 {
		t.Fatalf("pre-upgrade bundles %v", names)
	}
	end(second)
	out, err := LastStop(ctx, second.state)
	if err != nil || out.Stop == nil || out.Stop.Instance != stopped || out.ReleasedAt == nil || out.StartedAfter == nil || out.StartedAfter.Before(*out.ReleasedAt) {
		t.Fatalf("last stop after the start that released it: %+v, %v", out, err)
	}

	// The flag is still in the deployment when that daemon stops too.
	if again := recordStop(t, backend, location); again == stopped {
		t.Fatalf("two starts share the instance %s", again)
	}
	parks(stopped)
	if out, err = LastStop(ctx, second.state); err != nil || out.ReleasedAt != nil || out.StartedAfter != nil {
		t.Fatalf("the later stop: %+v, %v", out, err)
	}
}
