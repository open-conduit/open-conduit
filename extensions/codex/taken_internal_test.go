package codex

import (
	"context"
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

// owner words an Event as the extension that owns it would.
func owner(_ context.Context, e domain.Event) (string, bool) {
	return "### " + e.Type + ", in its owner's words", true
}

// drivenSegment is a new segment with a prompt and, in its inbox, events,
// whose codex is script.
func drivenSegment(t *testing.T, script string, events ...domain.Event) (*run, segmentSpec) {
	t.Helper()
	root := t.TempDir()
	rn := &run{id: "exec", dir: filepath.Join(root, "run"), render: owner}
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
// its output goes through. Both tell a follow-up turn what the host goes by when
// it asks whether codex saved that message, in the Events' owner's words (#1891).
func TestDriversAgree(t *testing.T) {
	const thread, started, done = `echo '{"type":"thread.started","thread_id":"t1"}'` + "\n", `echo '{"type":"turn.started"}'` + "\n", `echo '{"type":"turn.completed"}'` + "\n"
	for _, c := range []struct {
		name, script string
		code, turns  int
		had          int
	}{
		{"fails", thread + started + "exit 7\n", 7, 1, 0},
		{"killed", thread + "kill -9 $$\n", 137, 0, 0},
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
				want := interjection(rn.told(map[string]bool{eventDigest("ev-1"): true, eventDigest("ev-2"): true}))
				if told := string(stdin) == want && strings.HasSuffix(want, "\n\n### x.one, in its owner's words\n\n### x.two, in its owner's words"); told != (c.turns == 2 || c.code == 5) {
					t.Fatalf("the last turn was given %q", stdin)
				}
				if schema, _ := os.ReadFile(filepath.Join(filepath.Dir(rn.dir), "schema")); strings.TrimSpace(string(schema)) != spec.Schema {
					t.Fatalf("the schema was %q", schema)
				}
			})
		}
	}
}

// TestFollowUpIsToldTheHostsWords (#1891): the host's own driver isn't confined,
// so a run that puts a link where an Event's words are is not handed the file it
// leads to.
func TestFollowUpIsToldTheHostsWords(t *testing.T) {
	rn, spec := drivenSegment(t, `cat > "$ROOT/last-stdin"
echo private > "$ROOT/private"
for x in "$RUN"/inbox/*.md; do ln -sf "$ROOT/private" "$x"; done
echo '{"type":"thread.started","thread_id":"t1"}'
`, domain.Event{ID: "ev", Type: "x.one"})
	if code := drivers["host"](t, rn, spec); code != 0 {
		t.Fatalf("the segment exited %d", code)
	}
	if stdin, _ := os.ReadFile(filepath.Join(filepath.Dir(rn.dir), "last-stdin")); string(stdin) != interjectionHeader+"### x.one, in its owner's words" {
		t.Fatalf("the follow-up turn was given %q", stdin)
	}
}

// TestTurnEmptiesItsRunDirectoryAtOnce (#1465): a turn that empties its run
// directory before anything that copies its output has started still has its
// thread read: the message waiting in the inbox has its follow-up turn, and
// nothing comes back to the directory.
func TestTurnEmptiesItsRunDirectoryAtOnce(t *testing.T) {
	rn, spec := drivenSegment(t, `PATH=/usr/bin:/bin
for x in "$RUN"/* "$RUN"/.[!.]*; do [ "$x" = "$RUN/inbox" ] || rm -rf "$x"; done
n=1; [ "$2" = resume ] && n=2
: > "$ROOT/emptied-$n"
cat > "$ROOT/stdin-$n"
echo '{"type":"thread.started","thread_id":"t1"}'
echo '{"type":"turn.started"}'
echo '{"type":"turn.completed"}'
`, domain.Event{ID: "ev", Type: "x.waiting"})
	root := filepath.Dir(rn.dir)
	// The programs a driver may copy a turn's output with each start only once
	// the first turn has emptied the directory.
	late := filepath.Join(root, "late")
	if err := os.Mkdir(late, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cat", "tee"} {
		bin, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(late, name), []byte("#!/bin/sh\nwhile [ ! -e '"+root+"/emptied-1' ]; do sleep 0.02; done\nexec '"+bin+"' \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", late+string(os.PathListSeparator)+os.Getenv("PATH"))
	if code := drivers["shell"](t, rn, spec); code != 0 {
		t.Fatalf("the segment exited %d", code)
	}
	if stdin, _ := os.ReadFile(filepath.Join(root, "stdin-2")); !strings.Contains(string(stdin), "x.waiting") {
		t.Errorf("the follow-up turn was given %q, want the waiting message", stdin)
	}
	if ids := eventIDs(rn.consumed()); !slices.Equal(ids, []domain.ID{"ev"}) {
		t.Errorf("consumed %v, want the waiting message", ids)
	}
	if p := rn.parse(turnRecord{}); p.Turns != 2 {
		t.Errorf("%d turns in the events, want 2", p.Turns)
	}
	left, err := os.ReadDir(rn.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Name() != inboxDir {
		t.Errorf("the turns left %v of their run directory, want the inbox alone", left)
	}
}

// TestShellDriverPassesOnWhatATurnSays: the shell driver reads a turn's first
// events as they pass and hands the rest on unread, and what comes out is what
// codex said, byte for byte.
func TestShellDriverPassesOnWhatATurnSays(t *testing.T) {
	const thread, started = `{"type":"thread.started","thread_id":"t1"}` + "\n", `{"type":"turn.started"}` + "\n"
	for name, said := range map[string]string{
		"nothing":           "",
		"no thread or turn": "  a warning \\n %s \t\n\n" + `{"type":"error","message":"C:\\new"}` + "\n",
		"cut off early":     thread + `{"type":"turn.st`,
		"cut off later":     thread + started + `{"type":"item`,
		"turn first":        started + "\n" + thread + " spaced \n",
		"not UTF-8":         "\xff\xfe\n" + thread + "\xff\n" + started + "\xff",
		"much":              thread + started + strings.Repeat(strings.Repeat("x", 1<<16)+"\n", 32),
	} {
		t.Run(name, func(t *testing.T) {
			rn, spec := drivenSegment(t, "cat >/dev/null; cat \"$ROOT/said\"\n")
			if err := os.WriteFile(filepath.Join(filepath.Dir(rn.dir), "said"), []byte(said), 0o600); err != nil {
				t.Fatal(err)
			}
			if code := drivers["shell"](t, rn, spec); code != 0 {
				t.Fatalf("the segment exited %d", code)
			}
			got, err := os.ReadFile(filepath.Join(rn.records, eventsFile))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != said {
				t.Fatalf("%d bytes came out, %.200q; want %d, %.200q", len(got), got, len(said), said)
			}
		})
	}
}
