package codex

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// drivers run a segment's turns, each as its wrapper has it write its output.
var drivers = map[string]func(*testing.T, *run, segmentSpec) int{
	"host": func(t *testing.T, rn *run, spec segmentSpec) int {
		if err := writeJSON(filepath.Join(rn.records, specFile), spec); err != nil {
			t.Fatal(err)
		}
		return RunSegment([]string{rn.dir, rn.records})
	},
	"shell": func(t *testing.T, rn *run, spec segmentSpec) int {
		events, log, err := rn.output()
		if err != nil {
			t.Fatal(err)
		}
		defer events.Close()
		defer log.Close()
		argv := shellArgv(rn.dir, spec)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr = events, log
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	},
}

// drivenSegment is a new segment with a prompt and, in its inbox, events,
// whose codex is script.
func drivenSegment(t *testing.T, script string, events ...domain.Event) (*run, segmentSpec) {
	t.Helper()
	root := t.TempDir()
	rn := &run{id: "exec", dir: filepath.Join(root, "run")}
	if err := rn.makeSegment(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rn.dir, promptFile), []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &Executor{runs: map[domain.ID]*run{rn.id: rn}}
	for _, ev := range events {
		if err := e.Inject(t.Context(), rn.id, ev); err != nil {
			t.Fatal(err)
		}
	}
	codex := filepath.Join(root, "codex")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\nROOT='"+root+"' RUN='"+rn.dir+"'\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return rn, segmentSpec{Binary: codex, Schema: `{"type":"object"}`}
}

// TestFollowUpTurnHasItsInputTakenIn (#1146): under either driver, an injected
// Event counts as taken in from the moment the follow-up turn that carries it
// starts, so a wait that turn declares comes after it; and not while the turn
// before it, which never sees it, is still running.
func TestFollowUpTurnHasItsInputTakenIn(t *testing.T) {
	for name, drive := range drivers {
		t.Run(name, func(t *testing.T) {
			// Each turn records what is marked as taken in while it runs.
			rn, spec := drivenSegment(t, `cat >/dev/null; n=first; [ "$2" = resume ] && n=follow-up
cp "$RUN.records/events.jsonl" "$ROOT/$n"
echo '{"type":"thread.started","thread_id":"t1"}'
`, domain.Event{ID: "ev", Type: "github.comment.human"})
			if code := drive(t, rn, spec); code != 0 {
				t.Fatalf("the segment exited %d", code)
			}
			for turn, want := range map[string][]domain.ID{"first": nil, "follow-up": {"ev"}} {
				taken, consumed := marked(filepath.Join(filepath.Dir(rn.dir), turn))
				if ids := eventIDs(rn.delivered(taken)); !slices.Equal(ids, want) || len(consumed) != 0 {
					t.Fatalf("during the %s turn: taken in %v, had %v, want %v", turn, ids, consumed, want)
				}
			}
			if ids := eventIDs(rn.consumed()); !slices.Equal(ids, []domain.ID{"ev"}) {
				t.Fatalf("consumed %v", ids)
			}
		})
	}
}

// TestDriversAgree: the two drivers run the same turns with the same status.
// Neither takes an injected Event for had when codex never started its turn,
// both do when that turn failed, and a turn's exit status is codex's, whatever
// its output goes through.
func TestDriversAgree(t *testing.T) {
	const thread, started, done = `echo '{"type":"thread.started","thread_id":"t1"}'` + "\n", `echo '{"type":"turn.started"}'` + "\n", `echo '{"type":"turn.completed"}'` + "\n"
	for _, c := range []struct {
		name, script string
		code, turns  int
		had          int
	}{
		{"fails", thread + started + "exit 7\n", 7, 1, 0},
		{"no thread", started + done, 0, 1, 0},
		{"follows up", thread + started + done, 0, 2, 2},
		{"signed out", `[ "$2" = resume ] && exit 5` + "\n" + thread + started + done, 5, 1, 0},
		{"follow-up fails mid-line", thread + started + `[ "$2" = resume ] && { printf '{"type":"item'; exit 6; }` + "\n" + done, 6, 2, 2},
	} {
		for name, drive := range drivers {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				rn, spec := drivenSegment(t, "cat > \"$ROOT/last-stdin\"\nfor a in \"$@\"; do [ \"$p\" = --output-schema ] && cat \"$a\" > \"$ROOT/schema\"; p=$a; done\n"+c.script,
					domain.Event{ID: "ev-1", Type: "x.one"}, domain.Event{ID: "ev-2", Type: "x.two"})
				code := drive(t, rn, spec)
				p := rn.parse(turnRecord{})
				if code != c.code || p.Turns != c.turns || len(rn.consumed()) != c.had {
					events, _ := os.ReadFile(filepath.Join(rn.records, eventsFile))
					log, _ := os.ReadFile(filepath.Join(rn.records, errFile))
					t.Fatalf("exited %d after %d turns, %d inputs had; want %d, %d, %d\n%s%s", code, p.Turns, len(rn.consumed()), c.code, c.turns, c.had, events, log)
				}
				stdin, _ := os.ReadFile(filepath.Join(filepath.Dir(rn.dir), "last-stdin"))
				if told := strings.HasPrefix(string(stdin), interjectionHeader) && strings.Contains(string(stdin), "x.one") && strings.Contains(string(stdin), "x.two"); told != (c.turns == 2 || c.code == 5) {
					t.Fatalf("the last turn was given %q", stdin)
				}
				if schema, _ := os.ReadFile(filepath.Join(filepath.Dir(rn.dir), "schema")); strings.TrimSpace(string(schema)) != spec.Schema {
					t.Fatalf("the schema was %q", schema)
				}
			})
		}
	}
}
