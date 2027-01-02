package cli

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// The background service (`service install|uninstall|start|stop|status`)
// runs `serve` as a per-user launchd LaunchAgent on macOS or a systemd user
// unit on Linux, in the owner's session so the OS keyring and the gh and
// Claude logins work. The unit runs this binary with the paths and serve
// flags resolved at install time and the PATH the tools it starts need, and
// both its output streams go to <state>/logs/service.log.

const (
	launchdLabel = "com.open-conduit.daemon"
	systemdUnit  = "open-conduit.service"
)

// ServiceHost is what the service commands need from the machine; the
// open-conduit entrypoint supplies SystemServiceHost, tests a fake.
type ServiceHost struct {
	GOOS string
	// Executable is the open-conduit binary the unit runs.
	Executable string
	UID        int
	LookPath   func(string) (string, error)
	// Run runs launchctl or systemctl and returns its combined output.
	Run func(name string, args ...string) (string, error)
	// Answers reports whether the daemon answers on its socket; nil asks it
	// for its health with the operator's client.
	Answers func() bool
	// Alive reports whether a process of this user exists; nil asks the
	// kernel.
	Alive func(pid int) bool
	// Sleep waits between checks that a started daemon is up, or a stopped
	// one gone; nil is time.Sleep.
	Sleep func(time.Duration)
}

// SystemServiceHost is the real machine.
func SystemServiceHost() *ServiceHost {
	self, err := os.Executable()
	if err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
	}
	// A Homebrew install runs from a versioned Caskroom path that an upgrade
	// removes; the link on PATH keeps pointing at the current version.
	if found, err := exec.LookPath("open-conduit"); err == nil && strings.Contains(self, "/Caskroom/") {
		if f, err := filepath.EvalSymlinks(found); err == nil && f == self {
			self = found
		}
	}
	return &ServiceHost{GOOS: goruntime.GOOS, Executable: self, UID: os.Getuid(), LookPath: exec.LookPath,
		Run: func(name string, args ...string) (string, error) {
			out, err := exec.Command(name, args...).CombinedOutput()
			return string(out), err
		}}
}

// serviceState is what status and doctor report.
type serviceState struct {
	Installed, Running bool
	// Loaded is whether launchd holds the job, running or not (macOS only).
	Loaded    bool
	PID       int
	Path, Log string
}

const serviceHelp = `Usage: open-conduit service install [--no-start] [serve flags] | uninstall | start | stop | status

Runs the daemon in the background as a per-user service: a launchd LaunchAgent
on macOS (~/Library/LaunchAgents/` + launchdLabel + `.plist), a systemd user unit on
Linux (~/.config/systemd/user/` + systemdUnit + `). It starts at login and restarts
if the daemon exits with an error.

install takes the same flags as serve (for example --webhook-addr 127.0.0.1:8787
--tunnel cloudflared) and the global --data-dir and --socket, and records the
config path, the state directory and a PATH that finds claude, codex or agy, git
and gh (and keeps the installer's own, where a tunnel's tool is found). Run it again
to change the flags or after installing a tool the daemon needs. Output goes to
<state>/logs/service.log. --no-start installs it without starting it.
`

func (o *operator) service(args []string) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Fprint(o.out, serviceHelp)
		return 0
	}
	h := o.env.Service
	if h == nil {
		fmt.Fprintln(o.errOut, "open-conduit: service is not available in this binary")
		return 1
	}
	if h.GOOS != "darwin" && h.GOOS != "linux" {
		fmt.Fprintf(o.errOut, "open-conduit: service supports macOS (launchd) and Linux (systemd); on %s run open-conduit serve under your own supervisor\n", h.GOOS)
		return 1
	}
	verb, rest := args[0], args[1:]
	if verb != "install" && len(rest) != 0 {
		return usageError(o.errOut, "service "+verb+" takes no arguments")
	}
	var err error
	switch verb {
	case "install":
		return o.serviceInstall(h, rest)
	case "uninstall":
		err = o.serviceUninstall(h)
	case "start":
		err = o.serviceStart(h)
	case "stop":
		err = o.serviceStop(h)
	case "status":
		return o.serviceStatus(h)
	default:
		return usageError(o.errOut, "expected service install|uninstall|start|stop|status")
	}
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: service %s: %s\n", verb, err)
		return 1
	}
	return 0
}

