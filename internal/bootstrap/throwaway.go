package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest/devscope"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/web"
)

// throwaway is a daemon with a config, state and web view of its own in one
// directory, for a command that runs it only as long as the command runs
// (dev, try). It never reads or writes the operator's own, and it sends no
// usage reports: they count installs by state directory, and its directory is
// new each time.
type throwaway struct {
	// root holds everything: config.json, state, extensions and daemon.log.
	root   string
	state  string
	config string
	self   string
	// serveArgs are further arguments for serve, and env is added to the command's
	// own environment, for each daemon started.
	serveArgs []string
	env       []string
	// view is the web view's listener and webAddr its address. The command
	// binds it once and serves the view on it itself (serveView), so the
	// address it prints is one it holds for as long as it runs.
	view    net.Listener
	webAddr string
	// viewEnded receives the view's error if it stops serving.
	viewEnded chan error
	stopView  context.CancelFunc
	log       *os.File
	cmd       *exec.Cmd
	exited    chan struct{}
	// started are the processes each daemon started, seen as it was
	// stopped; an agent's wrapper outlives its daemon, so close kills what
	// is left of them.
	started []devscope.Process
}

// newThrowaway prepares one in root, with its view bound to addr (a free local
// port when empty). The view's port is bound here and kept, never found free
// and released for a daemon to bind later: another process can be given a
// released port in between.
func newThrowaway(root, addr string) (*throwaway, error) {
	t := &throwaway{root: root, state: filepath.Join(root, "state"), config: filepath.Join(root, "config.json")}
	var err error
	if t.self, err = os.Executable(); err != nil {
		return nil, err
	}
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	if t.view, err = web.Listen(addr); err != nil {
		return nil, fmt.Errorf("the web view cannot listen on %s: %w", addr, err)
	}
	t.webAddr = t.view.Addr().String()
	return t, nil
}

// openLog opens the daemon's log: its own output goes there, not to the
// terminal.
func (t *throwaway) openLog() (err error) {
	t.log, err = os.Create(filepath.Join(t.root, "daemon.log"))
	return err
}

// socket is the daemon's management socket.
func (t *throwaway) socket() string { return filepath.Join(t.state, "management.sock") }

// client is the operator's client for the daemon, with the token it wrote.
func (t *throwaway) client() (*client.Client, error) {
	f, err := client.ReadTokenFile(filepath.Join(t.state, "private", "operator.token"))
	if err != nil {
		return nil, err
	}
	return client.New("unix://"+t.socket(), f.Token)
}

