package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// run is one launched segment. done/state exist only in the instance that
// started the process (it reaps it); adopted segments are observed by polling.
type run struct {
	id domain.ID
	// dir is the run directory, which the run may write, and records the
	// host's own files of it (records.go).
	dir, records string
	nonce        string
	mu           sync.Mutex
	epoch        uint64
	deadline     time.Time
	timeout      int64
	pid          int
	done         chan struct{}
	state        *os.ProcessState

	// answered tells the host that the model provider has answered
	// (extension.RunRequest.Answered), nil once it has. offset is how far the
	// events have been read for that, partial the line being written, and away
	// when codex began to wait for a provider it can't connect to (watch).
	answered func()
	offset   int64
	partial  []byte
	away     time.Time

	// render words what is injected (extension.RunRequest.Render).
	render extension.RenderFunc
}

// watch reads what codex has written since it last looked: whether the provider
// has answered, and since when codex has been waiting to connect to it.
func (rn *run) watch(now time.Time) {
	path := filepath.Join(rn.records, eventsFile)
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if info, err := os.Stat(path); err != nil || info.Size() <= rn.offset {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err = f.Seek(rn.offset, io.SeekStart); err != nil {
		return
	}
	data, _ := io.ReadAll(f)
	rn.offset += int64(len(data))
	read := bytes.Split(append(rn.partial, data...), []byte("\n"))
	rn.partial = bytes.Clone(read[len(read)-1])
	for _, line := range read[:len(read)-1] {
		var ev codexEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "error" && waitsForNetwork(ev.Message):
			if rn.away.IsZero() {
				rn.away = now
			}
			continue
		case ev.Type == "turn.completed", ev.Item != nil && fromModel(ev.Item.Type):
			if rn.answered != nil {
				go rn.answered()
				rn.answered = nil
			}
		}
		rn.away = time.Time{}
	}
}

// stopAway is why a turn whose codex couldn't connect for networkWait was ended.
const stopAway = "provider_unavailable"

