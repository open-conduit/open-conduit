//go:build loadtest

package integration_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// TestLoadPostgresDaemons is what many idle daemons cost one PostgreSQL
// server they share, each with a schema of its own and a standby beside it,
// as a managed server hosting many small installations would run them: the
// sessions each holds, the lease renewals and transactions the server
// answers a second, and the server's CPU. The daemons run with the
// release's instance lease and loop timings, not the drills' shortened
// ones. Each holder also has an event archive on the server, in a schema
// of its own, so its pool is counted beside the store's.
//
// After the idle window comes a busy one: Events arrive at every holder at
// OC_LOAD_BUSY_RATE a second, each running a shell job that finishes at
// once, while a reader lists each holder's Events and Work every 2 s as the
// TUI does (an Event read is answered across the live log and the
// archive). The busy window gives the sessions under work and each holder's
// write transactions' wait for the writer and hold of it.
//
// OC_LOAD_DAEMONS sizes the runs, OC_LOAD_DURATION each window, and
// OC_LOAD_PG_CONTAINER names the server's docker container, whose cgroup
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
	rate := loadEnv(t, "OC_LOAD_BUSY_RATE", 1)[0]
	var rows, busyRows, txRows [][]string
	for _, n := range loadEnv(t, "OC_LOAD_DAEMONS", 10, 25) {
		d := newDrill(t)
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		run := "oc-load-" + hex.EncodeToString(b)
		var holders, standbys []*instanceDaemon
		var schemas, archives []string
		for i := range n {
			schema, archive := pgSchema(t, dsn), pgSchema(t, dsn)
			schemas, archives = append(schemas, schema), append(archives, archive)
			holders = append(holders, startLoadInstance(t, d, fmt.Sprintf("h%d", i),
				pgLocation(dsn, dsn.Host, schema, fmt.Sprintf("%s-h%d", run, i)),
				pgLocation(dsn, dsn.Host, archive, fmt.Sprintf("%s-ah%d", run, i))))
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
			standbys = append(standbys, startLoadInstance(t, d, fmt.Sprintf("s%d", i),
				pgLocation(dsn, dsn.Host, schema, fmt.Sprintf("%s-s%d", run, i)),
				pgLocation(dsn, dsn.Host, archives[i], fmt.Sprintf("%s-as%d", run, i))))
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
		idle := sampleSessions(t, admin, run, window)
		after := pgCounters(t, admin, container, schemas)
		elapsed := after.at.Sub(before.at).Seconds()
		cpu := "not measured"
		if container != "" {
			cpu = fmt.Sprintf("%.1f%%", 100*float64(after.cpuMicros-before.cpuMicros)/(elapsed*1e6))
		}
		rows = append(rows, []string{
			strconv.Itoa(n), strconv.Itoa(n),
			fmt.Sprintf("%d–%d", idle.holderMin, idle.holderMax), fmt.Sprintf("%.2f", float64(idle.holderMax)/float64(n)),
			strconv.Itoa(idle.archiveMax),
			strconv.Itoa(idle.standbyMax),
			fmt.Sprintf("%.1f", float64(after.renewals-before.renewals)/elapsed),
			fmt.Sprintf("%.1f", float64(after.xacts-before.xacts)/elapsed),
			cpu,
		})
		busy, txs := busyWindow(t, admin, container, run, schemas, holders, rate, window)
		busyRows = append(busyRows, append([]string{strconv.Itoa(n), strconv.Itoa(rate)}, busy...))
		txRows = append(txRows, append([]string{strconv.Itoa(n), strconv.Itoa(rate)}, txs...))
		for _, i := range append(standbys, holders...) {
			stopLoadInstance(i)
		}
	}
	report.table([]string{"Holders", "Standbys", "Holders' sessions", "Per holder (most)", "Archives' sessions (most)", "Standbys' sessions (most)", "Lease writes/s", "Transactions/s", "Server CPU"}, rows)
	report.note("Idle: sampled each second over the window, after every daemon has served or begun waiting and the start's connections have passed the idle limit. Holders' sessions are their stores'; an archive's are counted apart. Lease writes are the updates to every schema's instance_lease row (renewals, and a standby's refused attempt writes none). Transactions are the database's commits and rollbacks, the harness's own sampling included. Server CPU is the server container's cgroup CPU time over the window, as a share of one CPU.")
	report.table([]string{"Holders", "Events/s each", "Events accepted/s", "Holders' sessions", "Per holder (most)", "Archives' sessions", "Per archive (most)", "Standbys' sessions (most)", "Transactions/s", "Server CPU"}, busyRows)
	report.note("Busy: Events submitted to every holder at the rate shown, each opening a Work whose shell job finishes at once, with each holder's Events and Work listed every 2 s, sampled each second over the window. Events accepted is across every holder.")
	report.table([]string{"Holders", "Events/s each", "Write transactions since start (all holders)", "Wait median (median holder)", "Wait p95 (worst holder)", "Wait longest", "Hold median (median holder)", "Hold p95 (worst holder)", "Hold longest"}, txRows)
	report.note("Each holder's doctor `transactions` check at the end of the busy window: the latest 600 of its write transactions, from asking for a connection to holding the writer (wait) and from there to commit or rollback (hold), as `open_conduit.storage.transaction.wait` and `.hold` record them.")
}

