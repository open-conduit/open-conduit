// Package claudecode is the restart-safe Claude Code executor. A segment is
// `claude -p` on a Work's private session, run detached as its own process
// group with file-backed stream-json output, so it outlives the daemon and a
// later epoch adopts it. The prompt goes in on stdin and stdin stays open while
// this instance holds the process, so accepted input can be injected mid-turn.
// The toolbelt is presented as an MCP server (`os mcp`) named in a per-segment
// --mcp-config whose credential file is replaced on adoption.
//
// Session identity, resume-versus-fresh, the handoff note and attachment are
// executor-private continuity in namespaced KV (see
// continuity.go); outcomes carry only structured, session-free metadata.
package claudecode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	// RecoverySchema identifies the opaque metadata persisted before launch.
	RecoverySchema = "open-conduit.claudecode.recovery.v1"
	// ResultSchema is the outcome data schema of a turn that could not start
	// on its binding's config (see Config.StatusSchema for the others).
	ResultSchema = "open-conduit.claudecode.result.v1"
	// marker prefixes the wrapper's $0 so process identity is checked by an
	// unguessable per-segment nonce in the argument vector, not by PID alone.
	marker = "open-conduit-claude:"
	// TranscriptMediaType is the turn's stream-json output artifact.
	TranscriptMediaType = "application/x-ndjson"
	// LogMediaType is the stderr artifact.
	LogMediaType = "text/plain; charset=utf-8"
	// MCPServerName is the toolbelt's MCP server name: tools appear to the
	// agent as mcp__open-conduit__<operation>.
	MCPServerName = "open-conduit"
)

// wrapper is what a turn and a task each run under, given the directory of
// its records. It traps the group's termination signals, records its PID, runs
// the command (which those signals reach with default disposition, and stdin
// passes through to), then signals any remaining group members (a turn's MCP
// server among them) and atomically records the exit status. The trap comes
// before the PID, which a task's stop finds it by, so that stop can never end
// the wrapper before it records an exit, which the sweep would count lost.
//
// The trap would also absorb a stop that lands before the command exists, so
// the command starts from a subshell that restores the default disposition
// and only then looks for stop.json. A stop writes that file before it
// signals, so a TERM from before the restore is seen in the file and one
// from after it ends the subshell: either way the command doesn't run on
// until SIGKILL, and the wrapper still records the exit as 143.
const wrapper = `d=$1; shift
trap ':' HUP INT TERM
printf '%s\n' "$$" > "$d/pid.tmp" && mv -f "$d/pid.tmp" "$d/pid"
(
trap - HUP INT TERM
if [ -e "$d/stop.json" ]; then exit 143; fi
exec "$@"
)
c=$?
trap '' HUP INT TERM
kill -TERM 0 2>/dev/null
printf '%s\n' "$c" > "$d/exit.tmp" && mv -f "$d/exit.tmp" "$d/exit"
exit "$c"`

