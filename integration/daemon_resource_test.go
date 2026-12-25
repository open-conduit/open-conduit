package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/protocol/examples/branches"
)

// resourceScript is a run that asks for branches of a database while it keeps
// going. Which it does is its trigger's type.
const resourceScript = `set -e
cd "$DRILL_DIR"
echo "$OS_TRIGGER_TYPE $$" >> launches
ask() { os call resource.acquire --data "$1"; }
use() { touch using; while [ ! -e release ]; do sleep 0.05; done; os outcome completed --summary done --request-id done >/dev/null; }
case "$OS_TRIGGER_TYPE" in
drill.many)
  for i in 1 2 3 4 5; do ask '{"resource":"db","access":"connect"}' > "ask-$i" 2> "ask-$i.err" & done
  wait
  ask '{"resource":"db","access":"browse"}' > browse
  if ask '{"resource":"db","access":"report"}' > denied 2>&1; then exit 9; fi
  if ask '{"resource":"cache"}' > ungranted 2>&1; then exit 9; fi
  cat ask-1
  use ;;
drill.one)
  until ask '{"resource":"db","access":"connect"}' > got 2>> got.err; do sleep 0.1; done
  use ;;
drill.slow)
  ask '{"resource":"db","access":"connect"}' > early
  os wait --type core.resource.settled --timeout 3600 --request-id wait >/dev/null ;;
core.resource.settled)
  cat "$OS_INPUT_FILE" > told
  ask '{"resource":"db","access":"connect"}' > got
  use ;;
esac
`

type resourceDrill struct {
	*drill
	service branches.Service
}

// newResourceDrill is a daemon with the example database package installed, and a
// shell binding that is granted two of its three accesses.
func newResourceDrill(t *testing.T) *resourceDrill {
	t.Helper()
	d := &resourceDrill{drill: newDrill(t)}
	d.service = branches.Service{Dir: filepath.Join(d.root, "service")}
	if err := os.Mkdir(d.service.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, _ := assemble(t, t.TempDir(), packageBinaries(t)["branches-extension"])
	if out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "extension", "install", dir, "--config", d.config).CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	var cfg map[string]any
	if err := json.Unmarshal(drillConfig(d.root, map[string]any{"retry_delays_seconds": []int{1}}), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	binding := scope["bindings"].([]any)[0].(map[string]any)
	ops := []string{"declare_outcome", "wait", "resource.acquire"}
	scope["authorization"].(map[string]any)["operations"], binding["operations"] = ops, ops
	binding["config"].(map[string]any)["command"] = resourceScript
	binding["resources"] = []any{map[string]any{"name": "db", "provider": branches.Type, "config": map[string]any{"service": d.service.Dir}, "access": []string{"connect", "browse"}}}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *resourceDrill) submitted(typ string) {
	d.t.Helper()
	if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: typ, DeliveryID: typ, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit"); err != nil {
		d.t.Fatal(err)
	}
}

func (d *resourceDrill) file(name string) string {
	raw, _ := os.ReadFile(filepath.Join(d.root, name))
	return string(raw)
}

func (d *resourceDrill) touch(name string) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(d.root, name), nil, 0o600); err != nil {
		d.t.Fatal(err)
	}
}

func (d *resourceDrill) using() {
	d.t.Helper()
	d.until("the run to have its branch", 60*time.Second, func() bool { _, err := os.Stat(filepath.Join(d.root, "using")); return err == nil })
}

// only is the one branch there is.
func (d *resourceDrill) only(when string) branches.Branch {
	d.t.Helper()
	all, err := d.service.List()
	if err != nil || len(all) != 1 {
		d.t.Fatalf("%s: the service has %d branches (%v), want 1: %+v", when, len(all), err, all)
	}
	return all[0]
}

// finish lets the run end, and its branch go with it.
func (d *resourceDrill) finish() {
	d.t.Helper()
	d.touch("release")
	d.waitState("completed")
	d.until("the branch to be removed", 60*time.Second, func() bool { n, err := d.service.Count(); return err == nil && n == 0 })
}

// results counts the records of a name by their result.
func (d *resourceDrill) results(name string) map[string]int {
	d.t.Helper()
	out := map[string]int{}
	for _, r := range d.recordsNamed(name, "") {
		out[r.Attributes["resource.result"]]++
	}
	return out
}

// answered is what a call to resource.acquire was answered with.
func (d *resourceDrill) answered(file string) (state string, handle, secrets map[string]string) {
	d.t.Helper()
	var out struct {
		Data struct {
			State           string
			Handle, Secrets map[string]string
		}
	}
	if err := json.Unmarshal([]byte(d.file(file)), &out); err != nil {
		d.t.Fatalf("%s: %v\n%s\n%s", file, err, d.file(file), d.file(file+".err"))
	}
	return out.Data.State, out.Data.Handle, out.Data.Secrets
}

