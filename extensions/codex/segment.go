package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// SegmentCommand is the subcommand the executor's own binary runs a
// segment under: `<binary> segment <run dir> <records dir>`. A package's main
// hands it to RunSegment before anything else.
const SegmentCommand = "segment"

// segmentSpec is what a segment's driver is told of its turns.
type segmentSpec struct {
	// Binary is the Codex CLI and Args the options every turn passes.
	Binary string   `json:"binary"`
	Args   []string `json:"args"`
	// Thread is the session to resume; empty starts a new one.
	Thread string `json:"thread,omitempty"`
	// Schema is the status a structured segment ends with; empty for an
	// unstructured one. Once a turn has ended without a status and nothing is
	// pending, the driver runs one more on Ask, the only kind it gives Schema
	// as the --output-schema (endWithStatus).
	Schema string `json:"schema,omitempty"`
	Ask    string `json:"ask,omitempty"`
}

// Files in a segment's run directory: the prompt, which the host writes, and
// those the driver makes.
const (
	promptFile = "prompt.md"
	schemaFile = "status-schema.json"
)

// Files in a segment's records.
const (
	specFile   = "segment.json"
	eventsFile = "events.jsonl"
	errFile    = "err.log"
	// lastFile is the last message of a segment an older version launched.
	lastFile = "last.json"
)

const maxFollowUp = 20

// A driver says on its output, as an event among codex's, which injected
// Events a follow-up turn is about to be given, and once that turn has had
// them, by their digests.
const (
	takenEvent    = "open-conduit.taken"
	consumedEvent = "open-conduit.consumed"
)

// RunSegment is the detached segment driver: it runs one `codex exec`
// turn on the segment's prompt, then a `codex exec resume` turn for
// whatever was injected meanwhile, until nothing is pending, and one that asks
// for the status when the last ended without it. It exits with the last turn's
// exit status. args are the run directory and the records.
func RunSegment(args []string) int {
	if len(args) != 2 || !filepath.IsAbs(args[0]) || !filepath.IsAbs(args[1]) {
		fmt.Fprintln(os.Stderr, "usage: segment RUN_DIR RECORDS_DIR")
		return 2
	}
	dir, records := args[0], args[1]
	var spec segmentSpec
	if err := readJSON(filepath.Join(records, specFile), &spec); err != nil {
		fmt.Fprintln(os.Stderr, "segment: unreadable spec")
		return 2
	}
	text, err := os.ReadFile(filepath.Join(dir, promptFile))
	if err != nil {
		fmt.Fprintln(os.Stderr, "segment: unreadable prompt")
		return 2
	}
	events := filepath.Join(records, eventsFile)
	thread := spec.Thread
	had := map[string]bool{}
	code := runTurn(dir, records, spec, thread, string(text), "")
	for followUps, asked := 0, false; ; {
		if thread == "" {
			thread = threadOf(events)
		}
		if code != 0 || thread == "" {
			return code
		}
		var pending, digests []string
		if followUps < maxFollowUp {
			pending, digests = pendingInbox(filepath.Join(dir, inboxDir), filepath.Join(records, inboxDir), had)
		}
		if len(pending) == 0 {
			if spec.Schema == "" || asked || statusOf(parseEvents(events, "", Tokens{}).Last) != nil {
				return 0
			}
			asked = true
			code = runTurn(dir, records, spec, thread, spec.Ask, spec.Schema)
			continue
		}
		followUps, asked = followUps+1, false
		// The turn starts with the events, so whatever it declares comes
		// after it took them in (TakenIn).
		note(events, takenEvent, digests)
		before := turnsStarted(events)
		code = runTurn(dir, records, spec, thread, interjection(pending), "")
		if code != 0 && turnsStarted(events) == before {
			// codex never took the events in: they stay pending.
			return code
		}
		// The follow-up turn has had the events: acknowledge them, so the
		// result proves consumption, whatever that turn's outcome.
		note(events, consumedEvent, digests)
		for _, d := range digests {
			had[d] = true
		}
	}
}

// note appends a driver's own event to an events file, on a line of its own
// even after a turn that was cut off in the middle of one.
func note(path, kind string, digests []string) {
	line, _ := json.Marshal(map[string]any{"type": kind, "inputs": digests})
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write([]byte("\n" + string(line) + "\n"))
}

// runTurn runs one codex exec turn with message on stdin, held to schema unless
// that is empty, appending its JSONL events and stderr to the segment's records.
func runTurn(dir, records string, spec segmentSpec, thread, message, schema string) int {
	argv := []string{"exec"}
	if thread != "" {
		argv = append(argv, "resume")
	}
	argv = append(argv, spec.Args...)
	argv = append(argv, "--json")
	if schema != "" {
		// Written now, since an earlier turn may have removed it.
		file := filepath.Join(dir, schemaFile)
		if err := writeFile(file, []byte(schema)); err != nil {
			fmt.Fprintf(os.Stderr, "segment: could not write the status schema: %v\n", err)
			return 1
		}
		argv = append(argv, "--output-schema", file)
	}
	if thread != "" {
		argv = append(argv, thread)
	}
	argv = append(argv, "-")
	events, err := os.OpenFile(filepath.Join(records, eventsFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 1
	}
	defer events.Close()
	errs, err := os.OpenFile(filepath.Join(records, errFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 1
	}
	defer errs.Close()
	cmd := exec.Command(spec.Binary, argv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(message), events, errs
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				fmt.Fprintf(errs, "codex was killed: %v\n", ws.Signal())
				return 128 + int(ws.Signal())
			}
			if exit.ExitCode() > 0 {
				return exit.ExitCode()
			}
		}
		fmt.Fprintf(errs, "segment: could not run codex: %v\n", err)
		return 127
	}
	return 0
}

// turnsStarted counts the turns codex says it started in an events file.
func turnsStarted(path string) int {
	b, _ := os.ReadFile(path)
	return bytes.Count(b, []byte(`"turn.started"`))
}

// threadOf is the session `codex exec --json` started: its first
// thread.started event.
func threadOf(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.Type == "thread.started" && ev.ThreadID != "" {
			return ev.ThreadID
		}
		if err == io.EOF || err != nil {
			return ""
		}
	}
}
