package claudecode_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// Erasing ended Work removes what claude kept of its session (its transcript,
// what is beside it, and what claude files under the session's ID), its tasks'
// logs and its private directory, though what a turn resumes from went when the
// Work ended. It names the keys its tasks' Events are on, and waits for a task
// that still runs. Another session's files stay.
func TestEraseWork(t *testing.T) {
	th, handle := liveTurn(t, nil)
	ctx := context.Background()
	task := th.start(ctx, map[string]any{"command": `echo zanzibar; while :; do sleep 0.05; done`})
	log := task["log"].(string)
	waitFor(t, "the task's log", func() bool { b, _ := os.ReadFile(log); return strings.Contains(string(b), "zanzibar") })
	th.release(handle)
	transcripts, err := filepath.Glob(filepath.Join(th.config, "projects", "*", "*.jsonl"))
	if err != nil || len(transcripts) != 1 {
		t.Fatalf("the turn kept transcripts %v %v", transcripts, err)
	}
	project, session := filepath.Dir(transcripts[0]), strings.TrimSuffix(filepath.Base(transcripts[0]), ".jsonl")
	ours := []string{transcripts[0], filepath.Join(project, session, "tool-results", "1.txt"), filepath.Join(th.config, "todos", session+"-agent-1.json"), filepath.Join(th.config, "file-history", session, "a@v1")}
	const other = "11111111-2222-4333-8444-555555555555"
	theirs := []string{filepath.Join(project, other+".jsonl"), filepath.Join(th.config, "todos", other+"-agent-1.json"), filepath.Join(th.config, "settings.json")}
	for _, path := range append(ours[1:], theirs...) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("zanzibar"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	th.store.setWork(domain.Work{ID: "work/t", ScopeID: "eng", State: domain.WorkCompleted})
	if _, err = th.e.EraseWork(ctx, "work/t"); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("erased while a task runs: %v", err)
	}
	th.ended(1)
	want := []domain.CorrelationKey{{Source: "claude-code", ExternalID: "task/" + task["task"].(string)}}
	for range 2 {
		if keys, err := th.e.EraseWork(ctx, "work/t"); err != nil || !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys %v %v, want %v", keys, err, want)
		}
	}
	for _, path := range append(ours, log) {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there", path)
		}
	}
	for _, path := range theirs {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("another session's file went: %v", err)
		}
	}
	if dirs, _ := os.ReadDir(filepath.Join(th.state, "work")); len(dirs) != 0 {
		t.Errorf("the Work's directory is still there: %v", dirs)
	}
	if rec := th.store.record(t, "work/t"); len(rec) != 0 {
		t.Errorf("a turn could still go on: %v", rec)
	}
}