// serviceLog is the log of a service installed on the current state directory.
// An installed service may use another: installedLog gives its own.
func (o *operator) serviceLog() string { return filepath.Join(o.stateDir(), "logs", "service.log") }

// installedLog is the log the installed unit names, which needn't be under
// the current state directory. Without a unit that can be read and names one,
// it is serviceLog.
func (o *operator) installedLog(h *ServiceHost) string {
	if unit, err := os.ReadFile(o.unitPath(h)); err == nil {
		read := systemdUnitLog
		if h.GOOS == "darwin" {
			read = launchdPlistLog
		}
		if log := read(string(unit)); filepath.IsAbs(log) {
			return log
		}
	}
	return o.serviceLog()
}

func (o *operator) unitPath(h *ServiceHost) string {
	if h.GOOS == "darwin" {
		return filepath.Join(o.env.Getenv("HOME"), "Library", "LaunchAgents", launchdLabel+".plist")
	}
	dir := o.env.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		dir = filepath.Join(o.env.Getenv("HOME"), ".config")
	}
	return filepath.Join(dir, "systemd", "user", systemdUnit)
}

func (o *operator) serviceInstall(h *ServiceHost, args []string) int {
	noStart := false
	var serveArgs []string
	for _, a := range args {
		if a == "--no-start" || a == "-no-start" {
			noStart = true
		} else {
			serveArgs = append(serveArgs, a)
		}
	}
	r, fs, code := o.parseServeFlags(serveArgs)
	if code >= 0 {
		return code
	}
	if r.Restore != "" || r.RestoreReplica != "" {
		return usageError(o.errOut, "service install takes no --restore or --restore-replica: stop the service, run backup restore BUNDLE --in-place or backup restore-replica DATABASE --in-place, then start it")
	}
	if r.NoUpgradeBundle {
		return usageError(o.errOut, "service install takes no --no-upgrade-bundle, which would skip the bundle on every later upgrade: stop the service, run serve --no-upgrade-bundle once, then start it")
	}
	argv := []string{h.Executable, "--data-dir", r.StateDir}
	if r.Socket != "" {
		argv = append(argv, "--socket", r.Socket)
	}
	argv = append(argv, "serve", "--config", r.ConfigPath)
	if r.PolicyPath != "" {
		argv = append(argv, "--policy", r.PolicyPath)
	}
	// The shell's opt-out doesn't reach the service's environment.
	if r.NoTelemetry {
		argv = append(argv, "--no-telemetry")
	}
	argv = append(argv, fs.given("config", "policy", "no-telemetry")...)
	path, missing := o.servicePath(h)
	unit, log := o.unitPath(h), o.serviceLog()
	var content string
	if h.GOOS == "darwin" {
		content = launchdPlist(argv, path, log, o.env.Getenv("HOME"))
	} else {
		content = systemdUnitFile(argv, path, log)
	}
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: service install: %s\n", err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: service install: %s\n", err)
		return 1
	}
	// A loaded unit keeps its old definition until it is reloaded, whether or
	// not it runs right now: launchd also holds one it is waiting to restart.
	before, _ := o.serviceQuery(h)
	if before.Installed && (before.Running || before.Loaded) {
		if err := o.serviceStop(h); err != nil {
			fmt.Fprintf(o.errOut, "open-conduit: service install: %s\n", err)
			return 1
		}
	}
	if err := os.WriteFile(unit, []byte(content), 0o644); err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: service install: %s\n", err)
		return 1
	}
	if h.GOOS == "linux" {
		if err := systemctl(h, "daemon-reload"); err != nil {
			fmt.Fprintf(o.errOut, "open-conduit: service install: %s\n", err)
			return 1
		}
		if err := systemctl(h, "enable", systemdUnit); err != nil {
			fmt.Fprintf(o.errOut, "open-conduit: service install: %s\n", err)
			return 1
		}
	}
	fmt.Fprintf(o.out, "installed %s\n  runs: %s\n  log:  %s\n", unit, strings.Join(argv, " "), log)
	for _, m := range missing {
		fmt.Fprintf(o.out, "  warning: %s is not on PATH; install it and run service install again\n", m)
	}
	// Nobody reads a background service's output, so its first start is
	// announced here, before it can send anything.
	if o.env.UsageNotice != nil {
		if err := o.env.UsageNotice(o.out, r.StateDir, r.NoTelemetry); err != nil {
			fmt.Fprintf(o.errOut, "open-conduit: service install: recording that the usage notice was shown: %s\n", err)
		}
	}
	if noStart {
		fmt.Fprintln(o.out, "start it with open-conduit service start")
		return 0
	}
	if err := o.serviceStart(h); err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: service start: %s\n", err)
		return 1
	}
	return 0
}

