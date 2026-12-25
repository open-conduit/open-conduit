package codex_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/codex"
)

// machine is a container whose run outlives its wrapper, on a machine of
// its own that keeps the run directory at the path it was launched with.
// Launch stands for a host lost once its turn was recorded: it keeps the
// launch and refuses, so nothing ran on that host. Reattach gives a
// recovered segment a wrapper that runs the launch there, whose output is the
// run's. Where older is set, the run is one an older version launched: what
// stands for its driver leaves its events and last message in the run
// directory, and the wrapper brings them back to the one it is given, as a
// provider's copy back does.
type machine struct {
	fakeBroker
	refuse error
	older  bool
	runs   []string
}

func (b *machine) Launch(_ context.Context, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.needs, b.launches = append(b.needs, n), append(b.launches, l)
	return extension.SandboxPlan{}, &extension.NoCapacityError{Reason: "the host went"}
}

func (b *machine) Adopt(context.Context, bool) (extension.ContainerExit, error) {
	return extension.ContainerExit{}, errors.New("the container runs without its wrapper")
}

func (b *machine) Reattach(_ context.Context, run string) (extension.SandboxPlan, error) {
	if b.refuse != nil {
		return extension.SandboxPlan{}, b.refuse
	}
	b.runs = append(b.runs, run)
	_, l := b.last()
	script := `exec "$@"`
	if b.older {
		script = `"$@" > "$LAUNCHED/events.jsonl"; c=$?
printf '%s' '{"state":"review","summary":"turn 1","handoff":"note 1","report":""}' > "$LAUNCHED/last.json"
for f in events.jsonl last.json; do cp "$LAUNCHED/$f" "$HERE/$f"; done
exit $c`
	}
	argv := append(append([]string{"/bin/sh", "-c", script, "wrapper", "env"}, l.Secrets...), l.Argv...)
	return extension.SandboxPlan{Argv: argv, Env: append(append([]string{}, l.Env...), "LAUNCHED="+l.RunDir, "HERE="+run), Signals: extension.SandboxTerm}, nil
}

// TestRecoverReattachesOffTheHost (#1016): a turn launched in a container
// from another host's state directory has no run directory here. With a
// container that outlives its wrapper it carries on under a wrapper this
// host starts, from the turn its recovery metadata kept in the shared
// store, finishes from what the run wrote, and the Work's thread is this
// host's from then on, so its next turn resumes it. The controls: no
// container, a broker that can't reattach, metadata without the turn and a
// host that lost the lease are each not adoptable, with nothing left
// behind.
func TestRecoverReattachesOffTheHost(t *testing.T) {
	for name, older := range map[string]bool{"launched by this version": false, "launched by an older version": true} {
		t.Run(name, func(t *testing.T) { reattachOffTheHost(t, older) })
	}
}

func reattachOffTheHost(t *testing.T, older bool) {
	f := newFixture(t)
	home := filepath.Join(f.fake, "work-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := f.config(nil, nil)
	b := &machine{older: older}
	var saved domain.Payload
	r := request("work-off", "exec-off", cfg)
	r.Context.Container, r.Context.ContainerHome = b, home
	r.PersistRecovery = func(p domain.Payload) error { saved = p; return nil }
	run(t, f.executor(), r)
	var meta struct {
		Run  string          `json:"run"`
		Turn json.RawMessage `json:"turn"`
	}
	if saved.Schema != codex.RecoverySchema || json.Unmarshal(saved.Data, &meta) != nil || len(meta.Turn) == 0 {
		t.Fatalf("the container launch's recovery metadata %s carries no turn", saved.Data)
	}
	state := saved
	if older {
		var m map[string]any
		_ = json.Unmarshal(saved.Data, &m)
		delete(m["turn"].(map[string]any), "streams")
		state.Data, _ = json.Marshal(m)
	}

	// The successor, on a state directory of its own.
	f.state = filepath.Join(filepath.Dir(f.state), "state-b")
	succ := f.executor()
	dir := filepath.Join(f.state, "runs", meta.Run)
	recover := func(c extension.ContainerBroker, persist func(domain.Payload) error, s domain.Payload) (extension.RunHandle, domain.Payload, error) {
		r := request("work-off", "exec-off", cfg)
		r.Execution.Lease.Epoch = 2
		r.Context.Container, r.Context.ContainerHome = c, home
		var again domain.Payload
		r.PersistRecovery = func(p domain.Payload) error { again = p; return nil }
		if persist != nil {
			r.PersistRecovery = persist
		}
		h, err := succ.Recover(context.Background(), r, s)
		return h, again, err
	}
	gone := func(what string) {
		t.Helper()
		for _, left := range []string{dir, dir + ".records"} {
			if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s left %s: %v", what, left, err)
			}
		}
	}
	if _, _, err := recover(nil, nil, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover without a container: %v", err)
	}
	gone("recover without a container")
	if _, _, err := recover(&machine{refuse: extension.ErrNotAdoptable}, nil, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover with a container that can't reattach: %v", err)
	}
	gone("a refused reattach")
	lost := &machine{}
	if _, _, err := recover(lost, func(domain.Payload) error { return errors.New("lease lost") }, state); err == nil || len(lost.runs) != 0 {
		t.Fatalf("recover after a failed re-acknowledgement: %v, reattached %v", err, lost.runs)
	}
	gone("a failed re-acknowledgement")
	bare := state
	bare.Data, _ = json.Marshal(map[string]string{"run": meta.Run})
	if _, _, err := recover(b, nil, bare); !errors.Is(err, extension.ErrNotAdoptable) || len(b.runs) != 0 {
		t.Fatalf("recover from metadata without the turn: %v, reattached %v", err, b.runs)
	}
	gone("metadata without the turn")

	h, again, err := recover(b, nil, state)
	if err != nil {
		t.Fatal(err)
	}
	if again.Schema != state.Schema || string(again.Data) != string(state.Data) {
		t.Fatalf("re-acknowledged %+v, want the same metadata", again)
	}
	if len(b.runs) != 1 || b.runs[0] != dir {
		t.Fatalf("reattached into %v, want %s", b.runs, dir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "turn 1" {
		t.Fatalf("the reattached turn ended %+v, want the handoff its run reported", res.Outcome)
	}
	if fd := data(t, res); fd.Transcript == "" || !strings.Contains(string(f.art.data[fd.Transcript]), "thread.started") {
		t.Fatalf("the transcript isn't the run's events: %+v", fd)
	}
	// The Work's thread is the successor's now: its next turn resumes it.
	b2 := &fakeBroker{}
	r = request("work-off", "exec-next", cfg)
	r.Context.Container, r.Context.ContainerHome = b2, home
	run(t, succ, r)
	if call := f.read("call-2"); !strings.Contains(call, "resume\n") || !strings.Contains(call, "thread-1") {
		t.Fatalf("the next turn on the successor didn't resume the thread:\n%s", call)
	}
}
