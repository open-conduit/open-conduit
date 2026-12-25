package claudecode_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
)

// offHost is a container whose run outlives its wrapper, on a machine of
// its own. Launch stands for a host lost once its turn was recorded: it
// refuses, after the executor has persisted the turn, so nothing ran here.
// Adopt reports the run still going without its wrapper. Reattach gives a
// recovered segment a wrapper that replays the run's whole stream-json
// output from its start, and says so (Replays), unless noReplay: here, the
// fake claude run on the session the turn recorded, behind a line the run
// wrote before the takeover.
type offHost struct {
	claude, fake, home string
	refuse             error
	noReplay           bool
	runs               []string
}

func (b *offHost) Launch(context.Context, extension.SandboxNeeds, extension.SandboxLaunch) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, &extension.NoCapacityError{Reason: "the host went"}
}

func (b *offHost) Adopt(context.Context, bool) (extension.ContainerExit, error) {
	return extension.ContainerExit{}, errors.New("the container runs without its wrapper")
}

func (b *offHost) Reattach(_ context.Context, run string) (extension.SandboxPlan, error) {
	if b.refuse != nil {
		return extension.SandboxPlan{}, b.refuse
	}
	b.runs = append(b.runs, run)
	script := `echo '{"type":"system","subtype":"before-the-takeover"}'
s=$(sed -n 's/.*"session":"\([^"]*\)".*/\1/p' "$FAKE_DIR/session")
printf '%s\n' '{"message":{"content":"carry on","role":"user"},"type":"user"}' | "$1" -p --session-id "$s"`
	return extension.SandboxPlan{Argv: []string{"/bin/sh", "-c", script, "run", b.claude},
		Env: []string{"PATH=" + os.Getenv("PATH"), "FAKE_DIR=" + b.fake, "CLAUDE_CONFIG_DIR=" + b.home}, Signals: extension.SandboxTerm, Replays: !b.noReplay}, nil
}

// TestRecoverReattachesOffTheHost (#1016): a turn launched in a container
// from another host's state directory has no run directory here. With a
// container that outlives its wrapper it carries on under a wrapper this
// host starts, from the turn its recovery metadata kept in the shared
// store, and settles from the whole transcript the new wrapper relays. The
// controls: no container, a broker that can't reattach, metadata without
// the turn and a host that lost the lease are each not adoptable, with
// nothing left behind.
func TestRecoverReattachesOffTheHost(t *testing.T) {
	h := newHarness(t)
	home := filepath.Join(h.root, "homes", "w")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	b := &offHost{claude: h.binary, fake: h.fake, home: home}
	// The first host records the turn, then goes.
	first := h.executor()
	r, saved := h.request("work/off", "exec-off", 1, nil)
	r.Context.Container, r.Context.ContainerHome = b, home
	h.run(first, r)
	var meta struct {
		Run  string          `json:"run"`
		Turn json.RawMessage `json:"turn"`
	}
	if saved.Schema != claudecode.RecoverySchema || json.Unmarshal(saved.Data, &meta) != nil || len(meta.Turn) == 0 {
		t.Fatalf("the container launch's recovery metadata %s carries no turn", saved.Data)
	}
	state := *saved
	// The fake's session is the one the turn recorded in continuity.
	writeSession(t, h)

	// The successor, on a state directory of its own over the same store.
	h.state = filepath.Join(h.root, "state-b")
	succ := h.executor()
	dir := filepath.Join(h.state, "runs", meta.Run)
	recover := func(c extension.ContainerBroker, persist func(domain.Payload) error) (extension.RunHandle, *domain.Payload, error) {
		r, again := h.request("work/off", "exec-off", 2, nil)
		r.Context.Container, r.Context.ContainerHome = c, home
		if persist != nil {
			r.PersistRecovery = persist
		}
		handle, err := succ.Recover(context.Background(), r, state)
		return handle, again, err
	}
	gone := func(what string) {
		t.Helper()
		for _, left := range []string{dir, dir + ".records"} {
			if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s left %s: %v", what, left, err)
			}
		}
	}
	if _, _, err := recover(nil, nil); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover without a container: %v", err)
	}
	gone("recover without a container")
	if _, _, err := recover(&offHost{refuse: extension.ErrNotAdoptable}, nil); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover with a container that can't reattach: %v", err)
	}
	gone("a refused reattach")
	lost := &offHost{claude: h.binary, fake: h.fake, home: home}
	if _, _, err := recover(lost, func(domain.Payload) error { return errors.New("lease lost") }); err == nil || len(lost.runs) != 0 {
		t.Fatalf("recover after a failed re-acknowledgement: %v, reattached %v", err, lost.runs)
	}
	gone("a failed re-acknowledgement")
	bare := state
	bare.Data, _ = json.Marshal(map[string]string{"run": meta.Run})
	r2, _ := h.request("work/off", "exec-off", 2, nil)
	r2.Context.Container, r2.Context.ContainerHome = b, home
	if _, err := succ.Recover(context.Background(), r2, bare); !errors.Is(err, extension.ErrNotAdoptable) || len(b.runs) != 0 {
		t.Fatalf("recover from metadata without the turn: %v, reattached %v", err, b.runs)
	}
	gone("metadata without the turn")

	handle, again, err := recover(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.Schema != state.Schema || string(again.Data) != string(state.Data) {
		t.Fatalf("re-acknowledged %+v, want the same metadata", again)
	}
	if len(b.runs) != 1 || b.runs[0] != dir {
		t.Fatalf("reattached into %v, want %s", b.runs, dir)
	}
	// Its input went with the wrapper that started it.
	if err := succ.Inject(context.Background(), "exec-off", domain.Event{ID: "ev-late"}); !errors.Is(err, extension.ErrNotAccepting) {
		t.Fatalf("inject into a reattached turn: %v, want not accepting", err)
	}
	res := h.wait(handle)
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "turn 1" {
		t.Fatalf("the reattached turn ended %+v, want the handoff its run reported", res.Outcome)
	}
	var transcript string
	for _, a := range res.Artifacts {
		if a.MediaType == claudecode.TranscriptMediaType {
			transcript = string(h.art.data[a.ID])
		}
	}
	if !strings.Contains(transcript, "before-the-takeover") || !strings.Contains(transcript, `"type":"result"`) {
		t.Fatalf("the transcript isn't the run's whole output:\n%s", transcript)
	}
	// The turn applied to the Work's continuity once, under the successor.
	if rec := h.store.record(t, "work/off"); rec["applied"] == "" || rec["pending"] != nil {
		t.Fatalf("continuity after the reattached turn: %v", rec)
	}
}

