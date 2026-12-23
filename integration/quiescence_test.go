package integration_test

import (
	"context"
	"encoding/json"
	"os/exec"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// TestDaemonQuiescence runs the real daemon: idle, it answers quiescent with
// a time to be awake by and what its start cost, and the retention duty's due
// time survives a restart rather than starting again from zero.
func TestDaemonQuiescence(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	d := newDrill(t)
	d.start("")
	var q client.Quiescence
	quiet := func() bool {
		var err error
		q, err = d.c.Quiescence(context.Background())
		return err == nil && q.Quiescent && q.Startup != nil
	}
	d.until("quiescent", 30*time.Second, quiet)
	if q.Until == nil || q.Next == "" || !q.Until.After(time.Now()) {
		t.Fatalf("quiescent with no time to wake: %+v", q)
	}
	if q.Startup.FirstPassMS < q.Startup.ListeningMS {
		t.Fatalf("startup: %+v", q.Startup)
	}
	retention := func() time.Time {
		for _, o := range q.Obligations {
			if o.Duty == "retention" {
				return o.Due
			}
		}
		t.Fatalf("no retention obligation: %+v", q.Obligations)
		return time.Time{}
	}
	due := retention()
	began := q.Startup.At
	d.stop()
	d.start("")
	d.until("quiescent after restart", 30*time.Second, func() bool { return quiet() && q.Startup.At.After(began) })
	if got := retention(); !got.Equal(due) {
		t.Fatalf("retention due %v after a restart, was %v", got, due)
	}
}

// TestDaemonStopsWhileQuiescent runs the real daemon: asked to stop while
// quiescent, it exits 0, and its record of when it is next due reads offline
// and survives into the next start's answer.
func TestDaemonStopsWhileQuiescent(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	d := newDrill(t)
	d.start("")
	var out client.QuiescenceStop
	var stopErr error
	if !eventually(30*time.Second, func() bool {
		out, stopErr = d.c.StopIfQuiescent(context.Background())
		return stopErr == nil && out.Stopped
	}) {
		answer, _ := json.Marshal(out.Quiescence)
		t.Fatalf("timed out waiting for stopped while quiescent; the last answer was %s, %v\n%s", answer, stopErr, d.describe())
	}
	if out.Record == nil || out.Record.Until == nil || out.Quiescence.Until == nil || !out.Record.Until.Equal(*out.Quiescence.Until) {
		t.Fatalf("stop answer: %+v", out)
	}
	select {
	case <-d.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("daemon kept running after it stopped while quiescent")
	}
	if !d.cmd.ProcessState.Success() {
		t.Fatalf("exit after the stop: %v", d.cmd.ProcessState)
	}
	cmd := exec.Command(daemonBinary(t), "--data-dir", d.state, "quiescence", "last-stop")
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("quiescence last-stop: %v: %s", err, raw)
	}
	var offline struct {
		Stop         *client.QuiescenceStopRecord `json:"stop"`
		StartedAfter *time.Time                   `json:"started_after"`
	}
	if err = json.Unmarshal(raw, &offline); err != nil {
		t.Fatalf("last-stop output %s: %v", raw, err)
	}
	if r := offline.Stop; r == nil || r.Until == nil || !r.Until.Equal(*out.Record.Until) || offline.StartedAfter != nil {
		t.Fatalf("offline record %s, want until %v", raw, out.Record.Until)
	}
	d.start("")
	var q client.Quiescence
	d.until("answer after restart", 30*time.Second, func() bool {
		q, err = d.c.Quiescence(context.Background())
		return err == nil
	})
	if q.LastStop == nil || !q.LastStop.StoppedAt.Equal(out.Record.StoppedAt) {
		t.Fatalf("restarted answer's last stop %+v, want %+v", q.LastStop, out.Record)
	}
	// Killed now, the start still outdates the record.
	d.kill()
	if raw, err = exec.Command(daemonBinary(t), "--data-dir", d.state, "quiescence", "last-stop").Output(); err == nil {
		t.Fatalf("last-stop after a later start exited 0: %s", raw)
	}
	offline.Stop, offline.StartedAfter = nil, nil
	if err = json.Unmarshal(raw, &offline); err != nil || offline.StartedAfter == nil {
		t.Fatalf("last-stop after a later start: %s, %v", raw, err)
	}
}
