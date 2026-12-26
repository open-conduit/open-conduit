package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// takeoverTTL is the instance lease in the drill: long enough that a loaded
// machine still renews it, short enough to wait out.
const takeoverTTL = 3 * time.Second

// instanceDaemon is one real `serve` process on a state directory of its own
// over the drill's shared database, as a separate host would be.
type instanceDaemon struct {
	t      *testing.T
	state  string
	logs   string
	cmd    *exec.Cmd
	exited chan struct{}
	c      *client.Client
	// tokenDir is the state directory whose operator token the drill uses
	// for this daemon: the first instance's, which stays valid across a
	// takeover because its credential is in the shared database.
	tokenDir string
	// passFile is where this daemon publishes its completed loop passes.
	passFile string
}

func startInstance(t *testing.T, d *drill, name, shared string, flags ...string) *instanceDaemon {
	t.Helper()
	return startInstanceOn(t, d, name, "faultinject-shared", shared, flags...)
}

// startInstanceOn is startInstance on the shared backend and location named.
func startInstanceOn(t *testing.T, d *drill, name, backend, shared string, flags ...string) *instanceDaemon {
	t.Helper()
	return startInstanceOf(t, daemonBinary(t), d, name, backend, shared, flags...)
}

// startInstanceOf is startInstanceOn with the daemon binary bin: the
// previous release's, say.
func startInstanceOf(t *testing.T, bin string, d *drill, name, backend, shared string, flags ...string) *instanceDaemon {
	t.Helper()
	state := filepath.Join(d.root, name)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	stores := map[string]any{"backend": backend, "location": shared}
	if d.artifacts != "" {
		stores["artifacts"] = map[string]string{"backend": "faultinject-shared", "location": d.artifacts}
	}
	choice, _ := json.Marshal(stores)
	if err := os.WriteFile(filepath.Join(state, "storage.json"), choice, 0o600); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(d.root, name+".log")
	out, err := os.Create(logs)
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--data-dir", state, "serve", "--config", d.config, "--poll-interval", "50ms", "--lease-duration", drillLease.String(), "--probe-addr", "127.0.0.1:0", "--webhook-addr", "127.0.0.1:0"}, flags...)
	cmd := exec.Command(bin, args...)
	passes := filepath.Join(d.root, name+".passes")
	cmd.Env = append(os.Environ(), "OPEN_CONDUIT_INSTANCE_TTL="+takeoverTTL.String(), "OPEN_CONDUIT_PASS_FILE="+passes)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	i := &instanceDaemon{t: t, state: state, logs: logs, passFile: passes, cmd: cmd, exited: make(chan struct{}), tokenDir: filepath.Join(d.root, "a")}
	go func() { _ = cmd.Wait(); out.Close(); close(i.exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGCONT)
		_ = cmd.Process.Signal(syscall.SIGKILL)
		<-i.exited
		if t.Failed() {
			b, _ := os.ReadFile(logs)
			t.Logf("%s log:\n%s", name, b)
		}
	})
	return i
}

func (i *instanceDaemon) log() string {
	b, _ := os.ReadFile(i.logs)
	return string(b)
}

// serving reports whether the management API answers.
func (i *instanceDaemon) serving() bool {
	if i.c == nil {
		f, err := client.ReadTokenFile(filepath.Join(i.tokenDir, "private", "operator.token"))
		if err != nil {
			return false
		}
		if i.c, err = client.New("unix://"+filepath.Join(i.state, "management.sock"), f.Token); err != nil {
			return false
		}
	}
	_, err := i.c.Health(context.Background())
	return err == nil
}

