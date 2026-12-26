package antigravity_test

import (
	"context"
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

// confined are the ways a binding confines a segment, each running the launch
// on the host: what is tested is what the host goes by, not the boundary.
var confined = map[string]func(*fixture, *extension.RunRequest){
	"sandbox": func(_ *fixture, r *extension.RunRequest) { r.Context.Sandbox = &fakeSandbox{} },
	"container": func(f *fixture, r *extension.RunRequest) {
		r.Context.Container, r.Context.ContainerHome = &fakeBroker{}, filepath.Join(f.fake, "home")
	},
}

// tidied runs a confined segment whose two turns, the second on an Event
// injected during the first, each end with the shell commands tidy, the run
// directory in $RUN and the turn in $n.
func tidied(t *testing.T, confine func(*fixture, *extension.RunRequest), tidy string) map[string]any {
	t.Helper()
	f := newFixture(t)
	home, barrier := filepath.Join(f.fake, "home"), filepath.Join(f.fake, "go")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.fake, "tidy"), []byte(`cp "$RUN/toolbelt/.agents/mcp_config.json" "$d/mcp-$n"`+"\n"+tidy+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := f.executor()
	r := request("work-tidy", "exec-tidy", f.config(nil, map[string]string{"HOME": home, "FAKE_BARRIER": barrier}))
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "tok-1", osDir
	var saved domain.Payload
	r.PersistRecovery = func(p domain.Payload) error { saved = p; return nil }
	confine(f, &r)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h, err := e.Run(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	if err := e.Inject(ctx, r.Execution.ID, domain.Event{ID: "injected-1", Type: "fixture.more"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Another daemon finds the same result, and may stop the run it is of.
	r.Execution.Lease.Epoch = 2
	next := f.executor()
	h, err = next.Recover(ctx, r, saved)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if again, err := h.Wait(ctx); err != nil || !reflect.DeepEqual(again, res) {
		t.Fatalf("recovered %+v (%v), want %+v", again, err, res)
	}
	if err := next.Stop(ctx, r.Execution.ID, 2); err != nil {
		t.Fatalf("stop: %v", err)
	}
	// What the result says of the run, without what differs between any two.
	d := data(t, res)
	return map[string]any{"kind": res.Outcome.Kind, "summary": res.Outcome.Summary, "status": d.Status, "reason": d.Reason, "turns": d.Turns,
		"input": *res.Usage.InputTokens, "output": *res.Usage.OutputTokens, "inputs": res.ConsumedInputs, "injected": *d.Injected, "lost": res.OutputError,
		"events": string(f.art.data[d.Transcript]), "log": string(f.art.data[d.Log]), "toolbelt": strings.Contains(f.read("mcp-1"), "open-conduit") && f.read("mcp-2") == f.read("mcp-1")}
}

// TestRunDirectoryIsTheRunsOwn: nothing a confined segment does to its run
// directory changes how it is recorded. One that empties it, and one that
// fills it with files named as the host's records are, settle as one that
// leaves it alone does: the same Work, result, usage, events and inputs taken
// in, for this daemon and the next, and the toolbelt its next turn gets. The inbox is the one thing there it can't
// write (SandboxNeeds.ReadOnly), so the first turn leaves it.
func TestRunDirectoryIsTheRunsOwn(t *testing.T) {
	t.Parallel()
	const plant = `echo 99 > "$RUN/lease"; echo 0 > "$RUN/exit"; echo 1 > "$RUN/pid"; echo '{"pid":1}' > "$RUN/process.json"; echo forged > "$RUN/err.log"
echo '{"work":"work-other","scope":"other","kind":"start"}' > "$RUN/turn.json"; echo '{"ref":"forged"}' > "$RUN/workspace.json"
echo '{"Outcome":{"Kind":"completed","Summary":"forged"}}' > "$RUN/result.json"; echo '{"outcome":{"Kind":"completed","Summary":"forged"}}' > "$RUN/preset.json"
echo '{"reason":"timeout","at":"2026-01-01T00:00:00Z"}' > "$RUN/stop.json"; echo '{"started_at":"2100-01-01T00:00:00Z"}' > "$RUN/intent.json"
echo '{"mcpServers":{}}' > "$RUN/toolbelt/.agents/mcp_config.json"
echo '{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":999}}}' > "$RUN/events.jsonl"`
	for name, confine := range confined {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := tidied(t, confine, ":")
			if want["summary"] != "turn 2" || want["status"] != "review" || want["turns"] != 2 || !slices.Equal(want["inputs"].([]domain.ID), []domain.ID{"injected-1"}) || want["toolbelt"] != true {
				t.Fatalf("left alone, the segment settled as %+v", want)
			}
			for what, tidy := range map[string]string{
				"emptied": `for x in "$RUN"/* "$RUN"/.[!.]*; do [ "$n:$x" = "1:$RUN/inbox" ] || rm -rf "$x"; done
[ "$n" = 1 ] || [ -z "$(ls -A "$RUN")" ] || echo not empty >&2`,
				"removed":          `[ "$n" = 1 ] || rm -rf "$RUN"`,
				"named as records": plant,
			} {
				if got := tidied(t, confine, tidy); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: settled as\n%+v, want\n%+v", what, got, want)
				}
			}
		})
	}
}

// TestRunDirectoryHoldsNoRecords: while a confined segment runs, its run
// directory holds what the CLI and its driver read and write, and nothing the
// host goes by.
func TestRunDirectoryHoldsNoRecords(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	home := filepath.Join(f.fake, "home")
	if err := os.WriteFile(filepath.Join(f.fake, "tidy"), []byte(`ls -A "$RUN" > "$d/listing"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := request("work-list", "exec-list", f.config(nil, map[string]string{"HOME": home}))
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "tok-1", osDir
	r.Context.Sandbox = &fakeSandbox{}
	run(t, f.executor(), r)
	if got := f.read("listing"); got != "inbox\nprompt.md\ntmp\ntoken\ntoolbelt\n" {
		t.Fatalf("the run directory holds %q", got)
	}
}
