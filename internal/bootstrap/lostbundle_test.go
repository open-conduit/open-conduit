package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// ephemeralHost is a daemon on a host whose store outlives it and whose
// backup directory need not, with one destination configured.
type ephemeralHost struct {
	t   *testing.T
	now time.Time
	d   *daemon
	m   *memoryDestination
}

func newEphemeralHost(t *testing.T) *ephemeralHost {
	t.Helper()
	h := &ephemeralHost{t: t, now: time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC), m: newMemoryDestination()}
	h.d = backupDaemon(t, h.now)
	h.d.coord = h.d.backups.db.(storage.Store)
	h.d.now = func() time.Time { return h.now }
	h.d.o.BackupInterval = 24 * time.Hour
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"settings":{"backup":{"destinations":[{"name":"offsite","type":"memory"}]}},"connections":[],"scopes":[{"id":"org","name":"org"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	accept := func(json.RawMessage) error { return nil }
	configs, err := management.OpenConfig(context.Background(), h.d.coord, h.d.now, config.Registry{BackupDestinations: map[string]func(json.RawMessage) error{"memory": accept}}, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.d.configs = configs
	shipTo(h.d, h.m)
	return h
}

// start is the daemon's next start after a while, with its backups in dir.
func (h *ephemeralHost) start(after time.Duration, dir string) {
	h.t.Helper()
	h.now = h.now.Add(after)
	o := h.d.o
	o.BackupDir = dir
	r := &daemon{o: o, log: h.d.log, now: h.d.now, artifacts: h.d.artifacts, reported: map[string]string{}, coord: h.d.coord, configs: h.d.configs}
	shipTo(r, h.m)
	if err := r.startBackups(h.d.backups.name, h.d.backups.db); err != nil {
		h.t.Fatal(err)
	}
	h.d = r
}

// restartEmpty is a start that finds the backup directory gone.
func (h *ephemeralHost) restartEmpty(after time.Duration) {
	h.t.Helper()
	h.start(after, filepath.Join(h.t.TempDir(), "backups"))
}

// pass runs the host loop's backup phase twice: a bundle taken by the first
// is shipped by the second.
func (h *ephemeralHost) pass() {
	for range 2 {
		h.d.scheduleBackup(context.Background())
		h.d.wg.Wait()
	}
}

// want checks which bundles the destination holds, by when they were taken.
func (h *ephemeralHost) want(when string, taken ...time.Time) {
	h.t.Helper()
	var names []string
	for _, at := range taken {
		names = append(names, bundleName(at))
	}
	if got, _ := h.m.List(context.Background(), extension.BackupTarget{}); !slices.Equal(got, names) {
		h.t.Fatalf("%s the destination holds %v, want %v", when, got, names)
	}
}

func (h *ephemeralHost) doctor() runtime.Check { return h.d.backupCheck(context.Background()) }

// loseBundle publishes a bundle whose upload fails, then loses it with the
// backup directory.
func (h *ephemeralHost) loseBundle() {
	h.t.Helper()
	h.m.failPut = func(string) error { return errors.New("bucket refused") }
	h.pass()
	if n := len(bundleNames(h.t, h.d.o.BackupDir)); n == 0 {
		h.t.Fatal("no bundle was published")
	}
	h.want("after a failed upload")
	if !h.d.backups.shipDue.Equal(h.now.Add(backupRetry)) {
		h.t.Fatalf("the failed upload is owed at %v", h.d.backups.shipDue)
	}
	h.m.failPut = nil
	h.restartEmpty(time.Minute)
}

// A bundle lost before it reached its destination is made up for by a new one
// within the start grace, not a whole backup interval later, and doctor's
// note about the loss goes once that one lands.
func TestALostBundleIsReplacedWithinTheStartGrace(t *testing.T) {
	for name, wake := range map[string]func(*ephemeralHost){
		"first request": func(h *ephemeralHost) { h.d.requestServed() },
		"no request":    func(h *ephemeralHost) { h.now = h.now.Add(backupStartGrace) },
		"stopped until the grace ends": func(h *ephemeralHost) {
			h.restartEmpty(backupStartGrace)
		},
		// The grace began at the start that found the loss, whatever
		// starts come after it.
		"restarted within the grace": func(h *ephemeralHost) {
			h.restartEmpty(backupStartGrace / 2)
			h.restartEmpty(backupStartGrace / 2)
		},
		"first request after a restart within the grace": func(h *ephemeralHost) {
			h.restartEmpty(backupStartGrace / 2)
			h.d.requestServed()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newEphemeralHost(t)
			h.loseBundle()
			if c := h.doctor(); c.Code != "ship_failed" || len(c.Items) != 1 || !strings.Contains(c.Items[0], "was lost with the backup directory") {
				t.Fatalf("doctor after the loss: %+v", c)
			}
			h.pass()
			h.want("before the grace is up")
			wake(h)
			h.pass()
			h.want("after the grace", h.now)
			if c := h.doctor(); c.Code != "shipped" {
				t.Fatalf("doctor once the new bundle landed: %+v", c)
			}
			// One extra bundle, and the schedule goes on from it.
			taken := h.now
			h.restartEmpty(time.Minute)
			if c := h.doctor(); c.Code != "not_yet_shipped" {
				t.Fatalf("doctor after the next start: %+v", c)
			}
			if want := taken.Add(h.d.o.BackupInterval); !h.d.backups.next.Equal(want) || h.d.backups.deferred {
				t.Fatalf("next backup %v, want %v", h.d.backups.next, want)
			}
		})
	}
}

// wantLost checks the time doctor gives for the lost bundle.
func (h *ephemeralHost) wantLost(when string, taken time.Time) {
	h.t.Helper()
	c := h.doctor()
	if c.Code != "ship_failed" || len(c.Items) != 1 || !strings.Contains(c.Items[0], " "+taken.Format(time.RFC3339)+" was lost with the backup directory") {
		h.t.Fatalf("doctor %s: %+v, want the bundle of %v lost", when, c, taken)
	}
}

// A failed upload puts the shipment off to its retry. Doctor and the log still
// date the lost bundle by when it was taken, whatever starts come after, until
// a shipment lands.
func TestALostBundleIsDatedByWhenItWasTaken(t *testing.T) {
	h := newEphemeralHost(t)
	var log bytes.Buffer
	h.d.log = slog.New(slog.NewTextHandler(&log, nil))
	taken := h.now
	h.loseBundle()
	h.wantLost("after the loss", taken)
	if want := "bundle_taken=" + taken.Format("2006-01-02T15:04:05.000Z"); !strings.Contains(log.String(), want) {
		t.Fatalf("the log doesn't say %s:\n%s", want, log.String())
	}
	h.restartEmpty(time.Minute)
	h.wantLost("after another start", taken)
	h.restartEmpty(backupRetry)
	h.wantLost("after a start past the failed upload's retry", taken)

	// The bundle that makes up for it is lost the same way: the destination
	// has been behind since the first.
	second := h.now
	log.Reset()
	h.loseBundle()
	h.wantLost("after a second loss", taken)
	if want := "bundle_taken=" + second.Format("2006-01-02T15:04:05.000Z"); !strings.Contains(log.String(), want) {
		t.Fatalf("the log doesn't say %s:\n%s", want, log.String())
	}

	h.restartEmpty(backupStartGrace)
	third := h.now
	h.pass()
	h.want("after the grace", third)
	h.restartEmpty(time.Minute)
	if c := h.doctor(); c.Code != "not_yet_shipped" {
		t.Fatalf("doctor once a shipment landed: %+v", c)
	}
}

// A shipment a retry put off keeps its bundle's time across a start that still
// has the bundle.
func TestAnOwedBundleKeepsItsTimeAcrossAStart(t *testing.T) {
	h := newEphemeralHost(t)
	taken := h.now
	h.m.failPut = func(string) error { return errors.New("bucket refused") }
	h.pass()
	h.start(time.Minute, h.d.o.BackupDir)
	h.restartEmpty(time.Minute)
	h.wantLost("after the loss", taken)
}

// Versions before the bundle's time was stored kept only when the shipment was
// next due, and copied that for a loss.
func TestAnOlderShipmentRecordIsDatedByTheLastBackup(t *testing.T) {
	for name, record := range map[string]func(taken time.Time) string{
		"owed, never tried": func(taken time.Time) string {
			return `{"next_due":"` + taken.Format(time.RFC3339) + `"}`
		},
		"owed, waiting for a retry": func(taken time.Time) string {
			return `{"next_due":"` + taken.Add(backupRetry).Format(time.RFC3339) + `"}`
		},
		"lost after a failed upload": func(taken time.Time) string {
			return `{"next_due":"0001-01-01T00:00:00Z","lost":"` + taken.Add(backupRetry).Format(time.RFC3339) + `"}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newEphemeralHost(t)
			taken := h.now
			h.m.failPut = func(string) error { return errors.New("bucket refused") }
			h.pass()
			if err := h.d.coord.Transact(context.Background(), storage.Guard{Now: h.now}, func(tx storage.Tx) error {
				return tx.Put(dutyNamespace, dutyShipment, []byte(record(taken)))
			}); err != nil {
				t.Fatal(err)
			}
			h.restartEmpty(time.Minute)
			h.wantLost("after the upgrade", taken)
			h.restartEmpty(backupStartGrace)
			h.wantLost("after another start", taken)
			// A bundle that fails too stores the time anew.
			h.pass()
			h.restartEmpty(time.Minute)
			h.wantLost("after a second loss", taken)
		})
	}
}

// Only a lost bundle brings the backup forward: a start that owes nothing, or
// still has the bundle it owes, keeps the schedule.
func TestAStartThatLostNoBundleKeepsTheSchedule(t *testing.T) {
	t.Run("nothing owed", func(t *testing.T) {
		h := newEphemeralHost(t)
		taken := h.now
		h.pass()
		h.want("after the first backup", taken)
		h.restartEmpty(time.Minute)
		h.d.requestServed()
		h.now = h.now.Add(backupStartGrace)
		h.pass()
		h.want("after a start owing nothing", taken)
		if want := taken.Add(h.d.o.BackupInterval); !h.d.backups.next.Equal(want) {
			t.Fatalf("next backup %v, want %v", h.d.backups.next, want)
		}
	})
	t.Run("the owed bundle on disk", func(t *testing.T) {
		h := newEphemeralHost(t)
		taken := h.now
		h.m.failPut = func(string) error { return errors.New("bucket refused") }
		h.pass()
		h.m.failPut = nil
		h.start(time.Minute, h.d.o.BackupDir)
		h.d.requestServed()
		h.pass()
		h.want("before the retry is due")
		h.now = taken.Add(backupRetry)
		h.pass()
		h.want("after the retry", taken)
		if want := taken.Add(h.d.o.BackupInterval); !h.d.backups.next.Equal(want) {
			t.Fatalf("next backup %v, want %v", h.d.backups.next, want)
		}
	})
}

// A daemon killed between bringing the backup forward and dropping the
// shipment finds the loss again at its next start.
func TestALostBundleSurvivesAStartCutShort(t *testing.T) {
	ctx := context.Background()
	h := newEphemeralHost(t)
	h.m.failPut = func(string) error { return errors.New("bucket refused") }
	h.pass()
	h.m.failPut = nil
	h.now = h.now.Add(time.Minute)
	// The first write of the start lands and nothing after it does.
	store := h.d.coord
	h.d.coord = &cutShort{Store: store, writes: 1}
	h.restartEmpty(0)
	h.d.coord = store
	if r, err := h.d.loadDuty(ctx, dutyShipment, time.Time{}, 0); err != nil || r.NextDue.IsZero() {
		t.Fatalf("the shipment was dropped before the backup was brought forward: %+v, %v", r, err)
	}
	h.restartEmpty(backupStartGrace)
	h.pass()
	h.want("after the grace", h.now)
}

// cutShort is a store that takes only so many more writes.
type cutShort struct {
	storage.Store
	writes int
}

func (s *cutShort) View(ctx context.Context, fn func(storage.Tx) error) error {
	return storage.View(ctx, s.Store, time.Time{}, fn)
}

func (s *cutShort) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if s.writes == 0 {
		return errors.New("killed")
	}
	s.writes--
	return s.Store.Transact(ctx, g, fn)
}
