// Package codex is the Codex CLI executor. Each turn runs as a detached
// segment: a process group, restart-safe like the shell executor's, whose
// leader drives `codex exec --json` on the Work's thread. The agent reaches
// its toolbelt over MCP (`os mcp`, configured per segment), the Work's
// thread is resumed on its next turn (`codex exec resume`), and an Event
// injected while a turn runs becomes a follow-up turn on the same thread
// within the same segment. The package imports only public contracts; its
// process identity helpers are copied from extensions/shell, because one
// executor may not import another.
package codex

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
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	// Name is the executor's registration name.
	Name = "codex"
	// RecoverySchema identifies the opaque metadata persisted before launch.
	RecoverySchema = "open-conduit.codex.recovery.v1"
	// ResultSchema identifies outcome data without a turn status.
	ResultSchema = "open-conduit.codex.result.v1"
	// marker prefixes the wrapper's $0 so process identity is checked by an
	// unguessable per-segment nonce in the argument vector, not by PID alone.
	marker = "open-conduit-codex:"
	// LogMediaType is codex's stderr artifact; TranscriptMediaType its
	// JSONL events.
	LogMediaType        = "text/plain; charset=utf-8"
	TranscriptMediaType = "application/x-ndjson"
	// mcpServer is the toolbelt's MCP server name in codex's config.
	mcpServer = "open-conduit"
)

// wrapper traps the group's termination signals, records its PID, runs the
// driver (which those signals reach with default disposition), then signals
// any remaining group members and atomically records the exit status.
//
// The trap would also absorb a stop that lands before the driver exists, so
// the driver starts from a subshell that restores the default disposition
// and only then looks for stop.json. A stop writes that file before it
// signals, so a TERM from before the restore is seen in the file and one
// from after it ends the subshell: either way the driver doesn't run on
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
	// ErrUnknownExecution means this executor instance holds no live
	// segment for the execution.
	ErrUnknownExecution = errors.New("no codex process owned for execution")
	// ErrSuperseded means a newer lease epoch adopted the process.
	ErrSuperseded = errors.New("codex process adopted by a newer lease epoch")
	// ErrNotStopped means the process tree could not be verified stopped.
	ErrNotStopped = errors.New("codex process tree not verified stopped")
	errNoExit     = errors.New("codex process ended without a recorded exit status")
	hexName       = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// Options configure one executor registration.
type Options struct {
	// StateDir is a private absolute directory for segments and
	// workspace-free Works' folders.
	StateDir string
	// Store holds the Works' threads and handoff notes, in the executor's
	// own KV namespace (Name): a Work carries on from them on any host.
	Store storage.Store
	// Artifacts receives each segment's output (publishOutput). Optional.
	Artifacts storage.Artifacts
	// PublishRetry is how long a failing artifact store is tried again for
	// before a result is given without what it could not take (default
	// storage.DefaultPublishRetry).
	PublishRetry storage.RetryPolicy
	// Driver is the segment driver's argv; the run directory and the
	// segment's records are appended.
	// Default: this executable's `segment` subcommand (RunSegment).
	Driver []string
	// ToolbeltDir holds `os` when the request names none
	// (ExecutionContext.ToolbeltDir).
	ToolbeltDir string
	// Environ supplies the process baseline before sanitization.
	Environ func() []string
	// Grace is the delay between SIGTERM and SIGKILL (default 10s).
	Grace time.Duration
	// PollInterval paces observation of adopted segments (default 1s).
	PollInterval time.Duration
	// Now is the wall clock (default time.Now).
	Now func() time.Time
}

// Executor implements extension.Executor with interrupt, inject, resume,
// stop and forget.
type Executor struct {
	o     Options
	procs processTable
	mu    sync.Mutex
	runs  map[domain.ID]*run
}

// New validates options and creates the private state directory.
func New(o Options) (*Executor, error) {
	if !processSupported {
		return nil, errors.New("codex executor requires a Unix platform")
	}
	if !filepath.IsAbs(o.StateDir) {
		return nil, errors.New("codex executor state directory must be absolute")
	}
	if o.Store == nil {
		return nil, errors.New("codex executor requires a store")
	}
	for _, d := range []string{"runs", "work"} {
		if err := os.MkdirAll(filepath.Join(o.StateDir, d), 0o700); err != nil {
			return nil, err
		}
	}
	if info, err := os.Stat(o.StateDir); err != nil || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("codex executor state directory must be owner-only (0700)")
	}
	if len(o.Driver) == 0 {
		self, err := os.Executable()
		if err != nil {
			return nil, err
		}
		o.Driver = []string{self, SegmentCommand}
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
	return &Executor{o: o, procs: hostProcesses, runs: map[domain.ID]*run{}}, nil
}