// startLoadInstance is a daemon on its own state directory at location,
// with the release's timings.
// An archive location, when given, is the daemon's event archive.
func startLoadInstance(t *testing.T, d *drill, name, location string, archive ...string) *instanceDaemon {
	t.Helper()
	state := filepath.Join(d.root, name)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	choice := fmt.Sprintf(`{"backend":"postgres","location":%s}`, strconv.Quote(location))
	if len(archive) > 0 {
		choice = fmt.Sprintf(`{"backend":"postgres","location":%s,"archive":{"backend":"postgres","location":%s}}`, strconv.Quote(location), strconv.Quote(archive[0]))
	}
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

// sessionSpread is what one window's samples saw of each kind of session.
type sessionSpread struct {
	holderMin, holderMax, holderEach    int
	archiveMin, archiveMax, archiveEach int
	standbyMax                          int
}

// sampleSessions samples the server's sessions each second for window: the
// holders' stores' (run-hN), their archives' (run-ahN) and the standbys'
// (run-sN and run-asN), in total and the most any one holder or archive held.
func sampleSessions(t *testing.T, db *sql.DB, run string, window time.Duration) sessionSpread {
	t.Helper()
	sp := sessionSpread{holderMin: -1, archiveMin: -1}
	end := time.Now().Add(window)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for time.Now().Before(end) {
		<-tick.C
		var holders, archives, standbys int
		for app, n := range pgSessionsBy(t, db, run+"-%") {
			kind := strings.TrimPrefix(app, run+"-")
			switch {
			case strings.HasPrefix(kind, "h"):
				holders += n
				sp.holderEach = max(sp.holderEach, n)
			case strings.HasPrefix(kind, "ah"):
				archives += n
				sp.archiveEach = max(sp.archiveEach, n)
			default:
				standbys += n
			}
		}
		if sp.holderMin < 0 || holders < sp.holderMin {
			sp.holderMin = holders
		}
		if sp.archiveMin < 0 || archives < sp.archiveMin {
			sp.archiveMin = archives
		}
		sp.holderMax, sp.archiveMax, sp.standbyMax = max(sp.holderMax, holders), max(sp.archiveMax, archives), max(sp.standbyMax, standbys)
	}
	return sp
}

// pgSessionsBy counts the server's sessions whose application_name is like
// pattern, by name.
func pgSessionsBy(t *testing.T, db *sql.DB, pattern string) map[string]int {
	t.Helper()
	rows, err := db.Query(`SELECT application_name, count(*) FROM pg_stat_activity WHERE application_name LIKE $1 GROUP BY 1`, pattern)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var app string
		var n int
		if err = rows.Scan(&app, &n); err != nil {
			t.Fatal(err)
		}
		out[app] = n
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// busyWindow submits Events to every holder at rate a second for window,
// with a reader on each listing its Events and Work every 2 s, and samples
// the server meanwhile. It returns the busy table's row from Events
// accepted/s on, and the transactions table's from its write transactions
// on, read once every holder's Work has finished.
func busyWindow(t *testing.T, admin *sql.DB, container, run string, schemas []string, holders []*instanceDaemon, rate int, window time.Duration) (busy, txs []string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var accepted, refused atomic.Int64
	var wg sync.WaitGroup
	before := pgCounters(t, admin, container, schemas)
	for hi, h := range holders {
		wg.Add(2)
		go func() {
			defer wg.Done()
			tick := time.NewTicker(time.Second / time.Duration(rate))
			defer tick.Stop()
			for i := 0; ; i++ {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				id := fmt.Sprintf("%s-busy-%d-%d", run, hi, i)
				// A submission cut off by the window's end is neither.
				if _, err := h.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "load.busy", DeliveryID: id, CorrelationKey: &client.Key{Source: "load", ExternalID: id}}, id); err == nil {
					accepted.Add(1)
				} else if ctx.Err() == nil {
					refused.Add(1)
				}
			}
		}()
		go func() {
			defer wg.Done()
			tick := time.NewTicker(2 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				_, _ = h.c.Events(ctx, url.Values{"scope_id": {"drill"}, "limit": {"50"}})
				_, _ = h.c.Works(ctx, url.Values{"scope_id": {"drill"}, "limit": {"50"}})
			}
		}()
	}
	sp := sampleSessions(t, admin, run, window)
	after := pgCounters(t, admin, container, schemas)
	cancel()
	wg.Wait()
	if refused.Load() > 0 {
		t.Fatalf("%d submissions refused in the busy window", refused.Load())
	}
	elapsed := after.at.Sub(before.at).Seconds()
	cpu := "not measured"
	if container != "" {
		cpu = fmt.Sprintf("%.1f%%", 100*float64(after.cpuMicros-before.cpuMicros)/(elapsed*1e6))
	}
	n := len(holders)
	busy = []string{
		fmt.Sprintf("%.1f", float64(accepted.Load())/elapsed),
		fmt.Sprintf("%d–%d", sp.holderMin, sp.holderMax), strconv.Itoa(sp.holderEach),
		fmt.Sprintf("%d–%d", sp.archiveMin, sp.archiveMax), strconv.Itoa(sp.archiveEach),
		strconv.Itoa(sp.standbyMax),
		fmt.Sprintf("%.1f", float64(after.xacts-before.xacts)/elapsed),
		cpu,
	}
	if !eventually(5*time.Minute, func() bool {
		for _, h := range holders {
			page, err := h.c.Works(context.Background(), url.Values{"scope_id": {"drill"}, "state": {"ready,running,waiting"}, "limit": {"1"}})
			if err != nil || len(page.Items) > 0 {
				return false
			}
		}
		return true
	}) {
		t.Fatalf("the busy window's Work did not finish on all %d holders", n)
	}
	var total int64
	var waitMed, waitP95, waitMax, holdMed, holdP95, holdMax []time.Duration
	for _, h := range holders {
		r, err := h.c.Doctor(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		c := check(r, "transactions")
		var shown, all int64
		if _, err = fmt.Sscanf(c.Detail, "latest %d of %d write transactions", &shown, &all); err != nil {
			t.Fatalf("transactions check: %q: %v", c.Detail, err)
		}
		total += all
		for _, item := range c.Items {
			kind, spread, _ := strings.Cut(item, ": ")
			med, p95, longest := parseSpread(t, spread)
			if kind == "wait" {
				waitMed, waitP95, waitMax = append(waitMed, med), append(waitP95, p95), append(waitMax, longest)
			} else {
				holdMed, holdP95, holdMax = append(holdMed, med), append(holdP95, p95), append(holdMax, longest)
			}
		}
	}
	median := func(ds []time.Duration) string { slices.Sort(ds); return roundLatency(ds[len(ds)/2]) }
	most := func(ds []time.Duration) string { return roundLatency(slices.Max(ds)) }
	txs = []string{strconv.FormatInt(total, 10), median(waitMed), most(waitP95), most(waitMax), median(holdMed), most(holdP95), most(holdMax)}
	return busy, txs
}

// parseSpread reads the doctor's "median X, p95 Y, longest Z".
func parseSpread(t *testing.T, s string) (median, p95, longest time.Duration) {
	t.Helper()
	var parts [3]time.Duration
	for i, f := range strings.Split(s, ", ") {
		_, v, ok := strings.Cut(f, " ")
		d, err := time.ParseDuration(v)
		if !ok || err != nil || i > 2 {
			t.Fatalf("transactions spread %q", s)
		}
		parts[i] = d
	}
	return parts[0], parts[1], parts[2]
}
