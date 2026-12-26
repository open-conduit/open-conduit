package integration_test

// Takeover drills for a run off the host (#953): the shell executor's
// segment runs in the ssh provider's run on a fake remote, served by a
// third-party package (testdata/offhost) through the public contract. The
// holder's host goes, with its daemon, its run wrapper and its helper's
// ssh connection; the run, on the remote, goes on. The successor, on a
// state directory of its own, proves the pinned run alive, gives it a
// helper of its own, and the run reaches the successor's toolbelt through
// the forward that helper makes, with the token the successor issued, and
// its result lands under the successor once. The control: a run the
// provider can't prove (gone from the remote) is fenced and retried.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/ssh"
)

var (
	offhostOnce sync.Once
	offhostBins map[string]string
	offhostErr  error
)

// offhostBinaries builds the drill's package and its fake ssh client.
func offhostBinaries(t *testing.T) map[string]string {
	t.Helper()
	if err := buildOffhostBinaries(); err != nil {
		t.Fatal(err)
	}
	return offhostBins
}

// buildOffhostBinaries builds them on first use.
func buildOffhostBinaries() error {
	offhostOnce.Do(func() {
		builds := []struct{ out, pkg string }{{"offhost-extension", "./integration/testdata/offhost"}, {"fakessh", "./integration/testdata/fakessh"}}
		dir, err := sharedBuild("offhost-bin", []string{"race=" + strconv.FormatBool(raceEnabled)}, func(dir string) error {
			for _, b := range builds {
				args := []string{"build", "-o", filepath.Join(dir, b.out)}
				if raceEnabled && b.out == "offhost-extension" {
					args = append(args, "-race")
				}
				cmd := exec.Command("go", append(args, b.pkg)...)
				cmd.Dir = ".."
				if out, err := cmd.CombinedOutput(); err != nil {
					return fmt.Errorf("build %s: %v\n%s", b.out, err, out)
				}
			}
			return nil
		})
		if err != nil {
			offhostErr = err
			return
		}
		offhostBins = map[string]string{}
		for _, b := range builds {
			offhostBins[b.out] = filepath.Join(dir, b.out)
		}
	})
	return offhostErr
}

// offhostScript is the binding's command, run on the remote. The remote
// holds every path under its root, R, so the run names its toolbelt
// socket, token file and output directory there, as a run on a real
// remote names the same paths without a prefix. It counts its starts,
// waits for its release, empties its run directory, then reaches the toolbelt
// and leaves an output.
const offhostScript = `set -e
R=$DRILL_ROOT
echo "$OS_EXECUTION_ID" >> "$R/starts"
printf '%s' "${OS_ENDPOINT#unix://}" > "$R/endpoint"
: > "$R/started"
while [ ! -e "$R/release" ]; do sleep 0.05; done
export OS_ENDPOINT="unix://$R${OS_ENDPOINT#unix://}" OS_TOKEN_FILE="$R$OS_TOKEN_FILE"
RUN=${OS_OUTPUT_DIR%/outputs}
` + drillEmpty + `
os outcome completed --summary "carried on off the host" --request-id done >/dev/null
mkdir -p "$R$OS_OUTPUT_DIR"
printf 'from the remote' > "$R$OS_OUTPUT_DIR/carried.txt"
`

// drillEmpty has a run on the fake remote empty the remote's copy of its run
// directory, $RUN, which the remote holds under its root. An argument names it
// there already, and a variable as a run on a real remote would.
const drillEmpty = `RUN=$R${RUN#"$R"}; { echo "had=$(ls -A "$RUN" | tr '\n' ' ')"; ` + emptyRun + `; } > "$R/left"`

// emptied checks the run did, and had something there to remove.
func (o *offhostDrill) emptied(t *testing.T) {
	t.Helper()
	left, _ := os.ReadFile(filepath.Join(o.root, "left"))
	if had, now, ok := strings.Cut(string(left), "\n"); !ok || had == "had=" || now != "left=\n" {
		t.Fatalf("the run's directory on the remote: %q, want it emptied", left)
	}
}