// Capabilities are what the executor implements. Resume relaunches a
// woken attempt as a new segment on the same thread, Sandbox runs a
// binding's segments in its process sandbox and Container in its
// container.
func Capabilities() domain.Capabilities {
	return domain.Capabilities{Interrupt: true, Inject: true, Resume: true, Toolbelt: extension.ToolbeltMCP, Workspace: true, OnDemand: true, Sandbox: true, Container: true}
}

func (e *Executor) Capabilities() domain.Capabilities { return Capabilities() }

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

// recovery is the segment's recovery metadata: its run directory's key,
// and, for a container launch, the turn and workspace records the segment
// finishes from. Those are kept in its records too, but a successor
// that reattaches to the run from another host (Recover) has none of the
// first host's files until the run's own come back with it.
type recovery struct {
	Run       string           `json:"run"`
	Turn      *turnRecord      `json:"turn,omitempty"`
	Workspace *workspaceRecord `json:"workspace,omitempty"`
}

// turnRecord is what finishing a segment needs to know about its turn.
type turnRecord struct {
	Work  domain.ID `json:"work"`
	Scope domain.ID `json:"scope,omitempty"`
	// Attempt orders this turn's record of the Work's thread (writer).
	Attempt uint32 `json:"attempt,omitempty"`
	Kind    string `json:"kind"`
	// HandoffReason is why a handoff turn left its thread ("size", "cold" or
	// "missing").
	HandoffReason string `json:"handoff_reason,omitempty"`
	// CodexHome is where codex keeps its sessions, for the context the
	// turn ended with.
	CodexHome string `json:"codex_home,omitempty"`
	// Thread is the thread the turn resumed (empty for a new one) and Total
	// its running token total at launch, which the turn's usage is measured
	// from. Kept with the turn, it stays the same however often the turn is
	// finalized.
	Thread string `json:"thread,omitempty"`
	Total  Tokens `json:"total"`
	// Message is the digest of the message the turn was given (messageDigest),
	// to look for in codex's session file. An older version recorded none.
	Message      string `json:"message,omitempty"`
	Structured   bool   `json:"structured"`
	StatusSchema string `json:"status_schema,omitempty"`
	// Asked says another Work or a person asked for the Work, so an
	// unstructured turn's last message is its result.
	Asked bool `json:"asked,omitempty"`
	// Asks is the binding's Config.Asks at launch.
	Asks modelprovider.Asks `json:"asks,omitempty"`
	// Unanswered are the calls of an earlier turn this one is told of.
	Unanswered []toolCall `json:"unanswered,omitempty"`
	// Streams says the segment's driver gives codex's events as its output.
	// Without it an older version launched the segment, whose driver leaves
	// them in the run directory (run.older).
	Streams bool `json:"streams,omitempty"`
	// StartedAt is when the segment was launched. What codex's session file
	// says of the plan before then is an earlier turn's, which may have signed
	// in with another account. An older version recorded none.
	StartedAt time.Time `json:"started_at,omitzero"`
	// Service is what a sentence calls the provider the turn asks.
	Service string `json:"service,omitempty"`
	// Billing is how the turn's sign-in is paid for (Executor.billing), and
	// Model the binding's own model, "" for Codex's default.
	Billing string `json:"billing,omitempty"`
	Model   string `json:"model,omitempty"`
	// Held is what the thread has once it has the turn's message.
	Held heldText `json:"held,omitzero"`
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
	return e.launch(ctx, r, false)
}

// Resume relaunches a parked attempt as a new segment on the Work's thread.
func (e *Executor) Resume(ctx context.Context, r extension.RunRequest, _ domain.Payload) (extension.RunHandle, error) {
	return e.launch(ctx, r, true)
}

