package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/internal/tui"
	"github.com/open-conduit/open-conduit/storage"
)

// historyExecutor is a fake executor whose result is chosen per request. It
// publishes a log artifact like any real executor and records Forget calls.
type historyExecutor struct {
	caps      domain.Capabilities
	artifacts storage.Artifacts
	result    func(extension.RunRequest) extension.Result
	block     chan struct{}
	mu        sync.Mutex
	forgotten []domain.ID
}

type historyHandle struct {
	result extension.Result
	block  chan struct{}
}

func (h historyHandle) Wait(ctx context.Context) (extension.Result, error) {
	if h.block != nil {
		select {
		case <-h.block:
		case <-ctx.Done():
			return extension.Result{}, ctx.Err()
		}
	}
	return h.result, nil
}

func (e *historyExecutor) Capabilities() domain.Capabilities { return e.caps }
func (e *historyExecutor) Run(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	if err := r.PersistRecovery(domain.Payload{Schema: "fixture.history.v1", Data: json.RawMessage(`{}`)}); err != nil {
		return nil, err
	}
	res := e.result(r)
	w, err := e.artifacts.Create(ctx, "text/plain; charset=utf-8")
	if err != nil {
		return nil, err
	}
	if _, err = w.Write([]byte("log of " + string(r.Execution.ID) + " triggered by " + r.Trigger.Type + "\n")); err != nil {
		return nil, err
	}
	ref, err := w.Commit(ctx)
	if err != nil {
		return nil, err
	}
	res.Artifacts = append([]domain.ArtifactRef{ref}, res.Artifacts...)
	return historyHandle{result: res, block: e.block}, nil
}
func (e *historyExecutor) Recover(context.Context, extension.RunRequest, domain.Payload) (extension.RunHandle, error) {
	return nil, extension.ErrNotAdoptable
}
func (e *historyExecutor) Forget(_ context.Context, id domain.ID) error {
	e.mu.Lock()
	e.forgotten = append(e.forgotten, id)
	e.mu.Unlock()
	return nil
}

func typeRoute(typ, kind string) routingHandlerFunc {
	return func(in extension.RouteInput) (extension.RouteDecision, error) {
		ev := in.Event.Event
		if ev.Type != typ || ev.CorrelationKey == nil {
			return extension.RouteDecision{}, nil
		}
		return extension.RouteDecision{Match: true, CreateID: domain.ID("work/" + ev.CorrelationKey.ExternalID), Kind: kind}, nil
	}
}

func mixedConfig() string {
	return `{
  "version": 1, "settings": {}, "connections": [],
  "scopes": [{
    "id": "ops", "name": "Operations",
    "authorization": {"connections": [], "operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "read_scopes": []},
    "bindings": [
      {"name": "run", "executor": "shell", "requires": {"toolbelt": "cli"}, "operations": ["read_context"], "secret_names": ["api"], "config": {"command": "echo shell-run-output; exit 0"}},
      {"name": "agent", "executor": "agent", "requires": {"toolbelt": "mcp"}, "operations": ["read_context"], "secret_names": [], "config": {}},
      {"name": "job", "executor": "job", "requires": {}, "operations": [], "secret_names": [], "config": {}}
    ],
    "routes": [
      {"name": "conversations", "handler": "agent", "binding": "agent", "active_policy": "queue", "config": {}},
      {"name": "jobs", "handler": "job", "binding": "job", "active_policy": "queue", "config": {}},
      {"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": {}}
    ],
    "secret_refs": {"api": "cmd:printf shell-secret"}
  }]
}`
}

func mixedHost(t *testing.T, kept int) (*shellHost, *historyExecutor, *historyExecutor, *conformance.Clock) {
	t.Helper()
	state, bin := shellState(t, mixedConfig())
	tokens, cost := uint64(1200), 0.042
	out := uint64(300)
	agent := &historyExecutor{caps: domain.Capabilities{Toolbelt: extension.ToolbeltMCP}, result: func(extension.RunRequest) extension.Result {
		return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "answered"}, Usage: extension.Usage{InputTokens: &tokens, OutputTokens: &out, Cost: &cost, Currency: "USD"}}
	}}
	job := &historyExecutor{caps: domain.Capabilities{Toolbelt: extension.ToolbeltNone}, result: func(r extension.RunRequest) extension.Result {
		if r.Execution.Attempt == 1 {
			return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "job exit 2"}}
		}
		return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "job ok"}}
	}}
	clock := conformance.NewClock()
	h := newShellHostWith(t, state, bin, clock, "daemon", false, shellHostOptions{telemetry: true, kept: kept, ingress: true,
		executors: map[string]extension.Executor{"agent": agent, "job": job},
		handlers:  map[string]extension.RouteHandler{"agent": typeRoute("operator.agent", "fixture.conversation"), "job": typeRoute("operator.job", "fixture.job")}})
	agent.artifacts, job.artifacts = h.artifacts, h.artifacts
	return h, agent, job, clock
}

