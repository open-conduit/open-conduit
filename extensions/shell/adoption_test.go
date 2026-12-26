package shell_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/shell"
)

// TestSharedUndecidedAdoptionConformance: a run whose container or sandbox
// can't be asked about for a moment is left to be adopted later, whether its
// wrapper still runs or went.
func TestSharedUndecidedAdoptionConformance(t *testing.T) {
	for name, c := range map[string]struct{ sandboxed, lostWrapper bool }{
		"container": {}, "container whose wrapper went": {lostWrapper: true}, "sandbox": {sandboxed: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := stateDir(t)
			art := &memoryArtifacts{data: map[string][]byte{}}
			e := newExecutor(t, dir, art, "PATH=/usr/bin:/bin")
			conformance.RunUndecidedAdoption(t, conformance.UndecidedAdoptionFixture{Executor: e, Sandboxed: c.sandboxed,
				Lose: func(id domain.ID) (extension.RunRequest, domain.Payload, error) {
					started := filepath.Join(dir, string(id))
					r, saved := request(string(id), 1, fmt.Sprintf(`{"command":"echo up > %s; while :; do sleep 0.05; done"}`, started))
					if c.sandboxed {
						r.Context.Sandbox = &recordingSandbox{}
					} else {
						r.Context.Container = &recordingContainer{}
					}
					if _, err := newExecutor(t, dir, art, "PATH=/usr/bin:/bin").Run(context.Background(), r); err != nil {
						return r, *saved, err
					}
					t.Cleanup(func() { _ = newExecutor(t, dir, art).Stop(context.Background(), id, 100) })
					waitFile(t, started)
					if c.lostWrapper {
						loseWrapper(t, dir, *saved)
					}
					return r, *saved, nil
				}})
		})
	}
}

// loseWrapper kills a segment's wrapper and all it runs, as a machine that
// restarts does, so nothing records its exit.
func loseWrapper(t *testing.T, dir string, saved domain.Payload) {
	t.Helper()
	var meta struct{ Run string }
	var proc struct{ PID int }
	if saved.Schema != shell.RecoverySchema || json.Unmarshal(saved.Data, &meta) != nil {
		t.Fatalf("recovery metadata %+v", saved)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "runs", meta.Run+".records", "process.json"))
	if err != nil || json.Unmarshal(raw, &proc) != nil || proc.PID <= 1 {
		t.Fatalf("process record %s (%v)", raw, err)
	}
	_ = syscall.Kill(-proc.PID, syscall.SIGKILL)
	waitDead(t, proc.PID)
}
