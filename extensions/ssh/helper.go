package ssh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/gateway"
)

// HelperOptions are the helper's streams and timings.
type HelperOptions struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// StopGrace is how long a run left behind by a lost connection gets
	// after TERM before its group is killed (10s when zero).
	StopGrace time.Duration
	// SignalRetry is how long a signal waits for the run to start (30s
	// when zero), checked every Interval (100ms when zero).
	SignalRetry, Interval time.Duration
	Now                   func() time.Time
	// Gateway are the egress gateway's settings for a run behind one; the
	// helper sets its address and allowlist from the host's record. Tests
	// set its Resolve and Dial, so they reach no real service.
	Gateway gateway.Options
}

// gatewayAttempts is how many remote ports a run behind a gateway tries:
// the port is free on this host and may be taken on the remote.
const gatewayAttempts = 3

// RunHelper is `open-conduit extension-run ssh run --records <dir> <ref>`
// (and the older `open-conduit remote run`): what an
// executor's wrapper runs to start a created run. It stays in the
// wrapper's process group, so an Interrupt reaches it, and runs ssh in a
// group of its own, with the execution's toolbelt socket forwarded to the
// same path on the remote. It turns TERM, INT and HUP into the same
// signal to the run's stub, each recorded first as one the host sent.
// Once ssh ends it reads the run's status from the remote (a run a lost
// connection left running is stopped), copies back what the run changed
// in its write grants and exits with the run's status; 125 when the run
// never started, its status can't be read or its changes can't be copied
// back.
func RunHelper(args []string, o HelperOptions) int {
	if o.StopGrace == 0 {
		o.StopGrace = 10 * time.Second
	}
	if o.SignalRetry == 0 {
		o.SignalRetry = 30 * time.Second
	}
	if o.Interval == 0 {
		o.Interval = 100 * time.Millisecond
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(o.Stderr, "open-conduit remote run: "+format+"\n", a...)
		return 125
	}
	if len(args) != 3 || args[0] != "--records" {
		return fail("usage: open-conduit remote run --records <dir> <remote>/<run>")
	}
	records, ref := args[1], args[2]
	i := strings.LastIndex(ref, "/")
	if i < 0 || !idPattern.MatchString(ref[i+1:]) {
		return fail("%q is not an ssh run reference", ref)
	}
	id := ref[i+1:]
	var run Run
	raw, err := os.ReadFile(RunFile(records, id))
	if err == nil {
		err = json.Unmarshal(raw, &run)
	}
	if err != nil || run.Ref != ref || run.ID != id || len(run.SSH) == 0 || run.Host == "" {
		return fail("no record of run %s", ref)
	}
	// The gateway's refusals share stderr with ssh. A file is safe to share
	// and stays ssh's own descriptor, so an attach keeps its terminal.
	if _, isFile := o.Stderr.(*os.File); run.Gateway && !isFile {
		o.Stderr = &syncWriter{w: o.Stderr}
	}
	h := &helper{run: run, records: records, o: o}

	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigs)
	for attempt := 1; ; attempt++ {
		var gw *gateway.Gateway
		port := ""
		if run.Gateway {
			if gw, port, err = h.startGateway(); err != nil {
				return fail("could not start the egress gateway: %v", err)
			}
		}
		code, err := h.attach(port, sigs)
		if gw != nil {
			gw.Close()
		}
		if err != nil {
			return fail("%v", err)
		}
		// ssh's own failure before the run started, most likely the
		// forward's port being taken on the remote: try another.
		if !run.Gateway || code != 255 || attempt >= gatewayAttempts {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		st, err := h.state(ctx)
		cancel()
		if err != nil || !st.StartedAt.IsZero() {
			break
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	st, err := h.state(ctx)
	if err != nil {
		return fail("could not read the run's status: %v", err)
	}
	// Another helper was given the run (a reattach from the host that
	// recovered it): that one stops and collects it, not this one.
	if !h.owns(st) {
		return fail("another helper attached to the run on %s", run.Host)
	}
	code := st.ExitCode
	lost := false
	if st.Running {
		// The connection went with the run still running: it is stopped,
		// as a lost container's would be, rather than left unwatched.
		lost = true
		_ = extension.RecordContainerSignal(records, ref, "stop")
		if _, err := h.remote(ctx, nil, scriptStop, id, tenths(o.StopGrace)); err != nil {
			return fail("the connection was lost and the run could not be stopped: %v", err)
		}
	}
	if st.StartedAt.IsZero() {
		return fail("the run did not start")
	}
	if err := h.collect(ctx); err != nil {
		return fail("could not copy the run's changes back: %v", err)
	}
	if lost {
		return fail("the connection to %s was lost while the run ran", run.Host)
	}
	return code
}

// syncWriter is a writer two sources share.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type helper struct {
	run     Run
	records string
	o       HelperOptions
	// env is ssh's environment; nil inherits this process's.
	env []string
}

// startGateway serves the run's egress gateway on this host's loopback and
// returns its port, which the run's forward uses on the remote's loopback
// too. Beyond the classes every gateway refuses, a name may not resolve to
// an address of this host: the gateway runs here, not beside the run.
func (h *helper) startGateway() (*gateway.Gateway, string, error) {
	o := h.o.Gateway
	o.Listen, o.Allow = "127.0.0.1:0", h.run.Allow
	o.Socket, o.Forward = "", ""
	if o.Log == nil {
		o.Log = h.o.Stderr
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, "", fmt.Errorf("this host's addresses: %v", err)
	}
	o.Deny = append([]net.IP{}, o.Deny...)
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			o.Deny = append(o.Deny, n.IP)
		}
	}
	g, err := gateway.Start(o)
	if err != nil {
		return nil, "", err
	}
	_, port, err := net.SplitHostPort(g.ProxyAddr())
	if err != nil {
		g.Close()
		return nil, "", err
	}
	return g, port, nil
}

