package codex

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// TestFollowUpTurnHasItsInputTakenIn (#1146): under either driver, an injected
// Event counts as taken in from the moment the follow-up turn that carries it
// starts, so a wait that turn declares comes after it; and not while the turn
// before it, which never sees it, is still running.
func TestFollowUpTurnHasItsInputTakenIn(t *testing.T) {
	for name, drive := range map[string]func(string, segmentSpec) error{
		"host": func(dir string, _ segmentSpec) error {
			if code := RunSegment([]string{dir}); code != 0 {
				t.Errorf("the segment exited %d", code)
			}
			return nil
		},
		"shell": func(dir string, spec segmentSpec) error {
			argv := shellArgv(dir, spec)
			return exec.Command(argv[0], argv[1:]...).Run()
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			inbox := filepath.Join(dir, inboxDir)
			if err := os.MkdirAll(filepath.Join(inbox, "consumed"), 0o700); err != nil {
				t.Fatal(err)
			}
			// Each turn records what is marked as taken in while it runs.
			codex := filepath.Join(dir, "codex")
			script := "#!/bin/sh\ncat >/dev/null\nn=first; [ \"$2\" = resume ] && n=follow-up\nls '" + inbox + "/taken' >'" + dir + "/'$n 2>/dev/null\n" +
				`echo '{"type":"thread.started","thread_id":"t1"}'` + "\n"
			if err := os.WriteFile(codex, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			ev := domain.Event{ID: "ev", Type: "github.comment.human"}
			digest := eventDigest(ev.ID)
			spec := segmentSpec{Binary: codex}
			for path, v := range map[string]any{filepath.Join(dir, specFile): spec, filepath.Join(inbox, "000001-"+digest+".json"): toInput(ev)} {
				if err := writeJSON(path, v); err != nil {
					t.Fatal(err)
				}
			}
			for path, text := range map[string]string{filepath.Join(dir, promptFile): "go", filepath.Join(dir, interjectionFile): "", filepath.Join(inbox, "000001-"+digest+".md"): "news"} {
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := drive(dir, spec); err != nil {
				t.Fatal(err)
			}
			for turn, want := range map[string]string{"first": "", "follow-up": digest + "\n"} {
				got, err := os.ReadFile(filepath.Join(dir, turn))
				if err != nil || string(got) != want {
					t.Fatalf("during the %s turn: %q %v, want %q", turn, got, err, want)
				}
			}
			if ids := consumedInputs(dir); !slices.Equal(ids, []domain.ID{"ev"}) {
				t.Fatalf("consumed %v", ids)
			}
		})
	}
}
