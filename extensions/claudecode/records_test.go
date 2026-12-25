package claudecode_test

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

// confined are the ways a binding confines a turn, each running the launch on
// the host: what is tested is what the host goes by, not the boundary.
var confined = map[string]func(*harness, *extension.RunRequest){
	"sandbox": func(_ *harness, r *extension.RunRequest) { r.Context.Sandbox = &recordingBroker{} },
	"container": func(h *harness, r *extension.RunRequest) {
		r.Context.Container, r.Context.ContainerHome = &fakeContainer{}, filepath.Join(h.root, "homes", "w")
	},
}

// tidied runs a confined turn that ends with the shell commands tidy, its run
// directory in $RUN, after it took in one Event injected into it.
func tidied(t *testing.T, confine func(*harness, *extension.RunRequest), tidy string) map[string]any {
	t.Helper()
	h := newHarness(t)
	if err := os.MkdirAll(filepath.Join(h.root, "homes", "w"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.fake, "tidy"), []byte(tidy+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := h.executor()
	r, saved := h.request("work/tidy", "exec-tidy", 1, map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_MESSAGES": "2"}})
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/x.sock", "tok-1"
	confine(h, &r)
	handle, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(h.fake, "started"))
	if err := e.Inject(context.Background(), r.Execution.ID, domain.Event{ID: "injected-1", Type: "fixture.more"}); err != nil {
		t.Fatal(err)
	}
	res := h.wait(handle)
	// Another daemon finds the same result, and may stop the turn it is of.
	r.Execution.Lease.Epoch = 2
	next := h.executor()
	handle, err = next.Recover(context.Background(), r, *saved)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if again := h.wait(handle); !reflect.DeepEqual(again, res) {
		t.Fatalf("recovered %+v, want %+v", again, res)
	}
	if err := next.Stop(context.Background(), r.Execution.ID, 2); err != nil {
		t.Fatalf("stop: %v", err)
	}
	// What the result says of the turn, without what differs between any two.
	d := dataOf(t, res)
	transcript := string(h.art.data[d.Transcript])
	return map[string]any{"kind": res.Outcome.Kind, "summary": res.Outcome.Summary, "status": d.Status, "reason": d.Reason, "models": d.Models, "tokens": *d.Tokens,
		"input": *res.Usage.InputTokens, "output": *res.Usage.OutputTokens, "cost": *res.Usage.Cost, "inputs": res.ConsumedInputs, "injected": *d.Injected,
		"lost": res.OutputError, "transcript": strings.Count(transcript, "\n"), "log": string(h.art.data[d.Log])}
}

// TestRunDirectoryIsTheRunsOwn: nothing a confined turn does to its run
// directory changes how it is recorded. One that empties it, and one that
// fills it with files named as the host's records are, settle as one that
// leaves it alone does: the same Work, result, usage, transcript and inputs
// taken in, for this daemon and the next.
func TestRunDirectoryIsTheRunsOwn(t *testing.T) {
	const plant = `echo 99 > "$RUN/lease"; echo 0 > "$RUN/exit"; echo 1 > "$RUN/pid"; echo '{"pid":1}' > "$RUN/process.json"; echo forged > "$RUN/err.log"
echo '{"execution_id":"other","work_id":"work/other","scope_id":"other"}' > "$RUN/turn.json"; echo '{"ref":"forged"}' > "$RUN/workspace.json"
echo '{"Outcome":{"Kind":"completed","Summary":"forged"}}' > "$RUN/result.json"; echo '{"reason":"timeout","at":"2026-01-01T00:00:00Z"}' > "$RUN/stop.json"
echo '{"accepted":["forged"],"consumed":["forged"]}' > "$RUN/injected.json"; : > "$RUN/reply_asked"
echo '{"type":"result","subtype":"success","is_error":false,"result":"forged","total_cost_usd":9}' > "$RUN/out.jsonl"`
	for name, confine := range confined {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := tidied(t, confine, ":")
			if want["summary"] != "turn 1" || want["status"] != "review" || !slices.Equal(want["inputs"].([]domain.ID), []domain.ID{"ev-exec-tidy", "injected-1"}) || want["transcript"] == 0 {
				t.Fatalf("left alone, the turn settled as %+v", want)
			}
			for what, tidy := range map[string]string{
				"emptied":          `rm -rf "$RUN"/* "$RUN"/.[!.]*; [ -z "$(ls -A "$RUN")" ] || echo not empty >&2`,
				"removed":          `rm -rf "$RUN"`,
				"named as records": plant,
			} {
				if got := tidied(t, confine, tidy); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: settled as\n%+v, want\n%+v", what, got, want)
				}
			}
		})
	}
}