// launch persists recovery intent before starting any process, so a crash
// can never leave an unacknowledged launch that recovery cannot find. parked
// says the attempt's last segment ended in a wait, which has woken.
func (e *Executor) launch(ctx context.Context, r extension.RunRequest, parked bool) (extension.RunHandle, error) {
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
		return e.preset(ctx, rn, "invalid_config", "invalid codex binding config")
	}
	events, log, err := rn.output()
	if err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare codex")
	}
	defer events.Close()
	defer log.Close()
	workdir := cfg.Dir
	// A workspace at the container's site isn't on the host, and one the agent
	// hasn't asked for is nowhere, so what the turn reads of it came back with
	// the acquisition.
	var site string
	var siteFiles map[string]string
	var layer map[string]string
	var held extension.Resource
	if r.Context.Resources != nil {
		if cfg.Dir != "" {
			return e.preset(ctx, rn, "invalid_config", "codex dir conflicts with the binding's workspace")
		}
		req := extension.ResourceRequest{Mode: ResourceMode(r.Context.Config.Data), Log: log}
		if cfg.Playbook != "" && cfg.Playbook != "-" {
			req.Files = []string{additionsFile(cfg.Playbook)}
		}
		if cfg.Branch != "" {
			params, _ := json.Marshal(map[string]string{"branch": cfg.branch(r.Work)})
			req.Params = domain.Payload{Schema: "open-conduit.git.request.v1", Data: params}
		}
		res, err := r.Context.Resources.Acquire(ctx, req)
		if res.Ref != "" {
			_ = writeJSON(filepath.Join(rn.records, "workspace.json"), workspaceRecord{Ref: res.Ref, Schema: res.Data.Schema, Data: res.Data.Data, Kind: res.Kind, Dir: res.Dir, Summary: res.Summary})
		}
		switch {
		case errors.Is(err, extension.ErrResourceSetup):
			return e.preset(ctx, rn, "workspace_setup_failed", "workspace setup failed")
		case errors.Is(err, extension.ErrResourceExhausted):
			return e.preset(ctx, rn, "workspace_no_space", err.Error())
		case errors.Is(err, extension.ErrInvalid):
			// The binding's resource is misconfigured (a checkout that is
			// not a work tree's root): every attempt would fail the same way.
			return e.presetWith(ctx, rn, "workspace_unavailable", unavailable(err), true)
		case errors.Is(err, extension.ErrOutage):
			// The host holds the Work until the service answers.
			return e.preset(ctx, rn, modelprovider.Unavailable, unavailable(err))
		case err != nil || res.Dir == "" && !res.Unmade:
			return e.preset(ctx, rn, "workspace_unavailable", unavailable(err))
		}
		workdir, layer, held = res.Dir, res.Env, res
		site, siteFiles, held.Files = res.Site, res.Files, nil
	} else if workdir != "" {
		if info, err := os.Stat(workdir); err != nil || !info.IsDir() {
			return e.preset(ctx, rn, "workspace_unavailable", "the binding's dir is not there")
		}
	}
	if workdir == "" {
		// The sessions of a binding with no workspace, or of a run that
		// hasn't asked for its own yet, live in a folder that stays the same
		// for the Work.
		workdir = filepath.Join(e.o.StateDir, "work", executionKey(r.Work.ID))
		if err = os.MkdirAll(workdir, 0o700); err == nil && held.Unmade && !held.Unread {
			held.Files, held.Unread, err = bringInstructions(ctx, r.Context.Resources, workdir)
		}
		if err != nil {
			return e.preset(ctx, rn, "start_failed", "could not prepare codex")
		}
	}
	rn.timeout = cfg.TimeoutSeconds
	if cfg.TimeoutSeconds > 0 {
		rn.deadline = e.o.Now().Add(time.Duration(cfg.TimeoutSeconds) * time.Second).UTC()
	}
	in := intent{ExecutionID: string(r.Execution.ID), Nonce: nonce, StartedAt: e.o.Now().UTC(), TimeoutSeconds: cfg.TimeoutSeconds}
	if !rn.deadline.IsZero() {
		in.Deadline = &rn.deadline
	}
	if err = writeJSON(filepath.Join(rn.records, "intent.json"), in); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare codex")
	}
	contained := r.Context.Container != nil
	env, err := e.environment(cfg, r, dir, layer)
	if err != nil {
		return e.preset(ctx, rn, "invalid_config", "invalid codex binding config")
	}
	// A container binding keeps codex's home in the Work's own, and its
	// credentials out of the environment. A sandboxed one keeps it in the
	// binding's own, never the operator's (sandbox.go).
	var secrets, deny []string
	var ownHome string
	sandboxed := r.Context.Sandbox != nil && !contained
	if sandboxed {
		var reason string
		if ownHome, deny, reason, err = e.sandboxedCodex(cfg, r, env); err != nil {
			return e.preset(ctx, rn, reason, err.Error())
		}
		// srt keeps /tmp for its own sockets, whose paths would otherwise
		// pass the platform's limit; codex's temporary files go in the
		// segment's own directory.
		tmp := filepath.Join(dir, "tmp")
		if err = os.MkdirAll(tmp, 0o700); err != nil {
			return e.preset(ctx, rn, "start_failed", "could not prepare codex")
		}
		env = setEnv(env, "TMPDIR", tmp)
	}
	if contained {
		if env, secrets, err = containerHome(cfg, r.Context.ContainerHome, env, r.Context.Secrets); err != nil {
			return e.preset(ctx, rn, extension.ContainerReason(err), err.Error())
		}
		if e.hasToolbelt(r, contained) {
			// codex passes these on to its MCP server (env_vars); the
			// provider moves the endpoint to its forward.
			env = setEnv(env, "OS_ENDPOINT", r.Context.ToolbeltEndpoint)
			env = setEnv(env, "OS_TOKEN_FILE", tokenFile(r, dir))
		}
	}
	// The turn: a Work with a thread resumes it on the events since its
	// last turn; one without starts a new thread. A thread whose session is
	// no longer in codex's home (the Work moved to another host), whose last
	// turn ended with more than handoff_tokens of context, or (cold_turns:
	// handoff) more than handoff_minutes ago, is left for a new one started
	// from that turn's handoff note.
	rec, err := e.loadThread(ctx, r.Work.ID)
	if err != nil {
		return e.preset(ctx, rn, "start_failed", "could not read the Work's thread")
	}
	if parked {
		// The wait landed, answered or not, and the toolbelt takes a turn's
		// calls in order, so those before it were answered.
		rec.Unanswered = nil
	}
	home := codexHome(env)
	thread, kind, reason := rec.next(cfg, e.o.Now(), func(id string) bool { return sessionFiled(home, id) })
	var total Tokens
	// has is what the thread still has of what it was given. Only codex's file
	// for the session says whether it has been compacted since.
	var has, holds heldText
	if thread != "" {
		said := threadUsage(home, thread)
		holds.Compactions = said.Compactions
		if rec.Held.Compactions == said.Compactions && sessionFiled(home, thread) {
			has = rec.Held
		}
		// A record an earlier version wrote has no total; codex's own file
		// for the session may.
		known := rec.Total
		if known == nil {
			known = said.Total
		}
		if known != nil {
			total = *known
		}
	}
	plugins := cfg.PluginDir
	if plugins == "" {
		plugins = r.Context.PlaybookDir
	}
	playbook, err := readPlaybook(plugins, cfg.Playbook)
	if err != nil {
		return e.preset(ctx, rn, "invalid_config", "the binding's playbook "+cfg.Playbook+" was not found")
	}
	inputs := r.Inputs
	if err = writeJSON(filepath.Join(rn.records, inputsFile), inputs); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare codex")
	}
	if thread == "" {
		inputs = extension.MergeInputs(inputs, rec.Taken)
	}
	args, text := body(kind, expand(cfg.Args, r.Work), rec.Handoff, extension.RenderInputs(ctx, r.Render, inputs))
	note := unansweredNote(rec.Unanswered)
	if note == "" && thread != "" {
		note = cutOffNote(rec.Taken, inputs)
	}
	text = strings.TrimSpace(note + "\n\n" + text)
	text = strings.TrimSpace(text + "\n\n" + held.AskNote(thread != ""))
	if held.Remade {
		text = strings.TrimSpace(text + "\n\n" + remadeNote(held.RemadeNote))
	}
	for _, note := range []string{held.MovedNote(), held.LatestNote(thread != "")} {
		text = strings.TrimSpace(text + "\n\n" + note)
	}
	additions := projectAdditions(workdir, cfg.Playbook)
	if site != "" || held.Unmade {
		additions = siteAdditions(siteFiles, cfg.Playbook)
	}
	if holds.Additions = textDigest(additions); has.Additions != holds.Additions {
		text = withAdditions(text, additions)
	}
	spec := segmentSpec{Binary: cfg.Binary, Thread: thread}
	if *cfg.Structured {
		status := statusSchema(modelprovider.AskerOf(r.Work))
		schema, _ := json.Marshal(status)
		shown, _ := json.Marshal(promptSchema(status))
		spec.Schema, spec.Ask = string(schema), askForStatus(string(schema))
		text = strings.TrimSpace(text + "\n\n" + endWithStatus(string(shown)))
	}
	holds.Playbook = textDigest(playbook)
	message := prompt(playbook, args, text)
	if playbook != "" && has.Playbook == holds.Playbook {
		message = prompt("", "ARGUMENTS: "+args, text)
	}
	if err = writeFile(filepath.Join(dir, promptFile), []byte(message)); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare codex")
	}
	if spec.Args, err = e.codexArgs(cfg, r, dir, contained); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare the toolbelt")
	}
	if err = writeJSON(filepath.Join(rn.records, specFile), spec); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare codex")
	}
	turn := turnRecord{Work: r.Work.ID, Scope: r.Work.ScopeID, Attempt: r.Execution.Attempt, Kind: string(kind), HandoffReason: reason, CodexHome: home, Thread: thread, Total: total, Message: messageDigest(message), Structured: *cfg.Structured, StatusSchema: domain.TurnSchema, Asked: modelprovider.AskerOf(r.Work) != modelprovider.AskedByNobody, Asks: cfg.Asks, Unanswered: rec.Unanswered, Streams: true, StartedAt: in.StartedAt, Service: e.service(cfg, r), Billing: e.billing(cfg, r), Model: cfg.Model, Held: holds}
	if err = writeJSON(filepath.Join(rn.records, "turn.json"), turn); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not prepare codex")
	}
	argv := append(append([]string{}, e.o.Driver...), dir, rn.records)
	var plan extension.SandboxPlan
	if contained {
		// The container runs the driver in /bin/sh. It needs its workspace,
		// the Work's home, its token and toolbelt socket and the model's
		// API; the run directory is the container's own, but for the inbox,
		// which only the host writes.
		needs := extension.SandboxNeeds{Write: []string{workdir, r.Context.ContainerHome}, ReadOnly: []string{filepath.Join(dir, inboxDir)}, Hosts: []string{cfg.apiHost()}}
		if r.Context.ToolbeltTokenFile != "" {
			needs.Read = append(needs.Read, filepath.Dir(r.Context.ToolbeltTokenFile))
		}
		if sock, ok := strings.CutPrefix(r.Context.ToolbeltEndpoint, "unix://"); ok && r.Context.ToolbeltToken != "" {
			needs.Sockets = []string{sock}
		}
		// A run in a container may outlive this host: the turn and
		// workspace it finishes from go with its recovery metadata, in the
		// shared store, for a successor that reattaches to it (Recover).
		meta := recovery{Run: key + "/" + nonce, Turn: &turn}
		var ws workspaceRecord
		if readJSON(filepath.Join(rn.records, "workspace.json"), &ws) == nil && ws.Ref != "" {
			meta.Workspace = &ws
		}
		data, _ := json.Marshal(meta)
		if err = r.PersistRecovery(domain.Payload{Schema: RecoverySchema, Data: data}); err != nil {
			return e.preset(ctx, rn, "start_failed", "could not record the turn for recovery")
		}
		if plan, err = r.Context.Container.Launch(ctx, needs, extension.SandboxLaunch{Argv: shellArgv(dir, spec), Dir: workdir, Env: env, RunDir: dir, Secrets: secrets}); err != nil {
			return e.preset(ctx, rn, extension.ContainerReason(err), err.Error())
		}
		argv, env = plan.Argv, plan.Env
	} else if sandboxed {
		// The sandbox runs the driver in /bin/sh, as a container does. It
		// needs its workspace, its own codex home, its token, `os` and
		// toolbelt socket and the model's API, and never reaches the
		// operator's codex home; the host grants the run directory, whose
		// inbox only the host writes.
		needs := extension.SandboxNeeds{Write: []string{workdir, ownHome}, ReadOnly: []string{filepath.Join(dir, inboxDir)}, Deny: deny, Hosts: []string{cfg.apiHost()}}
		if e.hasToolbelt(r, contained) {
			needs.Read = append(needs.Read, e.toolbeltDir(r))
		}
		if r.Context.ToolbeltTokenFile != "" {
			needs.Read = append(needs.Read, filepath.Dir(r.Context.ToolbeltTokenFile))
		}
		if sock, ok := strings.CutPrefix(r.Context.ToolbeltEndpoint, "unix://"); ok && r.Context.ToolbeltToken != "" {
			needs.Sockets = []string{sock}
		}
		if plan, err = extension.WrapLaunch(ctx, r.Context.Sandbox, needs, extension.SandboxLaunch{Argv: shellArgv(dir, spec), Dir: workdir, Env: env, WrapperEnv: []string{"TMPDIR=/tmp"}, RunDir: dir}); err != nil {
			return e.preset(ctx, rn, extension.SandboxReason(err), err.Error())
		}
		argv, env = plan.Argv, plan.Env
	}
	cmd := exec.Command("/bin/sh", append([]string{"-c", wrapper, marker + nonce, rn.records}, argv...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = workdir, env, events, log
	// A workspace at the container's site isn't on the host: the wrapper
	// runs where the plan says.
	if plan.Dir != "" {
		cmd.Dir = plan.Dir
	}
	detach(cmd)
	if err = cmd.Start(); err != nil {
		return e.preset(ctx, rn, "start_failed", "could not start codex")
	}
	rn.pid, rn.done, rn.answered, rn.render = cmd.Process.Pid, make(chan struct{}), r.Answered, r.Render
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

// codexArgs are the options every turn of the segment passes: the
// sandbox, no approvals, the model, the toolbelt's MCP server, the
// provider and the binding's extra arguments. In a container, `os` is the
// container's own (first on its PATH) and the server takes its endpoint
// and token file from codex's environment.
func (e *Executor) codexArgs(cfg Config, r extension.RunRequest, dir string, contained bool) ([]string, error) {
	args := []string{"--skip-git-repo-check", "-c", "sandbox_mode=" + tomlString(cfg.Sandbox), "-c", `approval_policy="never"`}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if e.hasToolbelt(r, contained) {
		token := tokenFile(r, dir)
		if token != r.Context.ToolbeltTokenFile {
			if err := writeFile(token, []byte(r.Context.ToolbeltToken+"\n")); err != nil {
				return nil, err
			}
		}
		// The token itself never appears in codex's config or environment:
		// `os mcp` reads the file, which adoption replaces.
		prefix := "mcp_servers." + mcpServer + "."
		// Codex gives up on a tool call after five minutes unless told, which
		// is sooner than one that waits for the daemon to be upgraded. Claude
		// Code needs no such setting: it allows a stdio server 30 minutes.
		args = append(args, "-c", prefix+"tool_timeout_sec="+strconv.Itoa(int(extension.MaxToolCall.Seconds())))
		if contained {
			args = append(args,
				"-c", prefix+`command="os"`,
				"-c", prefix+`args=["mcp"]`,
				"-c", prefix+`env_vars=["OS_ENDPOINT","OS_TOKEN_FILE"]`)
		} else {
			args = append(args,
				"-c", prefix+"command="+tomlString(filepath.Join(e.toolbeltDir(r), "os")),
				"-c", prefix+`args=["mcp"]`,
				"-c", prefix+"env={OS_ENDPOINT="+tomlString(r.Context.ToolbeltEndpoint)+",OS_TOKEN_FILE="+tomlString(token)+"}")
		}
	}
	if n := cfg.AutoCompactTokens; n != nil && *n > 0 {
		args = append(args, "-c", "model_auto_compact_token_limit="+strconv.FormatInt(*n, 10))
	}
	args = append(args, cfg.providerArgs()...)
	return append(args, cfg.ExtraArgs...), nil
}

// toolbeltDir is the directory holding the `os` a run reaches the toolbelt
// through: the one the host names for the run, else the executor's own.
func (e *Executor) toolbeltDir(r extension.RunRequest) string {
	if r.Context.ToolbeltDir != "" {
		return r.Context.ToolbeltDir
	}
	return e.o.ToolbeltDir
}

// hasToolbelt reports whether the segment gets the toolbelt: a credential, an
// endpoint and an `os` to reach it through. A container has an `os` of its own,
// so what the host has doesn't matter there.
func (e *Executor) hasToolbelt(r extension.RunRequest, contained bool) bool {
	return r.Context.ToolbeltToken != "" && r.Context.ToolbeltEndpoint != "" && (contained || e.toolbeltDir(r) != "")
}

// tokenFile is the toolbelt credential file the MCP server reads: the
// host-kept one, else the segment's own.
func tokenFile(r extension.RunRequest, dir string) string {
	if r.Context.ToolbeltTokenFile != "" {
		return r.Context.ToolbeltTokenFile
	}
	return filepath.Join(dir, "token")
}

// setEnv sets name in a KEY=VALUE list, in place of any value it had.
func setEnv(env []string, name, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != name {
			out = append(out, kv)
		}
	}
	return append(out, name+"="+value)
}

// tomlString quotes a value as a TOML basic string (JSON's escapes are
// TOML's).
func tomlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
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
	out.Data = resultData(ResultSchema, resultFields{Reason: reason})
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

// environment applies the B05 order: sanitized baseline, the executor
// config's pass_env and the binding's (HostEnv) → resource-provider layer → the extensions' run layer → binding env →
// selected secrets (the provider's key as its env_key) → execution identity. codex never gets the toolbelt
// credential; only its MCP server does. A run layer gets the toolbelt
// client (OS_ENDPOINT, OS_TOKEN_FILE, `os` on PATH) so it can call `os`.
func (e *Executor) environment(cfg Config, r extension.RunRequest, dir string, layer map[string]string) ([]string, error) {
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if vars["PATH"] == "" {
		vars["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin"
	}
	extension.ApplyEnv(vars, layer)
	extension.ApplyEnv(vars, r.Context.Env)
	toolbelt := r.Context.ToolbeltDir
	if toolbelt == "" {
		toolbelt = e.o.ToolbeltDir
	}
	if len(r.Context.Env) > 0 && r.Context.ToolbeltToken != "" && r.Context.ToolbeltEndpoint != "" {
		vars["OS_ENDPOINT"] = r.Context.ToolbeltEndpoint
		vars["OS_TOKEN_FILE"] = r.Context.ToolbeltTokenFile
		if vars["OS_TOKEN_FILE"] == "" {
			vars["OS_TOKEN_FILE"] = filepath.Join(dir, "token")
		}
		if toolbelt != "" {
			vars["PATH"] = toolbelt + string(os.PathListSeparator) + vars["PATH"]
		}
	}
	if err := cfg.bindingVars(vars, r.Context.Secrets); err != nil {
		return nil, err
	}
	vars["OS_SCOPE_ID"] = string(r.Work.ScopeID)
	vars["OS_WORK_ID"] = string(r.Work.ID)
	vars["OS_EXECUTION_ID"] = string(r.Execution.ID)
	vars["OS_ATTEMPT"] = strconv.FormatUint(uint64(r.Execution.Attempt), 10)
	out := make([]string, 0, len(vars))
	for name, value := range vars {
		out = append(out, name+"="+value)
	}
	sort.Strings(out)
	return out, nil
}

// hostVars are the host's own variables that reach codex: the sanitized
// baseline and what the config's and the binding's pass_env name.
func (e *Executor) hostVars(cfg Config, hostEnv map[string]string) map[string]string {
	vars := map[string]string{}
	for _, kv := range e.o.Environ() {
		name, value, ok := strings.Cut(kv, "=")
		if ok && (baseline(name) || contains(cfg.PassEnv, name)) && !reserved(name) {
			vars[name] = value
		}
	}
	// The host's values of the variables the binding's pass_env names
	// (HostEnv, which the host authorized) win over this process's: out of
	// process, its environment is sanitized, so the daemon's CODEX_HOME
	// or proxy reaches a run only this way.
	for name, value := range hostEnv {
		if !reserved(name) {
			vars[name] = value
		}
	}
	return vars
}

// bindingVars sets the binding's own layers in vars, over the earlier
// ones: its env, then its selected secrets under their variables (the
// provider's key under the provider's). They decide the credential codex
// runs on, so doctor's credential check and Account read them the same way.
func (c Config) bindingVars(vars, secrets map[string]string) error {
	for name, value := range c.Env {
		vars[name] = value
	}
	for secret, value := range secrets {
		name := c.secretVariable(secret)
		if c.providerKey(secret) {
			name = providerKeyVar
		}
		if reserved(name) || strings.ContainsRune(value, 0) {
			return refuse(extension.Invalid("/secret_env", "reserved_env", "a selected secret maps to a reserved variable or holds NUL"))
		}
		vars[name] = value
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// baseline admits only safe process variables: unrelated credentials,
// toolbelt variables and Open Conduit settings never reach codex.
func baseline(name string) bool {
	switch name {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "TZ", "TMPDIR", "TERM", "CODEX_HOME":
		return true
	}
	return strings.HasPrefix(name, "LC_")
}

// codexHome is where codex keeps its sessions, from the environment it
// runs in: CODEX_HOME, else ~/.codex.
func codexHome(env []string) string {
	var home string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok && v != "" {
			return v
		}
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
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
		// container that outlives its wrapper (one off the host) can carry
		// on here, under a wrapper this host starts for it.
		if r.Context.Container == nil || !errors.Is(err, os.ErrNotExist) || meta.Turn == nil {
			return nil, extension.ErrNotAdoptable
		}
		found.epoch, found.answered, found.render = epoch, r.Answered, r.Render
		return e.reattach(ctx, r, state, found, meta, true)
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
	rn.epoch, rn.answered, rn.render = epoch, r.Answered, r.Render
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
				h, rerr := e.reattach(ctx, r, state, rn, meta, false)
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
// runs on without one (extension.ContainerBroker.Reattach), with the
// segment's run directory and records: made here from the recovery
// metadata's turn and workspace records when the segment ran from another
// host's state directory (fresh). The run's output, codex's events, is the
// new wrapper's, so the segment finishes as a launched one does. That of a
// run an older version launched is in its run directory, which comes back
// here with it. A fresh segment's
// timeout runs from the reattach, and an Event injected into it can't
// reach the run, whose inbox is on the run's machine.
func (e *Executor) reattach(ctx context.Context, r extension.RunRequest, state domain.Payload, rn *run, meta recovery, fresh bool) (extension.RunHandle, error) {
	if r.PersistRecovery == nil {
		return nil, extension.ErrInvalid
	}
	dir := rn.dir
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
		turn, dirs := *meta.Turn, rn.makeSegment
		if !turn.Streams {
			dirs = rn.makeOlder
		}
		if err := dirs(); err != nil {
			return failed(err)
		}
		// codex keeps its sessions in the Work's home, which is this
		// host's own here.
		if r.Context.ContainerHome != "" {
			turn.CodexHome = filepath.Join(r.Context.ContainerHome, ".codex")
		}
		if err := writeJSON(filepath.Join(rn.records, "turn.json"), turn); err != nil {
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
	events, log, err := rn.output()
	if err != nil {
		return failed(err)
	}
	defer events.Close()
	defer log.Close()
	plan, err := r.Context.Container.Reattach(ctx, dir)
	if err != nil {
		return failed(extension.AdoptionError(err))
	}
	// A new wrapper that replays the run's whole output from its start
	// (extension.SandboxPlan.Replays) starts its files afresh; otherwise
	// what it writes is added to what they have.
	if plan.Replays {
		_ = events.Truncate(0)
		_ = log.Truncate(0)
	}
	_ = os.Remove(filepath.Join(rn.records, "pid"))
	cmd := exec.Command("/bin/sh", append([]string{"-c", wrapper, marker + rn.nonce, rn.records}, plan.Argv...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, plan.Env, events, log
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
	nonces, err := segments(filepath.Join(e.o.StateDir, "runs", executionKey(id)))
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
var ErrLiveSegment = errors.New("codex: segment still running")

// Forget removes every run directory of an execution once runtime retention
// expired it. The Work's thread is kept: it belongs to the Work, not the
// execution, and Maintain releases it. It never signals: a segment without
// a recorded result whose verified leader is still alive is refused,
// leaving its state intact.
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
	extension.InjectExecutor
	extension.ResumeExecutor
	extension.StopExecutor
	extension.ForgetExecutor
	extension.IntakeExecutor
	extension.LiveExecutor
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

// remadeNote tells the agent its workspace was lost and made again, with
// what the workspace's provider says went with it.
func remadeNote(lost string) string {
	return strings.TrimSpace("## Your workspace was made again\n\nThe workspace your earlier turns used was lost, and this one was made afresh. Look at what is here before you rely on it, and redo what is missing. " + lost)
}
