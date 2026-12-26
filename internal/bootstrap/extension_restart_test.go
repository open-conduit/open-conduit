package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// extensionGateEnv names the file the test extension needs to start.
const extensionGateEnv = "OPEN_CONDUIT_TEST_EXTENSION_GATE"

func gatedManifest() (protocol.Manifest, error) {
	self, err := os.Executable()
	return protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{self},
		Provides: protocol.Provides{Routes: []protocol.RouteDecl{{Handler: "acme", Config: true, Binding: true}}, Checks: []protocol.CheckDecl{{Name: "acme"}}}}, err
}

// serveGatedExtension is the test binary as an extension (TestMain). It dies
// before its handshake while its gate is missing, and announces the version
// its gate holds, if any.
func serveGatedExtension() int {
	m, err := gatedManifest()
	if err == nil {
		var version []byte
		if version, err = os.ReadFile(os.Getenv(extensionGateEnv)); len(version) > 0 {
			m.Version = string(version)
		}
	}
	if err == nil {
		err = sdk.Serve(&sdk.Extension{Manifest: m, Validate: func(_ context.Context, p protocol.ValidateParams) error {
			if strings.Contains(string(p.Config), "refuse") {
				return errors.New("refused")
			}
			return nil
		}, Checks: map[string]func(context.Context, *sdk.Host, bool) (string, error){"acme": func(context.Context, *sdk.Host, bool) (string, error) { return "asked", nil }}})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// testClock is a clock the test sets, read by the process's supervisor too.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// gatedExtension is a daemon running the test extension in a process of its
// own, which waits backoff before it is first started again.
func gatedExtension(t *testing.T, clock *testClock, backoff time.Duration) (d *daemon, p *extproc.Process, gate string) {
	t.Helper()
	m, err := gatedManifest()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gate = filepath.Join(dir, "gate")
	if err = os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := extproc.Load(context.Background(), extproc.Found{Dir: dir, Manifest: m}, extproc.Deps{Now: clock.now}, extproc.Options{
		StateDir: filepath.Join(dir, "state"), Now: clock.now, MinBackoff: backoff, HandshakeTimeout: time.Minute,
		Env: []string{providerEnv + "=extension", extensionGateEnv + "=" + gate}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Process().Close() })
	d = &daemon{o: Options{StateDir: dir}, now: clock.now}
	x := &installed{m: m, r: r, d: d}
	d.external.packages, d.external.byName, d.external.catalogue = []*installed{x}, map[string]*installed{"acme": x}, []*installed{x}
	return d, r.Process(), gate
}

// awaitHealth waits until the process's health is as ok wants it.
func awaitHealth(t *testing.T, p *extproc.Process, what string, ok func(extproc.Health) bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !ok(p.Health()); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never %s: %+v", what, p.Health())
		}
	}
}

// wantExtension checks the doctor's one extension item, its status and code,
// and whether GET /v1/extensions says it runs.
func wantExtension(t *testing.T, d *daemon, status, code, item string, running bool) {
	t.Helper()
	c := d.extensionCheck(context.Background())
	if c.Status != status || c.Code != code || len(c.Items) != 1 || c.Items[0] != item {
		t.Errorf("check %s %s %q\nwant %s %s %q", c.Status, c.Code, c.Items, status, code, item)
	}
	if l := d.installedExtensions(); len(l) != 1 || l[0].Running != running {
		t.Errorf("listed %+v, want running %t", l, running)
	}
}