// probe answers a probe path on the address this daemon logged.
func (i *instanceDaemon) probe(path string) (int, string) {
	i.t.Helper()
	m := regexp.MustCompile(`probe listener serving" address=(\S+)`).FindStringSubmatch(i.log())
	if m == nil {
		i.t.Fatalf("no probe listener in the log:\n%s", i.log())
	}
	r, err := http.Get("http://" + m[1] + path)
	if err != nil {
		i.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, strings.TrimSpace(string(b))
}

// settle waits for full loop passes that began after the call, so what the
// daemon would do with the state at the call has been done.
func (i *instanceDaemon) settle() {
	i.t.Helper()
	count := func() int {
		b, err := os.ReadFile(i.passFile)
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		return n
	}
	target := count() + 1 + settlePasses
	waitFor(i.t, "the daemon's loop passes", func() bool { return count() >= target })
}

// tenure is the instance lease as the shared database records it.
type tenure struct {
	owner   string
	epoch   int64
	expires int64
}

// sqliteTenure reads the stand-in's lease, whose expiry is in nanoseconds.
const sqliteTenure = `SELECT owner, epoch, expires_at FROM instance_lease WHERE id=1`

func readTenure(t *testing.T, db *sql.DB) tenure {
	t.Helper()
	return readTenureWith(t, db, sqliteTenure)
}

// readTenureWith reads the lease with query, which gives its owner, epoch and
// expiry in Unix nanoseconds.
func readTenureWith(t *testing.T, db *sql.DB, query string) tenure {
	t.Helper()
	var r tenure
	var expires sql.NullInt64
	if err := db.QueryRow(query).Scan(&r.owner, &r.epoch, &expires); err != nil {
		t.Fatal(err)
	}
	r.expires = expires.Int64
	return r
}

// takeoverFixture has a holder running one in-flight attempt, a standby
// waiting behind it, and a read connection on the shared database.
type takeoverFixture struct {
	d               *drill
	holder, standby *instanceDaemon
	db              *sql.DB
	work            client.Work
	attempt         client.Execution
	before          tenure
	// agent is the attempt's process on the holder's host.
	agent int
	// tenureSQL reads the lease from db; empty is the stand-in's.
	tenureSQL string
}

func (f *takeoverFixture) tenure(t *testing.T) tenure {
	t.Helper()
	if f.tenureSQL == "" {
		return readTenure(t, f.db)
	}
	return readTenureWith(t, f.db, f.tenureSQL)
}

// newTakeover runs the attempt event asks for: drill.slow, whose retry parks,
// or drill.held, whose retry runs too.
func newTakeover(t *testing.T, event string) *takeoverFixture {
	t.Helper()
	d := newDrill(t)
	shared := filepath.Join(d.root, "shared.db")
	return newTakeoverWith(t, d, event, func(name string) *instanceDaemon { return startInstance(t, d, name, shared) }, func() (*sql.DB, string) {
		db, err := sql.Open("sqlite", "file:"+shared+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		return db, ""
	})
}

// newTakeoverWith is newTakeover over the shared state start puts each named
// daemon on, read through the connection open returns once the holder has
// made the state, with the query that reads its lease (empty for the
// stand-in's).
func newTakeoverWith(t *testing.T, d *drill, event string, start func(name string) *instanceDaemon, open func() (*sql.DB, string)) *takeoverFixture {
	t.Helper()
	holder := start("a")
	waitFor(t, "the holder serving", holder.serving)
	if _, err := holder.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: event, DeliveryID: "takeover-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-takeover-1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the attempt running", func() bool { return len(agents(t, d)) == 1 })
	page, err := holder.c.Works(context.Background(), url.Values{"scope_id": {"drill"}})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("works: %+v %v", page.Items, err)
	}
	xs, err := holder.c.Executions(context.Background(), url.Values{"work_id": {page.Items[0].ID}})
	if err != nil || len(xs.Items) != 1 || xs.Items[0].State != "running" {
		t.Fatalf("executions: %+v %v", xs.Items, err)
	}
	db, tenureSQL := open()
	t.Cleanup(func() { db.Close() })
	standby := start("b")
	waitFor(t, "the second daemon waiting as a standby", func() bool {
		return strings.Contains(standby.log(), "another instance holds this state")
	})
	if standby.serving() {
		t.Fatal("the standby served while the holder's lease was live")
	}
	if code, body := standby.probe("/livez"); code != http.StatusOK {
		t.Fatalf("standby /livez: %d %q", code, body)
	}
	if code, body := standby.probe("/readyz"); code != http.StatusServiceUnavailable || body != "standby" {
		t.Fatalf("standby /readyz: %d %q", code, body)
	}
	if strings.Contains(standby.log(), "webhook listener serving") {
		t.Fatal("the standby opened the webhook listener while the holder's lease was live")
	}
	f := &takeoverFixture{d: d, holder: holder, standby: standby, db: db, work: page.Items[0], attempt: xs.Items[0], agent: agents(t, d)[0], tenureSQL: tenureSQL}
	f.before = f.tenure(t)
	return f
}