// TestDaemonMakesAResourceWhileItsRunKeepsGoing: five calls at once have one
// branch made, and each is told how to reach it, in the turn that asked. An
// access of the same kind reaches the same one. One that isn't granted is
// refused, and its provider hears nothing. What is secret is scrubbed from what
// the run prints, and the branch is removed once its Work has ended.
func TestDaemonMakesAResourceWhileItsRunKeepsGoing(t *testing.T) {
	d := newResourceDrill(t)
	d.start("")
	d.submitted("drill.many")
	d.using()
	b := d.only("while the run uses it")
	for i := 1; i <= 5; i++ {
		if state, handle, secrets := d.answered("ask-" + strconv.Itoa(i)); state != "ready" || handle["branch"] != b.Name || handle["user"] != "writer" || !strings.Contains(secrets["url"], b.Password) {
			t.Errorf("call %d was answered %s %v %v, want branch %s", i, state, handle, secrets, b.Name)
		}
	}
	if state, handle, _ := d.answered("browse"); state != "ready" || handle["branch"] != b.Name || handle["user"] != "reader" {
		t.Errorf("another access to it was answered %s %v", state, handle)
	}
	if got := d.file("denied"); !strings.Contains(got, "access_denied") || !strings.Contains(got, "connect, browse") {
		t.Errorf("an access that isn't granted: %s", got)
	}
	if got := d.file("ungranted"); !strings.Contains(got, "no_resource") {
		t.Errorf("a resource that isn't granted: %s", got)
	}
	if got := strings.Count(d.file("launches"), "\n"); got != 1 {
		t.Errorf("it took %d runs, want the one that asked:\n%s", got, d.file("launches"))
	}
	d.until("the asks to be recorded", 30*time.Second, func() bool { return len(d.recordsNamed("resource.asked", "")) >= 8 })
	asked := d.results("resource.asked")
	if asked["new"] != 1 || asked["joined"]+asked["existing"] != 5 || asked["access_denied"] != 1 || asked["no_resource"] != 1 {
		t.Errorf("the asks were recorded as %v", asked)
	}
	d.finish()
	d.until("its removal to be recorded", 30*time.Second, func() bool { return d.results("resource.removed")["removed"] == 1 })
	if got := d.results("resource.settled"); got["made"] != 1 || len(got) != 1 {
		t.Errorf("the calls to make it were recorded as %v", got)
	}
	w, _ := d.work()
	published := ""
	for _, a := range d.executions(w.ID)[0].Artifacts {
		raw, err := os.ReadFile(filepath.Join(d.state, "artifacts", "objects", a.ID[:2], a.ID, "data"))
		if err != nil {
			t.Fatal(err)
		}
		published += string(raw)
	}
	if !strings.Contains(published, b.Name) || strings.Contains(published, b.Password) {
		t.Errorf("the run should publish what it printed without the branch's password: %s", published)
	}
}

// TestDaemonKilledAsAResourceIsMade: a daemon killed after it has recorded an
// ask, or after the outside system has made the branch and before anything here
// knows, comes back to exactly one, though each call to that system makes another.
func TestDaemonKilledAsAResourceIsMade(t *testing.T) {
	for _, at := range []struct {
		name, fault, service string
		left                 int
	}{
		{"before the provider is asked", "kv:after:core.instance", "", 0},
		{"after the branch is made", "", branches.FaultKill, 1},
	} {
		t.Run(at.name, func(t *testing.T) {
			d := newResourceDrill(t)
			if err := d.service.SetFault(at.service); err != nil {
				t.Fatal(err)
			}
			d.start(at.fault)
			d.submitted("drill.one")
			select {
			case <-d.exited:
			case <-time.After(60 * time.Second):
				t.Fatal("the daemon was never killed")
			}
			if ws, ok := d.cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
				t.Fatalf("the daemon ended with %v", d.cmd.ProcessState)
			}
			if n, err := d.service.Count(); err != nil || n != at.left {
				t.Fatalf("the daemon left %d branches (%v), want %d", n, err, at.left)
			}
			d.start("")
			d.using()
			b := d.only("once it recovered")
			if state, handle, _ := d.answered("got"); state != "ready" || handle["branch"] != b.Name {
				t.Errorf("the run was answered %s %v, want branch %s", state, handle, b.Name)
			}
			d.finish()
		})
	}
}

// TestDaemonTellsARunHowItsResourceWent: a call that has waited long enough is
// answered that the branch is still being made. The Work is told once it is
// ready, with an Event that wakes it, and asks again to be told how to reach it.
func TestDaemonTellsARunHowItsResourceWent(t *testing.T) {
	t.Setenv("OPEN_CONDUIT_RESOURCE_WAIT", "1ms")
	d := newResourceDrill(t)
	if err := d.service.SetFault(branches.FaultSlow); err != nil {
		t.Fatal(err)
	}
	d.start("")
	d.submitted("drill.slow")
	d.waitState("waiting")
	if state, handle, _ := d.answered("early"); state != "making" || len(handle) > 0 {
		t.Errorf("while it was being made the call was answered %s %v", state, handle)
	}
	if err := d.service.SetFault(""); err != nil {
		t.Fatal(err)
	}
	d.using()
	if got := d.file("told"); !strings.Contains(got, `"state":"ready"`) || !strings.Contains(got, `"resource":"db"`) {
		t.Errorf("the run was told %s", got)
	}
	if state, handle, _ := d.answered("got"); state != "ready" || handle["branch"] != d.only("once it is ready").Name {
		t.Errorf("the run was answered %s %v", state, handle)
	}
	d.finish()
}
