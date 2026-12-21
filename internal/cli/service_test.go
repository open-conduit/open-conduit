package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// fakeServiceManager answers launchctl and systemctl like a machine whose
// unit is loaded and running once started.
type fakeServiceManager struct {
	loaded, running bool
	// throttled loads the unit without running it until a kickstart, as
	// launchd does inside the ThrottleInterval after the daemon exited;
	// broken never runs it.
	throttled, broken bool
	// unloadIn and exitIn are how long after a bootout the job stays loaded
	// and its process alive, as launchd tears a job down after bootout has
	// returned. bootoutErr is what bootout fails with, having begun anyway
	// when it says the operation is in progress.
	unloadIn, exitIn time.Duration
	bootoutErr       string
	// plist, when set, is read at each bootstrap into definition.
	plist, definition string
	stopping          bool
	clock, stoppedAt  time.Duration
	calls             []string
}

func (f *fakeServiceManager) sleep(d time.Duration) {
	f.clock += d
	f.settle()
}

// settle unloads a job whose teardown is over.
func (f *fakeServiceManager) settle() {
	if f.stopping && f.clock-f.stoppedAt >= f.unloadIn {
		f.loaded, f.running, f.stopping = false, false, false
	}
}

// alive reports whether the job's process exists: while it runs, and for
// exitIn after a bootout.
func (f *fakeServiceManager) alive(pid int) bool {
	return pid == 4242 && (f.running && !f.stopping || f.exitIn > 0 && f.clock-f.stoppedAt < f.exitIn)
}

func (f *fakeServiceManager) run(name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	switch {
	case strings.Contains(call, "launchctl print"):
		if !f.loaded {
			return "Could not find service", errors.New("exit 113")
		}
		// The shape of launchctl print: the coalition blocks carry a state
		// of their own after the service's.
		state, pid := "not running", ""
		if f.running {
			state, pid = "running", "\tpid = 4242\n"
		}
		return "gui/501/" + launchdLabel + " = {\n\tstate = " + state + "\n\targuments = {\n\t\t/opt/oc/open-conduit\n\t}\n" + pid +
			"\tlast exit code = 1\n\n\tresource coalition = {\n\t\tstate = active\n\t}\n\n\tjetsam coalition = {\n\t\tstate = active\n\t}\n}\n", nil
	case strings.Contains(call, "launchctl bootstrap"):
		// launchd refuses a job it still has.
		if f.loaded {
			return "Bootstrap failed: 5: Input/output error", errors.New("exit 5")
		}
		if f.plist != "" {
			b, err := os.ReadFile(f.plist)
			if err != nil {
				return err.Error(), err
			}
			f.definition = string(b)
		}
		f.loaded, f.running = true, !f.throttled && !f.broken
	case strings.Contains(call, "launchctl kickstart"):
		f.running = f.loaded && !f.broken
	case strings.Contains(call, "launchctl bootout"):
		if f.bootoutErr != "" && !strings.Contains(f.bootoutErr, "in progress") {
			return f.bootoutErr, errors.New("exit 1")
		}
		f.stopping, f.stoppedAt = true, f.clock
		f.settle()
		if f.bootoutErr != "" {
			return f.bootoutErr, errors.New("exit 36")
		}
	case strings.Contains(call, "systemctl --user show"):
		if f.running {
			return "ActiveState=active\nMainPID=4242\n", nil
		}
		return "ActiveState=inactive\nMainPID=0\n", nil
	case strings.Contains(call, "systemctl --user start"):
		f.running = true
	case strings.Contains(call, "systemctl --user stop"):
		f.running = false
	}
	return "", nil
}