// agents are the processes the drill's long-running attempts have been, in the
// order they started.
func agents(t *testing.T, d *drill) []int {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(d.root, "pids"))
	var pids []int
	for _, line := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(line)
		if err != nil {
			t.Fatalf("the drill's processes: %q", b)
		}
		pids = append(pids, pid)
	}
	return pids
}

// agentRunning reports whether pid is a process that hasn't exited.
func agentRunning(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// awaitTwoAgents waits for the successor's retry to run beside the old
// holder's agent, which nothing has told to stop: the overlap that ends when
// the old holder learns it was superseded.
func (f *takeoverFixture) awaitTwoAgents(t *testing.T) {
	t.Helper()
	waitFor(t, "the successor's agent running", func() bool { return len(agents(t, f.d)) == 2 })
	if !agentRunning(f.agent) {
		t.Fatal("the old holder's agent was gone before the old holder came back, so the drill shows nothing")
	}
}

// oneAgent checks, once the old holder has exited, that its agent went before
// it did and that the successor's is the one process left for the Work, which
// it then finishes.
func (f *takeoverFixture) oneAgent(t *testing.T) {
	t.Helper()
	if agentRunning(f.agent) {
		t.Fatalf("the superseded holder left its agent, process %d, running:\n%s", f.agent, f.holder.log())
	}
	if left, err := procsUnder(f.holder.state); err != nil || len(left) != 0 {
		t.Fatalf("the superseded holder left processes %+v (%v)", left, err)
	}
	if log := f.holder.log(); !strings.Contains(log, "stopped a run on this host") || !strings.Contains(log, f.attempt.ID) {
		t.Fatalf("the holder didn't log the run it stopped:\n%s", log)
	}
	if pids := agents(t, f.d); len(pids) != 2 || !agentRunning(pids[1]) {
		t.Fatalf("processes %v, want the successor's the only one running", pids)
	}
	waitFor(t, "the successor serving again", f.standby.serving)
	f.standby.settle()
	if pids := agents(t, f.d); len(pids) != 2 || !agentRunning(pids[1]) {
		t.Fatalf("processes %v, want the successor's still the only one", pids)
	}
	writeFile(t, filepath.Join(f.d.root, "release"), "", 0o600)
	waitFor(t, "the successor's attempt carrying the Work on", func() bool {
		w, err := f.standby.c.Work(context.Background(), f.work.ID)
		return err == nil && (w.State == "waiting" || w.State == "completed")
	})
	xs, err := f.standby.c.Executions(context.Background(), url.Values{"work_id": {f.work.ID}})
	if err != nil || len(xs.Items) != 2 {
		t.Fatalf("attempts %+v (%v), want the old holder's and its one retry", xs.Items, err)
	}
}

// awaitTakeover watches the lease and fails if it changes hands before the
// expiry the old holder last wrote. The old holder must already be unable to
// renew. A successor's acquire precedes the observation, so observing the new
// epoch before the expiry proves an early takeover.
func (f *takeoverFixture) awaitTakeover(t *testing.T) tenure {
	t.Helper()
	last := f.tenure(t)
	if last.epoch != f.before.epoch {
		t.Fatalf("the lease moved before the holder stopped: %+v -> %+v", f.before, last)
	}
	var now tenure
	waitFor(t, "the standby acquiring the lease", func() bool {
		now = f.tenure(t)
		if now.epoch == last.epoch {
			return false
		}
		if at := time.Now().UnixNano(); at < last.expires {
			t.Fatalf("the standby took over %s before the lease expired", time.Duration(last.expires-at))
		}
		return true
	})
	if now.epoch <= last.epoch || now.owner == last.owner {
		t.Fatalf("takeover: %+v -> %+v", last, now)
	}
	waitFor(t, "the standby serving", f.standby.serving)
	waitFor(t, "the successor ready", func() bool {
		code, _ := f.standby.probe("/readyz")
		return code == http.StatusOK
	})
	if !strings.Contains(f.standby.log(), "webhook listener serving") {
		t.Fatal("the successor did not open the webhook listener")
	}
	return now
}

// The holder is killed with no release. The standby waits out the lease, fences
// the holder's Execution lease, and the attempt fails and retries under it.
func TestDaemonTakeoverFromKilledHolder(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	f := newTakeover(t, "drill.slow")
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
		if x.ID == f.attempt.ID {
			if x.State == "running" && x.Lease.Epoch == f.attempt.Lease.Epoch {
				t.Fatalf("the old attempt kept its lease: %+v", x)
			}
			if x.Lease.Owner == f.attempt.Lease.Owner {
				t.Fatalf("the old holder still owns the attempt: %+v", x.Lease)
			}
		}
	}
	waitFor(t, "the retry parking", func() bool {
		w, err := f.standby.c.Work(ctx, f.work.ID)
		return err == nil && w.State == "waiting"
	})
}