// TestRecoverReattachesItsOwnRun (#1016): on the host that launched it, a
// turn whose wrapper died with its container still running carries on
// under a new wrapper rather than being stopped and retried. Under a
// provider that replays the run's output its transcript is the new
// wrapper's whole replay, not appended to what the lost one wrote; under
// one that doesn't, what the new wrapper relays is added to it.
func TestRecoverReattachesItsOwnRun(t *testing.T) {
	if got := reattachOwnRun(t, true); strings.Contains(got, "stale") {
		t.Fatalf("the transcript kept what the lost wrapper wrote under a provider that replays:\n%s", got)
	}
	// Control: a provider that doesn't replay keeps the transcript's start.
	if got := reattachOwnRun(t, false); !strings.Contains(got, "stale") || !strings.Contains(got, "before-the-takeover") {
		t.Fatalf("the transcript lost what the lost wrapper wrote, or the new one's, under a provider that doesn't replay:\n%s", got)
	}
}

// reattachOwnRun reattaches a turn whose wrapper died after writing a
// stale line to its transcript, and returns the transcript it settled with.
func reattachOwnRun(t *testing.T, replays bool) string {
	t.Helper()
	h := newHarness(t)
	home := filepath.Join(h.root, "homes", "w")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	h.mode("wait")
	launched := &fakeContainer{}
	e := h.executor()
	r, saved := h.request("work/own", "exec-own", 1, nil)
	r.Context.Container, r.Context.ContainerHome = launched, home
	if _, err := e.Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(h.fake, "started"))
	var meta struct {
		Run string `json:"run"`
	}
	_ = json.Unmarshal(saved.Data, &meta)
	dir := filepath.Join(h.state, "runs", meta.Run)
	var proc struct {
		PID int `json:"pid"`
	}
	raw, _ := os.ReadFile(filepath.Join(dir+".records", "process.json"))
	if json.Unmarshal(raw, &proc) != nil || proc.PID <= 1 {
		t.Fatalf("process record %s", raw)
	}
	// The wrapper dies with what it wrote; the "container" is the broker's.
	_ = syscall.Kill(-proc.PID, syscall.SIGKILL)
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(proc.PID, 0) == nil; {
		if time.Now().After(deadline) {
			t.Fatal("the wrapper didn't die")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f, _ := os.OpenFile(filepath.Join(dir+".records", "out.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(`{"type":"system","subtype":"stale"}` + "\n")
	f.Close()
	h.mode("review")
	writeSession(t, h)

	b := &offHost{claude: h.binary, fake: h.fake, home: home, noReplay: !replays}
	again := h.executor()
	r, _ = h.request("work/own", "exec-own", 2, nil)
	r.Context.Container, r.Context.ContainerHome = b, home
	handle, err := again.Recover(context.Background(), r, *saved)
	if err != nil {
		t.Fatal(err)
	}
	res := h.wait(handle)
	if res.Outcome.Kind == domain.OutcomeFailed || len(b.runs) != 1 || b.runs[0] != dir {
		t.Fatalf("result %+v, reattached into %v", res.Outcome, b.runs)
	}
	for _, a := range res.Artifacts {
		if a.MediaType == claudecode.TranscriptMediaType {
			return string(h.art.data[a.ID])
		}
	}
	t.Fatal("no transcript")
	return ""
}

// writeSession records the session the Work's pending turn holds where the
// offHost wrapper reads it.
func writeSession(t *testing.T, h *harness) {
	t.Helper()
	for _, work := range []string{"work/off", "work/own"} {
		rec := h.store.record(t, work)
		if p, ok := rec["pending"].(map[string]any); ok {
			raw, _ := json.Marshal(map[string]any{"session": p["session"]})
			if err := os.WriteFile(filepath.Join(h.fake, "session"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("no pending turn")
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
