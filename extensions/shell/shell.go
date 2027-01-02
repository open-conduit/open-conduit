// Package shell is the restart-safe shell executor. Each segment runs as its own
// process group with file-backed output, so it survives the daemon and can be
// adopted by a later epoch. It presents the CLI toolbelt through OS_ENDPOINT,
// OS_TOKEN (plus the replaceable OS_TOKEN_FILE) and an `os` binary on PATH.
package shell

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	// RecoverySchema identifies the opaque metadata persisted before launch.
	RecoverySchema = "open-conduit.shell.recovery.v1"
	// ResultSchema identifies structured outcome data.
	ResultSchema = "open-conduit.shell.result.v1"
	// InputSchema identifies the OS_INPUT_FILE document.
	InputSchema = "open-conduit.shell.input.v1"
	// marker prefixes the wrapper's $0 so process identity is checked by an
	// unguessable per-segment nonce in the argument vector, not by PID alone.
	marker = "open-conduit-shell:"
	// LogMediaType is the combined stdout/stderr artifact media type.
	LogMediaType = "text/plain; charset=utf-8"
	maxOutputs   = 64
)

// wrapper, given the segment's records, traps the group's termination
// signals, records its PID there, runs the command (which those signals reach
// with default disposition), then signals any remaining group members and
// atomically records the exit status.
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
	// ErrUnknownExecution means this executor instance holds no live segment for
	// the execution; it never acts on unowned or unverified processes.
	ErrUnknownExecution = errors.New("no shell process owned for execution")
	// ErrSuperseded means a newer lease epoch adopted the process.
	ErrSuperseded = errors.New("shell process adopted by a newer lease epoch")
	// ErrNotStopped means the process tree could not be verified stopped.
	ErrNotStopped = errors.New("shell process tree not verified stopped")
	errNoExit     = errors.New("shell process ended without a recorded exit status")
	hexName       = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// Options configure one executor registration.
type Options struct {
	// StateDir is a private absolute directory for segment state and logs.
	StateDir string
	// Artifacts receives the combined log and OS_OUTPUT_DIR files. Optional.
	Artifacts storage.Artifacts
	// PublishRetry is how long a failing artifact store is tried again for
	// before a result is given without what it could not take (default
	// storage.DefaultPublishRetry).
	PublishRetry storage.RetryPolicy
	// ToolbeltDir contains the `os` binary and is prepended to PATH. Defaults
	// to the running executable's directory when it contains `os`.
	ToolbeltDir string
	// Environ supplies the process baseline before sanitization (os.Environ).
	Environ func() []string
	// Resume advertises the resume capability: a woken parked attempt relaunches
	// the command as a new segment of the same attempt with the wake trigger.
	// Otherwise a toolbelt wait ends the attempt and the wake creates N+1.
	Resume bool
	// Grace is the delay between SIGTERM and SIGKILL (default 10s).
	Grace time.Duration
	// PollInterval paces observation of adopted processes (default 1s).
	PollInterval time.Duration
	// Now is the wall clock for process deadlines (default time.Now).
	Now func() time.Time
}

