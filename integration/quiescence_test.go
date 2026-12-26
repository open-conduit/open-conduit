package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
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

// TestDaemonGoesQuietAfterAnExtensionStops runs the real daemon through
// config changes with a schedule entry, without it, and with it again (#1718):
// the change that stops the package leaves the daemon quiescent, and so does
// any later one, including after a restart, which reads back the waits the
// package's tasks left in storage.
func TestDaemonGoesQuietAfterAnExtensionStops(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	d := newDrill(t)
	ctx := context.Background()
	config := func(name string, job bool) []byte {
		var cfg map[string]any
		if err := json.Unmarshal(drillConfig(d.root, map[string]any{}), &cfg); err != nil {
			t.Fatal(err)
		}
		scope := cfg["scopes"].([]any)[0].(map[string]any)
		scope["name"] = name
		if job {
			scope["extensions"] = []any{map[string]any{"name": "jobs", "type": "schedule", "secret_names": []any{}, "config": map[string]any{
				"namespace": "schedule/drill", "scope": "drill", "jobs": []any{map[string]any{"name": "yearly", "cron": "0 5 1 1 *"}}}}}
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	apply := func(cfg []byte, key string) {
		t.Helper()
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.c.ValidateConfig(ctx, cfg)
		if err != nil || !v.Valid {
			t.Fatalf("validate: %+v %v", v, err)
		}
		if _, err := d.c.ApplyConfig(ctx, cfg, v.CandidateHash, current.Generation, key); err != nil {
			t.Fatal(err)
		}
	}
	// quiet is the daemon's answer once it is quiescent, after passes that
	// began after the call, with the schedule package running or not and each
	// of its tasks waiting if it is.
	quiet := func(when string, running bool) {
		t.Helper()
		d.settle()
		var q client.Quiescence
		var err error
		if !eventually(30*time.Second, func() bool {
			if q, err = d.c.Quiescence(ctx); err != nil || !q.Quiescent {
				return false
			}
			sleeping := 0
			for _, task := range q.PackageTasks {
				if task.Sleeping {
					sleeping++
				}
			}
			return !running || sleeping == 3
		}) {
			t.Fatalf("%s: quiescent %t, reasons %+v, package tasks %+v, %v", when, q.Quiescent, q.Reasons, q.PackageTasks, err)
		}
		if got := slices.Contains(packageProcesses(t, d.cmd.Process.Pid), "schedule"); got != running {
			t.Fatalf("%s: the schedule package runs: %t, want %t", when, got, running)
		}
	}
	if err := os.WriteFile(d.config, config("Drill", true), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	quiet("started with the entry", true)
	apply(config("Drill", false), "remove")
	quiet("the entry removed", false)
	apply(config("Renamed", false), "rename")
	quiet("the scope renamed", false)
	d.stop()
	d.start("")
	quiet("restarted", false)
	apply(config("Renamed again", false), "rename-again")
	quiet("the scope renamed after the restart", false)
	apply(config("Renamed again", true), "put-back")
	quiet("the entry put back", true)
}
