package management

import (
	"context"
	"fmt"
	"iter"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// ---- unified run history ----

type wireTrigger struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Source      string `json:"source"`
	OccurredAt  string `json:"occurred_at,omitempty"`
	CausationID string `json:"causation_id,omitempty"`
}
type wireUsage struct {
	InputTokens  *uint64  `json:"input_tokens,omitempty"`
	OutputTokens *uint64  `json:"output_tokens,omitempty"`
	CachedTokens *uint64  `json:"cached_tokens,omitempty"`
	Cost         *float64 `json:"cost,omitempty"`
	Currency     string   `json:"currency,omitempty"`
	// Units are the amounts in named units the executor reported, which
	// budgets are charged in ("minutes", ...).
	Units map[string]float64 `json:"units,omitempty"`
	// Attribution is the executor's own description of what did the work, such
	// as its model and how it is billed.
	Attribution map[string]string `json:"attribution,omitempty"`
}
type wireWorkspace struct {
	Kind    string `json:"kind,omitempty"`
	Ref     string `json:"ref"`
	Dir     string `json:"dir,omitempty"`
	Summary string `json:"summary,omitempty"`
}
type wireRetry struct {
	FailureCount  int    `json:"failure_count"`
	EligibleAt    string `json:"eligible_at,omitempty"`
	Blocked       bool   `json:"blocked"`
	Exhausted     bool   `json:"exhausted"`
	BlockedReason string `json:"blocked_reason,omitempty"`
}

// wireSegment is one stretch of a run holding its lease: the first start,
// a resume after a wake (wake_event_id names the wake on either) or a new
// owner's recovery, ended by a park, a recovery or the run's finish. An
// open segment, the one running now, has no ended_at.
type wireSegment struct {
	StartedAt   string `json:"started_at"`
	EndedAt     string `json:"ended_at,omitempty"`
	WakeEventID string `json:"wake_event_id,omitempty"`
	Parked      bool   `json:"parked,omitempty"`
	Recovered   bool   `json:"recovered,omitempty"`
	// Sandbox is the sandbox plan the segment ran under (B09).
	Sandbox *wireSandbox `json:"sandbox,omitempty"`
	// Container is the container the segment ran in: its plan, image and
	// container daemon, pinned at launch.
	Container *wireContainer `json:"container,omitempty"`
	// Relaunched says a new owner recovered the run while its launch had
	// started nothing, and launched it afresh.
	Relaunched bool `json:"relaunched,omitempty"`
	// Launch is the segment's launch, phase by phase; a phase still
	// running has no ended_at (and a duration_ms of 0).
	Launch []wireLaunchPhase `json:"launch,omitempty"`
	// Artifacts are the ones the segment's turn published (its transcript,
	// its activity, ...), readable at /v1/artifacts/{id}/content for as long
	// as the run's own.
	Artifacts []wireArtifact `json:"artifacts,omitempty"`
	// OutputError says what the turn wrote that artifacts leaves out, and
	// why (the artifact store stayed down).
	OutputError string `json:"output_error,omitempty"`
	// ArtifactsPending says the segment has ended but its artifacts may
	// still come: the run ended while the turn ran (an interrupt, a
	// cancel, a deadline) and the turn's process is not yet confirmed
	// stopped. An ended segment without it has all the artifacts it
	// will ever have.
	ArtifactsPending bool `json:"artifacts_pending,omitempty"`
}

