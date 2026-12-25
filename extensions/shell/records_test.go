package shell_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// confined are the ways a binding confines a run, each running the launch on
// the host: what is tested is what the host goes by, not the boundary.
var confined = map[string]func(*extension.RunRequest){
	"sandbox":   func(r *extension.RunRequest) { r.Context.Sandbox = &recordingSandbox{} },
	"container": func(r *extension.RunRequest) { r.Context.Container = &recordingContainer{} },
}

// tidyConfig is a command that takes in the Event injected into it, waits for
// gate and then runs tidy with its own run directory as $RUN.
func tidyConfig(t *testing.T, gate, tidy string) string {
	t.Helper()
	cfg, err := json.Marshal(map[string]string{"command": `RUN=$(dirname "$OS_INPUT_FILE"); echo started
while :; do for f in "$OS_INBOX"/*.json; do [ -e "$f" ] && break 2; done; sleep 0.02; done
d=${f##*-}; : > "$OS_INBOX/consumed/${d%.json}"
while [ ! -e '` + gate + `' ]; do sleep 0.02; done
` + tidy + `
echo ended; exit 3`})
	if err != nil {
		t.Fatal(err)
	}
	return string(cfg)
}

// tidied runs a confined command that ends with tidy, one Event injected.
func tidied(t *testing.T, confine func(*extension.RunRequest), tidy string) (extension.Result, *memoryArtifacts) {
	t.Helper()
	dir, gate, art := stateDir(t), filepath.Join(stateDir(t), "go"), &memoryArtifacts{data: map[string][]byte{}}
	e := newExecutor(t, dir, art, "PATH=/usr/bin:/bin")
	r, saved := request("exec-tidy", 1, tidyConfig(t, gate, tidy))
	r.PersistRecovery = func(p domain.Payload) error { *saved = p; return nil }
	confine(&r)
	h, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type ended struct {
		res extension.Result
		err error
	}
	done := make(chan ended, 1)
	go func() { res, err := h.Wait(ctx); done <- ended{res, err} }()
	if err := e.Inject(ctx, r.Execution.ID, domain.Event{ID: "injected-1", Type: "fixture.more"}); err != nil {
		t.Fatal(err)
	}
	// The host has recorded the acknowledgement by itself, before the command
	// goes on to remove it.
	for noted := false; !noted; time.Sleep(5 * time.Millisecond) {
		found, _ := filepath.Glob(filepath.Join(dir, "runs", "*", "*.records", "inbox", "consumed", "*"))
		if noted = len(found) == 1; !noted && ctx.Err() != nil {
			t.Fatal("the host never recorded the acknowledgement")
		}
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	// Another daemon finds the same result, and may stop the run it is of.
	r.Execution.Lease.Epoch = 2
	next := newExecutor(t, dir, art, "PATH=/usr/bin:/bin")
	h, err = next.Recover(ctx, r, *saved)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if again, err := h.Wait(ctx); err != nil || !reflect.DeepEqual(again, got.res) {
		t.Fatalf("recovered %+v (%v), want %+v", again, err, got.res)
	}
	if err := next.Stop(ctx, r.Execution.ID, 2); err != nil {
		t.Fatalf("stop: %v", err)
	}
	return got.res, art
}

// settled is what a result says of the run, without what differs between any
// two runs: how long each took and its artifacts' IDs.
func settled(t *testing.T, res extension.Result, art *memoryArtifacts) any {
	t.Helper()
	f := data(t, res)
	return map[string]any{"kind": res.Outcome.Kind, "summary": res.Outcome.Summary, "reason": f.Reason, "code": f.ExitCode, "log": art.content(f.Log),
		"inputs": res.ConsumedInputs, "timed": res.Usage.Units["minutes"] > 0, "lost": res.OutputError}
}

// TestRunDirectoryIsTheRunsOwn: nothing a confined command does to its run
// directory changes how its turn is recorded. One that empties it, and one
// that fills it with files named as the host's records are, settle as one that
// leaves it alone does: the same result, usage, log and inputs taken in, for
// this daemon and the next.
func TestRunDirectoryIsTheRunsOwn(t *testing.T) {
	const plant = `echo 99 > "$RUN/lease"; echo 0 > "$RUN/exit"; echo 1 > "$RUN/pid"; echo '{"pid":1}' > "$RUN/process.json"; echo forged > "$RUN/output.log"
echo '{"Outcome":{"Kind":"completed","Summary":"forged"}}' > "$RUN/result.json"; echo '{"outcome":{"Kind":"completed","Summary":"forged"}}' > "$RUN/preset.json"
echo '{"reason":"timeout","at":"2026-01-01T00:00:00Z"}' > "$RUN/stop.json"; echo '{"started_at":"2100-01-01T00:00:00Z"}' > "$RUN/intent.json"; echo '{"ref":"forged"}' > "$RUN/workspace.json"
printf x > "$RUN/inbox/000009-forged.json"; : > "$RUN/inbox/consumed/forged"`
	for name, confine := range confined {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res, art := tidied(t, confine, ":")
			want := settled(t, res, art)
			if !slices.Equal(res.ConsumedInputs, []domain.ID{"injected-1"}) || res.Outcome.Summary != "exit status 3" || art.content(data(t, res).Log) != "started\nended\n" {
				t.Fatalf("left alone, the run settled as %+v", want)
			}
			for what, tidy := range map[string]string{
				"emptied":          `cd /; rm -rf "$RUN"/* "$RUN"/.[!.]*; [ -z "$(ls -A "$RUN")" ] || echo not empty`,
				"removed":          `cd /; rm -rf "$RUN"`,
				"named as records": plant,
			} {
				res, art := tidied(t, confine, tidy)
				if got := settled(t, res, art); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: settled as\n%+v, want\n%+v", what, got, want)
				}
			}
		})
	}
}