type intent struct {
	ExecutionID    string     `json:"execution_id"`
	Nonce          string     `json:"nonce"`
	StartedAt      time.Time  `json:"started_at"`
	TimeoutSeconds int64      `json:"timeout_seconds,omitempty"`
	Deadline       *time.Time `json:"deadline,omitempty"`
}
type processRecord struct {
	PID int `json:"pid"`
	// Signals is what the segment's sandbox lets a stop deliver: term or
	// kill (B09); empty without one.
	Signals string `json:"signals,omitempty"`
}
type stopRecord struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// load restores a segment from its files: its deadline, and its process
// (locate).
func (rn *run) load(procs processTable) error {
	var in intent
	if err := readJSON(filepath.Join(rn.records, "intent.json"), &in); err == nil {
		rn.timeout = in.TimeoutSeconds
		if in.Deadline != nil {
			rn.deadline = *in.Deadline
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return rn.locate(procs)
}

// locate finds the segment's process: the one the daemon recorded, or the PID
// the wrapper itself wrote, or a scan for the nonce when neither exists. An
// error says it couldn't be looked for, not that there is none.
func (rn *run) locate(procs processTable) error {
	if rn.pid != 0 {
		return nil
	}
	var p processRecord
	if err := readJSON(filepath.Join(rn.records, "process.json"), &p); err == nil && p.PID > 1 {
		rn.pid = p.PID
		return nil
	}
	if b, err := os.ReadFile(filepath.Join(rn.records, "pid")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
			rn.pid = pid
			return nil
		}
	}
	pid, err := procs.find(rn.matches)
	rn.pid = pid
	return err
}

// matches checks identity beyond PID: a session/group leader whose argument
// vector carries this segment's nonce.
func (rn *run) matches(p procInfo) bool {
	return p.PID > 1 && p.PGID == p.PID && strings.Contains(p.Args, marker+rn.nonce)
}

func (e *Executor) leaderAlive(rn *run) (bool, error) {
	if rn.done != nil {
		select {
		case <-rn.done:
			return false, nil
		default:
			return true, nil
		}
	}
	if rn.pid <= 1 {
		return false, nil
	}
	p, ok, err := e.procs.inspect(rn.pid)
	if err != nil {
		return false, err
	}
	return ok && rn.matches(p), nil
}

// owner refuses process control once a newer epoch has adopted the segment.
func (e *Executor) owner(rn *run) error {
	current, err := readLease(rn.records)
	if err != nil {
		return err
	}
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if current > rn.epoch {
		return ErrSuperseded
	}
	return nil
}

// verified returns the leader PID only after re-checking identity immediately
// before a signal.
func (e *Executor) verified(rn *run) (int, bool, error) {
	if err := e.owner(rn); err != nil {
		return 0, false, err
	}
	if rn.pid <= 1 {
		return 0, false, nil
	}
	p, ok, err := e.procs.inspect(rn.pid)
	if err != nil || !ok || !rn.matches(p) {
		return 0, false, err
	}
	return p.PID, true, nil
}

// requestStop records the first stop reason and sends SIGTERM to the verified
// process group.
func (e *Executor) requestStop(rn *run, reason string) error {
	pid, ok, err := e.verified(rn)
	if err != nil || !ok {
		return err
	}
	path := filepath.Join(rn.records, "stop.json")
	if !exists(path) {
		if err = writeJSON(path, stopRecord{Reason: reason, At: e.o.Now().UTC()}); err != nil {
			return err
		}
	}
	return signalGroup(pid, sigTerm)
}

func (e *Executor) killVerified(rn *run) error {
	pid, ok, err := e.verified(rn)
	if err != nil || !ok {
		return err
	}
	return signalGroup(pid, sigKill)
}

// drainGroup waits for remaining group members after the leader has gone,
// escalating to SIGKILL after the grace period. Signals are only sent while the
// group is live, when its ID cannot have been reused.
func (e *Executor) drainGroup(ctx context.Context, rn *run) error {
	if rn.pid <= 1 {
		return nil
	}
	if err := e.owner(rn); err != nil {
		return err
	}
	// A live process holding the leader PID without this segment's identity
	// means the PID was reused, which is only possible after this group emptied.
	reused := func() (bool, error) {
		p, ok, err := e.procs.inspect(rn.pid)
		return ok && !rn.matches(p), err
	}
	if r, err := reused(); err != nil || r {
		return err
	}
	start := e.o.Now()
	killed := false
	for groupAlive(rn.pid) {
		elapsed := e.o.Now().Sub(start)
		if elapsed >= e.o.Grace && !killed {
			if r, err := reused(); err != nil || r {
				return err
			}
			if err := signalGroup(rn.pid, sigKill); err != nil {
				return err
			}
			killed = true
		}
		if killed && elapsed >= e.o.Grace+5*time.Second {
			return ErrNotStopped
		}
		if err := sleep(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

type handle struct {
	e *Executor
	r *run
}

// Wait observes the segment. Cancelling ctx stops observation only; it never
// terminates the detached process. A look at it that fails hands it back to be
// recovered (undecided).
func (h *handle) Wait(ctx context.Context) (extension.Result, error) {
	result, err := h.observe(ctx)
	return result, undecided(err)
}

func (h *handle) observe(ctx context.Context) (extension.Result, error) {
	e, rn := h.e, h.r
	ticker := time.NewTicker(e.o.PollInterval)
	defer ticker.Stop()
	for {
		if result, ok, err := readResult(rn.records); err != nil {
			return result, err
		} else if ok {
			return e.republish(ctx, rn, result)
		}
		alive, err := e.leaderAlive(rn)
		if err != nil {
			return extension.Result{}, err
		}
		if !alive {
			break
		}
		if err = e.enforce(rn); err != nil && !errors.Is(err, ErrSuperseded) {
			return extension.Result{}, err
		}
		wake := e.o.PollInterval
		if rn.done == nil || !rn.deadline.IsZero() || exists(filepath.Join(rn.records, "stop.json")) {
			wake = min(wake, 50*time.Millisecond)
		}
		timer := time.NewTimer(wake)
		select {
		case <-ctx.Done():
			timer.Stop()
			return extension.Result{}, ctx.Err()
		case <-rn.done:
		case <-timer.C:
		}
		timer.Stop()
	}
	if err := e.drainGroup(ctx, rn); err != nil {
		return extension.Result{}, err
	}
	return e.finalize(ctx, rn)
}

// enforce applies the persisted deadline and SIGKILL escalation, so both hold
// across daemon restart.
func (e *Executor) enforce(rn *run) error {
	var stop stopRecord
	err := readJSON(filepath.Join(rn.records, "stop.json"), &stop)
	switch {
	case errors.Is(err, os.ErrNotExist):
		now := e.o.Now()
		if !rn.deadline.IsZero() && !now.Before(rn.deadline) {
			return e.requestStop(rn, "timeout")
		}
		rn.watch(now)
		rn.mu.Lock()
		away := rn.away
		rn.mu.Unlock()
		if !away.IsZero() && now.Sub(away) >= networkWait {
			return e.requestStop(rn, stopAway)
		}
		return nil
	case err != nil:
		return err
	case e.o.Now().Sub(stop.At) >= e.o.Grace:
		return e.killVerified(rn)
	}
	return nil
}

type resultFields struct {
	// Status is the turn's reported state (building, review, help, done,
	// finished) for projections; empty without a status.
	Status string `json:"status,omitempty"`
	// Asks is what the status asks of a person (domain.TurnDeclaration.Asks).
	Asks   string `json:"asks,omitempty"`
	Reason string `json:"reason"`
	// Detail and Remedy explain a turn the model provider refused: what it
	// said, with anything credential-shaped hidden, and what to do.
	Detail string `json:"detail,omitempty"`
	Remedy string `json:"remedy,omitempty"`
	// permanent marks a failure trying again cannot cure.
	permanent bool
	// total is the thread's running token total once the segment ended.
	total Tokens
	// handoff is the last completed turn's note, for the Work's next thread.
	handoff string
	// unanswered are the toolbelt calls the segment left without an answer,
	// for the Work's next turn.
	unanswered []toolCall
	// thread is the thread the segment ran on, given whether it has the
	// message the segment started with, and consumed the injected Events it
	// has (run.had).
	thread   string
	given    bool
	consumed []domain.Event
	// Report is the status's write-up for the operator.
	Report string `json:"report,omitempty"`
	// Result is the turn's answer to whoever asked for the Work
	// (domain.TurnDeclaration.Result).
	Result    string  `json:"result,omitempty"`
	Kind      string  `json:"kind,omitempty"`
	Turns     int     `json:"turns,omitempty"`
	ToolCalls int     `json:"tool_calls,omitempty"`
	Tokens    *Tokens `json:"tokens,omitempty"`
	// Context is the thread's context when the segment ended, in tokens
	// (0 when codex's session file doesn't say).
	Context int64 `json:"context_tokens,omitempty"`
	// HandoffReason is why the turn started a new thread from the handoff
	// note ("size", "cold" or "missing"); empty otherwise.
	HandoffReason string `json:"handoff_reason,omitempty"`
	Limited       bool   `json:"limited,omitempty"`
	// ResetsAt is when the usage limit lifts, when codex's session file says.
	ResetsAt *time.Time `json:"resets_at,omitempty"`
	ExitCode *int       `json:"exit_code,omitempty"`
	Signal   string     `json:"signal,omitempty"`
	// Injected counts the events delivered to this segment and those a
	// follow-up turn took in.
	Injected       *injected `json:"injected,omitempty"`
	TimeoutSeconds int64     `json:"timeout_seconds,omitempty"`
	Activity       string    `json:"activity,omitempty"`
	Transcript     string    `json:"transcript,omitempty"`
	Conversation   string    `json:"conversation,omitempty"`
	Log            string    `json:"log,omitempty"`
	ArtifactError  string    `json:"artifact_error,omitempty"`
	// Workspace describes the resource the segment ran in, if any.
	Workspace *workspaceRecord `json:"workspace,omitempty"`
}

type injected struct {
	Accepted int `json:"accepted"`
	Consumed int `json:"consumed"`
}

// maxReport bounds a status report kept with the turn's outcome.
const maxReport = 20000

func resultData(schema string, f resultFields) domain.Payload {
	b, _ := json.Marshal(f)
	return domain.Payload{Schema: schema, Data: b}
}

// outcome maps the recorded stop reason, exit status, codex's events and
// the turn's status to a structured result: a finished status completes
// the Work, every other status hands it back for the next input, and an
// error, a missing status or an interrupt fails it.
func (e *Executor) outcome(rn *run) (domain.Outcome, resultFields, *extension.RetryHint, error) {
	var f resultFields
	var stop stopRecord
	stopped := readJSON(filepath.Join(rn.records, "stop.json"), &stop) == nil
	if b, err := os.ReadFile(filepath.Join(rn.records, "exit")); err == nil {
		if code, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			f.ExitCode = &code
		}
	}
	rn.mu.Lock()
	state := rn.state
	rn.mu.Unlock()
	if f.ExitCode == nil && state != nil {
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			f.Signal = ws.Signal().String()
		} else {
			code := state.ExitCode()
			f.ExitCode = &code
		}
	}
	var turn turnRecord
	_ = readJSON(filepath.Join(rn.records, "turn.json"), &turn)
	p := rn.parse(turn)
	f.Turns, f.ToolCalls, f.Tokens, f.total = p.Turns, p.ToolCalls, p.Tokens, p.Total
	f.Kind = turn.Kind
	if f.thread = p.Thread; f.thread == "" {
		// A resumed turn may not announce its thread again.
		f.thread = turn.Thread
	}
	f.given, f.consumed = rn.had(turn, p, f.thread, f.ExitCode != nil && *f.ExitCode == 0)
	f.unanswered = p.Unanswered
	if !f.given {
		// What the turn was to be told still is.
		f.unanswered = turn.Unanswered
	}
	s := statusOf(p.Last)
	if s != nil {
		f.handoff = s.Handoff
	}
	failed := func(summary string) (domain.Outcome, resultFields, *extension.RetryHint, error) {
		return domain.Outcome{Kind: domain.OutcomeFailed, Summary: truncate(summary, 300)}, f, nil, nil
	}
	refused := func(reason, msg string) (domain.Outcome, resultFields, *extension.RetryHint, error) {
		f.Reason, f.Detail = reason, truncate(modelprovider.Redact(msg), 1000)
		var summary string
		summary, f.Remedy = modelprovider.Explain(reason, msg, "Set the key the binding gives codex again, or sign codex in again (codex login)")
		return failed(summary)
	}
	switch {
	case stopped && stop.Reason == stopAway:
		return refused(modelprovider.Unavailable, p.Error)
	case stopped && stop.Reason == "timeout":
		f.Reason, f.TimeoutSeconds = "timeout", rn.timeout
		return failed("codex turn timed out")
	case stopped:
		f.Reason = "interrupted"
		return failed("codex turn interrupted")
	case f.Signal != "":
		f.Reason = "signal"
		return failed("codex terminated by signal")
	case f.ExitCode == nil:
		return domain.Outcome{}, f, nil, errNoExit
	case *f.ExitCode == 127 && p.Turns == 0:
		f.Reason = "start_failed"
		return failed("codex could not be started: is it installed?")
	case *f.ExitCode != 0 || p.Failed:
		f.Reason = "error"
		msg := p.Error
		if msg == "" {
			msg = lastLine(filepath.Join(rn.records, errFile))
		}
		if msg == "" {
			msg = "codex exited with status " + strconv.Itoa(*f.ExitCode)
		}
		if limited(msg) {
			f.Reason, f.Limited = "usage_limit", true
			out, f, _, _ := failed(msg)
			return out, f, &extension.RetryHint{}, nil
		}
		// Only what codex reported as the turn's error is the provider's; a
		// line on stderr can be anyone's.
		if reason, permanent := refusal(p.Error); reason != "" {
			f.permanent = permanent
			return refused(reason, msg)
		}
		return failed(msg)
	}
	if len(p.Unanswered) > 0 {
		// Whatever the turn says it did, it ended before these were done, or
		// before it could know. Only the wait of one that parked the Work
		// needs nothing more, and core goes by that wait, not by this.
		f.Reason = "unanswered_call"
		now := e.o.Now()
		out, f, _, _ := failed("codex ended its turn before the toolbelt answered " + callNames(p.Unanswered))
		return out, f, &extension.RetryHint{ResetAt: &now}, nil
	}
	if !turn.Structured {
		f.Reason = "result"
		if turn.Asked {
			f.Result = strings.TrimSpace(p.Text)
		}
		return domain.Outcome{Kind: domain.OutcomeCompleted, Summary: truncate(strings.TrimSpace(p.Text), 300)}, f, nil, nil
	}
	if s == nil {
		f.Reason = "no_status"
		return failed("codex ended its turn without a status")
	}
	f.Reason, f.Status, f.Asks, f.Report = "status", s.State, turn.Asks[s.State], truncate(s.Report, maxReport)
	f.Result = strings.TrimSpace(s.Result)
	kind := domain.OutcomeHandoff
	if s.State == StateFinished {
		kind = domain.OutcomeCompleted
	}
	return domain.Outcome{Kind: kind, Summary: truncate(s.Summary, 300)}, f, nil, nil
}

// parse is what the segment's events say.
func (rn *run) parse(turn turnRecord) parsed {
	p := parseEvents(filepath.Join(rn.records, eventsFile), turn.Thread, turn.Total)
	if rn.older() {
		b, _ := os.ReadFile(filepath.Join(rn.records, lastFile))
		p.Last = string(b)
	}
	return p
}

// had is what thread has of what the segment's turns were given: whether it
// has the message the segment started with, and which injected Events.
//
// A turn that ended well (ok) had its message, and so did one the model
// answered. Any other may not have: codex says that a turn started seconds
// before it saves the turn's message, and dying in between leaves a thread
// that never had it. Codex's session file then says which it was. Without
// proof the message counts as not had, because hearing it twice does less
// harm than never hearing it.
func (rn *run) had(turn turnRecord, p parsed, thread string, ok bool) (given bool, consumed []domain.Event) {
	consumed = rn.consumed()
	if ok || p.Answered {
		return true, consumed
	}
	if p.FollowUp == nil {
		// An older version launched a segment with no digest.
		return turn.Message != "" && messageSaved(turn.CodexHome, thread, turn.Message), consumed
	}
	// The driver runs a follow-up only once the turn before it ended well.
	told := map[string]bool{}
	for _, digest := range p.FollowUp {
		told[digest] = true
	}
	if !messageSaved(turn.CodexHome, thread, messageDigest(interjection(rn.told(told)))) {
		consumed = slices.DeleteFunc(consumed, func(ev domain.Event) bool { return told[eventDigest(ev.ID)] })
	}
	return true, consumed
}

// lastLine is the last non-empty line of a file, for an error codex gave
// only on stderr.
func lastLine(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// presetRecord is a segment that ended before it started a process, kept so
// that a later Recover can finish recording it.
type presetRecord struct {
	Outcome domain.Outcome `json:"outcome"`
	// Permanent marks a failure that trying again cannot cure (see
	// extension.Result.Permanent).
	Permanent bool `json:"permanent,omitempty"`
}

const presetFile = "preset.json"

// inputsFile keeps the inputs core gave the segment, for its result to say
// whether the turn took them in.
const inputsFile = "inputs.json"

// finalize records the Work's thread, publishes the segment's output and
// durably records the result exactly once across instances; a later Recover
// returns this identical result, unless output it lost can be published by
// then (republish). When ctx ends first nothing is recorded, so a later
// Recover finalizes it.
func (e *Executor) finalize(ctx context.Context, rn *run) (extension.Result, error) {
	if result, ok, err := readResult(rn.records); err != nil || ok {
		return result, err
	}
	var preset presetRecord
	err := readJSON(filepath.Join(rn.records, presetFile), &preset)
	ended := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return extension.Result{}, err
	}
	var output resultFields
	var artifacts []domain.ArtifactRef
	if e.o.Artifacts != nil {
		// Before the lock, which Inject waits for: a store that is down
		// holds only this up.
		if artifacts, err = e.publishOutput(ctx, rn, &output, nil); err != nil {
			return extension.Result{}, err
		}
	}
	unlock, err := lockFile(filepath.Join(rn.records, "finalize.lock"))
	if err != nil {
		return extension.Result{}, err
	}
	defer unlock()
	if result, ok, err := readResult(rn.records); err != nil || ok {
		return result, err
	}
	var turn turnRecord
	_ = readJSON(filepath.Join(rn.records, "turn.json"), &turn)
	schema := ResultSchema
	var outcome domain.Outcome
	var f resultFields
	var hint *extension.RetryHint
	var result extension.Result
	var given []domain.Event
	model := turn.Model
	if ended {
		outcome = preset.Outcome
		_ = json.Unmarshal(outcome.Data.Data, &f)
	} else {
		if outcome, f, hint, err = e.outcome(rn); err != nil {
			return extension.Result{}, err
		}
		if (f.Status != "" || f.Result != "") && turn.StatusSchema != "" {
			schema = turn.StatusSchema
		}
		if id := f.thread; id != "" && turn.Work != "" {
			if f.given {
				// The thread has the prompt and the inputs in it. A segment an
				// earlier version launched kept no record of them, and core
				// presents them again.
				_ = readJSON(filepath.Join(rn.records, inputsFile), &given)
			}
			usage := threadUsage(turn.CodexHome, id)
			f.Context = usage.Context
			result.Plan = usage.plan(turn.StartedAt, e.o.Now())
			if m := usage.model(turn.StartedAt); m != "" {
				model = m
			}
			if f.Limited {
				f.ResetsAt = usage.resets(e.o.Now())
			}
			rn.mu.Lock()
			by := writer{Attempt: turn.Attempt, Epoch: rn.epoch}
			rn.mu.Unlock()
			// A new thread without its first message has nothing to resume, and
			// codex may not have saved it at all: the next turn starts another.
			if f.given || turn.Thread != "" {
				if err := e.saveThread(ctx, turn.CodexHome, thread{Work: turn.Work, Scope: turn.Scope, Thread: id, Handoff: f.handoff, Context: f.Context, Filed: sessionFiled(turn.CodexHome, id), Had: f.given, Held: turn.Held, Total: &f.total, Limited: f.Limited, Away: f.Reason == modelprovider.Unavailable, Settled: f.Status == StateDone || f.Status == StateFinished, Taken: slices.Concat(given, f.consumed), Unanswered: f.unanswered, By: by}, outcome.Kind == domain.OutcomeFailed); err != nil {
					return extension.Result{}, err
				}
			}
		}
		if f.Limited {
			// The hint is for a host that doesn't hold Work at its account's
			// limit.
			hint.ResetAt, result.Limit = f.ResetsAt, &extension.UsageLimit{ResetsAt: f.ResetsAt}
		}
		if f.Reason == modelprovider.Unavailable {
			result.Outage = &extension.Outage{Service: turn.Service}
		}
		f.HandoffReason = turn.HandoffReason
		u := extension.Usage{}
		if f.Tokens != nil {
			in, out, cached := uint64(max(f.Tokens.Input, 0)), uint64(max(f.Tokens.Output, 0)), uint64(max(f.Tokens.CacheRead, 0))
			u.InputTokens, u.OutputTokens, u.CachedTokens = &in, &out, &cached
		}
		u.Attribute(extension.AttributionModel, model)
		billing := turn.Billing
		if billing == "" && result.Plan != nil {
			// Only a plan has limits to tell a turn of.
			billing = extension.BillingPlan
		}
		u.Attribute(extension.AttributionBilling, billing)
		result.Usage = u
	}
	f.Activity, f.Transcript, f.Conversation, f.Log, f.ArtifactError = output.Activity, output.Transcript, output.Conversation, output.Log, output.ArtifactError
	result.Artifacts, result.OutputError = artifacts, output.ArtifactError
	var ws workspaceRecord
	if readJSON(filepath.Join(rn.records, "workspace.json"), &ws) == nil && ws.Ref != "" {
		f.Workspace = &ws
		result.Workspace = &extension.WorkspaceRecord{Kind: ws.Kind, Ref: ws.Ref, Dir: ws.Dir, Summary: ws.Summary, Data: domain.Payload{Schema: ws.Schema, Data: ws.Data}}
	}
	result.ConsumedInputs = eventIDs(slices.Concat(given, f.consumed))
	if entries, _ := inboxEntries(filepath.Join(rn.records, inboxDir)); len(entries) > 0 {
		f.Injected = &injected{Accepted: len(entries), Consumed: len(f.consumed)}
	}
	outcome.Data = resultData(schema, f)
	result.Outcome = outcome
	result.Permanent = f.permanent || preset.Permanent
	result.RetryHint = hint
	if err = writeJSON(filepath.Join(rn.records, "result.json"), result); err != nil {
		return extension.Result{}, err
	}
	_ = dropToken(rn.dir)
	result, _, err = readResult(rn.records)
	return result, err
}

// publishOutput publishes the segment's rendered activity, codex's events, the
// conversation in them and its stderr, but for those f names already, whose refs
// are in had, and returns every ref in order: the activity first, so an
// operator's log view shows it. f gets their IDs, and in ArtifactError what the
// store would not take. The only error is ctx's, once it has ended.
func (e *Executor) publishOutput(ctx context.Context, rn *run, f *resultFields, had []domain.ArtifactRef) ([]domain.ArtifactRef, error) {
	store := &storage.Publisher{Artifacts: e.o.Artifacts, Retry: e.o.PublishRetry}
	said := sync.OnceValue(func() string { return string(rn.conversation()) })
	text := func(render func() string) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) {
			if s := render(); s != "" {
				return io.NopCloser(strings.NewReader(s)), nil
			}
			return nil, os.ErrNotExist
		}
	}
	file := func(name string) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return openRegular(filepath.Join(rn.records, name)) }
	}
	var out []domain.ArtifactRef
	for _, a := range []struct {
		name, media string
		id          *string
		open        func() (io.ReadCloser, error)
	}{
		{"the activity", modelprovider.ActivityMediaType, &f.Activity, text(func() string { return modelprovider.RenderActivity(said()) })},
		{"the transcript", TranscriptMediaType, &f.Transcript, file(eventsFile)},
		{"the conversation", extension.ConversationMediaType, &f.Conversation, text(said)},
		{"the log", LogMediaType, &f.Log, file(errFile)},
	} {
		ref, ok := refOf(had, *a.id)
		if !ok {
			var err error
			if ref, err = store.Publish(ctx, a.name, a.media, a.open); err != nil {
				*a.id = ""
				continue
			}
		}
		*a.id = ref.ID
		out = append(out, ref)
	}
	f.ArtifactError = store.Err()
	return out, ctx.Err()
}