// offhostDrill is a holder running one attempt on the fake remote and a
// standby waiting behind it, over the shared stand-in.
type offhostDrill struct {
	d               *drill
	machine, root   string
	holder, standby *instanceDaemon
	work            client.Work
	attempt         client.Execution
	shared          string
}

// offhostBinding is the drill's binding for the remote it names: the
// shell executor running offhostScript when nil.
type offhostBinding func(o *offhostDrill, container map[string]any) map[string]any

func newOffhostDrill(t *testing.T, binding offhostBinding) *offhostDrill {
	t.Helper()
	return newOffhostDrillOn(t, binding, false)
}

// newOffhostDrillOn is newOffhostDrill, with the daemons' artifacts in one
// store both reach when shareArtifacts is set, and each on its own disk
// otherwise.
func newOffhostDrillOn(t *testing.T, binding offhostBinding, shareArtifacts bool) *offhostDrill {
	t.Helper()
	bins := offhostBinaries(t)
	d := newDrill(t)
	o := &offhostDrill{d: d, machine: filepath.Join(d.root, "m"), shared: filepath.Join(d.root, "shared.db")}
	o.root = filepath.Join(o.machine, "root")
	bin := filepath.Join(o.machine, "bin")
	for _, dir := range []string{o.root, filepath.Join(o.machine, "home"), bin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(bins["fakessh"])
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(bin, "ssh"), string(raw), 0o700)
	if _, err := exec.LookPath("setsid"); err != nil {
		// macOS has no setsid(1); the remote's is util-linux's.
		writeFile(t, filepath.Join(bin, "setsid"), `#!/bin/sh
exec perl -e 'use POSIX qw(setsid); setsid() or die "setsid: $!"; exec @ARGV or die "exec: $!"' "$@"
`, 0o700)
	}
	key := make([]byte, 51)
	_, _ = rand.Read(key)
	s := ssh.Settings{Host: "runner.test", User: "oc", Port: 22, HostKey: "ssh-ed25519 " + base64.StdEncoding.EncodeToString(key), Network: ssh.NetworkHost}
	digest, err := ssh.HostKeyDigest(s.HostKey)
	if err != nil {
		t.Fatal(err)
	}
	container := map[string]any{"provider": "offhost", "config": map[string]any{"image": s.Host + "@sha256:" + digest, "provider": s}}
	b := map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": []string{"read_context", "declare_outcome", "wait"}, "secret_names": []any{},
		"config": map[string]any{"command": offhostScript, "env": map[string]string{"DRILL_ROOT": o.root}}, "container": container}
	if binding != nil {
		b = binding(o, container)
	}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1, 1}}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": []string{"read_context", "declare_outcome", "wait"}, "read_scopes": []any{}},
			"bindings":      []any{b},
			"routes":        []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"secret_refs":   map[string]any{},
		}},
	})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	dir, _ := assemble(t, t.TempDir(), bins["offhost-extension"])
	if out, err := exec.Command(daemonBinary(t), "--data-dir", filepath.Join(d.root, "a"), "extension", "install", dir, "--config", d.config).CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	// Each host names the same remote to its copy of the package.
	machine, _ := json.Marshal(map[string]string{"root": o.root, "ssh": filepath.Join(bin, "ssh")})
	for _, host := range []string{"a", "b"} {
		writeFile(t, filepath.Join(d.root, host, "containers", "offhost", "machine.json"), string(machine), 0o600)
	}

	if shareArtifacts {
		d.artifacts = filepath.Join(d.root, "shared-artifacts")
	}
	o.holder = startInstance(t, d, "a", o.shared)
	waitFor(t, "the holder serving", o.holder.serving)
	ctx := context.Background()
	if _, err := o.holder.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "drill.offhost", DeliveryID: "offhost-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-offhost-1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the run starting on the remote", func() bool {
		_, err := os.Stat(filepath.Join(o.root, "started"))
		return err == nil
	})
	page, err := o.holder.c.Works(ctx, url.Values{"scope_id": {"drill"}})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("works: %+v %v", page.Items, err)
	}
	o.work = page.Items[0]
	xs, err := o.holder.c.Executions(ctx, url.Values{"work_id": {o.work.ID}})
	if err != nil || len(xs.Items) != 1 || xs.Items[0].State != "running" {
		t.Fatalf("executions: %+v %v", xs.Items, err)
	}
	o.attempt = xs.Items[0]
	o.standby = startInstance(t, d, "b", o.shared)
	waitFor(t, "the second daemon waiting as a standby", func() bool {
		return strings.Contains(o.standby.log(), "another instance holds this state")
	})
	return o
}

