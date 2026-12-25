package codex_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestRetryIsShownWhatAFailedTurnWasGiven (#1409): however a turn fails, the
// prompts that reach the retry's thread have its input: once from core when
// codex never began the turn, once from the thread when it did, and once from
// the Work's record when that thread is gone.
func TestRetryIsShownWhatAFailedTurnWasGiven(t *testing.T) {
	for _, c := range []struct {
		name   string
		config map[string]any
		env    map[string]string
		// took says codex began the turn, and lost that its thread is gone
		// before the retry.
		took, lost bool
	}{
		{name: "the workspace isn't there", config: map[string]any{"dir": "/no/such/dir"}},
		{name: "codex isn't installed", config: map[string]any{"binary": "/no/such/codex"}},
		{name: "codex began the turn and failed", env: map[string]string{"FAKE_FAIL": "stream closed"}, took: true},
		{name: "codex began the turn and its thread is gone", env: map[string]string{"FAKE_FAIL": "stream closed"}, took: true, lost: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			home := filepath.Join(f.fake, "home")
			env := map[string]string{"CODEX_HOME": home, "FAKE_ROLLOUT": `{"type":"event_msg","payload":{}}`}
			ok := f.config(nil, env)
			for k, v := range c.env {
				env[k] = v
			}
			asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}}
			first, retry := request("work-r", "exec-r1", f.config(c.config, env), asked), request("work-r", "exec-r2", ok)
			retry.Execution.Attempt = 2
			runs := 0
			prompts := func() (all []string) {
				names, _ := filepath.Glob(filepath.Join(f.fake, "stdin-*"))
				for _, name := range names {
					b, err := os.ReadFile(name)
					if err != nil {
						t.Fatal(err)
					}
					all = append(all, string(b))
				}
				return all
			}
			conformance.RunRetryInput(t, conformance.RetryInputFixture{First: first, Retry: retry,
				Executor: func() extension.Executor {
					if runs++; runs == 2 && c.lost {
						if err := os.RemoveAll(home); err != nil {
							t.Fatal(err)
						}
					}
					return f.executor()
				},
				Shown: func(domain.Event) (int, error) {
					all := prompts()
					if c.lost {
						all = all[1:]
					}
					n := strings.Count(strings.Join(all, "\n"), "please fix")
					if n > 1 {
						t.Errorf("the retry's thread was shown the message %d times: %q", n, all)
					}
					return n, nil
				}})
			last := "call-1"
			if c.took {
				last = "call-2"
			}
			if resumed := strings.Contains(f.read(last), "\nresume\n"); resumed != (c.took && !c.lost) {
				t.Errorf("the retry resumed: %t\n%s", resumed, f.read(last))
			}
		})
	}
}