// attach runs ssh for the run until it ends, relaying signals, and returns
// ssh's exit code. port is the gateway's, forwarded to the same port on
// the remote's loopback; "" for a run with no gateway.
func (h *helper) attach(port string, sigs <-chan os.Signal) (int, error) {
	run, o := h.run, h.o
	start := append([]string{}, run.SSH...)
	if run.Toolbelt != "" {
		local := run.Toolbelt
		if run.LocalToolbelt != "" {
			local = run.LocalToolbelt
		}
		start = append(start, "-R", run.Root+run.Toolbelt+":"+local, "-o", "StreamLocalBindUnlink=yes")
	}
	if port != "" {
		start = append(start, "-R", "127.0.0.1:"+port+":127.0.0.1:"+port)
	}
	if run.Toolbelt != "" || port != "" {
		start = append(start, "-o", "ExitOnForwardFailure=yes")
	}
	tty := "-T"
	if run.TTY {
		tty = "-t"
	}
	// A segment's output is kept on the remote, so it outlives this
	// helper's connection and a reattached helper relays all of it; an
	// operator's terminal is the connection itself.
	kept := "1"
	if run.TTY {
		kept = "0"
	}
	script, args := scriptRun, []string{run.ID, strconv.FormatInt(o.Now().UnixNano(), 10), kept}
	if port != "" {
		args = append(args, port)
	}
	if run.Attach != "" {
		script, args = scriptAttach, []string{run.ID, run.Attach}
	}
	start = append(start, tty, run.Host, command(run.Root, script, args...))
	cli := exec.Command(start[0], start[1:]...)
	cli.Stdin, cli.Stdout, cli.Stderr = o.Stdin, o.Stdout, o.Stderr
	// An operator's attach runs ssh on their terminal, which carries their
	// keys and signals itself; a segment's runs off the group.
	if !run.TTY {
		cli.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := cli.Start(); err != nil {
		return 0, err
	}
	done := make(chan struct{})
	go func() { _ = cli.Wait(); close(done) }()
	names := map[os.Signal]string{syscall.SIGTERM: "TERM", syscall.SIGINT: "INT", syscall.SIGHUP: "HUP"}
	relayed := make(chan struct{})
	go func() {
		defer close(relayed)
		for {
			select {
			case s := <-sigs:
				if run.TTY {
					continue
				}
				_ = extension.RecordContainerSignal(h.records, run.Ref, strings.ToLower(names[s]))
				h.relay(names[s])
			case <-done:
				return
			}
		}
	}()
	<-done
	<-relayed
	return cli.ProcessState.ExitCode(), nil
}

// collect copies the run's changes back once: a run already collected,
// by its helper or by the provider's Collect, is left alone, so a change
// the host made since is never undone.
func (h *helper) collect(ctx context.Context) error {
	if collected(h.records, h.run.ID) {
		return nil
	}
	if err := h.copyBack(ctx); err != nil {
		return err
	}
	return markCollected(h.records, h.run.ID)
}

// remote runs a script on the run's remote.
func (h *helper) remote(ctx context.Context, stdin io.Reader, script string, args ...string) ([]byte, error) {
	argv := append(append([]string{}, h.run.SSH...), "-T", h.run.Host, command(h.run.Root, script, args...))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = h.env
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, &sshError{endpoint: h.run.Host, stderr: stderr.String(), err: err}
	}
	return out, nil
}

// runState is the run's state on the remote and the nonce of the helper
// attached to it, "" while none has been.
type runState struct {
	extension.ContainerState
	attached string
}