// TestDoctorForgivesARestartAfterAnHour (#1564): an extension whose process
// was killed and came back warns for an hour. After that its restarts are
// only listed, with when the last was, until it restarts again.
func TestDoctorForgivesARestartAfterAnHour(t *testing.T) {
	clock := &testClock{at: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	d, p, _ := gatedExtension(t, clock, time.Millisecond)
	wantExtension(t, d, runtime.CheckOK, "ok", "acme 1.0.0: running, protocol 1, 0 restart(s)", true)
	restart := func() {
		t.Helper()
		gen := p.Generation()
		p.Kill()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := p.AwaitGeneration(ctx, gen); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	wantExtension(t, d, runtime.CheckWarn, "extension_restarted", "acme 1.0.0: running, protocol 1, 1 restart(s), 1 in the last hour, last at 2026-12-25T12:00:00Z", true)
	clock.advance(restartedFor - time.Second)
	wantExtension(t, d, runtime.CheckWarn, "extension_restarted", "acme 1.0.0: running, protocol 1, 1 restart(s), 1 in the last hour, last at 2026-12-25T12:00:00Z", true)
	clock.advance(time.Second)
	wantExtension(t, d, runtime.CheckOK, "ok", "acme 1.0.0: running, protocol 1, 1 restart(s), last at 2026-12-25T12:00:00Z", true)

	// One that keeps restarting warns however long ago it first did, and
	// says how many of its restarts are recent.
	for range 2 {
		clock.advance(40 * time.Minute)
		restart()
	}
	wantExtension(t, d, runtime.CheckWarn, "extension_restarted", "acme 1.0.0: running, protocol 1, 3 restart(s), 2 in the last hour, last at 2026-12-25T14:20:00Z", true)
}

// TestDoctorSaysAnExtensionStopped (#1564): an extension that exited isn't
// running until it has been started again. Doctor warns while that is to
// come, and fails with the reason once it has been tried and didn't work.
func TestDoctorSaysAnExtensionStopped(t *testing.T) {
	start := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// Tried again only in an hour, so the check falls before the first try.
	d, p, _ := gatedExtension(t, &testClock{at: start}, time.Hour)
	p.Kill()
	awaitHealth(t, p, "waiting to be started again", func(h extproc.Health) bool { return !h.Next.IsZero() })
	wantExtension(t, d, runtime.CheckWarn, "extension_restarted", "acme 1.0.0: stopped at 2026-12-25T12:00:00Z, starting again at 2026-12-25T13:00:00Z, protocol 1, 0 restart(s)", false)

	// Its own check is answered for it, not waited for until it is back.
	own := d.external.packages[0].Checks()[0]
	if c := own.Run(context.Background(), protocol.CheckConfig{}); c.Status != runtime.CheckWarn || c.Code != "extension_check_failed" || !strings.HasPrefix(c.Detail, "not checked: the extension isn't running") {
		t.Errorf("its own check while it is stopped: %+v", c)
	}

	clock := &testClock{at: start}
	d, p, gate := gatedExtension(t, clock, time.Millisecond)
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	p.Kill()
	awaitHealth(t, p, "failed to start again", func(h extproc.Health) bool { return h.Tries > 0 })
	c := d.extensionCheck(context.Background())
	if c.Status != runtime.CheckFail || c.Code != "handshake_failed" || len(c.Items) != 1 ||
		!strings.HasPrefix(c.Items[0], "acme 1.0.0: stopped at 2026-12-25T12:00:00Z: the process exited or did not answer initialize/configure in time (handshake_failed), failed to start ") ||
		!strings.Contains(c.Items[0], " time(s); trying again at 2026-12-25T12:00:0") || !strings.HasSuffix(c.Items[0], ", protocol 1, 0 restart(s)") {
		t.Errorf("an extension that can't be started again: %+v", c)
	}
	if l := d.installedExtensions(); len(l) != 1 || l[0].Running {
		t.Errorf("listed %+v, want not running", l)
	}

	// Once it can start it runs, and nothing is left of the failures.
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	awaitHealth(t, p, "running again", func(h extproc.Health) bool { return h.Running })
	wantExtension(t, d, runtime.CheckWarn, "extension_restarted", "acme 1.0.0: running, protocol 1, 1 restart(s), 1 in the last hour, last at 2026-12-25T12:00:00Z", true)

	if c := d.external.packages[0].Checks()[0].Run(context.Background(), protocol.CheckConfig{}); c.Status != runtime.CheckOK || c.Detail != "asked" {
		t.Errorf("its own check once it is back: %+v", c)
	}

	// One refused when it was started again isn't tried any more.
	if err := os.WriteFile(gate, []byte("2.0.0"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Hour)
	p.Kill()
	awaitHealth(t, p, "refused", func(h extproc.Health) bool { return p.Err() != nil })
	wantExtension(t, d, runtime.CheckFail, "manifest_mismatch", "acme 1.0.0: stopped at 2026-12-25T14:00:00Z: the process announced a manifest that differs from its manifest file (manifest_mismatch), protocol 1, 1 restart(s), last at 2026-12-25T12:00:00Z", false)
}

// TestConfigOfAStoppedExtension (#1619): a config that routes to an extension
// can't be checked while the extension is stopped, and is refused as that, not
// as a wrong config. Doctor's check asks nothing of it, so never waits.
func TestConfigOfAStoppedExtension(t *testing.T) {
	clock := &testClock{at: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
	d, p, _ := gatedExtension(t, clock, time.Hour)
	x := d.external.packages[0]
	d.external.catalogue = []*installed{{m: x.m, d: d, dir: x.dir, offline: &offlinePackage{f: extproc.Found{Dir: x.dir, Manifest: x.m}}}}
	validate := func(prompt bool, route string) *config.ValidationError {
		t.Helper()
		reg := d.configRegistry(prompt)
		reg.Executors["job"] = manifestExecutor{decl: protocol.ExecutorDecl{Name: "job", Capabilities: protocol.Capabilities{Toolbelt: "none"}}}
		_, err := config.Validate([]byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"ops","name":"ops","secret_refs":{},
			"authorization":{"connections":[],"operations":[],"read_scopes":[]},
			"bindings":[{"name":"run","executor":"job","requires":{"toolbelt":"none"},"operations":[],"secret_names":[],"config":{}}],
			"routes":[{"name":"in","handler":"acme","binding":"run","active_policy":"queue","config":`+route+`}]}]}`), reg)
		var invalid *config.ValidationError
		if err != nil && !errors.As(err, &invalid) {
			t.Fatal(err)
		}
		return invalid
	}
	for _, prompt := range []bool{false, true} {
		if err := validate(prompt, `{}`); err != nil {
			t.Fatalf("control: running, prompt %t: %v", prompt, err)
		}
		if err := validate(prompt, `{"refuse":true}`); err == nil || len(err.Unasked) != 0 || len(err.Diagnostics) != 1 || err.Diagnostics[0].Code != "invalid_config" {
			t.Fatalf("control: refused, prompt %t: %+v", prompt, err)
		}
	}

	stopped := func(prompt bool) {
		t.Helper()
		err := validate(prompt, `{}`)
		if err == nil || !slices.Equal(err.Unasked, []string{"acme"}) || len(err.Diagnostics) != 2 ||
			slices.ContainsFunc(err.Diagnostics, func(d config.Diagnostic) bool { return d.Code != config.ExtensionUnavailable }) {
			t.Errorf("stopped, prompt %t: %+v", prompt, err)
		}
	}
	p.Kill()
	awaitHealth(t, p, "stopped", func(h extproc.Health) bool { return !h.Running })
	// The clock stands at the moment it stopped, when an apply still waits.
	began := time.Now()
	stopped(true)
	if took := time.Since(began); took >= extproc.ValidateTimeout {
		t.Errorf("doctor's check waited %s for the extension", took)
	}
	clock.advance(extproc.ValidateTimeout)
	stopped(false)

	// One that failed its first start is no different to doctor.
	delete(d.external.byName, "acme")
	d.external.absent = map[string]*absentPackage{"acme": {}}
	stopped(true)
}