// servicePath is the PATH the unit runs with: the installer's own, then the
// directories of the tools the daemon starts, then the system defaults.
// It also names the required tools it could not find.
func (o *operator) servicePath(h *ServiceHost) (string, []string) {
	var dirs []string
	seen := map[string]bool{}
	add := func(d string) {
		if d != "" && filepath.IsAbs(d) && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	for _, d := range filepath.SplitList(o.env.Getenv("PATH")) {
		add(d)
	}
	tools := []string{"claude", "codex", "agy", "git", "gh"}
	required := map[string]bool{"git": true}
	// A tunnel's tool is its package's concern: the unit keeps the
	// installer's PATH, and the package's own check (doctor) says when the
	// tool is missing.
	var missing []string
	agents := 0
	for _, t := range tools {
		if p, err := h.LookPath(t); err == nil {
			add(filepath.Dir(p))
			if t == "claude" || t == "codex" || t == "agy" {
				agents++
			}
		} else if required[t] {
			missing = append(missing, t)
		}
	}
	// The daemon's agents run on Claude Code, the Codex CLI or the Antigravity
	// CLI: one of them is needed, whichever the bindings name.
	if agents == 0 {
		missing = append(missing, "claude (or codex, or agy)")
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(d)
	}
	return strings.Join(dirs, string(os.PathListSeparator)), missing
}

func (o *operator) serviceUninstall(h *ServiceHost) error {
	unit := o.unitPath(h)
	if _, err := os.Stat(unit); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(o.out, "no service installed")
		return nil
	}
	if err := o.serviceStop(h); err != nil {
		return err
	}
	if h.GOOS == "linux" {
		if err := systemctl(h, "disable", systemdUnit); err != nil {
			return err
		}
	}
	log := o.installedLog(h) // the unit names it, so before the unit goes
	if err := os.Remove(unit); err != nil {
		return err
	}
	if h.GOOS == "linux" {
		if err := systemctl(h, "daemon-reload"); err != nil {
			return err
		}
	}
	fmt.Fprintf(o.out, "removed %s (the log stays at %s)\n", unit, log)
	return nil
}

func (o *operator) serviceStart(h *ServiceHost) error {
	s, err := o.serviceQuery(h)
	if err != nil {
		return err
	}
	if !s.Installed {
		return errors.New("no service installed; run open-conduit service install")
	}
	if s.Running {
		fmt.Fprintf(o.out, "already running (pid %d)\n", s.PID)
		return nil
	}
	if h.GOOS == "darwin" {
		if out, err := h.Run("launchctl", "bootstrap", o.launchdDomain(h), s.Path); err != nil {
			// Already loaded but not running: start it in place.
			if _, kerr := h.Run("launchctl", "kickstart", o.launchdDomain(h)+"/"+launchdLabel); kerr != nil {
				return fmt.Errorf("launchctl bootstrap: %s", strings.TrimSpace(out))
			}
		}
	} else if err := systemctl(h, "start", systemdUnit); err != nil {
		return err
	}
	starting, err := o.awaitService(h)
	if err != nil {
		return err
	}
	if starting != "" {
		fmt.Fprintf(o.out, "%s\nfollow it with tail -f %s or open-conduit service status\n", starting, s.Log)
		return nil
	}
	fmt.Fprintf(o.out, "started; follow it with tail -f %s, check it with open-conduit doctor\n", s.Log)
	return nil
}

