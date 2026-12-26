package integration_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
)

// The takeover drills over a real PostgreSQL server (make test-postgres runs
// them). Each daemon has a state directory of its own and reaches the server
// through a proxy of its own, its own network path, as a separate host
// would, so one host can be cut off from the server while the other isn't.

// pgTenure reads the PostgreSQL lease, whose expiry is the server's time.
const pgTenure = `SELECT owner, epoch, (extract(epoch FROM expires_at) * 1000000000)::bigint FROM instance_lease WHERE id=1`

func pgDSN(t *testing.T) *url.URL {
	t.Helper()
	dsn := os.Getenv("OPEN_CONDUIT_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to run the takeover drills against PostgreSQL (make test-postgres starts one)")
	}
	if testing.Short() {
		t.Skip("process kill drills")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// pgSchema is a fresh schema name, dropped when the test ends.
func pgSchema(t *testing.T, dsn *url.URL) string {
	t.Helper()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	schema := "oc_drill_" + hex.EncodeToString(b)
	t.Cleanup(func() {
		admin, err := sql.Open("pgx", dsn.String())
		if err != nil {
			t.Error(err)
			return
		}
		defer admin.Close()
		if _, err := admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	return schema
}

// pgLocation is the state at schema reached at addr, with app as the
// sessions' application_name, so the drill can tell whose they are.
func pgLocation(dsn *url.URL, addr, schema, app string) string {
	u := *dsn
	u.Host = addr
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("application_name", app)
	u.RawQuery = q.Encode()
	return u.String()
}

// pgProxy forwards TCP connections to the server until it is partitioned.
// Partitioned, it passes nothing in either direction and opens nothing new,
// but drops no connection: bytes sent meanwhile arrive once it heals, as TCP
// delivers them after a partition ends.
type pgProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	open   *sync.Cond
	cut    bool
}

func newPGProxy(t *testing.T, target string) *pgProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pgProxy{ln: ln, target: target}
	p.open = sync.NewCond(&p.mu)
	var conns sync.WaitGroup
	t.Cleanup(func() {
		p.heal()
		ln.Close()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() { defer conns.Done(); p.serve(c) }()
		}
	}()
	return p
}

func (p *pgProxy) addr() string { return p.ln.Addr().String() }

// pass waits while the proxy is partitioned.
func (p *pgProxy) pass() {
	p.mu.Lock()
	for p.cut {
		p.open.Wait()
	}
	p.mu.Unlock()
}

func (p *pgProxy) partition() {
	p.mu.Lock()
	p.cut = true
	p.mu.Unlock()
}

func (p *pgProxy) heal() {
	p.mu.Lock()
	p.cut = false
	p.open.Broadcast()
	p.mu.Unlock()
}

func (p *pgProxy) serve(c net.Conn) {
	defer c.Close()
	p.pass()
	s, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer s.Close()
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				p.pass()
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					_ = dst.Close()
				}
				return
			}
		}
	}
	go pipe(s, c)
	go pipe(c, s)
	<-done
}

// pgTakeover is a takeover fixture over PostgreSQL, the holder ("a") and the
// standby ("b") each on its own proxy.
type pgTakeover struct {
	*takeoverFixture
	schema                  string
	holderPath, standbyPath *pgProxy
}

func newPostgresTakeover(t *testing.T, event string) *pgTakeover {
	t.Helper()
	dsn := pgDSN(t)
	schema := pgSchema(t, dsn)
	d := newDrill(t)
	paths := map[string]*pgProxy{"a": newPGProxy(t, dsn.Host), "b": newPGProxy(t, dsn.Host)}
	f := newTakeoverWith(t, d, event, func(name string) *instanceDaemon {
		return startInstanceOn(t, d, name, "postgres", pgLocation(dsn, paths[name].addr(), schema, "drill-"+name))
	}, func() (*sql.DB, string) {
		db, err := sql.Open("pgx", pgLocation(dsn, dsn.Host, schema, "drill-reader"))
		if err != nil {
			t.Fatal(err)
		}
		return db, pgTenure
	})
	return &pgTakeover{takeoverFixture: f, schema: schema, holderPath: paths["a"], standbyPath: paths["b"]}
}