func (h *shellHost) runOnce(work string) domain.ID {
	h.t.Helper()
	a, err := h.scheduler.Start(context.Background(), domain.ID(work))
	if err != nil {
		h.t.Fatal(err)
	}
	h.observe(a)
	return a.Lease.ExecutionID
}

func runKeys(t *testing.T, c *client.Client, ctx context.Context, q url.Values) []map[string]json.RawMessage {
	t.Helper()
	var page struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := c.Do(ctx, "GET", "runs", q, nil, "", &page); err != nil {
		t.Fatal(err)
	}
	return page.Items
}

// TestUnifiedHistoryMixedExecutors is the 02-08 history/TUI contract: a real
// shell attempt and fake agent/job attempts are queried and rendered through
// one record shape and one view, with trigger, state, outcome, attempts,
// usage, artifact access and a single retention policy.
func TestUnifiedHistoryMixedExecutors(t *testing.T) {
	ctx := context.Background()
	h, agent, job, clock := mixedHost(t, 1)
	c := h.operator()
	agentWork := h.submit("operator.agent", "agent-1", "agent-1").RoutedWorkID
	jobWork := h.submit("operator.job", "job-1", "job-1").RoutedWorkID
	shellWork := h.submit("operator.requested", "shell-1", "shell-1").RoutedWorkID
	agentRun := h.runOnce(agentWork)
	jobRun1 := h.runOnce(jobWork)
	shellRun := h.runOnce(shellWork)

	// Retry status is visible on the failed attempt before the retry runs.
	failed, err := c.Run(ctx, string(jobRun1))
	if err != nil || failed.Retry == nil || failed.Retry.FailureCount != 1 || !failed.Retry.Blocked || failed.Retry.EligibleAt == "" {
		t.Fatalf("failed job run retry status: %+v %v", failed.Retry, err)
	}
	clock.Advance(6 * time.Minute)
	if _, err = h.scheduler.Poll(ctx, h.timers, 20); err != nil {
		t.Fatal(err)
	}
	jobRun2 := h.runOnce(jobWork)

	page, err := c.Runs(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("history has %d runs", len(page.Items))
	}
	byID := map[string]client.Run{}
	for _, r := range page.Items {
		byID[r.ID] = r
		if r.Trigger == nil || r.Trigger.Type == "" || r.State == "" || r.Outcome == nil || r.Attempt == 0 || r.Executor == "" || r.ConfigGeneration != "1" || len(r.Artifacts) == 0 || r.Retention.State != "retained" || r.StartedAt == "" || r.FinishedAt == "" || !r.ResourceExcluded {
			t.Fatalf("incomplete run record: %+v", r)
		}
	}
	a := byID[string(agentRun)]
	if a.Executor != "agent" || a.WorkKind != "fixture.conversation" || a.Usage == nil || *a.Usage.InputTokens != 1200 || *a.Usage.Cost != 0.042 || a.Usage.Currency != "USD" || a.Outcome.Summary != "answered" {
		t.Fatalf("agent run: %+v usage %+v", a, a.Usage)
	}
	s := byID[string(shellRun)]
	if s.Executor != "shell" || s.Usage != nil && (s.Usage.Cost != nil || s.Usage.InputTokens != nil) || s.Outcome.Summary != "exit status 0" || s.Trigger.Type != "operator.requested" {
		t.Fatalf("shell run: %+v", s)
	}
	j2 := byID[string(jobRun2)]
	if j2.Attempt != 2 || j2.Trigger.Type != "core.retry.due" || j2.Outcome.Summary != "job ok" || j2.Retry != nil {
		t.Fatalf("retried job run: %+v", j2)
	}
	// One schema for every executor: identical top-level keys modulo
	// optional fields that only appear when present.
	optional := map[string]bool{"usage": true, "retry": true, "current_trigger": true, "deadline": true, "remaining_timeout_seconds": true, "wait_id": true, "wake_event_id": true}
	var reference []string
	for _, item := range runKeys(t, c, ctx, nil) {
		var keys []string
		for k := range item {
			if !optional[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		if reference == nil {
			reference = keys
		} else if strings.Join(keys, ",") != strings.Join(reference, ",") {
			t.Fatalf("run schema differs by executor: %v vs %v", keys, reference)
		}
	}
	for q, want := range map[string]int{"executor=agent": 1, "executor=shell": 1, "work_kind=fixture.job": 2, "outcome=failed": 1, "executor_binding=job": 2, "state=completed": 3} {
		k, v, _ := strings.Cut(q, "=")
		got, err := c.Runs(ctx, url.Values{k: {v}})
		if err != nil || len(got.Items) != want {
			t.Fatalf("filter %s: %d %v", q, len(got.Items), err)
		}
	}

	// Newest first, one run is a Work's latest; a page of the default order
	// is its oldest. An unknown sort is refused.
	for sortBy, want := range map[string]string{"-created": string(jobRun2), "created": string(jobRun1)} {
		got, err := c.Runs(ctx, url.Values{"work_id": {string(jobWork)}, "sort": {sortBy}, "limit": {"1"}})
		if err != nil || len(got.Items) != 1 || got.Items[0].ID != want || got.NextCursor == "" {
			t.Fatalf("sort %s: %+v %v", sortBy, got.Items, err)
		}
		next, err := c.Runs(ctx, url.Values{"work_id": {string(jobWork)}, "sort": {sortBy}, "limit": {"1"}, "cursor": {got.NextCursor}})
		if err != nil || len(next.Items) != 1 || next.Items[0].ID == want {
			t.Fatalf("sort %s second page: %+v %v", sortBy, next.Items, err)
		}
	}
	if _, err := c.Runs(ctx, url.Values{"sort": {"updated"}}); err == nil {
		t.Fatal("runs took sort=updated")
	}

	// The same row/detail code renders every executor's attempt.
	now := time.Now()
	for _, r := range page.Items {
		row := runview.Row(r, now)
		if !strings.Contains(row, r.State) || !strings.Contains(row, r.ExecutorBinding) || !strings.Contains(row, runview.TriggerText(r)) || !strings.Contains(row, r.Outcome.Kind) {
			t.Fatalf("row for %s: %q", r.ID, row)
		}
	}
	detail := runview.Detail(a, []client.Run{a}, now)
	for _, want := range []string{"operator.agent", "agent", "answered", "in 1200", "cost 0.0420 USD", "Attempts for this work", a.Artifacts[0].ID} {
		if !strings.Contains(detail, want) {
			t.Fatalf("agent detail lacks %q:\n%s", want, detail)
		}
	}

	// Interactive model over the real management API: list, detail with the
	// Work's attempts, and log access.
	m := tui.New(c, time.Hour)
	batch := m.Init()().(tea.BatchMsg)
	model, _ := m.Update(batch[0]())
	view := model.View()
	for _, id := range []domain.ID{agentRun, jobRun1, jobRun2, shellRun} {
		r := byID[string(id)]
		if !strings.Contains(view, r.Executor) || !strings.Contains(view, r.WorkKind) {
			t.Fatalf("list view lacks %s:\n%s", id, view)
		}
	}
	// List every turn (g), then select the first job attempt (the list is
	// newest first).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})
	runs, _ := tui.FetchRuns(c, "")
	target := -1
	for i, r := range runs {
		if r.ID == string(jobRun1) {
			target = i
		}
	}
	for i := 0; i < target; i++ {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	model, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model, _ = model.Update(cmd())
	view = model.View()
	for _, want := range []string{"Run " + string(jobRun1), "job exit 2", "Attempts for this work", "core.retry.due", "job ok"} {
		if !strings.Contains(view, want) {
			t.Fatalf("detail view lacks %q:\n%s", want, view)
		}
	}
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	model, _ = model.Update(cmd())
	if view = model.View(); !strings.Contains(view, "log of "+string(jobRun1)+" triggered by operator.job") {
		t.Fatalf("log view:\n%s", view)
	}

	// One retention policy for every executor (kept_executions=1 per Work):
	// the older job attempt expires, metadata stays, content and executor
	// state are released, and the view reports it.
	result, err := h.scheduler.SweepRetention(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Expired) != 1 || result.Expired[0] != jobRun1 || len(result.Released) != 1 || result.Pending != 0 {
		t.Fatalf("retention sweep: %+v", result)
	}
	if job.forgotten == nil || job.forgotten[0] != jobRun1 || agent.forgotten != nil {
		t.Fatalf("executor Forget: job %v agent %v", job.forgotten, agent.forgotten)
	}
	expired, err := c.Run(ctx, string(jobRun1))
	if err != nil || expired.Retention.State != "expired" || !expired.Retention.ContentReleased || expired.Outcome == nil || expired.Outcome.Summary != "job exit 2" || len(expired.Artifacts) != 1 {
		t.Fatalf("expired run keeps metadata: %+v %v", expired, err)
	}
	var b strings.Builder
	var api *client.Error
	if err = c.ArtifactContent(ctx, expired.Artifacts[0].ID, "", &b); !errors.As(err, &api) || !strings.Contains(api.Error(), "artifact_expired") {
		t.Fatalf("expired artifact content: %v", err)
	}
	if again, err := h.scheduler.SweepRetention(ctx, 100); err != nil || len(again.Expired)+len(again.Released) != 0 {
		t.Fatalf("second sweep not idempotent: %+v %v", again, err)
	}
	rs := recordSet(h.records())
	rs.one(t, "execution.retention_expired", forExecution(jobRun1))
	agentDone := rs.one(t, "execution.completed", forExecution(agentRun))
	if agentDone.Usage == nil || agentDone.Usage.InputTokens == nil || *agentDone.Usage.InputTokens != 1200 || agentDone.Usage.Cost == nil || agentDone.Usage.Currency != "USD" {
		t.Fatalf("executor usage report not on outcome telemetry: %+v", agentDone)
	}
	shellDone := rs.one(t, "execution.completed", forExecution(shellRun))
	if shellDone.Usage == nil {
		t.Fatalf("a shell run's minutes are not on its telemetry: %+v", shellDone)
	}
	if _, ok := shellDone.Usage.Units["minutes"]; !ok {
		t.Fatalf("a shell run's minutes are not on its telemetry: %+v", shellDone.Usage)
	}

	// The same history is available through the operator CLI.
	var out, errOut strings.Builder
	args := []string{"--endpoint", h.endpoint, "--token-file", filepath.Join(h.state, "private", "operator.token")}
	if code := cli.RunOperator("t", "c", append(args, "runs", "table", "--work-id", jobWork), cli.Env{Getenv: func(string) string { return "" }}, &out, &errOut); code != 0 || !strings.Contains(out.String(), runview.Header) || strings.Count(out.String(), "fixture.job") != 2 {
		t.Fatalf("runs table: %d %q %q", code, out.String(), errOut.String())
	}
	out.Reset()
	if code := cli.RunOperator("t", "c", append(args, "runs", "log", string(shellRun)), cli.Env{Getenv: func(string) string { return "" }}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "shell-run-output") {
		t.Fatalf("runs log: %d %q %q", code, out.String(), errOut.String())
	}
}

func shellRunDir(state string, id domain.ID) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(state, "executors", "shell", "runs", hex.EncodeToString(sum[:16]))
}

// TestShellRetentionReleasesRunDirectories applies the shared policy to real
// shell attempts: the expired attempt's run directory and artifacts are
// released, the kept attempt is untouched.
func TestShellRetentionReleasesRunDirectories(t *testing.T) {
	ctx := context.Background()
	script := `case "$OS_TRIGGER_TYPE" in
operator.flaky) echo first-failure; exit 3;;
*) echo retried-ok;;
esac`
	state, bin := shellState(t, shellConfig(t, map[string]any{"command": script}))
	clock := conformance.NewClock()
	h := newShellHostWith(t, state, bin, clock, "daemon", false, shellHostOptions{telemetry: true, kept: 1})
	work := h.submit("operator.flaky", "flaky", "flaky").RoutedWorkID
	first := h.runOnce(work)
	clock.Advance(6 * time.Minute)
	if _, err := h.scheduler.Poll(ctx, h.timers, 20); err != nil {
		t.Fatal(err)
	}
	second := h.runOnce(work)
	for _, id := range []domain.ID{first, second} {
		if _, err := os.Stat(shellRunDir(state, id)); err != nil {
			t.Fatalf("run directory for %s missing before sweep: %v", id, err)
		}
	}
	x1, _ := h.operator().Execution(ctx, string(first))
	result, err := h.scheduler.SweepRetention(ctx, 10)
	if err != nil || len(result.Released) != 1 || result.Released[0] != first {
		t.Fatalf("sweep: %+v %v", result, err)
	}
	if _, err = os.Stat(shellRunDir(state, first)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired run directory kept: %v", err)
	}
	if _, err = os.Stat(shellRunDir(state, second)); err != nil {
		t.Fatalf("kept run directory removed: %v", err)
	}
	var b strings.Builder
	for _, a := range x1.Artifacts {
		if err = h.operator().ArtifactContent(ctx, a.ID, "", &b); err == nil {
			t.Fatalf("expired artifact %s still served", a.ID)
		}
	}
	x2, _ := h.operator().Execution(ctx, string(second))
	if err = h.operator().ArtifactContent(ctx, x2.Artifacts[0].ID, "", &b); err != nil || !strings.Contains(b.String(), "retried-ok") {
		t.Fatalf("kept artifact: %v %q", err, b.String())
	}

	// A backup after the sweep records the expired attempt's references as
	// omitted instead of failing on their missing content, and restores.
	bundle := filepath.Join(state, "backup")
	expired := func(tx storage.Tx, id domain.ID) (bool, error) {
		r, err := runtime.RetentionInTx(tx, id)
		return r.Expired, err
	}
	if err = backup.Create(ctx, bundle, nil, "sqlite", h.store, h.artifacts, "test-build", backup.Retention{Expired: expired, Hold: runtime.HoldRetention, Release: runtime.ReleaseRetention}); err != nil {
		t.Fatalf("backup after retention: %v", err)
	}
	info, err := backup.Inspect(bundle)
	if err != nil || info.Omitted != len(x1.Artifacts) || info.Artifacts != len(x2.Artifacts) {
		t.Fatalf("bundle after retention: %+v %v", info, err)
	}
	if err = backup.Restore(ctx, bundle, filepath.Join(state, "restored"), backup.Trust{}, clock.Now(), expired, storage.LookupBackend, backup.Target{Artifacts: artifacts.Backend}, nil); err != nil {
		t.Fatalf("restore after retention: %v", err)
	}
}

// TestShellRetentionExpiresFinishedWorkByAge: a finished Work's attempts keep
// their content within kept_finished_days even under kept_executions, and
// all of them expire once it has been finished for longer. The record and
// its outcome stay in history, and the expiration says why.
func TestShellRetentionExpiresFinishedWorkByAge(t *testing.T) {
	ctx := context.Background()
	state, bin := shellState(t, shellConfig(t, map[string]any{"command": "echo done"}))
	clock := conformance.NewClock()
	h := newShellHostWith(t, state, bin, clock, "daemon", false, shellHostOptions{telemetry: true, keptFinished: 48 * time.Hour})
	work := h.submit("operator.finished", "finished", "finished").RoutedWorkID
	run := h.runOnce(work)
	w, err := h.operator().Work(ctx, work)
	if err != nil || !domain.WorkState(w.State).Terminal() {
		t.Fatalf("work did not finish: %+v %v", w, err)
	}
	clock.Advance(47 * time.Hour)
	if result, err := h.scheduler.SweepRetention(ctx, 10); err != nil || len(result.Expired) != 0 {
		t.Fatalf("sweep within kept_finished_days: %+v %v", result, err)
	}
	// Until then the Work is marked settled, so later sweeps skip its attempts;
	// the marker goes once it expires whole.
	countedRows := func() int {
		var n int
		if err := h.store.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
			rows, err := tx.List("core.retention.counted", "")
			n = len(rows)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countedRows(); n != 1 {
		t.Fatalf("settled markers after the first sweep: %d, want 1", n)
	}
	clock.Advance(2 * time.Hour)
	result, err := h.scheduler.SweepRetention(ctx, 10)
	if err != nil || len(result.Expired) != 1 || result.Expired[0] != run || len(result.Released) != 1 {
		t.Fatalf("sweep after kept_finished_days: %+v %v", result, err)
	}
	if _, err = os.Stat(shellRunDir(state, run)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired run directory kept: %v", err)
	}
	if n := countedRows(); n != 0 {
		t.Fatalf("settled marker kept after the Work expired whole: %d", n)
	}
	x, err := h.operator().Run(ctx, string(run))
	if err != nil || x.Retention.State != "expired" || x.Outcome == nil {
		t.Fatalf("expired run keeps its record and outcome: %+v %v", x, err)
	}
	if err = h.store.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		r, err := runtime.RetentionInTx(tx, run)
		if err == nil && r.Reason != runtime.RetentionFinished {
			t.Errorf("retention reason %q, want %q", r.Reason, runtime.RetentionFinished)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	expired := recordSet(h.records()).one(t, "execution.retention_expired", forExecution(run))
	if expired.Attributes["retention.reason"] != runtime.RetentionFinished {
		t.Fatalf("retention telemetry: %+v", expired.Attributes)
	}

	// A ledger written before the pending list existed is indexed once: an
	// entry still unreleased is picked up and released by the next sweep.
	if err = h.store.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		rows, err := tx.List("core.retention", "")
		if err != nil || len(rows) != 1 {
			return fmt.Errorf("ledger rows %d: %v", len(rows), err)
		}
		var record map[string]any
		if err = json.Unmarshal(rows[0].Value, &record); err != nil {
			return err
		}
		record["ArtifactsReleased"], record["Forgotten"] = false, false
		b, _ := json.Marshal(record)
		for _, e := range []error{tx.Put("core.retention", rows[0].Key, b), tx.Delete("core.retention.pending", rows[0].Key), tx.Delete("core.retention.index", "pending")} {
			if e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if again, err := h.scheduler.SweepRetention(ctx, 10); err != nil || len(again.Released) != 1 || again.Released[0] != run {
		t.Fatalf("an unreleased ledger entry from before the pending list was not released: %+v %v", again, err)
	}

	// Once all its attempts have expired, later sweeps skip the Work without
	// reading its ledger: with the ledger rows removed, a sweep that still
	// read them would expire the run again.
	if err = h.store.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		rows, err := tx.List("core.retention", "")
		for _, row := range rows {
			if err == nil {
				err = tx.Delete("core.retention", row.Key)
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if again, err := h.scheduler.SweepRetention(ctx, 10); err != nil || len(again.Expired) != 0 {
		t.Fatalf("a fully expired finished Work was swept again: %+v %v", again, err)
	}
}

// doctorIngress declares one family that can't be re-derived, for doctor to
// list, and answers each reconcile with one complete, empty page until it is
// told to fail.
type doctorIngress struct {
	mu      sync.Mutex
	failure error
}

const doctorOneShotFamily = "fixture.receipt.v1"

func (*doctorIngress) Spec() extension.IngressSpec {
	return extension.IngressSpec{Families: []extension.EventFamily{{Type: "fixture.changed.v1", ReDerivable: true}, {Type: doctorOneShotFamily, Loss: "An arbitrary POST receipt has no backing history; unaccepted receipts are lost when push is unavailable."}}}
}
func (*doctorIngress) Push(context.Context, extension.Source, extension.Delivery) (extension.PushResult, error) {
	return extension.PushResult{}, nil
}
func (a *doctorIngress) Reconcile(context.Context, extension.Scan) (extension.Snapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failure != nil {
		return extension.Snapshot{}, a.failure
	}
	return extension.Snapshot{ScanID: "scan-1", Complete: true, Checkpoint: "c1"}, nil
}
func (a *doctorIngress) fail(err error) { a.mu.Lock(); defer a.mu.Unlock(); a.failure = err }

// TestDoctorChecks covers storage, config, bindings, connections, secrets,
// reconcile lag/failure, declared non-re-derivable families, lease recovery,
// pinned executors and the CLI.
func TestDoctorChecks(t *testing.T) {
	ctx := context.Background()
	h, _, job, clock := mixedHost(t, 20)
	c := h.operator()
	source := extension.Source{Namespace: "fixture/doctor", ScopeID: "ops"}
	adapter := &doctorIngress{}
	if err := h.ingress.Register(ctx, "doctor_source", source, adapter, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ingress.Reconcile(ctx, "doctor_source"); err != nil {
		t.Fatal(err)
	}
	checks := func(secrets bool) (client.Doctor, map[string]client.Check) {
		t.Helper()
		d, err := c.Doctor(ctx, secrets)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]client.Check{}
		for _, ch := range d.Checks {
			m[ch.Name] = ch
		}
		return d, m
	}
	d, m := checks(false)
	for name, status := range map[string]string{"storage": "ok", "lease_recovery": "ok", "resource_holds": "ok", "retention": "ok", "reconcile_lag": "ok", "non_rederivable": "info", "config": "ok", "bindings": "ok", "connections": "ok", "secrets": "info", "pinned_executors": "ok", "providers": "ok"} {
		if m[name].Status != status {
			t.Fatalf("check %s = %+v, want %s (all %+v)", name, m[name], status, d.Checks)
		}
	}
	if d.State != "ok" || len(m["non_rederivable"].Items) != 1 || !strings.Contains(m["non_rederivable"].Items[0], doctorOneShotFamily) {
		t.Fatalf("doctor baseline: %+v", d)
	}
	if _, m = checks(true); m["secrets"].Status != "ok" || m["secrets"].Code != "resolved" {
		t.Fatalf("check_secrets: %+v", m["secrets"])
	}
	raw := map[string]any{}
	if err := c.Do(ctx, "GET", "doctor", url.Values{"check_secrets": {"true"}}, nil, "", &raw); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(raw); strings.Contains(string(b), "shell-secret") || strings.Contains(string(b), "cmd:") {
		t.Fatalf("doctor leaked secret material: %s", b)
	}

	// Degradations: a failing scan, an unrecovered expired lease and an
	// unapplied config edit.
	adapter.fail(errors.New("fixture scan unavailable: token=abc"))
	clock.Advance(2 * time.Minute)
	if _, err := h.ingress.Reconcile(ctx, "doctor_source"); err == nil {
		t.Fatal("expected scan failure")
	}
	job.block = make(chan struct{})
	defer close(job.block)
	running := h.submit("operator.job", "job-held", "job-held").RoutedWorkID
	attempt, err := h.scheduler.Start(ctx, domain.ID(running))
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	if err = config.SaveAtomic(filepath.Join(h.state, "config", "config.json"), []byte(strings.Replace(mixedConfig(), `"Operations"`, `"Operations edited"`, 1))); err != nil {
		t.Fatal(err)
	}
	d, m = checks(false)
	if d.State != "warn" || m["reconcile_lag"].Code != "scan_failing" || m["lease_recovery"].Code != "expired_leases" || m["lease_recovery"].Items[0] != string(attempt.Lease.ExecutionID) || m["config"].Code != "pending_edit" {
		t.Fatalf("degraded doctor: %+v", d.Checks)
	}
	if b, _ := json.Marshal(d); strings.Contains(string(b), "token=abc") {
		t.Fatalf("doctor echoed provider error text: %s", b)
	}
	rs := recordSet(h.records())
	rs.one(t, "ingress.scan_started", nil)
	completed := rs.one(t, "ingress.scan_completed", nil)
	failedScan := rs.one(t, "ingress.scan_failed", nil)
	if completed.Attributes["ingress.source"] != source.Namespace || completed.Correlation.ScopeID != "ops" || failedScan.Attributes["ingress.error"] != "provider_failed" || failedScan.Attributes["ingress.error_class"] != "unauthored" || failedScan.Attributes["ingress.error_code"] != "internal" || strings.Contains(fmt.Sprint(failedScan.Attributes), "token") {
		t.Fatalf("ingress telemetry: %+v %+v", completed, failedScan)
	}

	var out, errOut strings.Builder
	args := []string{"--endpoint", h.endpoint, "--token-file", filepath.Join(h.state, "private", "operator.token")}
	if code := cli.RunOperator("t", "c", append(args, "doctor"), cli.Env{Getenv: func(string) string { return "" }}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "overall: warn") || !strings.Contains(out.String(), "expired_leases") {
		t.Fatalf("doctor CLI: %d %q %q", code, out.String(), errOut.String())
	}
	out.Reset()
	if code := cli.RunOperator("t", "c", append(args, "doctor", "--json"), cli.Env{Getenv: func(string) string { return "" }}, &out, &errOut); code != 0 || json.Unmarshal([]byte(out.String()), &client.Doctor{}) != nil {
		t.Fatalf("doctor --json: %d %q", code, out.String())
	}
}

// A retention sweep reads the live Work, the finished Work changed since
// its change cursor and the finished Work that aged since its age cursor,
// not every Work ever made (#707): once 60 finished Work are counted, a
// sweep reads the live one, and once they age and expire whole, a sweep
// reads the live one again, and the one whose attempt's resource hold is
// uncertain from the held list rather than every aged Work after it. The
// control, a store answering every query
// from the whole list, sweeps the same and fails the bound.
func TestRetentionSweepReadsTheLiveChangedAndAged(t *testing.T) {
	for _, unqueried := range []bool{false, true} {
		ctx := context.Background()
		store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		clock := conformance.NewClock()
		write := func(fn func(storage.Tx) error) {
			t.Helper()
			if err := store.Transact(ctx, storage.Guard{Now: clock.Now()}, fn); err != nil {
				t.Fatal(err)
			}
		}
		write(func(tx storage.Tx) error {
			return tx.PutScope(domain.Scope{ID: "s", Name: "s", Bindings: []domain.Binding{{Name: "fixture", Executor: "fixture"}}}, 0)
		})
		// finish puts Work id with one attempt run to completion; live
		// leaves the attempt running and the Work with it.
		finish := func(id string, live bool) {
			write(func(tx storage.Tx) error {
				w := domain.Work{ID: domain.ID(id), Kind: "fixture.work", ScopeID: "s", State: domain.WorkReady}
				if e := tx.PutWork(w, 0); e != nil {
					return e
				}
				trigger, _, e := runtime.AcceptInTx(tx, "s", historyEvent(clock, id+"/trigger", id))
				if e != nil {
					return e
				}
				xid := domain.ID(id + "/attempt")
				if e := tx.PutExecution(domain.Execution{ID: xid, WorkID: w.ID, ExecutorBinding: "fixture", Attempt: 1, State: domain.ExecutionPending, TriggerID: trigger.Event.ID}, 0); e != nil {
					return e
				}
				if _, e := tx.Claim(xid, "owner", time.Minute); e != nil || live {
					return e
				}
				x, e := tx.Execution(xid)
				if e != nil {
					return e
				}
				x.State, x.Outcome = domain.ExecutionCompleted, &domain.Outcome{Kind: domain.OutcomeCompleted}
				if e = tx.PutExecution(x, x.Revision); e != nil {
					return e
				}
				if w, e = tx.Work(w.ID); e != nil {
					return e
				}
				w.State = domain.WorkCompleted
				return tx.PutWork(w, w.Revision)
			})
		}
		for i := range 60 {
			finish(fmt.Sprintf("work-%02d", i), false)
		}
		finish("live", true)
		// stuck's attempt has a resource hold that was never confirmed
		// released, so its content can't expire; it comes first in the age
		// order, ahead of the 60.
		finish("aaa-stuck", false)
		write(func(tx storage.Tx) error {
			h := sha256.New()
			fmt.Fprintf(h, "%d:%s", len("aaa-stuck/attempt"), "aaa-stuck/attempt")
			state, _ := json.Marshal(map[string]any{"ExecutionID": "aaa-stuck/attempt", "WorkID": "aaa-stuck", "Excluded": false})
			return tx.Put("core.scheduler.attempts", hex.EncodeToString(h.Sum(nil)), state)
		})
		read := 0
		counted := recordCounter{Store: store, read: &read, unqueried: unqueried}
		router, err := runtime.NewRouter(counted, clock.Now, runtime.RouterOptions{Generation: "g", Handlers: map[string]extension.RouteHandler{}, Bindings: map[string]runtime.RouteBinding{"fixture": {Executor: routingFixtureExecutor{}}}})
		if err != nil {
			t.Fatal(err)
		}
		sched, err := runtime.NewScheduler(counted, clock.Now, router, runtime.SchedulerOptions{Owner: "owner", LeaseDuration: time.Minute, Generation: "g", Executors: map[string]extension.Executor{"fixture": routingFixtureExecutor{}}, KeptFinished: 24 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		sweep := func() runtime.RetentionResult {
			t.Helper()
			read = 0
			r, err := sched.SweepRetention(ctx, 100)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		// touch changes the live Work, so the change cursor, a lag behind
		// the latest change read, passes what came before.
		touch := func() {
			write(func(tx storage.Tx) error {
				w, e := tx.Work("live")
				if e != nil {
					return e
				}
				return tx.PutWork(w, w.Revision)
			})
		}
		bound := func(stage string, limit int) {
			t.Helper()
			if unqueried == (read <= limit) {
				t.Fatalf("unqueried %v, %s: a sweep read %d records, bound %d", unqueried, stage, read, limit)
			}
		}
		if r := sweep(); len(r.Expired) != 0 {
			t.Fatalf("expired within kept_finished_days: %+v", r)
		}
		clock.Advance(2 * storage.ChangeLag)
		touch()
		sweep()
		sweep()
		// The live Work and its attempt, and the first finished Work not
		// yet aged.
		bound("counted", 3)
		// A day on, the 60 have aged: one sweep expires them whole.
		clock.Advance(25 * time.Hour)
		touch()
		if r := sweep(); len(r.Expired) != 60 {
			t.Fatalf("aged sweep expired %d, want 60", len(r.Expired))
		}
		// The stuck Work's hold doesn't hold the age cursor back: it is read
		// from the held list (it and its attempt), beside the live Work, its
		// attempt and the first not yet aged.
		sweep()
		bound("expired", 5)
	}
}