// launchdThrottle is the plist's ThrottleInterval: launchd starts the daemon
// no sooner than this after it last exited, so a start right after a stop
// can be held back.
const launchdThrottle = 10 * time.Second

// serviceStartWait bounds how long service start waits for the daemon to
// answer: past launchd's throttle, with time for the daemon to open its
// store and socket.
const serviceStartWait = 30 * time.Second

// awaitService waits, up to serviceStartWait, for the started service to run
// and the daemon to answer. On macOS, once the throttle has passed with the
// service still not running, it asks launchd to start it once more. A daemon
// that doesn't come up is an error naming the log, never "started". One that
// answers that it is still starting is not an error, and what it says it is
// doing is returned.
func (o *operator) awaitService(h *ServiceHost) (starting string, err error) {
	const step = time.Second
	kicked := false
	for waited := time.Duration(0); ; waited += step {
		s, err := o.serviceQuery(h)
		if err != nil {
			return "", err
		}
		answers, starting := false, ""
		if s.Running {
			answers, starting = o.daemonAnswers(h)
		}
		if answers {
			return "", nil
		}
		if waited >= serviceStartWait {
			// It is at work and says so: a long first start isn't a failed one.
			if starting != "" {
				return starting, nil
			}
			state := "is not running"
			if s.Running {
				state = fmt.Sprintf("runs (pid %d) but does not answer", s.PID)
			}
			return "", fmt.Errorf("the daemon %s after %s; see %s and open-conduit service status", state, serviceStartWait, s.Log)
		}
		if h.GOOS == "darwin" && !s.Running && !kicked && waited > launchdThrottle {
			kicked = true
			_, _ = h.Run("launchctl", "kickstart", o.launchdDomain(h)+"/"+launchdLabel)
		}
		h.sleep(step)
	}
}