// start starts the daemon and waits until the management API answers. The
// socket is named, because OPEN_CONDUIT_SOCKET in the command's environment is
// the operator's own daemon's.
func (t *throwaway) start(ctx context.Context) error {
	fmt.Fprintf(t.log, "--- start %s\n", time.Now().UTC().Format(time.RFC3339))
	cmd := exec.Command(t.self, append([]string{"--data-dir", t.state, "--socket", t.socket(), "serve", "--config", t.config, "--no-telemetry"}, t.serveArgs...)...)
	cmd.Env = append(os.Environ(), t.env...)
	cmd.Stdout, cmd.Stderr = t.log, t.log
	// A Ctrl-C reaches the terminal's whole process group. The command stops
	// the daemon itself, once it has seen what the daemon started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	t.cmd, t.exited = cmd, make(chan struct{})
	go func(exited chan struct{}) { _ = cmd.Wait(); close(exited) }(t.exited)
	deadline := time.Now().Add(60 * time.Second)
	var c *client.Client
	for {
		select {
		case <-t.exited:
			return fmt.Errorf("the daemon exited at start (%v); its log, %s:\n%s", cmd.ProcessState, t.log.Name(), indent(tail(t.log.Name(), 40)))
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if c == nil {
			c, _ = t.client()
		}
		if c != nil {
			if _, err := c.Health(ctx); err == nil {
				return nil
			}
		}
		//duty:throwaway_watch
		if time.Now().After(deadline) {
			return fmt.Errorf("the daemon did not answer within a minute; its log is %s", t.log.Name())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// serveView serves the web view on the command's listener until close. The
// view is a client of the daemon's socket with the operator token the daemon
// wrote, as serve --web's is. The token, the socket's path and the sign-in are
// the state directory's, so the one view carries on with each daemon started
// there, and its URL stays good through every restart. It offers no release to
// install: the daemon is a throwaway.
func (t *throwaway) serveView() error {
	c, err := t.client()
	if err != nil {
		return err
	}
	signIn := cli.WebSignInPath(t.state)
	in, err := web.LoadSignIn(signIn)
	if err != nil {
		return err
	}
	srv, err := web.New(c, web.Options{Addr: t.webAddr, NewKey: cli.NewKey, SignIn: &in,
		SaveSignIn: func(in web.SignIn) error { return web.SaveSignIn(signIn, in) }})
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	t.stopView, t.viewEnded = stop, make(chan error, 1)
	go func(ended chan error) { ended <- srv.Serve(ctx, t.view, t.log) }(t.viewEnded)
	return nil
}

// signInURLs are the view's sign-in URLs: by name, then by address.
func (t *throwaway) signInURLs() []string {
	in, err := web.LoadSignIn(cli.WebSignInPath(t.state))
	if err != nil {
		return nil
	}
	return web.SignInURLs(in, t.webAddr, "")
}

// stop stops the daemon: SIGTERM, then SIGKILL if it is still running a
// while later. What it started is kept for reap.
func (t *throwaway) stop() {
	if t.cmd == nil || t.cmd.Process == nil {
		return
	}
	select {
	case <-t.exited:
		return
	default:
	}
	t.started = append(t.started, devscope.Descendants(t.cmd.Process.Pid)...)
	_ = t.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-t.exited:
	//duty:throwaway_watch
	case <-time.After(15 * time.Second):
		_ = t.cmd.Process.Kill()
		<-t.exited
	}
}

// reap kills whatever the daemons started that is still alive a few
// seconds after the last one stopped, so the command leaves no process behind.
func (t *throwaway) reap() {
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := devscope.Alive(t.started)
		if len(left) == 0 {
			return
		}
		//duty:throwaway_watch
		if time.Now().After(deadline) {
			for _, p := range left {
				devscope.Kill(p)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// close stops the view, the daemon and all the daemon started. Whoever made
// root removes it.
func (t *throwaway) close() {
	if t.stopView != nil {
		t.stopView()
		if t.viewEnded != nil {
			<-t.viewEnded
		}
	} else {
		t.view.Close()
	}
	t.stop()
	t.reap()
	if t.log != nil {
		t.log.Close()
	}
}

// throwawayRun is cli.ExtensionOps.Throwaway: it runs a daemon on r's config
// and calls use with it, then stops it.
func throwawayRun(ctx context.Context, r cli.ThrowawayRequest, use func(context.Context, cli.ThrowawayDaemon) error) error {
	t, err := newThrowaway(r.Root, r.WebAddr)
	if err != nil {
		return err
	}
	defer t.close()
	if err := t.openLog(); err != nil {
		return err
	}
	for _, dir := range r.Packages {
		if err := devscope.Install(dir, extensionsRoot(t.config)); err != nil {
			return err
		}
	}
	if err := os.WriteFile(t.config, r.Config, 0o600); err != nil {
		return err
	}
	t.serveArgs = r.ServeArgs
	if err := t.start(ctx); err != nil {
		return err
	}
	if err := t.serveView(); err != nil {
		return err
	}
	c, err := t.client()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func(exited chan struct{}) {
		select {
		case <-exited:
			cancel(errors.New("the daemon stopped"))
		case <-ctx.Done():
		}
	}(t.exited)
	err = use(ctx, cli.ThrowawayDaemon{Client: c, StateDir: t.state, SignInURLs: t.signInURLs(), AddressWarning: web.AddressWarning,
		WorkPath: func(id string) string { return web.WorkPath(id, 0) }})
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return fmt.Errorf("%w; the end of its log:\n%s", cause, indent(tail(t.log.Name(), 40)))
	}
	return err
}

// trials are the setups that need no service (SetupInfo.Trial), each by its
// type and by the names its package's executors go by (init --with), with the
// directory of its package when that is an installed one. The first is the one
// try picks when several are ready.
func trials(configPath, stateDir, version string) []cli.Trial {
	var out []cli.Trial
	for _, s := range extensionSetups(configPath, stateDir, version) {
		p, ok := s.(packageSetup)
		if !ok || !p.info.Trial {
			continue
		}
		t := cli.Trial{Setup: s, Names: []string{p.info.Type}}
		for _, x := range p.f.Manifest.Provides.Executors {
			t.Names = append(t.Names, x.LaunchNames...)
		}
		slices.Sort(t.Names)
		if !p.f.Bundled {
			t.Package = p.f.Dir
		}
		out = append(out, t)
	}
	slices.SortStableFunc(out, compareTrials)
	return out
}

// defaultAgent is the executor try picks when several are ready, as `init
// github` and the docs set agents up on it unless they are told otherwise.
const defaultAgent = "claude-code"

// compareTrials puts defaultAgent first and the others by type.
func compareTrials(a, b cli.Trial) int {
	x, y := a.Setup.SetupInfo().Type, b.Setup.SetupInfo().Type
	switch {
	case x == y:
		return 0
	case x == defaultAgent:
		return -1
	case y == defaultAgent:
		return 1
	}
	return strings.Compare(x, y)
}
