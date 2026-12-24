package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// restartAlways stands in for a service manager that keeps one copy of the
// daemon running and replaces any copy that exits, whatever its status (an
// ECS service, a Kubernetes Deployment, a Nomad service job). It ends only
// when scaled to zero.
type restartAlways struct {
	d     *drill
	args  []string
	mu    sync.Mutex
	cmd   *exec.Cmd
	exits []*exec.Cmd
	// starts counts the copies started; zero stops replacing them.
	starts int
	zero   bool
	done   chan struct{}
}

// superviseRestartAlways starts the daemon under the stand-in with serve's
// extra flags and waits for its first copy to serve.
func superviseRestartAlways(t *testing.T, d *drill, extra ...string) *restartAlways {
	t.Helper()
	m := &restartAlways{d: d, args: append([]string{"--data-dir", d.state, "serve", "--config", d.config, "--poll-interval", "50ms", "--lease-duration", drillLease.String()}, extra...), done: make(chan struct{})}
	first := m.launch()
	if first == nil {
		t.Fatal("the stand-in could not start the daemon")
	}
	go m.run(first)
	t.Cleanup(m.scaleToZero)
	d.until("daemon ready", 20*time.Second, func() bool {
		if d.c == nil {
			f, err := client.ReadTokenFile(filepath.Join(d.state, "private", "operator.token"))
			if err != nil {
				return false
			}
			if d.c, err = client.New("unix://"+filepath.Join(d.state, "management.sock"), f.Token); err != nil {
				return false
			}
		}
		_, err := d.c.Health(context.Background())
		return err == nil
	})
	return m
}

func (m *restartAlways) launch() *exec.Cmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.zero {
		return nil
	}
	m.starts++
	fmt.Fprintf(m.d.log, "--- restart-always start %d\n", m.starts)
	cmd := exec.Command(daemonBinary(m.d.t), m.args...)
	cmd.Env = m.d.env("")
	cmd.Stdout, cmd.Stderr = m.d.log, m.d.log
	if cmd.Start() != nil {
		return nil
	}
	m.cmd = cmd
	return cmd
}

// run replaces each copy as it exits, whatever its status, until scaled to
// zero.
func (m *restartAlways) run(cmd *exec.Cmd) {
	defer close(m.done)
	for cmd != nil {
		_ = cmd.Wait()
		m.mu.Lock()
		m.exits = append(m.exits, cmd)
		m.mu.Unlock()
		cmd = m.launch()
	}
}

func (m *restartAlways) copies() (starts, exits int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts, len(m.exits)
}

// end signals the running copy, as a restart or a new deployment does.
func (m *restartAlways) end(sig syscall.Signal) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = m.cmd.Process.Signal(sig)
}

func (m *restartAlways) scaleToZero() {
	m.mu.Lock()
	m.zero = true
	cmd := m.cmd
	m.mu.Unlock()
	_ = cmd.Process.Signal(syscall.SIGKILL)
	<-m.done
}

// probeBody is what the running copy's probe listener answers on path, or
// zero before the copy has one. Each copy binds a port of its own, as a
// replacement pod gets an address of its own.
func (a afterStop) probeBody(path string) (int, string) {
	addr := a.d.probeAddr()
	if addr == "" {
		return 0, ""
	}
	r, err := http.Get("http://" + addr + path)
	if err != nil {
		return 0, ""
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

// lastStopFromStore is `quiescence last-stop` (or `release`) with the
// store's location alone, as a waker with no state directory runs it.
func lastStopFromStore(t *testing.T, d *drill, action string) (stop *client.QuiescenceStopRecord, startedAfter *time.Time, schema string, err error) {
	t.Helper()
	cmd := exec.Command(daemonBinary(t), "quiescence", action, "--database-location", filepath.Join(d.state, "conduit.db"))
	cmd.Env = append(cmd.Environ(), "HOME="+t.TempDir())
	raw, runErr := cmd.Output()
	var out struct {
		Schema       string                       `json:"schema"`
		StateDir     string                       `json:"state_dir"`
		Stop         *client.QuiescenceStopRecord `json:"stop"`
		StartedAfter *time.Time                   `json:"started_after"`
	}
	if e := json.Unmarshal(raw, &out); e != nil {
		return nil, nil, "", fmt.Errorf("last-stop: %v, %v: %s", runErr, e, raw)
	}
	if out.StateDir != "" {
		t.Fatalf("read from the store alone named a state directory: %s", raw)
	}
	return out.Stop, out.StartedAfter, out.Schema, nil
}

// afterStop is a stop while quiescent run under the stand-in.
type afterStop struct {
	d    *drill
	m    *restartAlways
	stop client.QuiescenceStop
	// web is the web view's sign-in URL, when the daemon serves one.
	web string
}

// webServes reports whether the daemon's web view answers its sign-in URL:
// it signs the browser in and sends it on to the view. Asking that, not
// whether anything listens on the port, tells the view from another
// process that was given its port since.
func (a afterStop) webServes() bool {
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := browser.Get(a.web)
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == http.StatusSeeOther && len(r.Cookies()) > 0
}

// stopUnderRestartAlways runs the stop while quiescent under the stand-in,
// with serve's --after-stop, and waits for it to settle: parked, or a
// replacement serving.
func stopUnderRestartAlways(t *testing.T, then string, extra ...string) afterStop {
	t.Helper()
	a := afterStop{d: newDrill(t)}
	a.m = superviseRestartAlways(t, a.d, append([]string{"--probe-addr", "127.0.0.1:0", "--after-stop", then}, extra...)...)
	if slices.Contains(extra, "--web") {
		a.d.until("web view serving", 20*time.Second, func() bool {
			a.web = a.d.webSignInURL()
			return a.web != "" && a.webServes()
		})
	}
	a.d.until("stopped while quiescent", 30*time.Second, func() bool {
		var err error
		a.stop, err = a.d.c.StopIfQuiescent(context.Background())
		return err == nil && a.stop.Stopped
	})
	a.d.until("the stop settled", 30*time.Second, func() bool {
		if _, body := a.probeBody("/readyz"); body == "parked\n" {
			return true
		}
		starts, _ := a.m.copies()
		_, err := a.d.c.Health(context.Background())
		return starts > 1 && err == nil
	})
	return a
}

// startedAgain says how the daemon started again by itself after its stop,
// or "" when it didn't: an Event was accepted, the store is held, or a
// start is on record after the stop.
func (a afterStop) startedAgain(t *testing.T) string {
	t.Helper()
	if _, err := a.d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: "drill.after-stop", DeliveryID: "after-stop", CorrelationKey: &client.Key{Source: "drill", ExternalID: "after-stop"}}, "after-stop"); err == nil {
		return "an Event was accepted after the stop"
	}
	stop, since, _, err := lastStopFromStore(t, a.d, "last-stop")
	switch {
	case err != nil:
		return "the store is held: " + err.Error()
	case stop == nil || !stop.StoppedAt.Equal(a.stop.Record.StoppedAt):
		return "the stop's record is gone"
	case since != nil:
		return "a start is on record after the stop"
	}
	return ""
}