func (h *ServiceHost) sleep(d time.Duration) {
	if h.Sleep != nil {
		h.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (h *ServiceHost) alive(pid int) bool {
	if h.Alive != nil {
		return h.Alive(pid)
	}
	// The daemon runs as this user, so a PID we may not signal is another
	// process that has taken the number since.
	return syscall.Kill(pid, 0) == nil
}

// daemonAnswers reports whether the daemon serves and, when it answers that it
// is still starting, what it says it is doing.
func (o *operator) daemonAnswers(h *ServiceHost) (answers bool, starting string) {
	if h.Answers != nil {
		return h.Answers(), ""
	}
	c, _, err := o.client()
	if err != nil {
		return false, ""
	}
	cx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = c.Health(cx)
	starting, _ = client.Starting(err)
	return err == nil, starting
}

func (o *operator) serviceStop(h *ServiceHost) error {
	s, err := o.serviceQuery(h)
	if err != nil {
		return err
	}
	if !s.Installed {
		return errors.New("no service installed")
	}
	if h.GOOS == "darwin" {
		// Unloading stops it until the next start or login.
		if s.Loaded {
			if err := o.launchdUnload(h, s.PID); err != nil {
				return err
			}
		}
	} else if err := systemctl(h, "stop", systemdUnit); err != nil {
		return err
	}
	fmt.Fprintln(o.out, "stopped")
	return nil
}

// serviceStopWait bounds how long service stop waits for launchd to unload the
// job and the daemon to exit: past the 20 seconds launchd gives a process to
// stop before it kills it.
const serviceStopWait = 30 * time.Second

// launchdUnload boots the job out and waits, up to serviceStopWait, until
// launchd no longer has it and its process has exited. bootout can return
// while the job is still being torn down, and launchd refuses to load the
// job again until that is over. pid is the job's process, 0 for none.
func (o *operator) launchdUnload(h *ServiceHost, pid int) error {
	out, bootoutErr := h.Run("launchctl", "bootout", o.launchdDomain(h)+"/"+launchdLabel)
	// "Operation now in progress" is a teardown already under way.
	refused := bootoutErr != nil && !strings.Contains(out, "in progress")
	const step = 250 * time.Millisecond
	for waited := time.Duration(0); ; waited += step {
		s, err := o.serviceQuery(h)
		if err != nil {
			return err
		}
		if s.Loaded && refused {
			return fmt.Errorf("launchctl bootout: %s", strings.TrimSpace(out))
		}
		if s.PID != 0 {
			pid = s.PID // launchd restarted it before the bootout
		}
		alive := pid != 0 && h.alive(pid)
		if !s.Loaded && !alive {
			return nil
		}
		if waited >= serviceStopWait {
			var left []string
			if s.Loaded {
				left = append(left, "launchd still has "+launchdLabel+" loaded")
			}
			if alive {
				left = append(left, fmt.Sprintf("the daemon (pid %d) is still running", pid))
			}
			return fmt.Errorf("not stopped after %s: %s; see %s", serviceStopWait, strings.Join(left, " and "), s.Log)
		}
		h.sleep(step)
	}
}

// serviceRestart restarts the running service on the binary now installed.
// It returns once the restart is asked for, without waiting on it, so the
// daemon itself can call it: launchd and systemd stop the old process with
// SIGTERM and start the new one.
func (o *operator) serviceRestart(h *ServiceHost) error {
	if h.GOOS == "darwin" {
		if out, err := h.Run("launchctl", "kickstart", "-k", o.launchdDomain(h)+"/"+launchdLabel); err != nil {
			return fmt.Errorf("launchctl kickstart: %s", strings.TrimSpace(out))
		}
		return nil
	}
	return systemctl(h, "--no-block", "restart", systemdUnit)
}

func (o *operator) serviceStatus(h *ServiceHost) int {
	s, err := o.serviceQuery(h)
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: service status: %s\n", err)
		return 1
	}
	if !s.Installed {
		fmt.Fprintln(o.out, "not installed; open-conduit service install runs the daemon in the background")
		return 3
	}
	state := "stopped"
	if s.Running {
		state = "running (pid " + strconv.Itoa(s.PID) + ")"
	}
	fmt.Fprintf(o.out, "installed: %s\nstate:     %s\nlog:       %s\n", s.Path, state, s.Log)
	if !s.Running {
		return 3
	}
	if _, starting := o.daemonAnswers(h); starting != "" {
		fmt.Fprintf(o.out, "starting:  %s\n", starting)
	}
	return 0
}

func (o *operator) launchdDomain(h *ServiceHost) string { return "gui/" + strconv.Itoa(h.UID) }

// serviceQuery reports whether the unit file exists and the daemon runs.
func (o *operator) serviceQuery(h *ServiceHost) (serviceState, error) {
	s := serviceState{Path: o.unitPath(h), Log: o.installedLog(h)}
	if _, err := os.Stat(s.Path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, err
	}
	s.Installed = true
	if h.GOOS == "darwin" {
		out, err := h.Run("launchctl", "print", o.launchdDomain(h)+"/"+launchdLabel)
		if err != nil {
			return s, nil // not loaded
		}
		s.Loaded = true
		// Only the service's own keys count: nested blocks such as the
		// resource and jetsam coalitions carry a state of their own.
		depth := 0
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "}") {
				depth--
				continue
			}
			if strings.HasSuffix(line, "{") {
				depth++
				continue
			}
			k, v, ok := strings.Cut(line, " = ")
			switch {
			case !ok || depth != 1:
			case k == "state":
				s.Running = v == "running"
			case k == "pid":
				s.PID, _ = strconv.Atoi(v)
			}
		}
		return s, nil
	}
	out, err := h.Run("systemctl", "--user", "show", systemdUnit, "--property=ActiveState,MainPID")
	if err != nil {
		return s, fmt.Errorf("systemctl --user show: %s", systemctlFailure(out))
	}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "ActiveState":
			s.Running = v == "active" || v == "activating" || v == "reloading"
		case "MainPID":
			s.PID, _ = strconv.Atoi(v)
		}
	}
	return s, nil
}

func systemctl(h *ServiceHost, args ...string) error {
	if out, err := h.Run("systemctl", append([]string{"--user"}, args...)...); err != nil {
		return fmt.Errorf("systemctl --user %s: %s", strings.Join(args, " "), systemctlFailure(out))
	}
	return nil
}