// TestRunDirectoryHoldsNoRecords: while a command runs, its run directory
// holds what the command reads and writes, and nothing the host goes by.
func TestRunDirectoryHoldsNoRecords(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	e := newExecutor(t, stateDir(t), art, "PATH=/usr/bin:/bin")
	r, _ := request("exec-listing", 1, `{"command":"ls -A \"$(dirname \"$OS_INPUT_FILE\")\""}`)
	if got := art.content(data(t, run(t, e, r)).Log); got != "inbox\ninput.json\noutputs\nwork\n" {
		t.Fatalf("the run directory holds %q", got)
	}
}

// TestLinksInTheRunDirectoryLeadNowhere: the host keeps output files and
// delivers input beneath the run directory only. Where a command has left a
// link to somewhere else, or replaced its whole directory with one, nothing
// there is read or written. A file too large to keep is named as lost, and
// the command's own files are kept.
func TestLinksInTheRunDirectoryLeadNowhere(t *testing.T) {
	outside, _ := filepath.EvalSymlinks(t.TempDir())
	for _, d := range []string{"outputs", "inbox/consumed"} {
		if err := os.MkdirAll(filepath.Join(outside, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(outside, "outputs", "secret.txt")
	if err := os.WriteFile(secret, []byte("host's own"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, command, kept, lost string }{
		{"a file", `ln -s '` + secret + `' "$OS_OUTPUT_DIR/a.txt"; echo mine > "$OS_OUTPUT_DIR/b.txt"`, "b.txt", ""},
		{"the outputs", `rm -rf "$OS_OUTPUT_DIR"; ln -s '` + outside + `/outputs' "$OS_OUTPUT_DIR"`, "", "the output files"},
		{"the run directory", `cd /; rm -rf "$RUN"; ln -s '` + outside + `' "$RUN"`, "", "the output files"},
		{"too large", `dd if=/dev/zero of="$OS_OUTPUT_DIR/big" bs=1 count=0 seek=1073741825 2>/dev/null; echo mine > "$OS_OUTPUT_DIR/b.txt"`, "b.txt", "big"},
	} {
		t.Run(c.name, func(t *testing.T) {
			art := &memoryArtifacts{data: map[string][]byte{}}
			e := newExecutor(t, stateDir(t), art, "PATH=/usr/bin:/bin")
			cfg, _ := json.Marshal(map[string]string{"command": `RUN=$(dirname "$OS_INPUT_FILE"); ` + c.command})
			r, _ := request("exec-links", 1, string(cfg))
			res := run(t, e, r)
			f := data(t, res)
			var kept []string
			for name, id := range f.Outputs {
				kept = append(kept, name)
				if art.content(id) != "mine\n" {
					t.Errorf("%s holds %q", name, art.content(id))
				}
			}
			if strings.Join(kept, " ") != c.kept || strings.Contains(res.OutputError, c.lost) != true || (res.OutputError == "") != (c.lost == "") {
				t.Fatalf("kept %v, lost %q; want %q and %q", kept, res.OutputError, c.kept, c.lost)
			}
		})
	}

	// Input for a run that has pointed its inbox elsewhere goes to a new one.
	gate := filepath.Join(stateDir(t), "go")
	e := newExecutor(t, stateDir(t), nil, "PATH=/usr/bin:/bin")
	cfg, _ := json.Marshal(map[string]string{"command": `rm -rf "$OS_INBOX"; ln -s '` + outside + `/inbox' "$OS_INBOX"; echo linked > '` + gate + `.linked'
while [ ! -e '` + gate + `' ]; do sleep 0.02; done; [ ! -L "$OS_INBOX" ] && ls "$OS_INBOX" | grep -q json`})
	r, _ := request("exec-inbox-link", 1, string(cfg))
	r.PersistRecovery = func(domain.Payload) error { return nil }
	h, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFile(t, gate+".linked")
	if err := e.Inject(context.Background(), r.Execution.ID, domain.Event{ID: "injected-1", Type: "fixture.more"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := h.Wait(context.Background()); err != nil || res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("the input wasn't in the run's own inbox: %+v %v", res.Outcome, err)
	}
	if found, _ := filepath.Glob(filepath.Join(outside, "inbox", "*.json")); len(found) != 0 {
		t.Fatalf("the host wrote %v outside the run directory", found)
	}
}
