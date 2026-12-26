package antigravity_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestSharedUndecidedAdoptionConformance: a turn whose container or sandbox
// can't be asked about for a moment is left to be adopted later, whether its
// wrapper still runs or went.
func TestSharedUndecidedAdoptionConformance(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ sandboxed, lostWrapper bool }{
		"container": {}, "container whose wrapper went": {lostWrapper: true}, "sandbox": {sandboxed: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			home := filepath.Join(f.fake, "home")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			conformance.RunUndecidedAdoption(t, conformance.UndecidedAdoptionFixture{Executor: f.executor(), Sandboxed: c.sandboxed,
				Lose: func(id domain.ID) (extension.RunRequest, domain.Payload, error) {
					// One fake counts its calls, so each run has its own.
					fake := filepath.Join(f.fake, string(id))
					if err := os.MkdirAll(fake, 0o700); err != nil {
						return extension.RunRequest{}, domain.Payload{}, err
					}
					env := map[string]string{"FAKE_DIR": fake, "FAKE_BARRIER": filepath.Join(fake, "never"), "HOME": home}
					r := request("work-"+string(id), string(id), f.config(nil, env))
					var state domain.Payload
					r.PersistRecovery = func(p domain.Payload) error { state = p; return nil }
					if c.sandboxed {
						r.Context.Sandbox = &fakeSandbox{}
					} else {
						r.Context.Container, r.Context.ContainerHome = &fakeBroker{}, home
					}
					if _, err := f.executor().Run(context.Background(), r); err != nil {
						return r, state, err
					}
					t.Cleanup(func() { _ = f.executor().Stop(context.Background(), id, 100) })
					if err := waitFile(filepath.Join(fake, "started-1")); err != nil {
						return r, state, err
					}
					if c.lostWrapper {
						loseWrapper(t, f.state, state)
					}
					return r, state, nil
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
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(proc.PID, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the wrapper didn't die")
		}
	}
}
