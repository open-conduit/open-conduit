//go:build loadtest

package integration_test

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLoadPostgresDaemons is what many idle daemons cost one PostgreSQL
// server they share, each with a schema of its own and a standby beside it,
// as a managed server hosting many small installations would run them: the
// sessions each holds, the lease renewals and transactions the server
// answers a second, and the server's CPU. The daemons run with the
// release's instance lease and loop timings, not the drills' shortened
// ones. OC_LOAD_DAEMONS sizes the runs, OC_LOAD_DURATION the idle window,
// and OC_LOAD_PG_CONTAINER names the server's docker container, whose cgroup
// gives its CPU (make load-postgres sets it).
func TestLoadPostgresDaemons(t *testing.T) {
	dsn := pgDSN(t)
	report := newLoadReport(t, "Daemons sharing one PostgreSQL server")
	window := loadDuration(t, "OC_LOAD_DURATION", time.Minute)
	// Long enough for every connection a start used to pass the store's
	// idle limit (30s) and the pool's cleaner to close it.
	settle := loadDuration(t, "OC_LOAD_SETTLE", 75*time.Second)
	container := os.Getenv("OC_LOAD_PG_CONTAINER")
	admin, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	admin.SetMaxOpenConns(1)
	var rows [][]string
	for _, n := range loadEnv(t, "OC_LOAD_DAEMONS", 10, 25) {
		d := newDrill(t)
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		run := "oc-load-" + hex.EncodeToString(b)
		var holders, standbys []*instanceDaemon
		var schemas []string
		for i := range n {
			schema := pgSchema(t, dsn)
			schemas = append(schemas, schema)
			holders = append(holders, startLoadInstance(t, d, fmt.Sprintf("h%d", i), pgLocation(dsn, dsn.Host, schema, fmt.Sprintf("%s-h%d", run, i))))
		}
		if !eventually(3*time.Minute, func() bool {
			for _, h := range holders {
				if !h.serving() {
					return false
				}
			}
			return true
		}) {
			t.Fatalf("%d holders did not all serve", n)
		}
		for i, schema := range schemas {
			standbys = append(standbys, startLoadInstance(t, d, fmt.Sprintf("s%d", i), pgLocation(dsn, dsn.Host, schema, fmt.Sprintf("%s-s%d", run, i))))
		}
		if !eventually(3*time.Minute, func() bool {
			for _, s := range standbys {
				if !strings.Contains(s.log(), "another instance holds this state") {
					return false
				}
			}
			return true
		}) {
			t.Fatalf("%d standbys did not all wait", n)
		}
		settled := time.NewTimer(settle)
		<-settled.C
		before := pgCounters(t, admin, container, schemas)
		var holderMin, holderMax, standbyMax int
		holderMin = -1
		end := time.Now().Add(window)
		tick := time.NewTicker(time.Second)
		for time.Now().Before(end) {
			<-tick.C
			h, s := pgSessions(t, admin, run+"-h%"), pgSessions(t, admin, run+"-s%")
			if holderMin < 0 || h < holderMin {
				holderMin = h
			}
			holderMax, standbyMax = max(holderMax, h), max(standbyMax, s)
		}
		tick.Stop()
		after := pgCounters(t, admin, container, schemas)
		elapsed := after.at.Sub(before.at).Seconds()
		cpu := "not measured"
		if container != "" {
			cpu = fmt.Sprintf("%.1f%%", 100*float64(after.cpuMicros-before.cpuMicros)/(elapsed*1e6))
		}
		rows = append(rows, []string{
			strconv.Itoa(n), strconv.Itoa(n),
			fmt.Sprintf("%d–%d", holderMin, holderMax), fmt.Sprintf("%.2f", float64(holderMax)/float64(n)),
			strconv.Itoa(standbyMax),
			fmt.Sprintf("%.1f", float64(after.renewals-before.renewals)/elapsed),
			fmt.Sprintf("%.1f", float64(after.xacts-before.xacts)/elapsed),
			cpu,
		})
		for _, i := range append(standbys, holders...) {
			stopLoadInstance(i)
		}
	}
	report.table([]string{"Holders", "Standbys", "Holders' sessions", "Per holder (most)", "Standbys' sessions (most)", "Lease writes/s", "Transactions/s", "Server CPU"}, rows)
	report.note("Sampled each second over the idle window, after every daemon has served or begun waiting and the start's connections have passed the idle limit. Lease writes are the updates to every schema's instance_lease row (renewals, and a standby's refused attempt writes none). Transactions are the database's commits and rollbacks, the harness's own sampling included. Server CPU is the server container's cgroup CPU time over the window, as a share of one CPU.")
}

// startLoadInstance is a daemon on its own state directory at location,
// with the release's timings.
func startLoadInstance(t *testing.T, d *drill, name, location string) *instanceDaemon {
	t.Helper()
	state := filepath.Join(d.root, name)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	choice := fmt.Sprintf(`{"backend":"postgres","location":%s}`, strconv.Quote(location))
	if err := os.WriteFile(filepath.Join(state, "storage.json"), []byte(choice), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(d.root, name+".log")
	out, err := os.Create(logs)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(daemonBinary(t), "--data-dir", state, "serve", "--config", d.config, "--probe-addr", "127.0.0.1:0", "--webhook-addr", "127.0.0.1:0")
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	i := &instanceDaemon{t: t, state: state, logs: logs, cmd: cmd, exited: make(chan struct{}), tokenDir: state}
	go func() { _ = cmd.Wait(); out.Close(); close(i.exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGKILL)
		<-i.exited
	})
	return i
}

// stopLoadInstance stops a daemon gracefully, so a holder releases its lease.
func stopLoadInstance(i *instanceDaemon) {
	_ = i.cmd.Process.Signal(syscall.SIGTERM)
	<-i.exited
}

// pgSessions counts the server's sessions whose application_name is like
// pattern.
func pgSessions(t *testing.T, db *sql.DB, pattern string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE $1`, pattern).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// pgSample is the server's cumulative counters at one moment.
type pgSample struct {
	at              time.Time
	renewals, xacts int64
	cpuMicros       int64
}

func pgCounters(t *testing.T, db *sql.DB, container string, schemas []string) pgSample {
	t.Helper()
	// Each session reports its statistics within a second or so of
	// going idle, which the window's length makes small.
	s := pgSample{at: time.Now()}
	if err := db.QueryRow(`SELECT coalesce(sum(n_tup_upd), 0)::bigint FROM pg_stat_user_tables WHERE relname='instance_lease' AND schemaname = ANY($1)`, schemas).Scan(&s.renewals); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT (xact_commit + xact_rollback)::bigint FROM pg_stat_database WHERE datname = current_database()`).Scan(&s.xacts); err != nil {
		t.Fatal(err)
	}
	if container != "" {
		out, err := exec.Command("docker", "exec", container, "cat", "/sys/fs/cgroup/cpu.stat").Output()
		if err != nil {
			t.Fatalf("reading the server's CPU: %v", err)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
				s.cpuMicros, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			}
		}
	}
	return s
}