// republish gives a recorded result, first trying again to publish what the
// artifact store would not take when it was recorded: the host still has the
// files. A result that lost nothing is given as it is.
func (e *Executor) republish(ctx context.Context, rn *run, result extension.Result) (extension.Result, error) {
	var f resultFields
	if result.OutputError == "" || e.o.Artifacts == nil || json.Unmarshal(result.Outcome.Data.Data, &f) != nil {
		return result, nil
	}
	artifacts, err := e.publishOutput(ctx, rn, &f, result.Artifacts)
	if err != nil {
		return extension.Result{}, err
	}
	if f.ArtifactError == result.OutputError {
		return result, nil
	}
	result.Artifacts, result.OutputError = artifacts, f.ArtifactError
	result.Outcome.Data = resultData(result.Outcome.Data.Schema, f)
	unlock, err := lockFile(filepath.Join(rn.records, "finalize.lock"))
	if err != nil {
		return extension.Result{}, err
	}
	defer unlock()
	return result, writeJSON(filepath.Join(rn.records, "result.json"), result)
}

// refOf is the ref of had with id, if any.
func refOf(had []domain.ArtifactRef, id string) (domain.ArtifactRef, bool) {
	i := slices.IndexFunc(had, func(r domain.ArtifactRef) bool { return id != "" && r.ID == id })
	if i < 0 {
		return domain.ArtifactRef{}, false
	}
	return had[i], true
}

// openRegular opens a regular, non-empty file of the records; anything else there
// is no output (fs.ErrNotExist).
func openRegular(path string) (io.ReadCloser, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, os.ErrNotExist
	}
	return os.Open(path)
}

func readResult(dir string) (extension.Result, bool, error) {
	var r extension.Result
	err := readJSON(filepath.Join(dir, "result.json"), &r)
	if errors.Is(err, os.ErrNotExist) {
		return r, false, nil
	}
	return r, err == nil, err
}

func readLease(dir string) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(dir, "lease"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
}
func writeLease(dir string, epoch uint64) error {
	return writeFile(filepath.Join(dir, "lease"), []byte(strconv.FormatUint(epoch, 10)+"\n"))
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err = json.Compact(&out, b); err != nil {
		return err
	}
	return writeFile(path, out.Bytes())
}

// writeFile atomically replaces an owner-only file.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