// state is the run's state on the remote.
func (h *helper) state(ctx context.Context) (runState, error) {
	out, err := h.remote(ctx, nil, scriptInspect, h.run.ID)
	if err != nil {
		return runState{}, err
	}
	states, err := parseStates(Settings{}, out)
	if err != nil {
		return runState{}, err
	}
	st, ok := states[h.run.ID]
	if !ok || st.Gone {
		return runState{}, errors.New("the run's records are gone")
	}
	return runState{ContainerState: st, attached: attachedNonce(out, h.run.ID)}, nil
}

// owns reports whether this helper is the one that acts for the run: the
// one a reattach named, or the one that started it while none has.
func (h *helper) owns(st runState) bool { return st.attached == h.run.Attach }

// attachedNonce is the nonce the remote's report names as attached to run
// id, "" for none.
func attachedNonce(out []byte, id string) string {
	for _, line := range bytes.Split(out, []byte("\n")) {
		if rest, ok := bytes.CutPrefix(line, []byte("attached "+id+" ")); ok {
			return strings.TrimSpace(string(rest))
		}
	}
	return ""
}

// relay sends a signal to the run once it runs; one not yet started is
// retried, one that has ended (or is gone) needs none.
func (h *helper) relay(name string) {
	id := []byte(" " + h.run.ID)
	deadline := time.Now().Add(h.o.SignalRetry)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, err := h.remote(ctx, nil, scriptInspect, h.run.ID)
		if err == nil {
			has := func(fact string) bool { return bytes.Contains(out, append([]byte(fact), id...)) }
			switch {
			case attachedNonce(out, h.run.ID) != h.run.Attach:
				// Another helper acts for the run now.
				cancel()
				return
			case has("running"):
				if _, err := h.remote(ctx, nil, scriptSignal, h.run.ID, name); err == nil {
					cancel()
					return
				}
			case has("gone"), has("exit"), has("pid"):
				cancel()
				return
			}
		}
		cancel()
		time.Sleep(h.o.Interval)
	}
}

// here is where a path the run was launched with is on this host: the
// same path but for a reattached run (Run.Map).
func (h *helper) here(path string) string {
	best := -1
	for i, m := range h.run.Map {
		if extension.Within(path, []string{m[0]}) && (best < 0 || len(m[0]) > len(h.run.Map[best][0])) {
			best = i
		}
	}
	if best < 0 {
		return path
	}
	m := h.run.Map[best]
	return m[1] + strings.TrimPrefix(path, m[0])
}

// mapped is paths, each where it is on this host.
func (h *helper) mapped(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = h.here(p)
	}
	return out
}

// copyBack brings back what the run changed in its write grants.
func (h *helper) copyBack(ctx context.Context) error {
	listing, err := h.remote(ctx, nil, scriptList0, h.run.Write...)
	if err != nil {
		return err
	}
	argv := append(append([]string{}, h.run.SSH...), "-T", h.run.Host, command(h.run.Root, scriptDownload, append([]string{h.run.ID}, h.run.Write...)...))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = h.env
	// What the remote has and the host didn't copy comes back whatever its
	// times: a renamed file keeps its old mtime. A reattached helper's
	// host copied nothing, so what comes back besides what the run changed
	// is what this host lacks: a path it has that the run didn't change is
	// this host's own (its executor's files in the run directory, made
	// again here), newer than the remote's copy of the first host's.
	listed := ParseList(listing)
	var fresh []string
	for path := range listed {
		if len(h.run.Map) > 0 {
			if _, err := os.Lstat(h.here(path)); err != nil {
				fresh = append(fresh, path)
			}
		} else if _, ok := h.run.Manifest[path]; !ok {
			fresh = append(fresh, path)
		}
	}
	sort.Strings(fresh)
	var extra bytes.Buffer
	for _, path := range fresh {
		extra.WriteString("." + path + "\x00")
	}
	cmd.Stdin = &extra
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var archive io.Reader = out
	write, keep := h.run.Write, h.run.Keep
	if len(h.run.Map) > 0 {
		here := map[string]bool{}
		for path := range listed {
			here[h.here(path)] = true
		}
		listed, write, keep = here, h.mapped(write), h.mapped(keep)
		var done func()
		archive, done = renamed(out, h.here)
		defer done()
	}
	applyErr := Apply(archive, listed, h.run.Manifest, write, keep)
	if len(h.run.Map) > 0 {
		// Nothing else reads the remote's archive once Apply is done.
		_, _ = io.Copy(io.Discard, archive)
	}
	if applyErr != nil {
		_ = cmd.Process.Kill()
	}
	_, _ = io.Copy(io.Discard, out)
	waitErr := cmd.Wait()
	if applyErr != nil {
		return applyErr
	}
	if waitErr != nil {
		return &sshError{endpoint: h.run.Host, stderr: stderr.String(), err: waitErr}
	}
	return nil
}