// TestRunDirectoryHoldsNoRecords: while a turn runs, its run directory holds
// what claude reads and writes, and nothing the host goes by.
func TestRunDirectoryHoldsNoRecords(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.fake, "tidy"), []byte(`ls -A "$RUN" > "$f/listing"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := h.request("work/list", "exec-list", 1, nil)
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/x.sock", "tok-1"
	r.Context.Sandbox = &recordingBroker{}
	h.run(h.executor(), r)
	if got, _ := os.ReadFile(filepath.Join(h.fake, "listing")); string(got) != "mcp.json\ntmp\ntoken\n" {
		t.Fatalf("the run directory holds %q", got)
	}
}

// TestTurnLiveAcrossTheUpgradeSettles: a turn an older version launched, with
// its records in its run directory, is adopted by this one and settles from
// the records where they are. Another that is still running is stopped by them.
func TestTurnLiveAcrossTheUpgradeSettles(t *testing.T) {
	h := newHarness(t)
	h.mode("wait")
	e := h.executor()
	stdin := filepath.Join(h.root, "stdin")
	if err := os.WriteFile(stdin, []byte(`{"message":{"content":"go","role":"user"},"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + h.root, "CLAUDE_CONFIG_DIR=" + h.config, "FAKE_DIR=" + h.fake}
	r, _ := h.request("work/older", "exec-older", 2, nil)
	dir, saved, err := e.LaunchOlder(r.Work, r.Execution.ID, "0123456789abcdef0123456789abcdef", stdin, env, h.binary, "-p", "--session-id", "older")
	if err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(h.fake, "pid"))
	live, err := e.Live(context.Background(), r.Execution.ID, 0)
	if err != nil || len(live) != 3 || !strings.Contains(string(live[1].Content), `"isReplay":true`) {
		t.Fatalf("its output so far: %+v, %v", live, err)
	}
	handle, err := e.Recover(context.Background(), r, saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.fake, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := h.wait(handle)
	if d := dataOf(t, res); res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "turn 1" || d.Status != "review" || *res.Usage.InputTokens != 113 || h.art.data[d.Transcript] == nil {
		t.Fatalf("settled %+v, usage %+v", res.Outcome, res.Usage)
	}
	if _, err := os.Stat(filepath.Join(dir, "result.json")); err != nil {
		t.Fatalf("the result isn't with the turn's own records: %v", err)
	}
	if _, err := os.Stat(dir + ".records"); err == nil {
		t.Fatal("records were made for a turn that has its own")
	}

	r, _ = h.request("work/older-stopped", "exec-older-stopped", 2, nil)
	dir, _, err = e.LaunchOlder(r.Work, r.Execution.ID, "fedcba9876543210fedcba9876543210", stdin, env, "/bin/sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	// The harness's clock stands still, so the grace never passes by itself.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := e.Stop(ctx, r.Execution.ID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "stop.json")); err != nil {
		t.Fatalf("the turn wasn't stopped by its records: %v", err)
	}
	if err := e.Forget(ctx, r.Execution.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(dir)); err == nil {
		t.Fatal("forgetting the turn left its files")
	}
}