// systemctlFailure is what a failed systemctl said. A shell with no login
// session of its own has no user manager to talk to, which systemctl reports
// only as a bus it can't reach, so that case says how to get one.
func systemctlFailure(out string) string {
	out = strings.TrimSpace(out)
	if strings.Contains(out, "Failed to connect to") && strings.Contains(out, "bus") {
		out += " (this shell has no login session, as after su or sudo; log in as this user directly, for example over SSH, and run it again)"
	}
	return out
}

// serviceCheck is doctor's report on the background service; ok is false
// when the platform has none.
func (o *operator) serviceCheck() (c client.Check, ok bool) {
	h := o.env.Service
	if h == nil || (h.GOOS != "darwin" && h.GOOS != "linux") {
		return c, false
	}
	c.Name = "service"
	s, err := o.serviceQuery(h)
	switch {
	case err != nil:
		c.Status, c.Code, c.Detail = "warn", "unknown", err.Error()
	case !s.Installed:
		c.Status, c.Code, c.Detail = "info", "not_installed", "no background service; open-conduit service install runs the daemon in the background"
	case s.Running:
		c.Status, c.Code, c.Detail = "ok", "running", fmt.Sprintf("running (pid %d) from %s; log %s", s.PID, s.Path, s.Log)
	default:
		c.Status, c.Code, c.Detail = "warn", "stopped", fmt.Sprintf("installed at %s but not running; start it with open-conduit service start and see %s", s.Path, s.Log)
	}
	return c, true
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}

func launchdPlist(argv []string, path, log, home string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Written by open-conduit service install; run it again rather than editing this file. -->
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>` + launchdLabel + `</string>
  <key>ProgramArguments</key>
  <array>
`)
	for _, a := range argv {
		b.WriteString("    <string>" + xmlEscape(a) + "</string>\n")
	}
	b.WriteString(`  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>` + xmlEscape(path) + `</string>
  </dict>
  <key>WorkingDirectory</key>
  <string>` + xmlEscape(home) + `</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <dict>
    <key>SuccessfulExit</key>
    <false/>
  </dict>
  <key>ThrottleInterval</key>
  <integer>10</integer>
  <key>StandardOutPath</key>
  <string>` + xmlEscape(log) + `</string>
  <key>StandardErrorPath</key>
  <string>` + xmlEscape(log) + `</string>
</dict>
</plist>
`)
	return b.String()
}

// launchdPlistLog is the StandardOutPath of a plist as launchdPlist writes it,
// "" when it has none.
func launchdPlistLog(plist string) string {
	d := xml.NewDecoder(strings.NewReader(plist))
	key := ""
	for {
		t, err := d.Token()
		if err != nil {
			return ""
		}
		e, ok := t.(xml.StartElement)
		if !ok || e.Name.Local != "key" && e.Name.Local != "string" {
			continue
		}
		var text string
		if err := d.DecodeElement(&text, &e); err != nil {
			return ""
		}
		if e.Name.Local == "key" {
			key = text
		} else if key == "StandardOutPath" {
			return text
		}
	}
}

// systemdQuote quotes one word for a unit file: specifiers (%) and
// variables ($) are taken literally.
func systemdQuote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s)
	return `"` + s + `"`
}

func systemdUnitFile(argv []string, path, log string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = systemdQuote(a)
	}
	log = strings.ReplaceAll(log, "%", "%%")
	return `# Written by open-conduit service install; run it again rather than editing this file.
[Unit]
Description=Open Conduit daemon
Documentation=https://github.com/open-conduit/open-conduit

[Service]
Type=simple
ExecStart=` + strings.Join(words, " ") + `
Environment=` + systemdQuote("PATH="+path) + `
WorkingDirectory=%h
Restart=on-failure
RestartSec=10
StandardOutput=append:` + log + `
StandardError=append:` + log + `

[Install]
WantedBy=default.target
`
}

// systemdUnitLog is the file a unit as systemdUnitFile writes it appends its
// output to, "" when it names none.
func systemdUnitLog(unit string) string {
	for _, line := range strings.Split(unit, "\n") {
		if log, ok := strings.CutPrefix(line, "StandardOutput=append:"); ok {
			return strings.ReplaceAll(log, "%%", "%")
		}
	}
	return ""
}