// A successor on another host has none of its predecessor's disk. It ends up
// with its own working token, without revoking the one the operator already
// holds, and a further takeover retires it rather than piling up credentials.
func TestDaemonSuccessorHasAWorkingToken(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	f := newTakeover(t, "drill.slow")
	ctx := context.Background()
	token := func(name string) client.TokenFile {
		t.Helper()
		file, err := client.ReadTokenFile(filepath.Join(f.d.root, name, "private", "operator.token"))
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	first := token("a")
	if _, err := os.Stat(filepath.Join(f.standby.state, "private", "operator.token")); !os.IsNotExist(err) {
		t.Fatalf("a standby wrote a token before it held the lease: %v", err)
	}
	if err := f.holder.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-f.holder.exited
	f.awaitTakeover(t)
	second := token("b")
	if second.TokenID == first.TokenID {
		t.Fatal("the successor reused its predecessor's credential")
	}
	socket := "unix://" + filepath.Join(f.standby.state, "management.sock")
	works := func(file client.TokenFile) error {
		c, err := client.New(socket, file.Token)
		if err != nil {
			return err
		}
		_, err = c.Works(ctx, url.Values{"scope_id": {"drill"}})
		return err
	}
	if err := works(second); err != nil {
		t.Fatalf("the successor's own token: %v", err)
	}
	if err := works(first); err != nil {
		t.Fatalf("the takeover revoked the token the operator held: %v", err)
	}

	third := startInstance(t, f.d, "c", filepath.Join(f.d.root, "shared.db"))
	waitFor(t, "the third daemon waiting as a standby", func() bool {
		return strings.Contains(third.log(), "another instance holds this state")
	})
	if err := f.standby.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-f.standby.exited
	waitFor(t, "the third daemon serving", third.serving)
	socket = "unix://" + filepath.Join(third.state, "management.sock")
	if err := works(token("c")); err != nil {
		t.Fatalf("the third instance's own token: %v", err)
	}
	if err := works(first); err != nil {
		t.Fatalf("a second takeover revoked the first token: %v", err)
	}
	if err := works(second); err == nil {
		t.Fatal("the previous takeover's credential still authenticates")
	}
}

// A drain is the operator's hold on the state, so it outlives a takeover. The
// successor starts nothing until it is ended, and doesn't ask anyone to prove
// the old holder stopped, because the lease already has.
func TestDaemonDrainSurvivesTakeover(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	d := newDrill(t)
	shared := filepath.Join(d.root, "shared.db")
	holder := startInstance(t, d, "a", shared)
	waitFor(t, "the holder serving", holder.serving)
	ctx := context.Background()
	if _, err := holder.c.BeginDrain(ctx, "before a takeover"); err != nil {
		t.Fatal(err)
	}
	standby := startInstance(t, d, "b", shared)
	waitFor(t, "the second daemon waiting as a standby", func() bool {
		return strings.Contains(standby.log(), "another instance holds this state")
	})
	if err := holder.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-holder.exited
	waitFor(t, "the standby serving", standby.serving)
	status, err := standby.c.DrainStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Draining || status.Reason != "before a takeover" {
		t.Fatalf("the drain after the takeover: %+v", status)
	}
	log := standby.log()
	if !strings.Contains(log, "no attempt starts until you run") || strings.Contains(log, "moved here") {
		t.Fatalf("the successor's start log:\n%s", log)
	}
	if _, err := standby.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "drill.event", DeliveryID: "drained-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-drained-1"); err != nil {
		t.Fatal(err)
	}
	var work client.Work
	waitFor(t, "the Event routed to Work", func() bool {
		page, err := standby.c.Works(ctx, url.Values{"scope_id": {"drill"}})
		if err != nil || len(page.Items) != 1 {
			return false
		}
		work = page.Items[0]
		return true
	})
	standby.settle()
	xs, err := standby.c.Executions(ctx, url.Values{"work_id": {work.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(xs.Items) != 0 {
		t.Fatalf("a drained successor started attempts: %+v", xs.Items)
	}
	if _, err := standby.c.EndDrain(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the Work running once the drain ended", func() bool {
		w, err := standby.c.Work(ctx, work.ID)
		return err == nil && w.State == "waiting"
	})
}

// A list cursor the holder issued still works on its successor, which has none
// of the holder's disk.
func TestDaemonCursorSurvivesTakeover(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	d := newDrill(t)
	shared := filepath.Join(d.root, "shared.db")
	holder := startInstance(t, d, "a", shared)
	waitFor(t, "the holder serving", holder.serving)
	ctx := context.Background()
	if _, err := holder.c.BeginDrain(ctx, "keep the Work still"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		if _, err := holder.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "drill.event", DeliveryID: "cursor-" + id, CorrelationKey: &client.Key{Source: "drill", ExternalID: id}}, "submit-cursor-"+id); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "both Events routed to Work", func() bool {
		page, err := holder.c.Works(ctx, url.Values{"scope_id": {"drill"}})
		return err == nil && len(page.Items) == 2
	})
	first, err := holder.c.Works(ctx, url.Values{"scope_id": {"drill"}, "limit": {"1"}})
	if err != nil || len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatalf("the first page: %+v %v", first, err)
	}
	standby := startInstance(t, d, "b", shared)
	waitFor(t, "the second daemon waiting as a standby", func() bool {
		return strings.Contains(standby.log(), "another instance holds this state")
	})
	if err := holder.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-holder.exited
	waitFor(t, "the standby serving", standby.serving)
	second, err := standby.c.Works(ctx, url.Values{"scope_id": {"drill"}, "limit": {"1"}, "cursor": {first.NextCursor}})
	if err != nil {
		t.Fatalf("the holder's cursor on its successor: %v", err)
	}
	if len(second.Items) != 1 || second.Items[0].ID == first.Items[0].ID {
		t.Fatalf("the second page: %+v after %+v", second.Items, first.Items)
	}
	// The drill's artifacts are in the default file store, on one host's disk.
	report, err := standby.c.Doctor(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range report.Checks {
		if c.Name == "artifact_reach" {
			if c.Status != "warn" || c.Code != "artifacts_on_this_host" {
				t.Fatalf("doctor's artifact_reach: %+v", c)
			}
			return
		}
	}
	t.Fatalf("doctor has no artifact_reach check on shared state: %+v", report.Checks)
}