// loseHolder takes the holder's host away: its daemon, and every process
// it ran (the run's wrapper, the helper and its ssh connection to the
// remote), but not what runs on the remote.
func (o *offhostDrill) loseHolder(t *testing.T) {
	t.Helper()
	if err := o.holder.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-o.holder.exited
	// The remote's processes name the holder's paths under its root: they
	// aren't the holder's.
	if err := reapUnder(o.holder.state, o.machine); err != nil {
		t.Fatal(err)
	}
	pids, _ := os.ReadDir(filepath.Join(o.machine, "pids"))
	for _, p := range pids {
		if pid, err := strconv.Atoi(p.Name()); err == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	waitFor(t, "the holder's ssh connections gone", func() bool {
		left, _ := os.ReadDir(filepath.Join(o.machine, "pids"))
		for _, p := range left {
			if pid, err := strconv.Atoi(p.Name()); err == nil && syscall.Kill(pid, 0) == nil {
				return false
			}
		}
		return true
	})
}

// executions are the Work's attempts as the successor reports them.
func (o *offhostDrill) executions(t *testing.T) []client.Execution {
	t.Helper()
	page, err := o.standby.c.Executions(context.Background(), url.Values{"work_id": {o.work.ID}})
	if err != nil {
		return nil
	}
	return page.Items
}

func TestDaemonTakeoverAdoptsARunOffTheHost(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	o := newOffhostDrill(t, nil)
	o.loseHolder(t)
	waitFor(t, "the standby serving", o.standby.serving)
	ctx := context.Background()
	// The successor adopts the attempt under a new epoch, the run still
	// waiting for its release on the remote.
	waitFor(t, "the successor adopting the attempt", func() bool {
		xs := o.executions(t)
		return len(xs) == 1 && xs[0].ID == o.attempt.ID && xs[0].State == "running" && xs[0].Lease.Epoch != o.attempt.Lease.Epoch && xs[0].Lease.Owner != o.attempt.Lease.Owner
	})
	// The attempt is adopted before the successor's helper has made its
	// forward, and until it has the run's toolbelt path on the remote
	// reaches nothing (the old helper's forward went with its host): the
	// run is released once it reaches the successor's.
	endpoint, err := os.ReadFile(filepath.Join(o.root, "endpoint"))
	if err != nil || len(endpoint) == 0 {
		t.Fatalf("the run's toolbelt path: %q %v", endpoint, err)
	}
	waitFor(t, "the successor's forward serving the run's toolbelt path", func() bool {
		c, err := net.Dial("unix", o.root+string(endpoint))
		if err != nil {
			return false
		}
		c.Close()
		return true
	})
	writeFile(t, filepath.Join(o.root, "release"), "", 0o600)
	var x client.Execution
	waitFor(t, "the attempt completing under the successor", func() bool {
		xs := o.executions(t)
		if len(xs) != 1 {
			t.Fatalf("the attempt was retried: %+v", xs)
		}
		x = xs[0]
		return x.State != "running"
	})
	if x.State != "completed" || x.Outcome == nil || x.Outcome.Summary != "carried on off the host" {
		t.Fatalf("the attempt ended %s %+v, want completed with the outcome the run declared through the successor's toolbelt", x.State, x.Outcome)
	}
	if starts, _ := os.ReadFile(filepath.Join(o.root, "starts")); strings.Count(string(starts), o.attempt.ID) != 1 {
		t.Fatalf("the run started %q, want once", starts)
	}
	o.emptied(t)
	var carried string
	for _, a := range x.Artifacts {
		var b strings.Builder
		if err := o.standby.c.ArtifactContent(ctx, a.ID, "", &b); err == nil && b.String() == "from the remote" {
			carried = a.ID
		}
	}
	if carried == "" {
		t.Fatalf("the run's output didn't come back to the successor: %+v", x.Artifacts)
	}
	// What the run wrote came back to the successor's state directory, not
	// the old host's.
	if matches, _ := filepath.Glob(filepath.Join(o.holder.state, "executors", "shell", "runs", "*", "*", "outputs", "carried.txt")); len(matches) > 0 {
		t.Fatalf("the output came back to the old host's paths: %v", matches)
	}
	if matches, _ := filepath.Glob(filepath.Join(o.standby.state, "executors", "shell", "runs", "*", "*", "outputs", "carried.txt")); len(matches) != 1 {
		t.Fatalf("the successor's run directory has %v", matches)
	}
	// The successor's own helper carried the run: its recovered segment
	// reattached to the pinned container.
	run, err := o.standby.c.Run(ctx, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	reattached := false
	for _, g := range run.Segments {
		for _, p := range g.Launch {
			reattached = reattached || g.Recovered && p.Name == "container reattach" && p.Outcome == "ok"
		}
	}
	if !reattached {
		t.Fatalf("no recovered segment reattached: %+v", run.Segments)
	}
	w, err := o.standby.c.Work(ctx, o.work.ID)
	if err != nil || w.State != "completed" {
		t.Fatalf("work %+v %v", w, err)
	}
}

// A holder that was only paused leaves a run off its host alone when it wakes:
// the successor has reattached to it, and it finishes there, started once.
func TestDaemonPausedHolderLeavesARunOffTheHost(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	o := newOffhostDrill(t, nil)
	(&takeoverFixture{d: o.d}).pauseIdle(t, o.holder)
	waitFor(t, "the standby serving", o.standby.serving)
	waitFor(t, "the successor adopting the attempt", func() bool {
		xs := o.executions(t)
		return len(xs) == 1 && xs[0].ID == o.attempt.ID && xs[0].State == "running" && xs[0].Lease.Owner != "" && xs[0].Lease.Owner != o.attempt.Lease.Owner
	})
	if err := o.holder.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-o.holder.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the superseded holder kept running")
	}
	if log := o.holder.log(); !strings.Contains(log, "left a run off this host") || strings.Contains(log, "stopped a run on this host") {
		t.Fatalf("the superseded holder's log:\n%s", log)
	}
	writeFile(t, filepath.Join(o.root, "release"), "", 0o600)
	var x client.Execution
	waitFor(t, "the attempt completing under the successor", func() bool {
		xs := o.executions(t)
		if len(xs) != 1 {
			t.Fatalf("the attempt was retried: %+v", xs)
		}
		x = xs[0]
		return x.State != "running"
	})
	if x.State != "completed" {
		t.Fatalf("the attempt ended %s %+v, want completed", x.State, x.Outcome)
	}
	if starts, _ := os.ReadFile(filepath.Join(o.root, "starts")); strings.Count(string(starts), o.attempt.ID) != 1 {
		t.Fatalf("the run started %q, want once", starts)
	}
}

// The control: a run the provider can't prove alive (gone from the remote
// with the host) is not adopted. The successor fences it and the attempt
// is retried, as on any host.
func TestDaemonTakeoverRetriesAnOffHostRunItCantProve(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	o := newOffhostDrill(t, nil)
	o.loseHolder(t)
	// The remote loses the run too: its stub killed and its records gone.
	if err := reapUnder(filepath.Join(o.machine, "home")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(o.machine, "home", ".open-conduit", "runs")); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(o.root, "started"))
	waitFor(t, "the standby serving", o.standby.serving)
	var xs []client.Execution
	waitFor(t, "the attempt failing and retrying", func() bool {
		xs = o.executions(t)
		return len(xs) >= 2
	})
	for _, x := range xs {
		if x.ID == o.attempt.ID && (x.State == "running" || x.State == "completed") {
			t.Fatalf("the unproved attempt was adopted: %+v", x)
		}
	}
	waitFor(t, "the retry running on the remote", func() bool {
		_, err := os.Stat(filepath.Join(o.root, "started"))
		return err == nil
	})
}