// Executor implements extension.Executor, InterruptExecutor and ResumeExecutor.
type Executor struct {
	o     Options
	procs processTable
	mu    sync.Mutex
	runs  map[domain.ID]*run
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
		return errors.New("shell executor requires a Unix platform")
	}
	if !filepath.IsAbs(o.StateDir) {
		return errors.New("shell executor state directory must be absolute")
	}
	if err := os.MkdirAll(filepath.Join(o.StateDir, "runs"), 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(o.StateDir); err != nil || info.Mode().Perm()&0o077 != 0 {
		return errors.New("shell executor state directory must be owner-only (0700)")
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
	if o.Grace <= 0 {
		o.Grace = 10 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	e.o, e.procs, e.runs = o, hostProcesses, map[domain.ID]*run{}
	return nil
}

func (e *Executor) Capabilities() domain.Capabilities {
	return domain.Capabilities{Interrupt: true, Inject: true, Resume: e.o.Resume, Toolbelt: extension.ToolbeltCLI, Workspace: true, Sandbox: true, Container: true}
}

func executionKey(id domain.ID) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}
func newNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

type recovery struct {
	Run string `json:"run"`
}

// workspaceRecord is the acquired resource's opaque lease reference and
// description, kept with the segment and reported in its result.
type workspaceRecord struct {
	Ref     string          `json:"ref"`
	Schema  string          `json:"schema,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Kind    string          `json:"kind,omitempty"`
	Dir     string          `json:"dir,omitempty"`
	Summary string          `json:"summary,omitempty"`
}

// Run starts a new attempt segment.
func (e *Executor) Run(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	return e.launch(ctx, r)
}

// Resume relaunches a parked attempt as a new segment with the wake trigger.
func (e *Executor) Resume(ctx context.Context, r extension.RunRequest, _ domain.Payload) (extension.RunHandle, error) {
	if !e.o.Resume {
		return nil, extension.ErrUnsupported
	}
	return e.launch(ctx, r)
}

// launch persists recovery intent before starting any process, so a crash can
// never leave an unacknowledged launch that recovery cannot find.
func (e *Executor) launch(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.PersistRecovery == nil || r.Execution.ID == "" {
		return nil, extension.ErrInvalid
	}
	nonce, err := newNonce()
	if err != nil {
		return nil, err
	}
	key := executionKey(r.Execution.ID)
	if err = recordExecution(filepath.Join(e.o.StateDir, "runs", key), r.Execution.ID); err != nil {
		return nil, err
	}
	rn := e.segment(r.Execution.ID, nonce)
	rn.epoch = r.Execution.Lease.Epoch
	dir := rn.dir
	if err = rn.makeSegment(); err != nil {
		rn.remove()
		return nil, err
	}
	data, _ := json.Marshal(recovery{Run: key + "/" + nonce})
	if err = r.PersistRecovery(domain.Payload{Schema: RecoverySchema, Data: data}); err != nil {
		rn.remove()
		return nil, err
	}
	cfg, err := ParseConfig(r.Context.Config.Data)
	if err != nil {
		return e.preset(ctx, rn, "invalid_config", "invalid shell binding config")
	}
	log, err := os.OpenFile(filepath.Join(rn.records, "output.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare shell process")
	}
	defer log.Close()
	workdir := cfg.Dir
	var layer map[string]string
	if r.Context.Resources != nil {
		// The binding declares a resource provider: run in its workspace with
		// its environment layer. The provider records the lease before creating
		// anything, so a crash here is cleaned up from durable owner state.
		if cfg.Dir != "" {
			return e.preset(ctx, rn, "invalid_config", "shell dir conflicts with the binding's workspace")
		}
		res, err := r.Context.Resources.Acquire(ctx, extension.ResourceRequest{Log: log})
		if res.Ref != "" {
			_ = writeJSON(filepath.Join(rn.records, "workspace.json"), workspaceRecord{Ref: res.Ref, Schema: res.Data.Schema, Data: res.Data.Data, Kind: res.Kind, Dir: res.Dir, Summary: res.Summary})
		}
		switch {
		case errors.Is(err, extension.ErrResourceSetup):
			return e.preset(ctx, rn, "workspace_setup_failed", "workspace setup failed")
		case errors.Is(err, extension.ErrOutage):
			// The host holds the Work until the service answers.
			return e.preset(ctx, rn, extension.ReasonOutage, unavailable(err))
		case errors.Is(err, extension.ErrResourceExhausted):
			// Refused before anything was made (a full disk); the provider's
			// message says what to free.
			return e.preset(ctx, rn, "workspace_no_space", err.Error())
		case errors.Is(err, extension.ErrInvalid):
			// The binding's resource is misconfigured (a checkout that is
			// not a work tree's root): every attempt would fail the same way.
			return e.presetWith(ctx, rn, "workspace_unavailable", unavailable(err), true)
		case err != nil || res.Dir == "":
			return e.preset(ctx, rn, "workspace_unavailable", unavailable(err))
		}
		workdir, layer = res.Dir, res.Env
	}
	// The process deadline starts after workspace preparation (setup has its
	// own provider timeout).
	rn.timeout = cfg.TimeoutSeconds
	if cfg.TimeoutSeconds > 0 {
		rn.deadline = e.o.Now().Add(time.Duration(cfg.TimeoutSeconds) * time.Second).UTC()
	}
	in := intent{ExecutionID: string(r.Execution.ID), Nonce: nonce, StartedAt: e.o.Now().UTC(), TimeoutSeconds: cfg.TimeoutSeconds}
	if !rn.deadline.IsZero() {
		in.Deadline = &rn.deadline
	}
	if err = writeJSON(filepath.Join(rn.records, "intent.json"), in); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare shell process")
	}
	env, err := e.environment(cfg, r, dir, layer)
	if err != nil {
		return e.preset(ctx, rn, "invalid_config", "invalid shell binding config")
	}
	if err = writeInput(filepath.Join(dir, "input.json"), r); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare shell process")
	}
	if r.Context.ToolbeltToken != "" && r.Context.ToolbeltTokenFile == "" {
		if err = writeFile(filepath.Join(dir, "token"), []byte(r.Context.ToolbeltToken+"\n")); err != nil {
			return e.preset(ctx, rn, "start_failed", "could not prepare shell process")
		}
	}
	if workdir == "" {
		workdir = filepath.Join(dir, "work")
		if err = os.Mkdir(workdir, 0o700); err != nil {
			return e.preset(ctx, rn, "start_failed", "could not prepare shell process")
		}
	}
	argv := cfg.Argv
	if cfg.Command != "" {
		argv = []string{"/bin/sh", "-c", cfg.Command}
	}
	// A sandboxed binding wraps the command (B09), and a container binding
	// runs it in a container: it needs its workspace, its outputs and inbox,
	// its token and its toolbelt socket.
	needs := extension.SandboxNeeds{Write: []string{workdir, filepath.Join(dir, "outputs"), filepath.Join(dir, inboxDir)}, Read: []string{filepath.Join(dir, "input.json")}}
	if r.Context.ToolbeltTokenFile != "" {
		needs.Read = append(needs.Read, filepath.Dir(r.Context.ToolbeltTokenFile))
	}
	// The host's toolbelt directory, first on PATH, may be inside a
	// directory the sandbox otherwise hides (the daemon keeps a stable link
	// to `os` in its state directory); a container has its own `os`.
	if belt := e.toolbeltDir(r); r.Context.Container == nil && belt != "" {
		needs.Read = append(needs.Read, belt)
	}
	if sock, ok := strings.CutPrefix(r.Context.ToolbeltEndpoint, "unix://"); ok && r.Context.ToolbeltToken != "" {
		needs.Sockets = []string{sock}
	}
	launch := extension.SandboxLaunch{Argv: argv, Dir: workdir, Env: env, RunDir: dir}
	var plan extension.SandboxPlan
	if r.Context.Container != nil {
		if plan, err = r.Context.Container.Launch(ctx, needs, launch); err != nil {
			return e.preset(ctx, rn, extension.ContainerReason(err), err.Error())
		}
	} else if plan, err = extension.WrapLaunch(ctx, r.Context.Sandbox, needs, launch); err != nil {
		return e.preset(ctx, rn, extension.SandboxReason(err), err.Error())
	}
	argv, env = plan.Argv, plan.Env
	cmd := exec.Command("/bin/sh", append([]string{"-c", wrapper, marker + nonce, rn.records}, argv...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = workdir, env, log, log
	// A workspace at the container's site isn't on the host: the wrapper
	// runs where the plan says.
	if plan.Dir != "" {
		cmd.Dir = plan.Dir
	}
	detach(cmd)
	if err = cmd.Start(); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not start shell process")
	}
	rn.pid, rn.done = cmd.Process.Pid, make(chan struct{})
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

// preset finishes a segment that never started a process with a structured
// failed result, so no uncertain resource hold is left behind.
func (e *Executor) preset(ctx context.Context, rn *run, reason, summary string) (extension.RunHandle, error) {
	return e.presetWith(ctx, rn, reason, summary, reason == "invalid_config")
}

// presetWith is preset, saying whether trying again could help: a
// misconfigured binding or resource fails the same way every time.
func (e *Executor) presetWith(ctx context.Context, rn *run, reason, summary string, permanent bool) (extension.RunHandle, error) {
	out := domain.Outcome{Kind: domain.OutcomeFailed, Summary: summary}
	out.Data = resultData(resultFields{Reason: reason})
	if err := writeJSON(filepath.Join(rn.records, presetFile), presetRecord{Outcome: out, Permanent: permanent}); err != nil {
		return nil, err
	}
	if _, err := e.finalize(ctx, rn); err != nil {
		return nil, err
	}
	e.register(rn)
	return &handle{e: e, r: rn}, nil
}

func (e *Executor) register(rn *run) {
	e.mu.Lock()
	e.runs[rn.id] = rn
	e.mu.Unlock()
}

// environment applies the B05 order: sanitized baseline → resource-provider
// layer → the extensions' run layer → binding config.env → selected secrets → trusted toolbelt and
// execution variables, which no earlier layer can override.
// toolbeltDir is the directory holding the `os` a run reaches its toolbelt
// through: the one the host names for the run (ExecutionContext.ToolbeltDir,
// the stable link in its state directory), else the executor's own. Out of
// process the host's is the one that matters, since the executor's process
// need not sit beside it.
func (e *Executor) toolbeltDir(r extension.RunRequest) string {
	if r.Context.ToolbeltDir != "" {
		return r.Context.ToolbeltDir
	}
	return e.o.ToolbeltDir
}

func (e *Executor) environment(cfg Config, r extension.RunRequest, dir string, layer map[string]string) ([]string, error) {
	vars := map[string]string{}
	for _, kv := range e.o.Environ() {
		name, value, ok := strings.Cut(kv, "=")
		if ok && baseline(name) {
			vars[name] = value
		}
	}
	// The host's values of the variables the binding's pass_env names
	// (HostEnv, which the host authorized) join the baseline: out of
	// process, this process's own environment is sanitized.
	for name, value := range r.Context.HostEnv {
		if !reserved(name) {
			vars[name] = value
		}
	}
	if vars["PATH"] == "" {
		vars["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin"
	}
	// Neither a provider layer (such as a checkout .env) nor the
	// extensions' run layer can supply toolbelt variables, even where the
	// transport is none.
	extension.ApplyEnv(vars, layer)
	extension.ApplyEnv(vars, r.Context.Env)
	for name, value := range cfg.Env {
		vars[name] = value
	}
	for secret, value := range r.Context.Secrets {
		name := cfg.secretVariable(secret)
		if reserved(name) || strings.ContainsRune(value, 0) {
			return nil, refuse(extension.Invalid("/secret_env", "reserved_env", "a selected secret maps to a reserved variable or holds NUL"))
		}
		vars[name] = value
	}
	if belt := e.toolbeltDir(r); belt != "" {
		vars["PATH"] = belt + string(os.PathListSeparator) + vars["PATH"]
	}
	if r.Context.ToolbeltToken != "" && r.Context.ToolbeltEndpoint != "" {
		vars["OS_ENDPOINT"] = r.Context.ToolbeltEndpoint
		vars["OS_TOKEN"] = r.Context.ToolbeltToken
		vars["OS_TOKEN_FILE"] = filepath.Join(dir, "token")
		if r.Context.ToolbeltTokenFile != "" {
			vars["OS_TOKEN_FILE"] = r.Context.ToolbeltTokenFile
		}
	}
	vars["OS_SCOPE_ID"] = string(r.Work.ScopeID)
	vars["OS_WORK_ID"] = string(r.Work.ID)
	vars["OS_EXECUTION_ID"] = string(r.Execution.ID)
	vars["OS_ATTEMPT"] = strconv.FormatUint(uint64(r.Execution.Attempt), 10)
	vars["OS_TRIGGER_ID"] = string(r.Trigger.ID)
	vars["OS_TRIGGER_TYPE"] = r.Trigger.Type
	vars["OS_INPUT_FILE"] = filepath.Join(dir, "input.json")
	vars["OS_OUTPUT_DIR"] = filepath.Join(dir, "outputs")
	vars["OS_INBOX"] = filepath.Join(dir, inboxDir)
	out := make([]string, 0, len(vars))
	for name, value := range vars {
		out = append(out, name+"="+value)
	}
	sort.Strings(out)
	return out, nil
}

// baseline admits only safe process variables: unrelated credentials, toolbelt
// variables and Open Conduit settings never reach the command.
func baseline(name string) bool {
	switch name {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "TZ", "TMPDIR", "TERM":
		return true
	}
	return strings.HasPrefix(name, "LC_")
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
	key := executionKey(r.Execution.ID)
	if state.Schema != RecoverySchema {
		// No acknowledged launch: clean up anything this execution may have
		// left, then let core decide retry after verified stop.
		_ = e.Stop(ctx, r.Execution.ID, r.Execution.Lease.Epoch)
		return nil, extension.ErrNotAdoptable
	}
	var meta recovery
	if json.Unmarshal(state.Data, &meta) != nil {
		return nil, extension.ErrNotAdoptable
	}
	k, nonce, ok := strings.Cut(meta.Run, "/")
	if !ok || k != key || !hexName.MatchString(nonce) {
		return nil, extension.ErrNotAdoptable
	}
	found := e.segment(r.Execution.ID, nonce)
	epoch := r.Execution.Lease.Epoch
	if _, err := os.Stat(filepath.Join(found.records, "lease")); err != nil {
		// The segment ran from another host's state directory: only a
		// container that outlives its wrapper (one off the host) can
		// carry on here, under a wrapper this host starts for it.
		if r.Context.Container == nil || !errors.Is(err, os.ErrNotExist) {
			return nil, extension.ErrNotAdoptable
		}
		found.epoch = epoch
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
	fresh := rn == nil || rn.nonce != nonce
	if fresh {
		rn = found
	}
	rn.mu.Lock()
	rn.epoch = epoch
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
		if !exists(filepath.Join(rn.records, "exit")) && !exists(filepath.Join(rn.records, "stop.json")) && !exists(filepath.Join(rn.records, presetFile)) {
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
	if r.Context.Container != nil {
		if _, err := r.Context.Container.Adopt(ctx, true); err != nil {
			return nil, extension.AdoptionError(err)
		}
	} else if err := extension.AdoptSandboxed(ctx, r.Context.Sandbox, rn.pid); err != nil {
		return nil, err
	}
	// Replace the process credential before acknowledging adoption. Runtime has
	// already revoked lower-epoch tokens.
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
// runs on without one (extension.ContainerBroker.Reattach), in the
// segment's run directory: made here when the segment ran from another
// host's state directory (fresh), where the run's output comes back to.
// The wrapper is this executor's own, so the segment is observed,
// interrupted, stopped and finalized as a launched one is. A fresh run
// directory has none of the first host's files: the segment's own
// timeout runs from the reattach (the attempt's deadline, the host's, still
// holds), its log is the run's whole output when the provider replays it
// and otherwise what the new wrapper relays, and an Event
// injected into it can't reach the run, whose inbox is on the remote.
func (e *Executor) reattach(ctx context.Context, r extension.RunRequest, state domain.Payload, rn *run, fresh bool) (extension.RunHandle, error) {
	if r.PersistRecovery == nil {
		return nil, extension.ErrInvalid
	}
	dir := rn.dir
	// Everything that can fail here does before the provider claims the
	// run for a new wrapper: the re-acknowledgement (which a host that has
	// lost the lease fails) and the run directory's files. After the
	// claim only the wrapper's start can fail, and a fresh directory goes
	// with it.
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
		cfg, _ := ParseConfig(r.Context.Config.Data)
		in := intent{ExecutionID: string(r.Execution.ID), Nonce: rn.nonce, StartedAt: e.o.Now().UTC(), TimeoutSeconds: cfg.TimeoutSeconds}
		rn.timeout = cfg.TimeoutSeconds
		if cfg.TimeoutSeconds > 0 {
			rn.deadline = e.o.Now().Add(time.Duration(cfg.TimeoutSeconds) * time.Second).UTC()
			in.Deadline = &rn.deadline
		}
		if err := writeJSON(filepath.Join(rn.records, "intent.json"), in); err != nil {
			return failed(err)
		}
	}
	log, err := os.OpenFile(filepath.Join(rn.records, "output.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failed(err)
	}
	defer log.Close()
	plan, err := r.Context.Container.Reattach(ctx, dir)
	if err != nil {
		return failed(extension.AdoptionError(err))
	}
	// A new wrapper that replays the run's whole output from its start
	// (extension.SandboxPlan.Replays) starts the log afresh, even in a run
	// directory the lost wrapper wrote to; otherwise what it writes is
	// added to what the log has.
	if plan.Replays {
		_ = log.Truncate(0)
	}
	_ = os.Remove(filepath.Join(rn.records, "pid"))
	cmd := exec.Command("/bin/sh", append([]string{"-c", wrapper, marker + rn.nonce, rn.records}, plan.Argv...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, plan.Env, log, log
	if plan.Dir != "" {
		cmd.Dir = plan.Dir
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return failed(errors.Join(extension.ErrNotAdoptable, err))
	}
	rn.pid, rn.done = cmd.Process.Pid, make(chan struct{})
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

// Interrupt requests termination of the segment this instance holds for the
// execution. It verifies process identity and lease epoch first; success means
// the request was delivered, not that the tree has stopped.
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

// Stop is trusted host cleanup for a fenced attempt: it terminates any verified
// live segment of the execution and returns nil only once every segment's
// process tree is verified stopped, so the host may call ConfirmStopped with
// the same epoch. A newer adopting epoch makes it fail with ErrSuperseded.
func (e *Executor) Stop(ctx context.Context, id domain.ID, epoch uint64) error {
	base := filepath.Join(e.o.StateDir, "runs", executionKey(id))
	nonces, err := segments(base)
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
		if held := e.runs[id]; held != nil && held.dir == rn.dir {
			rn.pid, rn.done, rn.timeout, rn.deadline = held.pid, held.done, held.timeout, held.deadline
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

// ErrLiveSegment refuses Forget while a segment's verified process still runs.
var ErrLiveSegment = errors.New("shell: segment still running")

// Forget removes every run directory of an execution once runtime retention
// expired it. It never signals: a segment without a recorded result whose
// verified leader is still alive is refused, leaving its state intact.
func (e *Executor) Forget(ctx context.Context, id domain.ID) error {
	base := filepath.Join(e.o.StateDir, "runs", executionKey(id))
	nonces, err := segments(base)
	if err != nil {
		return err
	}
	for _, nonce := range nonces {
		rn := e.segment(id, nonce)
		if _, ok, _ := readResult(rn.records); ok {
			continue
		}
		// Its process alone matters here, so records that can't be read don't
		// stand in the way of looking for one.
		if err := rn.locate(e.procs); err != nil {
			return err // It may still run.
		}
		if alive, err := e.leaderAlive(rn); err != nil {
			return err
		} else if alive {
			return ErrLiveSegment
		}
	}
	e.mu.Lock()
	if held := e.runs[id]; held != nil {
		delete(e.runs, id)
	}
	e.mu.Unlock()
	return os.RemoveAll(base)
}

// stopTree terminates and waits for one segment's process tree.
func (e *Executor) stopTree(ctx context.Context, rn *run) error {
	if alive, err := e.leaderAlive(rn); err != nil {
		return err
	} else if alive {
		if err = e.requestStop(rn, "interrupted"); err != nil && !errors.Is(err, ErrSuperseded) {
			return err
		}
		killAt := e.o.Now().Add(e.o.Grace)
		for {
			alive, err = e.leaderAlive(rn)
			if err != nil {
				return err
			}
			if !alive {
				break
			}
			if !e.o.Now().Before(killAt) {
				if err = e.killVerified(rn); err != nil {
					return err
				}
			}
			if err = sleep(ctx, 20*time.Millisecond); err != nil {
				return err
			}
		}
	}
	return e.drainGroup(ctx, rn)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

var _ interface {
	extension.Executor
	extension.InterruptExecutor
	extension.ResumeExecutor
	extension.ForgetExecutor
	extension.IntakeExecutor
} = (*Executor)(nil)

// unavailable is the workspace_unavailable summary: the provider's reason in
// one line, so the run's history and tracker say why without the run's log.
func unavailable(err error) string {
	if err == nil {
		return "workspace acquisition failed"
	}
	line, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	return "workspace acquisition failed: " + line
}
