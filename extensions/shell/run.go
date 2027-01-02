package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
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
	"github.com/open-conduit/open-conduit/storage"
)

// run is one launched segment. done/state exist only in the instance that
// started the process (it reaps it); adopted segments are observed by polling.
type run struct {
	id domain.ID
	// dir is the run's own directory and records the host's records of it
	// (segmentRecords).
	dir, records string
	nonce        string
	mu           sync.Mutex
	epoch        uint64
	deadline     time.Time
	timeout      int64
	pid          int
	done         chan struct{}
	state        *os.ProcessState
	// injected says an Event has been put in the inbox, so Wait looks for its
	// acknowledgement.
	injected chan struct{}
}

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
		if _, waiting := rn.inbox(); waiting > 0 {
			// Its acknowledgements are in the run's own directory, so each is
			// recorded soon after it is made.
			wake = min(wake, 50*time.Millisecond)
		}
		if rn.done == nil || !rn.deadline.IsZero() || exists(filepath.Join(rn.records, "stop.json")) {
			wake = min(wake, 50*time.Millisecond)
		}
		timer := time.NewTimer(wake)
		select {
		case <-ctx.Done():
			timer.Stop()
			return extension.Result{}, ctx.Err()
		case <-rn.done:
		case <-rn.injected:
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
		if !rn.deadline.IsZero() && !e.o.Now().Before(rn.deadline) {
			return e.requestStop(rn, "timeout")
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
	Reason   string `json:"reason"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   string `json:"signal,omitempty"`
	// Interrupt says what an interrupted sandboxed segment received: term
	// (its handler could run) or kill.
	Interrupt      string            `json:"interrupt,omitempty"`
	TimeoutSeconds int64             `json:"timeout_seconds,omitempty"`
	Log            string            `json:"log,omitempty"`
	Outputs        map[string]string `json:"outputs,omitempty"`
	ArtifactError  string            `json:"artifact_error,omitempty"`
	// Workspace describes the resource the segment ran in, if any.
	Workspace *workspaceRecord `json:"workspace,omitempty"`
}

func resultData(f resultFields) domain.Payload {
	b, _ := json.Marshal(f)
	return domain.Payload{Schema: ResultSchema, Data: b}
}

// outcome maps the recorded stop reason and exit status to a structured result.
func (e *Executor) outcome(rn *run) (domain.Outcome, resultFields, error) {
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
	switch {
	case stopped && stop.Reason == "timeout":
		f.Reason, f.TimeoutSeconds = "timeout", rn.timeout
		return domain.Outcome{Kind: domain.OutcomeFailed, Summary: "shell command timed out"}, f, nil
	case stopped:
		f.Reason = "interrupted"
		var proc processRecord
		_ = readJSON(filepath.Join(rn.records, "process.json"), &proc)
		if f.Interrupt = proc.Signals; f.Interrupt == extension.SandboxKill {
			return domain.Outcome{Kind: domain.OutcomeFailed, Summary: "shell command interrupted (killed: its sandbox delivers no TERM)"}, f, nil
		}
		return domain.Outcome{Kind: domain.OutcomeFailed, Summary: "shell command interrupted"}, f, nil
	case f.Signal != "":
		f.Reason = "signal"
		return domain.Outcome{Kind: domain.OutcomeFailed, Summary: "shell command terminated by signal"}, f, nil
	case f.ExitCode == nil:
		return domain.Outcome{}, f, errNoExit
	case *f.ExitCode == 0:
		f.Reason = "exit"
		return domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "exit status 0"}, f, nil
	}
	f.Reason = "exit"
	return domain.Outcome{Kind: domain.OutcomeFailed, Summary: "exit status " + strconv.Itoa(*f.ExitCode)}, f, nil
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

// finalize publishes the segment's output and durably records the result
// exactly once across instances; a later Recover returns this identical
// result, unless output it lost can be published by then (republish). When
// ctx ends first nothing is recorded, so a later Recover finalizes it.
func (e *Executor) finalize(ctx context.Context, rn *run) (extension.Result, error) {
	if result, ok, err := readResult(rn.records); err != nil || ok {
		return result, err
	}
	var preset presetRecord
	err := readJSON(filepath.Join(rn.records, presetFile), &preset)
	outcome := preset.Outcome
	var f resultFields
	switch {
	case err == nil:
		_ = json.Unmarshal(outcome.Data.Data, &f)
	case !errors.Is(err, os.ErrNotExist):
		return extension.Result{}, err
	default:
		if outcome, f, err = e.outcome(rn); err != nil {
			return extension.Result{}, err
		}
	}
	ended := e.o.Now()
	var result extension.Result
	if e.o.Artifacts != nil {
		// Before the lock, which Inject waits for: a store that is down
		// holds only this up.
		if result.Artifacts, err = e.publishOutput(ctx, rn, &f, nil); err != nil {
			return extension.Result{}, err
		}
		result.OutputError = f.ArtifactError
	}
	unlock, err := lockFile(filepath.Join(rn.records, "finalize.lock"))
	if err != nil {
		return extension.Result{}, err
	}
	defer unlock()
	if result, ok, err := readResult(rn.records); err != nil || ok {
		return result, err
	}
	var ws workspaceRecord
	if readJSON(filepath.Join(rn.records, "workspace.json"), &ws) == nil && ws.Ref != "" {
		f.Workspace = &ws
		result.Workspace = &extension.WorkspaceRecord{Kind: ws.Kind, Ref: ws.Ref, Dir: ws.Dir, Summary: ws.Summary, Data: domain.Payload{Schema: ws.Schema, Data: ws.Data}}
	}
	outcome.Data = resultData(f)
	result.Outcome = outcome
	result.Permanent = preset.Permanent
	if outcome.Kind != domain.OutcomeFailed {
		// A command that failed is run again as a new process, which
		// remembers nothing: whatever this one read is given to it again.
		result.ConsumedInputs, _ = rn.inbox()
	}
	// The segment's wall time is what a shell command costs: budgets can
	// limit it in minutes (#361).
	var in intent
	if readJSON(filepath.Join(rn.records, "intent.json"), &in) == nil && !in.StartedAt.IsZero() {
		if d := ended.Sub(in.StartedAt); d > 0 {
			result.Usage.Units = map[string]float64{"minutes": d.Minutes()}
		}
	}
	if err = writeJSON(filepath.Join(rn.records, "result.json"), result); err != nil {
		return extension.Result{}, err
	}
	_ = dropToken(rn.dir)
	result, _, err = readResult(rn.records)
	return result, err
}

// publishOutput publishes the segment's log and output files, but for those
// f names already, whose refs are in had, and returns every ref in order. f
// gets their IDs, and in ArtifactError what the store would not take. The
// only error is ctx's, once it has ended.
func (e *Executor) publishOutput(ctx context.Context, rn *run, f *resultFields, had []domain.ArtifactRef) ([]domain.ArtifactRef, error) {
	store := &storage.Publisher{Artifacts: e.o.Artifacts, Retry: e.o.PublishRetry}
	var out []domain.ArtifactRef
	publish := func(name, id, media string, open func() (io.ReadCloser, error)) string {
		if ref, ok := refOf(had, id); ok {
			out = append(out, ref)
			return id
		}
		ref, err := store.Publish(ctx, name, media, open)
		if err != nil {
			return ""
		}
		out = append(out, ref)
		return ref.ID
	}
	f.Log = publish("the log", f.Log, LogMediaType, func() (io.ReadCloser, error) { return openRegular(filepath.Join(rn.records, "output.log")) })
	names, err := outputNames(rn.dir)
	if err != nil {
		publish("the output files", "", "", func() (io.ReadCloser, error) { return nil, err })
	}
	published := map[string]string{}
	for _, name := range names {
		media := mime.TypeByExtension(filepath.Ext(name))
		if media == "" {
			media = "application/octet-stream"
		}
		if id := publish(name, f.Outputs[name], media, func() (io.ReadCloser, error) { return openOutput(rn.dir, name) }); id != "" {
			published[name] = id
		}
	}
	if f.Outputs = nil; len(published) > 0 {
		f.Outputs = published
	}
	f.ArtifactError = store.Err()
	return out, ctx.Err()
}

// republish gives a recorded result, first trying again to publish what the
// artifact store would not take when it was recorded: the files are still
// there. A result that lost nothing is given as it is.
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
	result.Outcome.Data = resultData(f)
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

// maxOutput is the most of one output file the host keeps, and maxOutputNames
// how many names of a run's outputs directory it reads to find them.
const (
	maxOutput      = 1 << 30
	maxOutputNames = 10000
)

// outputNames lists the regular files in a run's outputs directory (no
// symlinks or directories), bounded.
func outputNames(dir string) ([]string, error) {
	root, outputs := beneath(dir, "outputs")
	entries, err := extension.ReadWorkspaceDir(root, outputs, maxOutputNames)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && len(names) < maxOutputs {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// openOutput opens one of a run's output files, refusing one over maxOutput.
func openOutput(dir, name string) (io.ReadCloser, error) {
	f, err := extension.OpenWorkspaceFile(beneath(dir, "outputs/"+name))
	if errors.Is(err, extension.ErrNotRegular) {
		return nil, os.ErrNotExist
	} else if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || info.Size() > maxOutput {
		f.Close()
		return nil, errors.Join(err, extension.ErrFileTooLarge)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, maxOutput), f}, nil
}

// openRegular opens a regular file of the segment's records; anything else
// there is no output (fs.ErrNotExist).
func openRegular(path string) (io.ReadCloser, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	return os.Open(path)
}

type inputEvent struct {
	ID             string                 `json:"id"`
	Type           string                 `json:"type"`
	Source         string                 `json:"source"`
	DeliveryID     string                 `json:"delivery_id"`
	OccurredAt     time.Time              `json:"occurred_at"`
	CorrelationKey *domain.CorrelationKey `json:"correlation_key,omitempty"`
	CausationID    string                 `json:"causation_id,omitempty"`
	Data           *inputPayload          `json:"data,omitempty"`
}
type inputPayload struct {
	Schema string          `json:"schema,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

func toInput(ev domain.Event) inputEvent {
	out := inputEvent{ID: string(ev.ID), Type: ev.Type, Source: ev.Source, DeliveryID: ev.DeliveryID, OccurredAt: ev.OccurredAt, CorrelationKey: ev.CorrelationKey, CausationID: string(ev.CausationID)}
	if ev.Data.Schema != "" || len(ev.Data.Data) > 0 {
		out.Data = &inputPayload{Schema: ev.Data.Schema, Data: ev.Data.Data}
	}
	return out
}

// writeInput exposes the trigger and acceptance-ordered input batch.
func writeInput(path string, r extension.RunRequest) error {
	doc := struct {
		Schema  string       `json:"schema"`
		Trigger inputEvent   `json:"trigger"`
		Inputs  []inputEvent `json:"inputs"`
	}{Schema: InputSchema, Trigger: toInput(r.Trigger), Inputs: []inputEvent{}}
	for _, ev := range r.Inputs {
		doc.Inputs = append(doc.Inputs, toInput(ev))
	}
	return writeJSON(path, doc)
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