func TestServiceLifecycle(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			root := t.TempDir()
			env := map[string]string{"HOME": root, "PATH": "/home/me/go/bin:relative"}
			fake := &fakeServiceManager{}
			host := &ServiceHost{GOOS: goos, Executable: "/opt/oc/open-conduit", UID: 501, Run: fake.run,
				Answers: func() bool { return fake.running }, Alive: fake.alive, Sleep: func(time.Duration) {},
				LookPath: func(name string) (string, error) {
					if name == "claude" {
						return "/Users/me/.local/bin/" + name, nil
					}
					return "", errors.New("not found")
				}}
			run := func(args ...string) (string, string, int) {
				var out, errOut bytes.Buffer
				e := Env{Getenv: func(k string) string { return env[k] }, Cwd: root, Service: host}
				code := RunOperator("test", "abc", args, e, &out, &errOut)
				return out.String(), errOut.String(), code
			}

			if out, _, code := run("service", "status"); code != 3 || !strings.Contains(out, "not installed") {
				t.Fatalf("status before install: %d %q", code, out)
			}
			// A tunnel's tool is its package's to find (doctor): install
			// doesn't look for it.
			if err := os.WriteFile(filepath.Join(root, "stored.json"), []byte(`{"settings": {"webhooks": {"addr": "127.0.0.1:8787", "tunnel": {"provider": "ngrok"}}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, errOut, code := run("service", "install", "--no-start", "--config", "stored.json"); code != 0 || strings.Contains(out, "ngrok") {
				t.Fatalf("install with a stored tunnel: %d %q %s", code, out, errOut)
			}
			out, errOut, code := run("service", "install", "--webhook-addr", "127.0.0.1:8787", "--tunnel", "cloudflared", "--config", "cfg.json")
			if code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			if !strings.Contains(out, "warning: git is not on PATH") || strings.Contains(out, "claude is not") {
				t.Fatalf("missing tools not reported: %s", out)
			}
			unitPath := filepath.Join(root, "Library", "LaunchAgents", "com.open-conduit.daemon.plist")
			if goos == "linux" {
				unitPath = filepath.Join(root, ".config", "systemd", "user", "open-conduit.service")
			}
			unit, err := os.ReadFile(unitPath)
			if err != nil {
				t.Fatal(err)
			}
			stateDir := filepath.Join(root, ".local", "state", "open-conduit")
			log := filepath.Join(stateDir, "logs", "service.log")
			for _, want := range []string{"/opt/oc/open-conduit", stateDir, filepath.Join(root, "cfg.json"), "127.0.0.1:8787", "cloudflared",
				"/home/me/go/bin:/Users/me/.local/bin:/opt/homebrew/bin", log} {
				if !strings.Contains(string(unit), want) {
					t.Fatalf("unit lacks %q:\n%s", want, unit)
				}
			}
			if strings.Contains(string(unit), "relative") || strings.Count(string(unit), "cfg.json") != 1 {
				t.Fatalf("relative PATH entry kept or --config repeated:\n%s", unit)
			}
			if out, _, code = run("service", "status"); code != 0 || !strings.Contains(out, "running (pid 4242)") || !strings.Contains(out, log) {
				t.Fatalf("status after install: %d %q", code, out)
			}

			// doctor, with the daemon itself unreachable, puts the service after it.
			out, _, _ = run("doctor", "--json")
			var d client.Doctor
			if err := json.Unmarshal([]byte(out), &d); err != nil || len(d.Checks) < 2 || d.Checks[1].Name != "service" || d.Checks[1].Code != "running" {
				t.Fatalf("doctor service check: %s", out)
			}

			if out, _, code = run("service", "stop"); code != 0 || !strings.Contains(out, "stopped") {
				t.Fatalf("stop: %d %q", code, out)
			}
			if out, _, code = run("service", "status"); code != 3 || !strings.Contains(out, "stopped") {
				t.Fatalf("status after stop: %d %q", code, out)
			}
			o := &operator{env: Env{Getenv: func(k string) string { return env[k] }, Service: host}, out: &bytes.Buffer{}, errOut: &bytes.Buffer{}}
			if c, ok := o.serviceCheck(); !ok || c.Status != "warn" || c.Code != "stopped" {
				t.Fatalf("doctor check when stopped: %+v", c)
			}
			if _, _, code = run("service", "start"); code != 0 || !fake.running {
				t.Fatalf("start: %d", code)
			}
			if out, _, code = run("service", "uninstall"); code != 0 || !strings.Contains(out, "removed") || fake.running {
				t.Fatalf("uninstall: %d %q", code, out)
			}
			if _, err := os.Stat(unitPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unit left behind: %v", err)
			}
			if c, ok := o.serviceCheck(); !ok || c.Code != "not_installed" {
				t.Fatalf("doctor check after uninstall: %+v", c)
			}
			if goos == "linux" && !strings.Contains(strings.Join(fake.calls, "\n"), "systemctl --user enable open-conduit.service") {
				t.Fatalf("unit not enabled: %v", fake.calls)
			}
		})
	}
}

func TestServiceUnsupportedPlatform(t *testing.T) {
	var out, errOut bytes.Buffer
	e := Env{Getenv: func(string) string { return "" }, Service: &ServiceHost{GOOS: "windows"}}
	if code := RunOperator("test", "abc", []string{"service", "status"}, e, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "macOS") {
		t.Fatalf("windows: %d %q", code, errOut.String())
	}
}

func TestSystemdQuote(t *testing.T) {
	if got := systemdQuote(`/a b/100%$x"y`); got != `"/a b/100%%$$x\"y"` {
		t.Fatal(got)
	}
}

// service start reports "started" only once the daemon answers. launchd
// holding a start back for its ThrottleInterval is waited out and the start
// asked for again; a daemon that never comes up is an error naming the log.
func TestServiceStartWaitsForTheDaemon(t *testing.T) {
	for _, tc := range []struct {
		name              string
		throttled, broken bool
		code              int
		want              string
	}{
		{"throttled", true, false, 0, "started"},
		{"broken", false, true, 1, "is not running after 30s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			env := map[string]string{"HOME": root, "PATH": "/usr/bin"}
			fake := &fakeServiceManager{}
			var slept time.Duration
			host := &ServiceHost{GOOS: "darwin", Executable: "/opt/oc/open-conduit", UID: 501, Run: fake.run,
				Answers: func() bool { return fake.running }, Alive: fake.alive, Sleep: func(d time.Duration) { slept += d },
				LookPath: func(string) (string, error) { return "", errors.New("not found") }}
			run := func(args ...string) (string, string, int) {
				var out, errOut bytes.Buffer
				code := RunOperator("test", "abc", args, Env{Getenv: func(k string) string { return env[k] }, Cwd: root, Service: host}, &out, &errOut)
				return out.String(), errOut.String(), code
			}
			if _, errOut, code := run("service", "install", "--no-start", "--config", "cfg.json"); code != 0 {
				t.Fatalf("install: %s", errOut)
			}
			fake.throttled, fake.broken = tc.throttled, tc.broken
			out, errOut, code := run("service", "start")
			if code != tc.code || !strings.Contains(out+errOut, tc.want) || code != 0 && strings.Contains(out, "started") {
				t.Fatalf("start: %d %q %q", code, out, errOut)
			}
			if code != 0 && !strings.Contains(errOut, "service.log") {
				t.Fatalf("a failed start does not point to the log: %q", errOut)
			}
			if tc.throttled && (slept <= launchdThrottle || !strings.Contains(strings.Join(fake.calls, "\n"), "launchctl kickstart")) {
				t.Fatalf("a throttled start was not waited out and asked again: slept %s, calls %v", slept, fake.calls)
			}
		})
	}
}

// launchctl bootout can return while launchd is still tearing the job down.
// service stop waits that out, so an install over a running service, or a
// start straight after a stop, loads the new definition.
func TestServiceStopWaitsForLaunchd(t *testing.T) {
	const inProgress = "Boot-out failed: 36: Operation now in progress"
	for _, tc := range []struct {
		name             string
		unloadIn, exitIn time.Duration
		bootoutErr       string
		want             []string // of a failed stop
		waits            time.Duration
	}{
		{name: "at once"},
		{name: "unloads late", unloadIn: 6 * time.Second, exitIn: 5 * time.Second, waits: 6 * time.Second},
		{name: "exits after it is unloaded", unloadIn: time.Second, exitIn: 6 * time.Second, waits: 6 * time.Second},
		{name: "already in progress", unloadIn: 6 * time.Second, bootoutErr: inProgress, waits: 6 * time.Second},
		{name: "never unloads", unloadIn: time.Hour, waits: serviceStopWait, want: []string{"not stopped after 30s", "still has " + launchdLabel + " loaded"}},
		{name: "never exits", exitIn: time.Hour, waits: serviceStopWait, want: []string{"not stopped after 30s", "pid 4242) is still running"}},
		{name: "refused", bootoutErr: "Boot-out failed: 1: Operation not permitted", want: []string{"launchctl bootout: Boot-out failed: 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			env := map[string]string{"HOME": root, "PATH": "/usr/bin"}
			unit := filepath.Join(root, "Library", "LaunchAgents", launchdLabel+".plist")
			fake := &fakeServiceManager{plist: unit}
			host := &ServiceHost{GOOS: "darwin", Executable: "/opt/oc/open-conduit", UID: 501, Run: fake.run,
				Answers: func() bool { return fake.running }, Alive: fake.alive, Sleep: fake.sleep,
				LookPath: func(string) (string, error) { return "", errors.New("not found") }}
			run := func(args ...string) (string, string, int) {
				var out, errOut bytes.Buffer
				code := RunOperator("test", "abc", args, Env{Getenv: func(k string) string { return env[k] }, Cwd: root, Service: host}, &out, &errOut)
				return out.String(), errOut.String(), code
			}
			if _, errOut, code := run("service", "install", "--config", "old.json"); code != 0 {
				t.Fatalf("install: %s", errOut)
			}
			fake.unloadIn, fake.exitIn, fake.bootoutErr = tc.unloadIn, tc.exitIn, tc.bootoutErr

			began := fake.clock
			out, errOut, code := run("service", "stop")
			if waited := fake.clock - began; waited != tc.waits {
				t.Fatalf("stop waited %s, want %s", waited, tc.waits)
			}
			if tc.want != nil {
				if code == 0 || strings.Contains(out, "stopped") {
					t.Fatalf("a service still there was reported stopped: %d %q", code, out)
				}
				for _, w := range tc.want {
					if !strings.Contains(errOut, w) {
						t.Fatalf("stop error lacks %q: %q", w, errOut)
					}
				}
				return
			}
			if code != 0 || out != "stopped\n" || fake.loaded || fake.alive(4242) {
				t.Fatalf("stop: %d %q %q, loaded %v", code, out, errOut, fake.loaded)
			}
			if _, errOut, code = run("service", "start"); code != 0 || !fake.running {
				t.Fatalf("start after stop: %d %q", code, errOut)
			}
			if _, errOut, code = run("service", "install", "--config", "new.json"); code != 0 || !fake.running || !strings.Contains(fake.definition, "new.json") {
				t.Fatalf("install over a running service: %d %q, running %v on:\n%s", code, errOut, fake.running, fake.definition)
			}
		})
	}
}

// A job launchd holds without running it, as between a crash and its restart,
// is reloaded too: started in place, it would run its old definition.
func TestServiceInstallReloadsAJobThatIsNotRunning(t *testing.T) {
	root := t.TempDir()
	unit := filepath.Join(root, "Library", "LaunchAgents", launchdLabel+".plist")
	fake := &fakeServiceManager{plist: unit}
	host := &ServiceHost{GOOS: "darwin", Executable: "/opt/oc/open-conduit", UID: 501, Run: fake.run,
		Answers: func() bool { return fake.running }, Alive: fake.alive, Sleep: fake.sleep,
		LookPath: func(string) (string, error) { return "", errors.New("not found") }}
	env := map[string]string{"HOME": root, "PATH": "/usr/bin"}
	install := func(config string) {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := RunOperator("test", "abc", []string{"service", "install", "--config", config}, Env{Getenv: func(k string) string { return env[k] }, Cwd: root, Service: host}, &out, &errOut); code != 0 {
			t.Fatalf("install: %s", errOut.String())
		}
	}
	install("old.json")
	fake.running = false
	install("new.json")
	if !fake.running || !strings.Contains(fake.definition, "new.json") {
		t.Fatalf("running %v on:\n%s", fake.running, fake.definition)
	}
}