// quiet waits until neither daemon has a session on the server that could
// still commit a row: a statement running on its own, a transaction that has
// written, or one holding the writer lock every write takes first. A
// read-only transaction left open (a backup's snapshot, which the idle limit
// spares) can commit nothing, and nor can a statement blocked sending its
// results to a stopped daemon, so neither counts. If they don't go quiet it
// reports what each busy session is doing.
func (f *pgTakeover) quiet(t *testing.T) {
	t.Helper()
	const busy = `FROM pg_stat_activity a WHERE application_name IN ('drill-a','drill-b') AND state <> 'idle' AND (
		(state = 'active' AND wait_event IS DISTINCT FROM 'ClientWrite')
		OR backend_xid IS NOT NULL
		OR EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid = a.pid AND l.relation = 'writer'::regclass))`
	if eventually(45*time.Second, func() bool {
		var n int
		if err := f.db.QueryRow(`SELECT count(*) ` + busy).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 0
	}) {
		return
	}
	rows, err := f.db.Query(`SELECT application_name, pid, state, coalesce(wait_event_type, ''), coalesce(wait_event, ''), extract(epoch FROM now() - state_change)::int, left(query, 120) ` + busy)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var sessions strings.Builder
	for rows.Next() {
		var app, state, waitType, wait, query string
		var pid, secs int
		if err := rows.Scan(&app, &pid, &state, &waitType, &wait, &secs, &query); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sessions, "%s pid %d: %s for %ds, waiting %s/%s: %s\n", app, pid, state, secs, waitType, wait, query)
	}
	t.Fatalf("the daemons' sessions stayed busy on the server:\n%s", sessions.String())
}

// digest is a digest of every row in the state.
func (f *pgTakeover) digest(t *testing.T) string {
	t.Helper()
	rows, err := f.db.Query(`SELECT tablename FROM pg_tables WHERE schemaname=$1 ORDER BY tablename`, f.schema)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	var all strings.Builder
	for _, name := range tables {
		var sum string
		if err := f.db.QueryRow(`SELECT coalesce(md5(string_agg(x::text, '|' ORDER BY x::text)), '') FROM ` + f.schema + `.` + name + ` x`).Scan(&sum); err != nil {
			t.Fatal(err)
		}
		all.WriteString(name + "=" + sum + ";")
	}
	return all.String()
}

func (f *pgTakeover) stop(t *testing.T, i *instanceDaemon) {
	t.Helper()
	if err := i.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
}

func (f *pgTakeover) resume(t *testing.T, i *instanceDaemon) {
	t.Helper()
	if err := i.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
}

// superseded is the end of a drill whose holder can't reach the server and
// a successor has taken over: with an agent of each running, the successor
// stopped and nothing of either's left open on the server, the holder is let
// back (by back), and it must stop as superseded, its agent with it, and
// change no row. The successor then serves on, and its agent is the only one.
func (f *pgTakeover) superseded(t *testing.T, back func()) {
	t.Helper()
	f.awaitTwoAgents(t)
	f.stop(t, f.standby)
	f.quiet(t)
	before := f.digest(t)
	back()
	select {
	case <-f.holder.exited:
	case <-time.After(60 * time.Second):
		t.Fatal("the superseded holder kept running")
	}
	if !strings.Contains(f.holder.log(), "another instance took over this state") {
		t.Fatalf("the holder did not stop as superseded:\n%s", f.holder.log())
	}
	if after := f.digest(t); after != before {
		t.Fatalf("the superseded holder changed the state:\nbefore %s\nafter  %s", before, after)
	}
	f.resume(t, f.standby)
	f.oneAgent(t)
}

// The holder is killed with no release. The standby waits out the lease on
// the server's clock, fences the holder's Execution lease, and the attempt
// fails and retries under it.
func TestPostgresTakeoverFromKilledHolder(t *testing.T) {
	f := newPostgresTakeover(t, "drill.slow")
	if err := f.holder.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-f.holder.exited
	f.awaitTakeover(t)
	ctx := context.Background()
	var xs []client.Execution
	waitFor(t, "the attempt failing and retrying", func() bool {
		page, err := f.standby.c.Executions(ctx, url.Values{"work_id": {f.work.ID}})
		if err != nil {
			return false
		}
		xs = page.Items
		return len(xs) >= 2
	})
	for _, x := range xs {
		if x.ID == f.attempt.ID && (x.State == "running" && x.Lease.Epoch == f.attempt.Lease.Epoch || x.Lease.Owner == f.attempt.Lease.Owner) {
			t.Fatalf("the old attempt kept its lease: %+v", x)
		}
	}
	waitFor(t, "the retry parking", func() bool {
		w, err := f.standby.c.Work(ctx, f.work.ID)
		return err == nil && w.State == "waiting"
	})
}

// A holder stopped at any point, mid-transaction included, loses the lease
// to the standby once it expires: the server ends a transaction left idle,
// so the holder's locks don't hold the successor up. Woken, the holder stops
// and commits nothing.
func TestPostgresPausedHolderCommitsNothing(t *testing.T) {
	f := newPostgresTakeover(t, "drill.held")
	f.stop(t, f.holder)
	f.awaitTakeover(t)
	f.superseded(t, func() { f.resume(t, f.holder) })
}