type wireLaunchPhase struct {
	Name       string `json:"name"`
	Step       string `json:"step,omitempty"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Outcome    string `json:"outcome,omitempty"`
}
type wireContainer struct {
	Digest  string `json:"digest"`
	Summary string `json:"summary,omitempty"`
	Image   string `json:"image"`
	Daemon  string `json:"daemon"`
	ID      string `json:"id"`
	// CPUs and Memory are the limits planned for the container, absent
	// when its binding set none.
	CPUs   float64 `json:"cpus,omitempty"`
	Memory string  `json:"memory,omitempty"`
}

// wireAttach is an operator's attach container: when it was pinned, and
// its plan, image and container daemon.
type wireAttach struct {
	At string `json:"at"`
	wireContainer
}

// wireLoss is work that went with the run's workspace when the machine it
// was on was removed.
type wireLoss struct {
	At      string `json:"at"`
	Ref     string `json:"ref"`
	Site    string `json:"site"`
	Reason  string `json:"reason"`
	Summary string `json:"summary,omitempty"`
}
type wireSandbox struct {
	Digest  string `json:"digest"`
	Summary string `json:"summary,omitempty"`
}
type wireRetention struct {
	State           string `json:"state"`
	ExpiredAt       string `json:"expired_at,omitempty"`
	ContentReleased bool   `json:"content_released"`
}

// wireRun is one attempt in the unified history: the execution record plus
// generic trigger, timeout, usage, retry and retention context. The same
// shape serves every executor.
type wireRun struct {
	wireExecution
	WorkKind         string         `json:"work_kind"`
	WorkState        string         `json:"work_state"`
	Trigger          *wireTrigger   `json:"trigger,omitempty"`
	CurrentTrigger   *wireTrigger   `json:"current_trigger,omitempty"`
	Executor         string         `json:"executor,omitempty"`
	ConfigGeneration string         `json:"config_generation,omitempty"`
	LaunchState      string         `json:"launch_state,omitempty"`
	ResourceExcluded bool           `json:"resource_excluded"`
	Deadline         string         `json:"deadline,omitempty"`
	DurationMS       int64          `json:"duration_ms,omitempty"`
	Segments         []wireSegment  `json:"segments,omitempty"`
	Attaches         []wireAttach   `json:"attaches,omitempty"`
	Losses           []wireLoss     `json:"losses,omitempty"`
	SegmentsDropped  int            `json:"segments_dropped,omitempty"`
	ActiveMS         int64          `json:"active_ms,omitempty"`
	Usage            *wireUsage     `json:"usage,omitempty"`
	Workspace        *wireWorkspace `json:"workspace,omitempty"`
	Inputs           int            `json:"inputs"`
	WaitID           string         `json:"wait_id,omitempty"`
	WakeEventID      string         `json:"wake_event_id,omitempty"`
	InterruptEventID string         `json:"interrupt_event_id,omitempty"`
	Interrupt        *wireTrigger   `json:"interrupt,omitempty"`
	Retry            *wireRetry     `json:"retry,omitempty"`
	Retention        wireRetention  `json:"retention"`
	DroppedArtifacts []string       `json:"dropped_artifacts,omitempty"`
}

func trigger(e *domain.Event) *wireTrigger {
	if e == nil {
		return nil
	}
	return &wireTrigger{ID: string(e.ID), Type: e.Type, Source: e.Source, OccurredAt: ts(e.OccurredAt), CausationID: string(e.CausationID)}
}

func toRun(r runtime.Run) wireRun {
	x := r.Execution
	out := wireRun{wireExecution: toExecution(x, r.ScopeID), WorkKind: r.WorkKind, WorkState: string(r.WorkState), Trigger: trigger(r.Trigger), CurrentTrigger: trigger(r.CurrentTrigger), Executor: r.Executor, ConfigGeneration: r.Generation, LaunchState: r.LaunchState, ResourceExcluded: r.ResourceExcluded, Inputs: r.Inputs, WaitID: string(r.WaitID), WakeEventID: string(r.WakeEventID), InterruptEventID: string(r.InterruptEventID), Retention: wireRetention{State: "retained"}}
	if !x.State.Terminal() && x.State != domain.ExecutionParked {
		out.Deadline = ts(r.Deadline)
	}
	out.Interrupt = trigger(r.Interrupt)
	if x.StartedAt != nil && x.FinishedAt != nil {
		out.DurationMS = x.FinishedAt.Sub(*x.StartedAt).Milliseconds()
	}
	for _, g := range r.Segments {
		seg := wireSegment{StartedAt: ts(g.StartedAt), EndedAt: tsPtr(g.EndedAt), WakeEventID: string(g.WakeEventID), Parked: g.Parked, Recovered: g.Recovered, Relaunched: g.Relaunched, ArtifactsPending: g.ArtifactsPending, OutputError: g.OutputError}
		for _, p := range g.Launch {
			seg.Launch = append(seg.Launch, wireLaunchPhase{Name: p.Name, Step: p.Step, StartedAt: ts(p.StartedAt), EndedAt: tsPtr(p.EndedAt), DurationMS: p.Duration(p.StartedAt).Milliseconds(), Outcome: p.Outcome})
		}
		if g.Sandbox != nil {
			seg.Sandbox = &wireSandbox{Digest: g.Sandbox.Digest, Summary: g.Sandbox.Summary}
		}
		if c := g.Container; c != nil {
			seg.Container = &wireContainer{Digest: c.Digest, Summary: c.Summary, Image: c.Image, Daemon: c.Daemon, ID: c.ID, CPUs: c.CPUs, Memory: c.Memory}
		}
		for _, a := range g.Artifacts {
			seg.Artifacts = append(seg.Artifacts, wireArtifact{ID: a.ID, Size: a.Size, MediaType: a.MediaType, SHA256: a.SHA256})
		}
		out.Segments = append(out.Segments, seg)
	}
	for _, c := range r.Attaches {
		out.Attaches = append(out.Attaches, wireAttach{At: ts(c.At), wireContainer: wireContainer{Digest: c.Digest, Summary: c.Summary, Image: c.Image, Daemon: c.Daemon, ID: c.ID, CPUs: c.CPUs, Memory: c.Memory}})
	}
	for _, l := range r.Losses {
		out.Losses = append(out.Losses, wireLoss{At: ts(l.At), Ref: l.Ref, Site: l.Site, Reason: l.Reason, Summary: l.Summary})
	}
	out.SegmentsDropped = r.DroppedSegments
	out.ActiveMS = r.ActiveTime.Milliseconds()
	if u := r.Usage; u != nil {
		out.Usage = &wireUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CachedTokens: u.CachedTokens, Cost: u.Cost, Currency: u.Currency, Units: u.Units, Attribution: u.Attribution}
	}
	if ws := r.Workspace; ws != nil {
		out.Workspace = &wireWorkspace{Kind: ws.Kind, Ref: ws.Ref, Dir: ws.Dir, Summary: ws.Summary}
	}
	if rt := r.Retry; rt != nil {
		out.Retry = &wireRetry{FailureCount: rt.FailureCount, EligibleAt: ts(rt.EligibleAt), Blocked: rt.Blocked, Exhausted: rt.Exhausted, BlockedReason: rt.BlockedReason}
	}
	if r.Retention.Expired {
		out.Retention = wireRetention{State: "expired", ExpiredAt: ts(r.Retention.ExpiredAt), ContentReleased: r.Retention.ArtifactsReleased}
	}
	out.DroppedArtifacts = r.DroppedArtifacts
	return out
}

func (s *Server) listRuns(c *call) (int, *wireList[wireRun], error) {
	q, err := s.query(c, "runs", listFilters["runs"]...)
	if err != nil {
		return 0, nil, err
	}
	// sort is created (oldest first, the default) or -created (newest
	// first, so limit=1 is a Work's latest run).
	newest := false
	switch q.filters["sort"] {
	case "", "created":
	case "-created":
		newest = true
	default:
		return 0, nil, fail(400, "invalid_filter", "sort takes created, -created")
	}
	// Storage selects by state, scope and Work and pages; the filters it has
	// no index for are checked on each attempt it returns, before the full
	// history record is built, which reads the attempt's state, trigger,
	// retry and retention records. The executor is only in the attempt
	// state, so that filter is checked once the record is built.
	var out *wireList[wireRun]
	err = s.read(c.ctx, func(tx storage.Tx) error {
		works := map[domain.ID]domain.Work{}
		var e error
		out, e = executionPage(s, tx, c, "runs", q, newest, func(x domain.Execution) (wireRun, bool, error) {
			outcome := ""
			if x.Outcome != nil {
				outcome = string(x.Outcome.Kind)
			}
			if !match(q, "executor_binding", x.ExecutorBinding) || !match(q, "outcome", outcome) {
				return wireRun{}, false, nil
			}
			if _, ok := q.filters["work_kind"]; ok {
				w, e := workOf(tx, works, x.WorkID)
				if e != nil || !match(q, "work_kind", w.Kind) {
					return wireRun{}, false, e
				}
			}
			r, e := runtime.RunOfInTx(tx, x, works)
			if e != nil {
				return wireRun{}, false, e
			}
			return toRun(r), match(q, "executor", r.Executor), nil
		})
		return e
	})
	if err != nil {
		return 0, nil, err
	}
	return 200, out, nil
}

// workOf is the Work id, read once into works.
func workOf(tx storage.Tx, works map[domain.ID]domain.Work, id domain.ID) (domain.Work, error) {
	w, ok := works[id]
	if !ok {
		var err error
		if w, err = tx.Work(id); err != nil {
			return domain.Work{}, err
		}
		works[id] = w
	}
	return w, nil
}

// maxExecutionBatch is the most attempts executionPage reads from storage at
// a time.
const maxExecutionBatch = 500

// executionPage is the page q asks for of the attempts c may see, each built
// by build, which says whether the attempt belongs in the list by the
// filters storage doesn't select by. Storage selects by the rest (scope_id,
// work_id and state), orders and pages through its indexes, so the page costs
// the attempts it returns and those build drops. newest lists the latest
// first.
func executionPage[T any](s *Server, tx storage.Tx, c *call, endpoint string, q listQuery, newest bool, build func(domain.Execution) (T, bool, error)) (*wireList[T], error) {
	sq := storage.ExecutionQuery{WorkID: domain.ID(q.filters["work_id"]), ScopeID: domain.ID(q.filters["scope_id"]), Within: c.scopes(), Order: storage.ExecutionCreated, Limit: q.limit + 1}
	if state, ok := q.filters["state"]; ok {
		sq.States = []domain.ExecutionState{domain.ExecutionState(state)}
	}
	for _, name := range []string{"work_id", "scope_id"} {
		if v, ok := q.filters[name]; ok && v == "" {
			// An empty value, which storage reads as no filter, matches no
			// attempt.
			sq.Within = []domain.ID{}
		}
	}
	key, bound := func(x domain.Execution) string { return createdKey(x.CreatedAt, x.ID) }, s.nowBound()
	if newest {
		// Newest first has no "now" bound: an inverted key puts a run
		// created after the first page before the cursor, so it is left out.
		sq.Order, bound = storage.ExecutionCreatedDesc, "\xff"
		key = func(x domain.Execution) string {
			return fmt.Sprintf("%020d/%s", math.MaxInt64-x.CreatedAt.UnixNano(), x.ID)
		}
	}
	if q.cursor != nil {
		// The position the cursor's last key stands for: key's inverse.
		n, id, ok := strings.Cut(q.cursor.Last, "/")
		at, err := strconv.ParseInt(n, 10, 64)
		if !ok || err != nil {
			return nil, fail(400, "invalid_cursor", "cursor is invalid")
		}
		if newest {
			at = math.MaxInt64 - at
		}
		sq.After = &storage.ExecutionKey{At: time.Unix(0, at), ID: domain.ID(id)}
	}
	return lazyPage(s, endpoint, q, bound, func(yield func(lazyKeyed[T], error) bool) {
		for x, err := range executionsFrom(tx, sq) {
			if !yield(lazyKeyed[T]{key: key(x), build: func() (T, bool, error) { return build(x) }}, err) {
				return
			}
		}
	})
}

// executionsFrom is every attempt from q's page on, read from storage as they
// are asked for. The first read is q's page; a list wants more only when it
// drops attempts, so each one after is larger, as it may drop most.
func executionsFrom(tx storage.Tx, q storage.ExecutionQuery) iter.Seq2[domain.Execution, error] {
	return func(yield func(domain.Execution, error) bool) {
		for {
			xs, err := tx.QueryExecutions(q)
			if err != nil {
				yield(domain.Execution{}, err)
				return
			}
			for _, x := range xs {
				if !yield(x, nil) {
					return
				}
			}
			if len(xs) < q.Limit {
				return
			}
			last := storage.KeyOf(xs[len(xs)-1])
			q.After, q.Limit = &last, min(2*q.Limit, maxExecutionBatch)
		}
	}
}

func (s *Server) getRun(c *call) (int, *wireRun, error) {
	if err := noQuery(c); err != nil {
		return 0, nil, err
	}
	var r runtime.Run
	if err := s.read(c.ctx, func(tx storage.Tx) error { var e error; r, e = runtime.RunInTx(tx, domain.ID(c.params[0])); return e }); err != nil {
		return 0, nil, err
	}
	if etag(c, r.Execution.Revision) {
		return 0, nil, nil
	}
	run := toRun(r)
	return 200, &run, nil
}

// LiveTail bounds each output GET /runs/{id}/live returns by default;
// MaxLiveTail bounds what a caller may ask for.
const (
	LiveTail    = 64 << 10
	MaxLiveTail = 4 << 20
)

// liveRun returns what a running attempt has written so far, through its
// executor's optional extension.LiveExecutor: the same outputs, in the same
// order, as the artifacts its result will publish.
func (s *Server) liveRun(c *call) (int, *wireLiveRun, error) {
	tail, err := liveTail(c)
	if err != nil {
		return 0, nil, err
	}
	var r runtime.Run
	if err := s.read(c.ctx, func(tx storage.Tx) error { var e error; r, e = runtime.RunInTx(tx, domain.ID(c.params[0])); return e }); err != nil {
		return 0, nil, err
	}
	if r.Execution.State != domain.ExecutionPending && r.Execution.State != domain.ExecutionRunning {
		return 0, nil, ErrNotLive
	}
	if s.o.Live == nil {
		return 0, nil, ErrLiveUnsupported
	}
	outputs, err := s.o.Live(c.ctx, r.Executor, r.Execution.ID, tail)
	if err != nil {
		return 0, nil, err
	}
	return 200, &wireLiveRun{RunID: string(r.Execution.ID), Outputs: liveItems(outputs)}, nil
}

// liveTail is the request's tail, the most bytes of each output to return.
func liveTail(c *call) (int64, error) {
	values := c.r.URL.Query()
	tail := int64(LiveTail)
	for k := range values {
		if k != "tail" {
			return 0, fail(400, "invalid_filter", "this endpoint accepts only tail")
		}
	}
	if v := values.Get("tail"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n > MaxLiveTail {
			return 0, fail(400, "invalid_filter", "tail is a positive byte count up to "+strconv.Itoa(MaxLiveTail))
		}
		tail = n
	}
	return tail, nil
}

func liveItems(outputs []extension.LiveOutput) []wireLiveOutput {
	items := make([]wireLiveOutput, 0, len(outputs))
	for _, o := range outputs {
		items = append(items, wireLiveOutput{Name: o.Name, MediaType: o.MediaType, Size: o.Size, Content: strings.ToValidUTF8(string(o.Content), "")})
	}
	return items
}

// wireLiveRun is what a running attempt has written so far.
type wireLiveRun struct {
	RunID   string           `json:"run_id"`
	Outputs []wireLiveOutput `json:"outputs"`
}

// wireLiveOutput is one output's tail: Size is the whole output's length,
// Content at most the tail asked for.
type wireLiveOutput struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	Content   string `json:"content"`
}

// ---- doctor ----

// wireCheck is one check. Data is what an extension's check found for a
// program to read, under the extension's own schema.
type wireCheck struct {
	Name   string       `json:"name"`
	Status string       `json:"status"`
	Code   string       `json:"code"`
	Detail string       `json:"detail,omitempty"`
	Items  []string     `json:"items,omitempty"`
	Data   *wirePayload `json:"data,omitempty"`
}

func checkRank(status string) int {
	switch status {
	case runtime.CheckFail:
		return 3
	case runtime.CheckWarn:
		return 2
	}
	return 0
}

// doctor runs generic runtime checks, configuration and binding checks, and
// extension-contributed checks (exporters, host watches, connection reach).
// check_secrets=true explicitly resolves scoped references, reporting only
// names and stable codes.
func (s *Server) doctor(c *call) (int, *wireDoctor, error) {
	values := c.r.URL.Query()
	checkSecrets := false
	for k, v := range values {
		if k != "check_secrets" || len(v) != 1 || v[0] != "true" && v[0] != "false" {
			return 0, nil, fail(400, "invalid_filter", "doctor accepts only check_secrets=true|false")
		}
		checkSecrets = v[0] == "true"
	}
	checks := runtime.Diagnose(c.ctx, s.o.Store, s.o.Now(), runtime.DoctorOptions{Ingress: s.o.Ingress})
	checks = append(checks, s.configChecks(c.ctx, checkSecrets)...)
	if s.o.Scheduler != nil {
		checks = append(checks, s.o.Scheduler.PinnedExecutorCheck(c.ctx))
	}
	checks = append(checks, s.providerCheck())
	for _, check := range s.o.Checks {
		if check != nil {
			checks = append(checks, check(c.ctx))
		}
	}
	if checkSecrets {
		for _, check := range s.o.DeepChecks {
			if check != nil {
				checks = append(checks, check(c.ctx))
			}
		}
	}
	state, out := runtime.CheckOK, []wireCheck{}
	for _, ch := range checks {
		if checkRank(ch.Status) > checkRank(state) {
			state = ch.Status
		}
		out = append(out, wireCheck{Name: ch.Name, Status: ch.Status, Code: ch.Code, Detail: ch.Detail, Items: ch.Items, Data: payload(ch.Data)})
	}
	return 200, &wireDoctor{State: state, Checks: out}, nil
}

// wireDoctor is the worst check's status and every check.
type wireDoctor struct {
	State  string      `json:"state"`
	Checks []wireCheck `json:"checks"`
}

func (s *Server) configChecks(ctx context.Context, checkSecrets bool) []runtime.Check {
	snapshot, generation := s.o.Config.Current()
	var checks []runtime.Check
	cfg := runtime.Check{Name: "config", Status: runtime.CheckOK, Code: "current", Detail: "generation " + strconv.FormatUint(generation, 10) + " is active and matches the config file"}
	switch disk, unasked := s.o.Config.DiskStatus(); disk {
	case "pending_edit":
		cfg.Status, cfg.Code, cfg.Detail = runtime.CheckWarn, "pending_edit", "the config file differs from active generation "+strconv.FormatUint(generation, 10)+"; validate and apply it"
	case "invalid":
		cfg.Status, cfg.Code, cfg.Detail = runtime.CheckWarn, "disk_invalid", "the config file is invalid; generation "+strconv.FormatUint(generation, 10)+" keeps running"
	case "unchecked":
		cfg.Status, cfg.Code, cfg.Detail, cfg.Items = runtime.CheckWarn, "disk_unchecked", "the config file couldn't be checked, because extensions it uses aren't running or didn't answer; the extensions check says why; generation "+strconv.FormatUint(generation, 10)+" keeps running", unasked
	case "default":
		cfg.Status, cfg.Code, cfg.Detail = runtime.CheckInfo, "default_config", "there is no config file: generation "+strconv.FormatUint(generation, 10)+" is the default configuration, what the first-run setup writes into an empty file; write a config file and apply it"
	case "missing":
		cfg.Status, cfg.Code, cfg.Detail = runtime.CheckWarn, "disk_missing", "the config file is missing; generation "+strconv.FormatUint(generation, 10)+" keeps running, and the next apply writes the file; open-conduit config export writes this one back"
	case "unreadable":
		cfg.Status, cfg.Code, cfg.Detail = runtime.CheckWarn, "disk_unreadable", "the config file cannot be read safely; generation "+strconv.FormatUint(generation, 10)+" keeps running"
	}
	checks = append(checks, cfg)
	if snapshot == nil {
		return append(checks, runtime.Check{Name: "bindings", Status: runtime.CheckFail, Code: "no_generation", Detail: "no configuration generation is active"})
	}
	registry := s.o.Config.Registry()
	var broken []string
	bindings := 0
	for _, id := range snapshot.Order {
		scope := snapshot.Scopes[id]
		for _, b := range scope.Bindings {
			bindings++
			e := registry.Executors[b.Executor]
			if e == nil {
				broken = append(broken, fmt.Sprintf("%s/%s: executor %s not registered", id, b.Name, b.Executor))
				continue
			}
			if err := extension.ValidateBinding(domain.Binding{Name: b.Name, Executor: b.Executor, Requires: b.Requires}, e); err != nil {
				broken = append(broken, fmt.Sprintf("%s/%s: capabilities not satisfied", id, b.Name))
			}
		}
	}
	if len(broken) > 0 {
		sort.Strings(broken)
		checks = append(checks, runtime.Check{Name: "bindings", Status: runtime.CheckFail, Code: "binding_unavailable", Detail: fmt.Sprintf("%d binding(s) cannot run", len(broken)), Items: broken})
	} else {
		checks = append(checks, runtime.Check{Name: "bindings", Status: runtime.CheckOK, Code: "registered", Detail: fmt.Sprintf("%d binding(s) resolve to registered executors with their required capabilities", bindings)})
	}
	conn := runtime.Check{Name: "connections", Status: runtime.CheckOK, Code: "declared", Detail: fmt.Sprintf("%d connection(s) declared; reachability checks belong to their extensions", len(snapshot.Connections))}
	var unregistered []string
	for _, cn := range snapshot.Connections {
		if _, ok := registry.Connections[cn.Type]; !ok && registry.Connections != nil {
			unregistered = append(unregistered, cn.ID+": type "+cn.Type+" not registered")
		}
	}
	if len(unregistered) > 0 {
		conn.Status, conn.Code, conn.Detail, conn.Items = runtime.CheckFail, "type_unregistered", fmt.Sprintf("%d connection(s) have no registered type", len(unregistered)), unregistered
	}
	checks = append(checks, conn)
	if !checkSecrets {
		return append(checks, runtime.Check{Name: "secrets", Status: runtime.CheckInfo, Code: "not_checked", Detail: "secret references are resolved only with check_secrets=true"})
	}
	if s.o.Resolver == nil {
		return append(checks, runtime.Check{Name: "secrets", Status: runtime.CheckWarn, Code: "resolver_unavailable", Detail: "no secret resolver is configured for doctor"})
	}
	var failed []string
	total := 0
	for _, cn := range snapshot.Connections {
		for _, name := range sortedKeys(cn.SecretRefs) {
			total++
			if _, err := s.o.Resolver.Fresh().ResolveNamed(ctx, name, cn.SecretRefs[name]); err != nil {
				failed = append(failed, fmt.Sprintf("connection %s secret %s: %s", cn.ID, name, secretFailure(cn.SecretRefs[name], err)))
			}
		}
	}
	for _, id := range snapshot.Order {
		scope := snapshot.Scopes[id]
		for _, name := range sortedKeys(scope.SecretRefs) {
			if scope.SecretRefs[name] == "" {
				continue
			}
			total++
			if _, err := s.o.Resolver.Fresh().ResolveNamed(ctx, name, scope.SecretRefs[name]); err != nil {
				failed = append(failed, fmt.Sprintf("scope %s secret %s: %s", id, name, secretFailure(scope.SecretRefs[name], err)))
			}
		}
	}
	if len(failed) > 0 {
		return append(checks, runtime.Check{Name: "secrets", Status: runtime.CheckFail, Code: "unresolved", Detail: fmt.Sprintf("%d of %d secret reference(s) failed to resolve", len(failed), total), Items: failed})
	}
	return append(checks, runtime.Check{Name: "secrets", Status: runtime.CheckOK, Code: "resolved", Detail: fmt.Sprintf("%d secret reference(s) resolved; values were discarded", total)})
}

// secretFailure is a failed reference's code, with a remedy when it is a
// cmd: reference's command that was not found or failed. Only the program is
// named, never its arguments, and nothing it printed is repeated: that may be
// part of a secret.
func secretFailure(ref string, err error) string {
	code := config.SecretCode(err)
	name := config.CommandName(ref)
	if name == "" {
		name = "the command"
	}
	switch code {
	case "command_not_found":
	case "command_failed":
		return fmt.Sprintf("%s (%s exited with an error, perhaps because it isn't signed in; run the reference's command in a terminal to see why)", code, name)
	default:
		return code
	}
	return fmt.Sprintf("%s (%s not found on PATH %s; install it, or give its absolute path in the cmd: reference)", code, name, config.CommandPath)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