// The policy is on each host. A daemon without it is refused as it starts, even
// as a standby, so it can't change the state or be relied on; a host with
// the same one does, and running without it takes an operator naming that.
func TestDaemonTakeoverKeepsThePolicy(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	d := newDrill(t)
	shared := filepath.Join(d.root, "shared.db")
	policy := filepath.Join(d.root, "policy.json")
	if err := os.WriteFile(policy, []byte(`{"version":1,"limits":{"concurrency":64}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	enforced := func(i *instanceDaemon) bool {
		t.Helper()
		report, err := i.c.Doctor(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range report.Checks {
			if c.Name == "policy" {
				return true
			}
		}
		return false
	}
	kill := func(i *instanceDaemon) {
		t.Helper()
		if err := i.cmd.Process.Signal(syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		<-i.exited
	}
	t.Setenv("OPEN_CONDUIT_POLICY", policy)
	holder := startInstance(t, d, "a", shared)
	waitFor(t, "the holder serving", holder.serving)
	if !enforced(holder) {
		t.Fatal("the holder doesn't enforce its policy")
	}

	t.Setenv("OPEN_CONDUIT_POLICY", "")
	without := startInstance(t, d, "b", shared)
	select {
	case <-without.exited:
	case <-time.After(30 * time.Second):
		t.Fatalf("a standby without the policy kept running:\n%s", without.log())
	}
	if !holder.serving() {
		t.Fatal("refusing the standby disturbed the holder")
	}
	kill(holder)
	if log := without.log(); !strings.Contains(log, "differs from the one this shared state last ran under") || strings.Contains(log, "open-conduit serving") {
		t.Fatalf("the refused successor's log:\n%s", log)
	}

	t.Setenv("OPEN_CONDUIT_POLICY", policy)
	same := startInstance(t, d, "c", shared)
	waitFor(t, "a successor with the same policy serving", same.serving)
	if !enforced(same) {
		t.Fatal("the successor doesn't enforce the policy")
	}
	kill(same)

	t.Setenv("OPEN_CONDUIT_POLICY", "")
	accepted := startInstance(t, d, "e", shared, "--accept-policy", "none")
	waitFor(t, "an accepted change serving", accepted.serving)
	if enforced(accepted) {
		t.Fatal("a daemon accepted to run without a policy reports one")
	}
}

// dataVersion changes when any other connection commits to the database.
func dataVersion(t *testing.T, c *sql.Conn) int64 {
	t.Helper()
	var v int64
	if err := c.QueryRowContext(context.Background(), `PRAGMA data_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// pauseIdle stops i between write transactions. SQLite's write lock is a file
// lock that a stopped process keeps, which a database server would time out,
// so a daemon stopped inside a transaction would block everyone else.
func (f *takeoverFixture) pauseIdle(t *testing.T, i *instanceDaemon) {
	t.Helper()
	writer, err := sql.Open("sqlite", "file:"+filepath.Join(f.d.root, "shared.db")+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	waitFor(t, "a daemon paused between transactions", func() bool {
		if err := i.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		// The signal is asynchronous: probe only once it has landed.
		waitUntil(t, "the process stopping", func() bool {
			out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(i.cmd.Process.Pid)).Output()
			return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "T")
		})
		if _, err := writer.Exec(`BEGIN IMMEDIATE; ROLLBACK`); err != nil {
			_ = i.cmd.Process.Signal(syscall.SIGCONT)
			return false
		}
		return true
	})
}

// A paused holder that wakes after the takeover commits nothing, and stops its
// agent, which ran on beside the successor's, before it exits. The successor is
// paused too, between transactions, so any commit in that window can only be
// the old holder's.
func TestDaemonPausedHolderCommitsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	f := newTakeover(t, "drill.held")
	f.pauseIdle(t, f.holder)
	f.awaitTakeover(t)
	f.awaitTwoAgents(t)

	ctx := context.Background()
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The detector's control: it sees the successor's own commits.
	seen := dataVersion(t, conn)
	waitFor(t, "a commit by the successor", func() bool { return dataVersion(t, conn) != seen })

	f.pauseIdle(t, f.standby)
	before := dataVersion(t, conn)
	if err := f.holder.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.holder.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the superseded holder kept running")
	}
	if !strings.Contains(f.holder.log(), "another instance took over this state") {
		t.Fatalf("the holder did not stop as superseded:\n%s", f.holder.log())
	}
	if after := dataVersion(t, conn); after != before {
		t.Fatalf("the superseded holder committed: data_version %d -> %d", before, after)
	}
	if err := f.standby.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	f.oneAgent(t)
}
