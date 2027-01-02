package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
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

// The service keeps the log it was installed with, so a command run on another
// state directory names that one. A unit that names no log leaves the current
// state directory's.
func TestServiceNamesTheInstalledServicesLog(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			root := t.TempDir()
			// Characters each unit format escapes.
			installed, other := filepath.Join(root, "a & <b> 100%h %%"), filepath.Join(root, "other")
			logOf := func(state string) string { return filepath.Join(state, "logs", "service.log") }
			fake := &fakeServiceManager{}
			host := &ServiceHost{GOOS: goos, Executable: "/opt/oc/open-conduit", UID: 501, Run: fake.run,
				Answers: func() bool { return fake.running }, Alive: fake.alive, Sleep: fake.sleep,
				LookPath: func(string) (string, error) { return "", errors.New("not found") }}
			env := Env{Getenv: func(k string) string { return map[string]string{"HOME": root, "PATH": "/usr/bin"}[k] }, Cwd: root, Service: host}
			run := func(state string, args ...string) string {
				var out, errOut bytes.Buffer
				RunOperator("test", "abc", append([]string{"--data-dir", state}, args...), env, &out, &errOut)
				return out.String() + errOut.String()
			}
			service := func(state string) string {
				t.Helper()
				var d client.Doctor
				out := run(state, "doctor", "--json")
				if err := json.Unmarshal([]byte(out), &d); err != nil {
					t.Fatalf("doctor: %s: %s", err, out)
				}
				for _, c := range d.Checks {
					if c.Name == "service" {
						return c.Detail
					}
				}
				t.Fatalf("doctor has no service row: %s", out)
				return ""
			}
			names := func(what, got, log string) {
				t.Helper()
				if !strings.Contains(got, log) || log != logOf(other) && strings.Contains(got, other) {
					t.Errorf("%s doesn't name %s: %q", what, log, got)
				}
			}

			run(installed, "service", "install", "--config", "cfg.json")
			unit := (&operator{env: env}).unitPath(host)
			for _, state := range []string{installed, other} {
				if got, want := service(state), "running (pid 4242) from "+unit+"; log "+logOf(installed); got != want {
					t.Errorf("doctor on %s: %q, want %q", state, got, want)
				}
				names("status", run(state, "service", "status"), logOf(installed))
				run(state, "service", "stop")
				names("doctor when stopped", service(state), logOf(installed))
				names("start", run(state, "service", "start"), logOf(installed))
			}

			b, err := os.ReadFile(unit)
			if err != nil {
				t.Fatal(err)
			}
			unnamed := strings.NewReplacer("StandardOutPath", "Other", "StandardOutput=", "Other=").Replace(string(b))
			for what, content := range map[string]string{"names no log": unnamed, "can't be parsed": "\x00<"} {
				if err := os.WriteFile(unit, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				names("status with a unit that "+what, run(other, "service", "status"), logOf(other))
			}
			if err := os.WriteFile(unit, b, 0o644); err != nil {
				t.Fatal(err)
			}
			names("uninstall", run(other, "service", "uninstall"), "the log stays at "+logOf(installed))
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

// A shell with no login session (after su or sudo) has no user manager, which
// systemctl reports only as a bus it can't reach: the error says how to get
// one. Any other failure is passed on as systemctl said it.
func TestServiceWithoutALoginSession(t *testing.T) {
	const noBus = "Failed to connect to bus: No medium found"
	for said, hint := range map[string]bool{noBus: true, "Unit is masked.": false} {
		var out, errOut bytes.Buffer
		host := &ServiceHost{GOOS: "linux", Executable: "/opt/oc/open-conduit",
			Run:      func(string, ...string) (string, error) { return said + "\n", errors.New("exit 1") },
			LookPath: func(string) (string, error) { return "", errors.New("not found") }}
		root := t.TempDir()
		e := Env{Getenv: func(k string) string { return map[string]string{"HOME": root}[k] }, Cwd: root, Service: host}
		code := RunOperator("test", "abc", []string{"service", "install"}, e, &out, &errOut)
		if code != 1 || !strings.Contains(errOut.String(), said) || strings.Contains(errOut.String(), "log in as this user directly") != hint {
			t.Errorf("systemctl says %q: %d %q, want the hint: %t", said, code, errOut.String(), hint)
		}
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

// The service runs from $HOME with its own environment, so the unit carries
// each path resolved where install ran, once, and the shell's telemetry
// opt-out.
func TestServiceInstallKeepsWhatTheShellMeant(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	install := func(t *testing.T, env map[string]string, args ...string) []string {
		t.Helper()
		env["HOME"] = home
		var out, errOut bytes.Buffer
		host := &ServiceHost{GOOS: "linux", Executable: "/opt/oc/open-conduit", Run: (&fakeServiceManager{}).run,
			LookPath: func(string) (string, error) { return "", errors.New("not found") }}
		e := Env{Getenv: func(k string) string { return env[k] }, Cwd: cwd, Service: host}
		if code := RunOperator("test", "abc", append([]string{"service", "install", "--no-start"}, args...), e, &out, &errOut); code != 0 {
			t.Fatalf("install: %d %s", code, errOut.String())
		}
		unit, err := os.ReadFile(filepath.Join(home, ".config", "systemd", "user", systemdUnit))
		if err != nil {
			t.Fatal(err)
		}
		_, line, _ := strings.Cut(string(unit), "ExecStart=")
		line, _, _ = strings.Cut(line, "\n")
		words := strings.Split(strings.Trim(line, `"`), `" "`)
		at := slices.Index(words, "serve")
		if at < 0 {
			t.Fatalf("no serve in %q", line)
		}
		return words[at+1:]
	}
	// parsed is what the daemon makes of the unit's arguments in $HOME.
	parsed := func(t *testing.T, args []string) ServeRequest {
		t.Helper()
		var errOut bytes.Buffer
		o := &operator{errOut: &errOut, env: Env{Cwd: home, Getenv: func(k string) string { return map[string]string{"HOME": home}[k] }}}
		r, code := o.parseServe(args)
		if code >= 0 {
			t.Fatalf("the unit's arguments don't parse: %v: %s", args, errOut.String())
		}
		return r
	}

	t.Run("paths", func(t *testing.T) {
		var args []string
		for _, name := range servePathFlags {
			if strings.HasPrefix(name, "restore") {
				continue // install refuses a restore
			}
			args = append(args, "--"+name, "rel/"+name)
		}
		args = append(args, "--web-subject-header", "X-User", "--backups-kept=3", "--web", "--poll-interval", "2s")
		got := install(t, map[string]string{}, args...)
		for _, name := range servePathFlags {
			if strings.HasPrefix(name, "restore") {
				continue
			}
			i := slices.Index(got, "--"+name)
			if i < 0 || got[i+1] != filepath.Join(cwd, "rel", name) || slices.Contains(got[i+1:], "--"+name) {
				t.Errorf("--%s isn't given once, resolved: %q", name, got)
			}
		}
		r := parsed(t, got)
		if r.PolicyPath != filepath.Join(cwd, "rel/policy") || r.BackupDir != filepath.Join(cwd, "rel/backup-dir") ||
			r.BackupsKept != 3 || !r.Web || r.PollInterval != 2*time.Second || r.WebSubjectHeader != "X-User" {
			t.Fatalf("the service would run %+v", r)
		}
	})
	t.Run("telemetry", func(t *testing.T) {
		for _, c := range []struct {
			name, value string
			args        []string
			off         bool
		}{
			{"DO_NOT_TRACK", "1", nil, true},
			{"OPEN_CONDUIT_NO_TELEMETRY", "1", nil, true},
			{"DO_NOT_TRACK", "1", []string{"--no-telemetry=false"}, true},
			{"", "", []string{"--no-telemetry"}, true},
			{"DO_NOT_TRACK", "0", nil, false},
			{"", "", nil, false},
		} {
			if r := parsed(t, install(t, map[string]string{c.name: c.value}, c.args...)); r.NoTelemetry != c.off {
				t.Errorf("%s=%s %v: telemetry off %v, want %v", c.name, c.value, c.args, r.NoTelemetry, c.off)
			}
		}
	})
}

// Nobody reads a background service's output, so install announces the usage
// reports itself, before it starts the daemon that sends them.
func TestServiceInstallShowsTheUsageNoticeBeforeItStarts(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		args []string
		off  bool
	}{
		{"on", nil, nil, false},
		{"flag", nil, []string{"--no-telemetry"}, true},
		{"variable", map[string]string{"DO_NOT_TRACK": "1"}, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			fake := &fakeServiceManager{}
			host := &ServiceHost{GOOS: "linux", Executable: "/opt/oc/open-conduit", Run: fake.run, Answers: func() bool { return true },
				LookPath: func(string) (string, error) { return "", errors.New("not found") }, Sleep: func(time.Duration) {}}
			asked := 0
			var out, errOut bytes.Buffer
			e := Env{Cwd: home, Service: host,
				Getenv: func(k string) string {
					if k == "HOME" {
						return home
					}
					return c.env[k]
				},
				UsageNotice: func(w io.Writer, stateDir string, off bool) error {
					asked++
					if want := filepath.Join(home, "state"); stateDir != want || off != c.off || fake.running {
						t.Errorf("asked for %s with reports off %v and the daemon running %v; want %s, %v and false", stateDir, off, fake.running, want, c.off)
					}
					_, err := io.WriteString(w, "THE NOTICE\n")
					return err
				}}
			args := append([]string{"--data-dir", filepath.Join(home, "state"), "service", "install"}, c.args...)
			if code := RunOperator("1.2.3", "abc", args, e, &out, &errOut); code != 0 {
				t.Fatalf("install: %d %s", code, errOut.String())
			}
			_, after, shown := strings.Cut(out.String(), "THE NOTICE\n")
			if asked != 1 || !shown || !strings.HasPrefix(after, "started; follow it with") {
				t.Fatalf("asked %d times; printed:\n%s", asked, out.String())
			}
		})
	}
}