var (
	// ErrUnknownExecution means this instance holds no live segment for the
	// execution; it never acts on unowned or unverified processes.
	ErrUnknownExecution = errors.New("no claude process owned for execution")
	// ErrNotAccepting (extension.ErrNotAccepting) means the segment's input
	// is closed: it was adopted (stdin went with the daemon that started it)
	// or its result arrived. Core keeps the input for the next attempt or wake.
	ErrNotAccepting = extension.ErrNotAccepting
	// ErrSuperseded means a newer lease epoch adopted the process.
	ErrSuperseded = errors.New("claude process adopted by a newer lease epoch")
	// ErrNotStopped means the process tree could not be verified stopped.
	ErrNotStopped = errors.New("claude process tree not verified stopped")
	// ErrLiveSegment refuses Forget while a segment's verified process runs.
	ErrLiveSegment = errors.New("claude code: segment still running")
	hexName        = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// Options configure one executor registration.
type Options struct {
	// StateDir is a private absolute directory for segment state and logs.
	StateDir string
	// Store is coordination storage; continuity uses only its namespaced KV
	// (and reads Work state in Maintain).
	Store storage.Store
	// Namespace separates this registration's continuity (default
	// "claude-code", the package's own).
	Namespace string
	// Artifacts receives each turn's transcript and stderr. Optional.
	Artifacts storage.Artifacts
	// PublishRetry is how long a failing artifact store is tried again for
	// before a result is given without what it could not take (default
	// storage.DefaultPublishRetry).
	PublishRetry storage.RetryPolicy
	// HTTP asks a binding's provider for its prices (default: a client of its
	// own).
	HTTP *http.Client
	// ToolbeltDir contains the `os` binary that serves MCP. Defaults to the
	// running executable's directory when it contains `os`.
	ToolbeltDir string
	// Environ supplies the process baseline before sanitization (os.Environ).
	Environ func() []string
	// PluginDir is the default --plugin-dir (the host-prepared playbook
	// plugin) for bindings that set no plugin_dir and use a playbook.
	PluginDir string
	// Report receives per-turn telemetry outside core.
	Report func(name string, attrs map[string]any)
	// Grace is the delay between SIGTERM and SIGKILL (default 10s).
	Grace time.Duration
	// PollInterval paces output following and observation (default 1s).
	PollInterval time.Duration
	// Now is the wall clock (default time.Now).
	Now func() time.Time
	// DryRun runs every turn as a stub on DryRunModel (default haiku) that
	// is told to do nothing and call no tools. Continuity and
	// outcomes behave as usual.
	DryRun      bool
	DryRunModel string
	// Command is the open-conduit binary a container session's attach
	// runs (`container attach`); the running executable when empty.
	Command string
}

// Executor implements extension.Executor with interrupt, inject and resume.
type Executor struct {
	o     Options
	procs processTable
	mu    sync.Mutex
	runs  map[domain.ID]*run
	tasks tasks
	// prices are what the bindings' providers charge.
	prices modelprovider.PriceBook
}

// Offline is an executor for validating and describing configs alone: it
// runs nothing.
func Offline() *Executor {
	return &Executor{}
}

// New validates options and creates the private state directory.
func New(o Options) (*Executor, error) {
	e := &Executor{}
	if err := e.Open(o); err != nil {
		return nil, err
	}
	return e, nil
}

// Open validates options, creates the private state directory and makes
// the executor ready to run, in place: an extension registers the executor
// before its host services exist and opens it at Start. Open runs once,
// before any run.
func (e *Executor) Open(o Options) error {
	if !processSupported {
		return errors.New("claude code executor requires a Unix platform")
	}
	if !filepath.IsAbs(o.StateDir) {
		return errors.New("claude code executor state directory must be absolute")
	}
	if o.Store == nil {
		return errors.New("claude code executor needs coordination storage for continuity")
	}
	for _, sub := range []string{"runs", "work", "tasks"} {
		if err := os.MkdirAll(filepath.Join(o.StateDir, sub), 0o700); err != nil {
			return err
		}
	}
	if info, err := os.Stat(o.StateDir); err != nil || info.Mode().Perm()&0o077 != 0 {
		return errors.New("claude code executor state directory must be owner-only (0700)")
	}
	if o.Namespace == "" {
		o.Namespace = Name
	}
	if o.ToolbeltDir == "" {
		if self, err := os.Executable(); err == nil {
			dir := filepath.Dir(self)
			if info, err := os.Stat(filepath.Join(dir, "os")); err == nil && info.Mode().IsRegular() {
				o.ToolbeltDir = dir
			}
		}
	}
	if o.Environ == nil {
		o.Environ = os.Environ
	}
	if o.Command == "" {
		if self, err := os.Executable(); err == nil {
			o.Command = self
		} else {
			o.Command = "open-conduit"
		}
	}
	if o.Grace <= 0 {
		o.Grace = 10 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	e.prices.HTTP, e.prices.Now = o.HTTP, o.Now
	e.o, e.procs, e.runs = o, hostProcesses, map[domain.ID]*run{}
	return nil
}

// Capabilities advertises interrupt, inject, resume, a workspace, the MCP
// toolbelt transport, a process sandbox and a container.
func (e *Executor) Capabilities() domain.Capabilities {
	return domain.Capabilities{Interrupt: true, Inject: true, Resume: true, Toolbelt: extension.ToolbeltMCP, Workspace: true, OnDemand: true, Sandbox: true, Container: true}
}

func hashKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

// recovery is the segment's recovery metadata: its run directory's key,
// and, for a container launch, the turn and workspace records the segment
// settles from. Those are kept in its records too, but a successor
// that reattaches to the run from another host (Recover) has none of the
// first host's files: the shared store's copy is what it settles from.
type recovery struct {
	Run       string           `json:"run"`
	Turn      *turnRecord      `json:"turn,omitempty"`
	Workspace *workspaceRecord `json:"workspace,omitempty"`
}

// Run starts a new attempt segment.
func (e *Executor) Run(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	return e.launch(ctx, r, domain.Payload{})
}

// Resume continues a parked attempt as a new segment on the same session,
// with the accepted wake event as its input.
func (e *Executor) Resume(ctx context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	return e.launch(ctx, r, state)
}

// Recover adopts a verified live segment or returns its finished result. It
// never launches a process; unknown, dead or unverifiable metadata returns
// ErrNotAdoptable, and a look at the host's processes that failed, or a
// sandbox or container that couldn't be asked about the segment,
// ErrAdoptionUnavailable.
func (e *Executor) Recover(ctx context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if state.Schema != RecoverySchema {
		// No acknowledged launch: clean up anything this execution may have
		// left, then let core decide retry after verified stop.
		_ = e.Stop(ctx, r.Execution.ID, r.Execution.Lease.Epoch)
		return nil, extension.ErrNotAdoptable
	}
	found, ok := e.recovered(r.Execution.ID, state)
	if !ok {
		return nil, extension.ErrNotAdoptable
	}
	epoch := r.Execution.Lease.Epoch
	if _, err := os.Stat(filepath.Join(found.records, "lease")); err != nil {
		// The segment ran from another host's state directory: only a
		// container that outlives its wrapper (one off the host) can carry
		// on here, under a wrapper this host starts for it.
		if r.Context.Container == nil || !errors.Is(err, os.ErrNotExist) {
			return nil, extension.ErrNotAdoptable
		}
		found.epoch, found.attempt, found.leaseOwner = epoch, r.Execution.Attempt, r.Execution.Lease.Owner
		found.answered, found.render = r.Answered, withTasks(r.Render)
		return e.reattach(ctx, r, state, found, true)
	}
	if current, err := readLease(found.records); err != nil || current > epoch {
		return nil, extension.ErrNotAdoptable
	}
	if err := writeLease(found.records, epoch); err != nil {
		return nil, err
	}
	e.mu.Lock()
	rn := e.runs[r.Execution.ID]
	fresh := rn == nil || rn.nonce != found.nonce
	if fresh {
		rn = found
	}
	rn.mu.Lock()
	rn.epoch, rn.attempt, rn.leaseOwner = epoch, r.Execution.Attempt, r.Execution.Lease.Owner
	rn.answered, rn.render = r.Answered, withTasks(r.Render)
	rn.mu.Unlock()
	e.mu.Unlock()
	// adopt re-acknowledges the identical metadata under the new lease (the
	// scheduler requires it) and never records replacement metadata.
	adopt := func() (extension.RunHandle, error) {
		if r.PersistRecovery == nil {
			return nil, extension.ErrInvalid
		}
		if err := r.PersistRecovery(state); err != nil {
			return nil, err
		}
		e.register(rn)
		return &handle{e: e, r: rn}, nil
	}
	if _, ok, err := readResult(rn.records); err != nil {
		return nil, err
	} else if ok {
		return adopt()
	}
	if fresh {
		if err := rn.load(e.procs); err != nil {
			return nil, extension.AdoptionError(undecided(err))
		}
	}
	alive, err := e.leaderAlive(rn)
	if err != nil {
		return nil, undecided(err)
	}
	if !alive {
		if !exists(filepath.Join(rn.records, "exit")) && !exists(filepath.Join(rn.records, "stop.json")) {
			// A container's exit stands for the wrapper's lost one, once the
			// host proves it is the container pinned.
			if r.Context.Container == nil {
				return nil, extension.ErrNotAdoptable
			}
			exit, err := r.Context.Container.Adopt(ctx, false)
			if err != nil && !exit.Exited {
				// A container still running without its wrapper carries on
				// under a new one when its provider can reattach.
				h, rerr := e.reattach(ctx, r, state, rn, false)
				if rerr == nil {
					return h, nil
				}
				return nil, extension.AdoptionError(err, rerr)
			}
			if err != nil || !exit.Exited {
				return nil, extension.AdoptionError(err)
			}
			if err := writeFile(filepath.Join(rn.records, "exit"), []byte(strconv.Itoa(exit.ExitCode)+"\n")); err != nil {
				return nil, err
			}
		}
		return adopt()
	}
	// A live segment of a sandboxed or container binding is adopted only
	// once the host proves it still runs inside its sandbox or container.
	// Its stdin went with the daemon that started it, so it takes no input
	// (ErrNotAccepting).
	if r.Context.Container != nil {
		if _, err := r.Context.Container.Adopt(ctx, true); err != nil {
			return nil, extension.AdoptionError(err)
		}
	} else if err := extension.AdoptSandboxed(ctx, r.Context.Sandbox, rn.pid); err != nil {
		return nil, err
	}
	// Replace the MCP server's credential before acknowledging adoption.
	// Runtime has already revoked lower-epoch tokens.
	// With a host-kept token file the host has rotated it already; a segment
	// launched with its own file (before the host kept one) keeps that current.
	if r.Context.ToolbeltToken != "" {
		if r.Context.ToolbeltTokenFile == "" || exists(filepath.Join(rn.dir, "token")) {
			err = deliver(rn.dir, "token", []byte(r.Context.ToolbeltToken+"\n"))
		}
	} else {
		err = dropToken(rn.dir)
	}
	if err != nil {
		return nil, err
	}
	return adopt()
}

// reattach starts a new wrapper for a recovered segment whose container
// runs on without one (extension.ContainerBroker.Reattach), with the
// segment's run directory and records: made here from the recovery
// metadata's turn and workspace records when the segment ran from another
// host's state directory (fresh). A provider that replays the run's output
// (extension.SandboxPlan.Replays) has the new wrapper write the whole
// stream-json output from its start, so the transcript and stderr start
// afresh and the turn settles from them as a launched one does; under
// one that doesn't, the new wrapper's output is added to what this host
// has of them, which in a fresh directory is nothing. Its input went with
// the wrapper that started it, so it takes none (ErrNotAccepting), and it
// is never asked for a missing reply.
func (e *Executor) reattach(ctx context.Context, r extension.RunRequest, state domain.Payload, rn *run, fresh bool) (extension.RunHandle, error) {
	if r.PersistRecovery == nil {
		return nil, extension.ErrInvalid
	}
	var meta recovery
	if json.Unmarshal(state.Data, &meta) != nil {
		return nil, extension.ErrNotAdoptable
	}
	dir := rn.dir
	if fresh && meta.Turn == nil {
		// Launched before the turn was kept with the metadata: nothing
		// here could settle it.
		return nil, extension.ErrNotAdoptable
	}
	// Everything that can fail here does before the provider claims the
	// run for a new wrapper: the re-acknowledgement (which a host that has
	// lost the lease fails) and the segment's files. After the claim
	// only the wrapper's start can fail, and a fresh directory goes with
	// it.
	if err := r.PersistRecovery(state); err != nil {
		return nil, err
	}
	failed := func(err error) (extension.RunHandle, error) {
		if fresh {
			rn.remove()
		}
		return nil, err
	}
	if fresh {
		if err := recordExecution(filepath.Dir(dir), r.Execution.ID); err != nil {
			return nil, err
		}
		if err := rn.makeSegment(); err != nil {
			return failed(err)
		}
		if err := writeJSON(filepath.Join(rn.records, "turn.json"), meta.Turn); err != nil {
			return failed(err)
		}
		if err := writeJSON(filepath.Join(rn.records, inputsFile), r.Inputs); err != nil {
			return failed(err)
		}
		if meta.Workspace != nil {
			if err := writeJSON(filepath.Join(rn.records, "workspace.json"), meta.Workspace); err != nil {
				return failed(err)
			}
		}
	}
	out, err := os.OpenFile(filepath.Join(rn.records, "out.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failed(err)
	}
	defer out.Close()
	errLog, err := os.OpenFile(filepath.Join(rn.records, "err.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failed(err)
	}
	defer errLog.Close()
	plan, err := r.Context.Container.Reattach(ctx, dir)
	if err != nil {
		return failed(extension.AdoptionError(err))
	}
	if plan.Replays {
		_ = out.Truncate(0)
		_ = errLog.Truncate(0)
	}
	_ = os.Remove(filepath.Join(rn.records, "pid"))
	cmd := exec.Command("/bin/sh", append([]string{"-c", wrapper, marker + rn.nonce, rn.records}, plan.Argv...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, plan.Env, out, errLog
	if plan.Dir != "" {
		cmd.Dir = plan.Dir
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return failed(errors.Join(extension.ErrNotAdoptable, err))
	}
	rn.mu.Lock()
	rn.pid, rn.done, rn.offset, rn.partial = cmd.Process.Pid, make(chan struct{}), 0, ""
	rn.mu.Unlock()
	_ = writeJSON(filepath.Join(rn.records, "process.json"), processRecord{PID: rn.pid, Signals: plan.Signals})
	go func() {
		state, _ := cmd.Process.Wait()
		rn.mu.Lock()
		rn.state = state
		rn.mu.Unlock()
		close(rn.done)
	}()
	e.register(rn)
	return &handle{e: e, r: rn}, nil
}

// recovered is the execution's segment that recovery metadata names, as this
// host has it.
func (e *Executor) recovered(id domain.ID, state domain.Payload) (*run, bool) {
	var meta recovery
	if state.Schema != RecoverySchema || json.Unmarshal(state.Data, &meta) != nil {
		return nil, false
	}
	k, nonce, ok := strings.Cut(meta.Run, "/")
	if !ok || k != hashKey(string(id)) || !hexName.MatchString(nonce) {
		return nil, false
	}
	return e.segment(id, nonce), true
}

// Interrupt requests termination of the segment this instance holds. Success
// means the request was delivered, not that the tree has stopped.
func (e *Executor) Interrupt(ctx context.Context, id domain.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return ErrUnknownExecution
	}
	if _, ok, _ := readResult(rn.records); ok {
		return nil
	}
	return e.requestStop(rn, "interrupted")
}

// Inject hands an accepted Event to the running turn as a user message.
// claude takes it in after the tool call in progress, before its next model
// call, and echoes it back; the echo is recorded as consumption in the
// result's injected counts and reported in Result.ConsumedInputs, so core
// consumes it with the turn instead of presenting it to the next attempt.
// Success itself means accepted for delivery only: an input that was never
// echoed stays eligible for the next attempt.
func (e *Executor) Inject(ctx context.Context, id domain.ID, ev domain.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		// Nothing this instance holds can take the input: definitively not
		// delivered.
		return fmt.Errorf("%w: %w", ErrNotAccepting, ErrUnknownExecution)
	}
	rn.mu.Lock()
	own := rn.render
	rn.mu.Unlock()
	return rn.send(ctx, ev, interjection(ctx, own, ev))
}

// TakenIn implements extension.IntakeExecutor: the injected
// Events claude has echoed back so far. claude writes the echo before its next
// model call, so one it took in before a toolbelt call is on its output by the
// time the call is made; the output is read here, not left to the follower.
func (e *Executor) TakenIn(ctx context.Context, id domain.ID) ([]domain.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return nil, nil
	}
	rn.readNew()
	rn.mu.Lock()
	defer rn.mu.Unlock()
	var in injected
	if err := readJSON(filepath.Join(rn.records, "injected.json"), &in); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ids := make([]domain.ID, 0, len(in.Consumed))
	for _, id := range in.Consumed {
		ids = append(ids, domain.ID(id))
	}
	return ids, nil
}

// Stop is trusted host cleanup for a fenced attempt: it terminates any
// verified live segment of the execution and returns nil only once every
// segment's process tree is verified stopped. A newer adopting epoch makes it
// fail with ErrSuperseded.
func (e *Executor) Stop(ctx context.Context, id domain.ID, epoch uint64) error {
	nonces, err := segments(filepath.Join(e.o.StateDir, "runs", hashKey(string(id))))
	if err != nil {
		return err
	}
	for _, nonce := range nonces {
		rn := e.segment(id, nonce)
		rn.epoch = epoch
		if current, err := readLease(rn.records); err != nil {
			return err
		} else if current > epoch {
			return ErrSuperseded
		}
		if _, ok, _ := readResult(rn.records); ok {
			continue
		}
		e.mu.Lock()
		if held := e.runs[id]; held != nil && held.nonce == nonce {
			rn.pid, rn.done = held.pid, held.done
		}
		e.mu.Unlock()
		if err := rn.load(e.procs); err != nil {
			return err
		}
		if err := e.stopTree(ctx, rn); err != nil {
			return err
		}
	}
	return nil
}

// Forget removes every segment directory of an execution once runtime
// retention expired it. It never signals: a segment without a recorded result
// whose verified leader is alive is refused. Work continuity is released by
// Maintain when the Work is terminal.
func (e *Executor) Forget(ctx context.Context, id domain.ID) error {
	base := filepath.Join(e.o.StateDir, "runs", hashKey(string(id)))
	nonces, err := segments(base)
	if err != nil {
		return err
	}
	for _, nonce := range nonces {
		rn := e.segment(id, nonce)
		if _, ok, _ := readResult(rn.records); ok {
			continue
		}
		if err := rn.load(e.procs); err != nil {
			return err // It may still run.
		}
		if alive, err := e.leaderAlive(rn); err != nil {
			return err
		} else if alive {
			return ErrLiveSegment
		}
	}
	e.mu.Lock()
	delete(e.runs, id)
	e.mu.Unlock()
	return os.RemoveAll(base)
}

func (e *Executor) register(rn *run) {
	e.mu.Lock()
	e.runs[rn.id] = rn
	e.mu.Unlock()
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

var _ interface {
	extension.Executor
	extension.InterruptExecutor
	extension.InjectExecutor
	extension.ResumeExecutor
	extension.ForgetExecutor
	extension.LiveExecutor
	extension.IntakeExecutor
	extension.PlaybookNamer
	extension.ResourceConfigValidator
	extension.VersionProber
	extension.LaunchNeeder
	extension.SessionKeeper
	extension.FolderConfigurer
} = (*Executor)(nil)
