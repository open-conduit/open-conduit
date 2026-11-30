package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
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

// freeAddr is a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func probeBody(addr, path string) (int, string) {
	r, err := http.Get("http://" + addr + path)
	if err != nil {
		return 0, ""
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

// lastStopFromStore is `quiescence last-stop` with the store's location
// alone, as a waker with no state directory runs it.
func lastStopFromStore(t *testing.T, d *drill) (stop *client.QuiescenceStopRecord, startedAfter *time.Time, schema string, err error) {
	t.Helper()
	cmd := exec.Command(daemonBinary(t), "quiescence", "last-stop", "--database-location", filepath.Join(d.state, "conduit.db"))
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
	d      *drill
	m      *restartAlways
	probes string
	stop   client.QuiescenceStop
}

// stopUnderRestartAlways runs the stop while quiescent under the stand-in,
// with serve's --after-stop, and waits for it to settle: parked, or a
// replacement serving.
func stopUnderRestartAlways(t *testing.T, then string) afterStop {
	t.Helper()
	a := afterStop{d: newDrill(t), probes: freeAddr(t)}
	a.m = superviseRestartAlways(t, a.d, "--probe-addr", a.probes, "--after-stop", then)
	a.d.until("stopped while quiescent", 30*time.Second, func() bool {
		var err error
		a.stop, err = a.d.c.StopIfQuiescent(context.Background())
		return err == nil && a.stop.Stopped
	})
	a.d.until("the stop settled", 30*time.Second, func() bool {
		if _, body := probeBody(a.probes, "/readyz"); body == "parked\n" {
			return true
		}
		starts, _ := a.m.copies()
		_, err := a.d.c.Health(context.Background())
		return starts > 1 && err == nil
	})
	return a
}

// startedAgain says how the daemon started again by itself after its stop,
// or "" when it didn't: the manager started another copy, an Event was
// accepted, or a start is on record after the stop.
func (a afterStop) startedAgain(t *testing.T) string {
	t.Helper()
	if starts, _ := a.m.copies(); starts > 1 {
		return fmt.Sprintf("the manager started copy %d", starts)
	}
	if _, err := a.d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: "drill.after-stop", DeliveryID: "after-stop", CorrelationKey: &client.Key{Source: "drill", ExternalID: "after-stop"}}, "after-stop"); err == nil {
		return "an Event was accepted after the stop"
	}
	stop, since, _, err := lastStopFromStore(t, a.d)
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

// Under a manager that replaces any copy that exits, a daemon that parks
// after its stop is not started again until the operator ends it: no second
// copy, no Event accepted, no start on record. Ended, it exits 0 and the
// manager's replacement starts. The negative control is today's exit 0
// under the same manager, which is replaced at once.
func TestStopStaysStoppedUnderARestartAlwaysManager(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	if why := stopUnderRestartAlways(t, "exit").startedAgain(t); why == "" {
		t.Fatal("negative control: exiting 0 under a restart-always manager stayed stopped")
	}
	a := stopUnderRestartAlways(t, "park")
	if why := a.startedAgain(t); why != "" {
		t.Fatalf("parked, the daemon started again by itself: %s", why)
	}
	if code, body := probeBody(a.probes, "/livez"); code != http.StatusOK {
		t.Fatalf("parked /livez: %d %q", code, body)
	}
	code, body := probeBody(a.probes, "/stopped")
	var parked struct {
		Schema string                       `json:"schema"`
		Stop   *client.QuiescenceStopRecord `json:"stop"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &parked) != nil || parked.Schema != "open-conduit.last-stop.v1" || parked.Stop == nil || !parked.Stop.StoppedAt.Equal(a.stop.Record.StoppedAt) {
		t.Fatalf("parked /stopped: %d %s", code, body)
	}
	// Holding nothing, it leaves the store readable with no state directory,
	// and the record there says when it is next due.
	stop, _, schema, err := lastStopFromStore(t, a.d)
	if err != nil || schema != "open-conduit.last-stop.v1" || stop.Until == nil || !stop.Until.Equal(*a.stop.Record.Until) {
		t.Fatalf("store read while parked: %+v, %q, %v", stop, schema, err)
	}
	// The operator starts it: a restart ends the parked copy, which exits
	// 0, and the manager's replacement starts.
	a.m.mu.Lock()
	parkedCopy := a.m.cmd
	a.m.mu.Unlock()
	a.m.end(syscall.SIGTERM)
	a.d.until("replacement serving", 30*time.Second, func() bool {
		starts, _ := a.m.copies()
		_, err := a.d.c.Health(context.Background())
		return starts == 2 && err == nil
	})
	if !parkedCopy.ProcessState.Success() {
		t.Fatalf("parked copy's exit: %v", parkedCopy.ProcessState)
	}
	q, err := a.d.c.Quiescence(context.Background())
	if err != nil || q.LastStop == nil || !q.LastStop.StoppedAt.Equal(a.stop.Record.StoppedAt) {
		t.Fatalf("replacement's last stop: %+v, %v", q.LastStop, err)
	}
}