// replace ends the running copy, as a node drain, an eviction or a new
// deployment does, and waits for the manager's next copy to settle: parked,
// or serving.
func (a afterStop) replace(t *testing.T) {
	t.Helper()
	before, _ := a.m.copies()
	a.m.mu.Lock()
	old := a.m.cmd
	a.m.mu.Unlock()
	a.m.end(syscall.SIGTERM)
	a.d.until("the replacement settled", 30*time.Second, func() bool {
		if starts, _ := a.m.copies(); starts <= before {
			return false
		}
		if _, body := a.probeBody("/readyz"); body == "parked\n" {
			return true
		}
		_, err := a.d.c.Health(context.Background())
		return err == nil
	})
	if !old.ProcessState.Success() {
		t.Fatalf("ended copy's exit: %v", old.ProcessState)
	}
}

// Under a manager that replaces any copy that exits, a daemon that parks
// after its stop doesn't start again until the operator releases the stop:
// not parked, and not when the manager replaces the parked copy for its own
// reasons (no Event accepted, no start on record either time). Released,
// the next copy starts. The negative control is today's exit 0 under the
// same manager, which is replaced and starts at once.
func TestStopStaysStoppedUnderARestartAlwaysManager(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	if why := stopUnderRestartAlways(t, "exit").startedAgain(t); why == "" {
		t.Fatal("negative control: exiting 0 under a restart-always manager stayed stopped")
	}
	a := stopUnderRestartAlways(t, "park", "--web", "--web-addr", "127.0.0.1:0")
	if why := a.startedAgain(t); why != "" {
		t.Fatalf("parked, the daemon started again by itself: %s", why)
	}
	if code, body := a.probeBody("/livez"); code != http.StatusOK {
		t.Fatalf("parked /livez: %d %q", code, body)
	}
	code, body := a.probeBody("/stopped")
	var parked struct {
		Schema string                       `json:"schema"`
		Stop   *client.QuiescenceStopRecord `json:"stop"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &parked) != nil || parked.Schema != "open-conduit.last-stop.v1" || parked.Stop == nil || !parked.Stop.StoppedAt.Equal(a.stop.Record.StoppedAt) {
		t.Fatalf("parked /stopped: %d %s", code, body)
	}
	// The web view went with the rest.
	if a.webServes() {
		t.Fatal("a parked daemon still serves its web view")
	}
	// Holding nothing, it leaves the store readable with no state directory,
	// and the record there says when it is next due.
	stop, _, schema, err := lastStopFromStore(t, a.d, "last-stop")
	if err != nil || schema != "open-conduit.last-stop.v1" || stop.Until == nil || !stop.Until.Equal(*a.stop.Record.Until) {
		t.Fatalf("store read while parked: %+v, %q, %v", stop, schema, err)
	}
	// The manager replaces the parked copy on its own account: the
	// replacement finds the stop in the store and parks too.
	a.replace(t)
	if starts, _ := a.m.copies(); starts != 2 {
		t.Fatalf("copies after a replacement: %d", starts)
	}
	if _, body := a.probeBody("/readyz"); body != "parked\n" {
		t.Fatalf("the replacement of a parked copy didn't park: /readyz %q", body)
	}
	if why := a.startedAgain(t); why != "" {
		t.Fatalf("replaced, the daemon started again by itself: %s", why)
	}
	// The operator releases the stop, then the next copy starts.
	if _, _, _, err = lastStopFromStore(t, a.d, "release"); err != nil {
		t.Fatal(err)
	}
	a.replace(t)
	q, err := a.d.c.Quiescence(context.Background())
	if err != nil || q.LastStop == nil || !q.LastStop.StoppedAt.Equal(a.stop.Record.StoppedAt) {
		t.Fatalf("released copy's last stop: %+v, %v", q.LastStop, err)
	}
	if _, since, _, err := lastStopFromStore(t, a.d, "last-stop"); err == nil && since == nil {
		t.Fatal("the released start isn't on record")
	}
}
