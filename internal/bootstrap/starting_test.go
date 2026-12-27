package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
)

// heldLog is a daemon's log that stops the daemon at the first line holding
// each key of at, runs its function there, and lets it go on.
type heldLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
	at  map[string]func()
}

func (h *heldLog) Write(p []byte) (int, error) {
	h.mu.Lock()
	h.buf.Write(p)
	var run func()
	for want, f := range h.at {
		if strings.Contains(string(p), want) {
			run = f
			delete(h.at, want)
		}
	}
	h.mu.Unlock()
	if run != nil {
		run()
	}
	return len(p), nil
}

func (h *heldLog) text() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}

// shortDir is a private directory whose path leaves room for a socket's.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "oc-start")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func operatorRun(state string, service *cli.ServiceHost, home string, args ...string) (string, string, int) {
	var out, errOut bytes.Buffer
	env := cli.Env{Getenv: func(k string) string { return map[string]string{"HOME": home}[k] }, Cwd: state, Service: service}
	code := cli.RunOperator("v2", "new", append([]string{"--data-dir", state}, args...), env, &out, &errOut)
	return out.String(), errOut.String(), code
}

// While a first start on a new format takes its bundle, the log, `work list`
// and `service status` each say so, and the daemon then serves as ever.
func TestASlowFirstStartSaysWhatItIsDoing(t *testing.T) {
	// service status prints paths in both the state directory and the home.
	// Each has a 503 in its name, as a random one can, which isn't the
	// daemon's 503 answer.
	state := filepath.Join(shortDir(t), "503")
	if err := os.CopyFS(state, os.DirFS(olderState(t))); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(state, "private")
	if err := errors.Join(os.Chmod(state, 0o700), os.Chmod(filepath.Join(state, "conduit.db"), 0o600), os.MkdirAll(private, 0o700)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte(takeoverConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	// The operator's credential from before the upgrade.
	if err := os.WriteFile(filepath.Join(private, "operator.token"), []byte(`{"token_id":"t","token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), "503")
	unit := filepath.Join(home, ".config", "systemd", "user", "open-conduit.service")
	if err := errors.Join(os.MkdirAll(filepath.Dir(unit), 0o755), os.WriteFile(unit, nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	service := &cli.ServiceHost{GOOS: "linux", Run: func(string, ...string) (string, error) { return "ActiveState=active\nMainPID=42\n", nil }}

	type answer struct{ list, status string }
	answers := map[string]answer{}
	ask := func(step string) func() {
		return func() {
			_, list, code := operatorRun(state, service, home, "work", "list")
			if code != 1 {
				t.Errorf("work list during %q exited %d", step, code)
			}
			status, _, code := operatorRun(state, service, home, "service", "status")
			if code != 0 {
				t.Errorf("service status during %q exited %d", step, code)
			}
			answers[step] = answer{list, status}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &heldLog{at: map[string]func(){"taking a pre-upgrade bundle": ask("taking"), "verifying the pre-upgrade bundle": ask("verifying"), "upgrading the database": func() {}}}
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- Serve(ctx, Options{StateDir: state, ConfigPath: filepath.Join(state, "config.json"), Socket: filepath.Join(state, "management.sock"),
			ToolbeltDir: state, Log: log, NoTunnel: true, NoTelemetry: true, BackupInterval: -1, PollInterval: 10 * time.Millisecond, Ready: func() { close(ready) }})
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the daemon stopped: %v\n%s", err, log.text())
	case <-time.After(time.Minute):
		t.Fatalf("the daemon never served\n%s", log.text())
	}
	// The daemon's answer as an error prints it, which neither command should.
	raw := (&client.Error{Status: http.StatusServiceUnavailable, Code: client.CodeStarting}).Error()
	for _, step := range []string{"taking", "verifying"} {
		a := answers[step]
		for from, said := range map[string]string{"work list": a.list, "service status": a.status} {
			for _, want := range []string{"the daemon is starting: " + step + " the bundle", "so far", "don't restart it"} {
				if !strings.Contains(said, want) {
					t.Errorf("%s while %s lacks %q: %q", from, step, want, said)
				}
			}
			if strings.Contains(said, "open-conduit serve") || strings.Contains(said, raw) {
				t.Errorf("%s while %s: %q", from, step, said)
			}
		}
	}
	if !strings.Contains(answers["taking"].list, " of about ") {
		t.Errorf("no size while taking the bundle: %q", answers["taking"].list)
	}
	last := 0
	for _, want := range []string{"taking a pre-upgrade bundle", "verifying the pre-upgrade bundle", "pre-upgrade bundle kept", "upgrading the database", "database upgraded", "open-conduit serving"} {
		at := strings.Index(log.text(), want)
		if at < last {
			t.Fatalf("%q is missing or out of order in the log:\n%s", want, log.text())
		}
		last = at
	}
	// Serving, it checks credentials again: this one was never the store's.
	c, err := client.New("unix://"+filepath.Join(state, "management.sock"), "secret")
	if err != nil {
		t.Fatal(err)
	}
	var api *client.Error
	if _, err = c.Health(context.Background()); !errors.As(err, &api) || api.Status != 401 {
		t.Fatalf("a served daemon answered %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := net.Dial("unix", filepath.Join(state, "management.sock")); err == nil {
		t.Fatal("the socket still answers after the stop")
	}
}

// A long step is logged at each tick with what it has written; a standby's
// wait, which is no progress, isn't.
func TestALongStartIsReported(t *testing.T) {
	d := upgradeDaemon(t.TempDir(), upgradeStart)
	log := &heldLog{}
	d.log = slog.New(slog.NewTextHandler(log, nil))
	ticks := make(chan time.Time)
	d.o.startTicks = ticks
	d.starting("taking it", 100, func() int64 { return 40 })
	d.now = func() time.Time { return upgradeStart.Add(90 * time.Second) }
	stop := d.reportingStart(context.Background())
	ticks <- time.Time{}
	ticks <- time.Time{} // taken once the first is logged
	d.starting("", 0, nil)
	ticks <- time.Time{}
	stop()
	stop()
	if got := log.text(); !strings.Contains(got, `step="taking it" for=1m30s bytes=40 of_about=100`) || strings.Contains(got, `step=""`) {
		t.Fatalf("log:\n%s", got)
	}
	if m := d.startingMessage(); !strings.Contains(m, "standing by") {
		t.Fatalf("a standby says %q", m)
	}
}

// A start stopped part way through the bundle leaves the database and the
// backup directory as they were, and one that crashed there leaves nothing the
// next start doesn't clear, whether or not it takes a bundle.
func TestAnInterruptedUpgradeBundleLeavesNothing(t *testing.T) {
	for _, line := range []string{"taking a pre-upgrade bundle", "verifying the pre-upgrade bundle"} {
		state := olderState(t)
		d := upgradeDaemon(state, upgradeStart)
		ctx, cancel := context.WithCancel(context.Background())
		log := &heldLog{at: map[string]func(){line: cancel}}
		d.log = slog.New(slog.NewTextHandler(log, nil))
		if err := d.preserveBeforeUpgrade(ctx); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "database is unchanged") {
			t.Fatalf("stopped at %q: %v", line, err)
		}
		if left, _ := os.ReadDir(d.o.BackupDir); len(left) != 0 {
			t.Fatalf("stopped at %q, it left %v", line, left)
		}
		if got := storedFormat(t, filepath.Join(state, "conduit.db")); got == "" || strings.Contains(log.text(), "upgrading") {
			t.Fatalf("stopped at %q, it went on to the upgrade", line)
		}
	}
	for name, next := range map[string]func(d *daemon) error{
		"retaken": func(d *daemon) error { return d.preserveBeforeUpgrade(context.Background()) },
		// The next start may take none: --no-upgrade-bundle, or backups off.
		"skipped": func(d *daemon) error { d.o.BackupInterval = -1; return d.startBackups(sqlite.Name, nil) },
	} {
		d := upgradeDaemon(olderState(t), upgradeStart)
		for _, stage := range []string{".conduit-snapshot-123", ".conduit-snapshot-upgrade-20261102T090000Z", backup.ReadBackScratch + "1/.conduit-snapshot-2"} {
			if err := os.MkdirAll(filepath.Join(d.o.BackupDir, stage, "artifacts"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := next(d); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if left, _ := filepath.Glob(filepath.Join(d.o.BackupDir, ".conduit-snapshot-*")); len(left) != 0 {
			t.Fatalf("%s: a crash's stages are still there: %v", name, left)
		}
	}
}
