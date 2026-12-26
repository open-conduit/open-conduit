package claudecode_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestSharedUndecidedAdoptionConformance: a turn whose container or sandbox
// can't be asked about for a moment is left to be adopted later, whether its
// wrapper still runs or went.
func TestSharedUndecidedAdoptionConformance(t *testing.T) {
	for name, c := range map[string]struct{ sandboxed, lostWrapper bool }{
		"container": {}, "container whose wrapper went": {lostWrapper: true}, "sandbox": {sandboxed: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.mode("wait")
			home := filepath.Join(h.root, "home")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			conformance.RunUndecidedAdoption(t, conformance.UndecidedAdoptionFixture{Executor: h.executor(), Sandboxed: c.sandboxed,
				Lose: func(id domain.ID) (extension.RunRequest, domain.Payload, error) {
					started := filepath.Join(h.fake, "started")
					_ = os.Remove(started)
					var cfg map[string]any
					if c.sandboxed {
						cfg = map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "CLAUDE_CONFIG_DIR": home}}
					}
					r, saved := h.request("work/"+string(id), string(id), 1, cfg)
					if c.sandboxed {
						r.Context.Sandbox = &recordingBroker{}
					} else {
						r.Context.Container, r.Context.ContainerHome = &fakeContainer{}, home
					}
					if _, err := h.executor().Run(context.Background(), r); err != nil {
						return r, *saved, err
					}
					t.Cleanup(func() { _ = h.executor().Stop(context.Background(), id, 100) })
					waitFor(t, "the turn started", func() bool {
						_, err := os.Stat(started)
						return err == nil
					})
					if c.lostWrapper {
						loseWrapper(t, h.state, *saved)
					}
					return r, *saved, nil
				}})
		})
	}
}

// loseWrapper kills a segment's wrapper and all it runs, as a machine that
// restarts does, so nothing records its exit.
func loseWrapper(t *testing.T, state string, saved domain.Payload) {
	t.Helper()
	var meta struct{ Run string }
	var proc struct{ PID int }
	if err := json.Unmarshal(saved.Data, &meta); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(state, "runs", meta.Run+".records", "process.json"))
	if err != nil || json.Unmarshal(raw, &proc) != nil || proc.PID <= 1 {
		t.Fatalf("process record %s (%v)", raw, err)
	}
	_ = syscall.Kill(-proc.PID, syscall.SIGKILL)
	waitFor(t, "the wrapper to die", func() bool { return syscall.Kill(proc.PID, 0) != nil })
}