// A holder cut off from the server by a network partition, while the
// standby still reaches it, is taken over once its lease expires by the
// server's clock. When the partition heals, the holder finds it was fenced,
// stops, and commits nothing, whatever it had in flight.
func TestPostgresPartitionedHolderIsFenced(t *testing.T) {
	f := newPostgresTakeover(t, "drill.held")
	f.holderPath.partition()
	f.awaitTakeover(t)
	f.superseded(t, f.holderPath.heal)
}

// previousRelease is the previous release's daemon, built with the
// faultinject tag and laid out as buildDaemonDir lays out this one's (make
// test-postgres builds it from the latest release tag).
func previousRelease(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("OPEN_CONDUIT_PREVIOUS_RELEASE")
	if bin == "" {
		t.Skip("set OPEN_CONDUIT_PREVIOUS_RELEASE to the previous release's daemon to run the upgrade drill (make test-postgres builds it)")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal(err)
	}
	return bin
}

// A rolling upgrade on shared PostgreSQL: the previous release holds the
// state at its record format, with an attempt running, and this binary
// waits as its standby, since it won't raise the format under a live
// holder. Once the holder dies and its lease expires, this binary takes
// over and raises the format, and the previous release is then refused
// the state rather than dropping fields it doesn't know. When no raise has
// come since the previous release, the takeover keeps the format and the
// previous release stands by on it.
func TestPostgresUpgradeFromPreviousRelease(t *testing.T) {
	previous := previousRelease(t)
	dsn := pgDSN(t)
	schema := pgSchema(t, dsn)
	d := newDrill(t)
	paths := map[string]*pgProxy{"a": newPGProxy(t, dsn.Host), "b": newPGProxy(t, dsn.Host), "c": newPGProxy(t, dsn.Host)}
	location := func(name string) string { return pgLocation(dsn, paths[name].addr(), schema, "drill-"+name) }
	f := newTakeoverWith(t, d, "drill.slow", func(name string) *instanceDaemon {
		if name == "a" {
			return startInstanceOf(t, previous, d, name, "postgres", location(name))
		}
		return startInstanceOn(t, d, name, "postgres", location(name))
	}, func() (*sql.DB, string) {
		db, err := sql.Open("pgx", pgLocation(dsn, dsn.Host, schema, "drill-reader"))
		if err != nil {
			t.Fatal(err)
		}
		return db, pgTenure
	})
	format := func() string {
		var v string
		if err := f.db.QueryRow(`SELECT value FROM metadata WHERE key='record_format'`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := format()
	if !strings.Contains(f.standby.log(), "another instance holds this state") {
		t.Fatalf("this binary did not wait for the previous release's live lease:\n%s", f.standby.log())
	}
	if err := f.holder.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-f.holder.exited
	f.awaitTakeover(t)
	after := format()
	// The previous release wrote either an older record format, which this
	// binary raises and the previous release is then refused, or the same
	// one (no raise since that release), which a takeover keeps and the
	// previous release can then stand by on, as in any rolling upgrade.
	raised := before != strconv.FormatUint(uint64(postgres.RecordFormat), 10)
	switch {
	case raised && after != strconv.FormatUint(uint64(postgres.RecordFormat), 10):
		t.Fatalf("the takeover left the record format at %s, want %d", after, postgres.RecordFormat)
	case !raised && after != before:
		t.Fatalf("the takeover changed the record format from %s to %s at the same format", before, after)
	}
	// The attempt the previous release was running is fenced and retried.
	waitFor(t, "the attempt retrying under this binary", func() bool {
		page, err := f.standby.c.Executions(context.Background(), url.Values{"work_id": {f.work.ID}})
		return err == nil && len(page.Items) >= 2
	})
	old := startInstanceOf(t, previous, d, "c", "postgres", location("c"))
	if raised {
		// The previous release is refused the newer state, and changes
		// nothing.
		select {
		case <-old.exited:
		case <-time.After(60 * time.Second):
			t.Fatal("the previous release kept running on state at a newer record format")
		}
		if !strings.Contains(old.log(), "stored records are newer than this binary writes") {
			t.Fatalf("the previous release did not refuse the newer records:\n%s", old.log())
		}
	} else {
		// At the same format the previous release waits as this binary's
		// standby.
		waitFor(t, "the previous release standing by", func() bool {
			return strings.Contains(old.log(), "another instance holds this state")
		})
	}
	if format() != after {
		t.Fatal("the previous release changed the record format")
	}
	waitFor(t, "this binary serving on", f.standby.serving)
}

// A daemon on the previous release that stopped while quiescent and parked
// is upgraded in place on shared PostgreSQL, whose record format this binary
// raises. Its `quiescence release` won't raise it and names the start that
// does. Started without --release-stop it parks and changes nothing; started
// with the flag, it raises the format, records the release and serves.
func TestPostgresUpgradeOfAParkedDaemon(t *testing.T) {
	previous := previousRelease(t)
	dsn := pgDSN(t)
	schema := pgSchema(t, dsn)
	d := newDrill(t)
	location := pgLocation(dsn, dsn.Host, schema, "drill-parked")
	park := []string{"--after-stop", "park"}
	parked := func(i *instanceDaemon) {
		t.Helper()
		waitFor(t, "the daemon parked", func() bool {
			if !strings.Contains(i.log(), "probe listener serving") {
				return false
			}
			_, body := i.probe("/readyz")
			return body == "parked"
		})
	}
	end := func(i *instanceDaemon) {
		t.Helper()
		if err := i.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		<-i.exited
		if !i.cmd.ProcessState.Success() {
			t.Fatalf("the ended daemon's exit: %v\n%s", i.cmd.ProcessState, i.log())
		}
	}

	old := startInstanceOf(t, previous, d, "a", "postgres", location, park...)
	waitFor(t, "the previous release serving", old.serving)
	var stop client.QuiescenceStop
	waitFor(t, "the previous release stopping while quiescent", func() bool {
		var err error
		stop, err = old.c.StopIfQuiescent(context.Background())
		return err == nil && stop.Stopped
	})
	parked(old)
	end(old)

	db, err := sql.Open("pgx", location)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	format := func() string {
		t.Helper()
		var v string
		if err := db.QueryRow(`SELECT value FROM metadata WHERE key='record_format'`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	current := strconv.FormatUint(uint64(postgres.RecordFormat), 10)
	before := format()
	// With no raise since the previous release, mark its state as the format
	// before, so the upgrade is always one that raises it.
	if before == current {
		before = strconv.FormatUint(uint64(postgres.RecordFormat-1), 10)
		if _, err := db.Exec(`UPDATE metadata SET value=$1 WHERE key='record_format'`, before); err != nil {
			t.Fatal(err)
		}
	}
	// quiescence runs this binary's `quiescence last-stop` or `release` with
	// the store's location alone, as a waker with no state directory does.
	quiescence := func(action string) (doc struct {
		Stop         *client.QuiescenceStopRecord `json:"stop"`
		StartedAfter *time.Time                   `json:"started_after"`
		ReleasedAt   *time.Time                   `json:"released_at"`
	}, failure string) {
		t.Helper()
		cmd := exec.Command(daemonBinary(t), "quiescence", action, "--database-backend", "postgres", "--database-location", location)
		cmd.Env = append(cmd.Environ(), "HOME="+t.TempDir())
		var errOut strings.Builder
		cmd.Stderr = &errOut
		raw, _ := cmd.Output()
		if len(raw) == 0 {
			return doc, errOut.String()
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("quiescence %s: %v: %s", action, err, raw)
		}
		return doc, ""
	}
	flag := "--release-stop " + stop.Record.Instance
	if _, failure := quiescence("release"); !strings.Contains(failure, flag) {
		t.Fatalf("the refused release doesn't name %q: %s", flag, failure)
	}

	held := startInstanceOn(t, d, "a", "postgres", location, park...)
	parked(held)
	end(held)
	if doc, failure := quiescence("last-stop"); failure != "" || doc.Stop == nil || doc.Stop.Instance != stop.Record.Instance || doc.ReleasedAt != nil || doc.StartedAfter != nil {
		t.Fatalf("last stop after a start that parked: %+v %s", doc, failure)
	}
	if got := format(); got != before {
		t.Fatalf("a start that parked changed the record format from %s to %s", before, got)
	}

	woken := startInstanceOn(t, d, "a", "postgres", location, append(park, strings.Fields(flag)...)...)
	waitFor(t, "this binary serving", woken.serving)
	waitFor(t, "this binary ready", func() bool { code, _ := woken.probe("/readyz"); return code == http.StatusOK })
	if got := format(); got != current {
		t.Fatalf("the record format is %s after the start, want %s", got, current)
	}
	if doc, failure := quiescence("last-stop"); failure != "" || doc.Stop == nil || doc.Stop.Instance != stop.Record.Instance || doc.ReleasedAt == nil || doc.StartedAfter == nil {
		t.Fatalf("last stop after the start that released it: %+v %s", doc, failure)
	}
}
