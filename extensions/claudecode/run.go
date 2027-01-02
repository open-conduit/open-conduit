package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol/pipe"
	"github.com/open-conduit/open-conduit/storage"
)

// run is one launched segment. done, stdin and the follower exist only in
// the instance that started the process; adopted segments are observed by
// polling and take no injected input.
type run struct {
	id domain.ID
	// dir is the run directory, which the run may write, and records the
	// host's own files of it (records.go).
	dir, records string
	nonce        string
	mu           sync.Mutex
	epoch        uint64
	// attempt and leaseOwner are, with epoch, the attempt and lease the
	// segment is held under.
	attempt    uint32
	leaseOwner string
	pid        int
	done       chan struct{}
	state      *os.ProcessState

	// stdin takes a line only as fast as claude reads it, so nothing waits
	// for it while holding mu. sending is held by the one send under way.
	stdin   *pipe.Writer
	sending chan struct{}
	open    bool
	offset  int64
	partial string
	waiting []pendingInput

	// reply is the binding's reply: text (Config.Reply), so a turn that
	// ends without final text is asked for it once (askReply); final
	// follows that text and replyAsked says the ask was made.
	reply      bool
	final      finalTracker
	replyAsked bool

	// answered tells the host that the model provider has answered
	// (extension.RunRequest.Answered), nil once it has.
	answered func()
	// render words what is injected (extension.RunRequest.Render).
	render extension.RenderFunc

	// space is where the segment's tasks run (tasks.go): known only to
	// the instance that launched it, so an adopted segment starts none.
	space *taskSpace
}

type pendingInput struct {
	ev   domain.Event
	text string
}

// turnRecord is the segment's own description of its turn, written before
// launch and read back when it is finalized (possibly by a later instance).
type turnRecord struct {
	ExecutionID   string    `json:"execution_id"`
	WorkID        string    `json:"work_id"`
	ScopeID       string    `json:"scope_id"`
	Nonce         string    `json:"nonce"`
	StartedAt     time.Time `json:"started_at"`
	Kind          turnKind  `json:"kind"`
	HandoffReason string    `json:"handoff_reason,omitempty"`
	Resume        bool      `json:"resume"`
	Structured    bool      `json:"structured"`
	StatusSchema  string    `json:"status_schema"`
	// Asks is the binding's Config.Asks at launch.
	Asks       modelprovider.Asks `json:"asks,omitempty"`
	FollowUps  int                `json:"follow_ups"`
	InputTypes []string           `json:"input_types,omitempty"`
	// Service is what a sentence calls the provider the turn asks.
	Service string `json:"service,omitempty"`
	// Billing is how the turn's sign-in is paid for (Executor.billing).
	Billing string `json:"billing,omitempty"`
	// Elsewhere says the turn's requests go to a provider other than
	// Anthropic, and PricesAt where that one may list its prices
	// (Executor.endpoint). Transcripts are where the session's may be.
	Elsewhere   bool     `json:"elsewhere,omitempty"`
	PricesAt    string   `json:"prices_at,omitempty"`
	Transcripts []string `json:"transcripts,omitempty"`
	// Asked says another Work or a person asked for the Work and is owed an
	// answer, so an unstructured turn's final text is its result.
	Asked bool `json:"asked,omitempty"`
	// Playbook is the digest of the playbook the segment's system prompt was
	// launched with, empty when it had none (heldPlaybook).
	Playbook string `json:"playbook,omitempty"`
	// Additions is the digest of the project's additions the session has once
	// claude has taken the turn's message in, empty when there are none.
	Additions string `json:"additions,omitempty"`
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

// injected records input handed to the running turn: accepted for delivery,
// and consumed once claude echoed it back.
type injected struct {
	Accepted []string `json:"accepted"`
	Consumed []string `json:"consumed"`
	// Events are the inputs themselves, for a later session to be
	// shown those a failed turn consumed (record.Taken).
	Events []domain.Event `json:"events,omitempty"`
}

// inputsFile keeps the inputs core gave the segment, for the result to say
// whether the turn took them in (given).
const inputsFile = "inputs.json"

// given are the inputs core gave the segment, once stdout shows that claude
// read the prompt they are in; none before that, and none for a segment an
// earlier version launched, which kept no record of them.
func (rn *run) given(stdout string) []domain.Event {
	var inputs []domain.Event
	if !readPrompt(stdout) || readJSON(filepath.Join(rn.records, inputsFile), &inputs) != nil {
		return nil
	}
	return inputs
}

// readPrompt reports whether claude took the turn's prompt in, and so has it
// in its session: it echoed a message (--replay-user-messages), the first of
// which is the prompt, or answered.
func readPrompt(stdout string) bool {
	for line := range strings.Lines(stdout) {
		if isMessage([]byte(line)) {
			return true
		}
	}
	return false
}

// compacted reports whether claude compacted the conversation in its output, and
// so may have dropped what a message gave it.
func compacted(stdout string) bool {
	for line := range strings.Lines(stdout) {
		if !strings.Contains(line, `"compact_boundary"`) {
			continue
		}
		var m struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal([]byte(line), &m) == nil && m.Type == "system" && m.Subtype == "compact_boundary" {
			return true
		}
	}
	return false
}

// isMessage reports whether a line of claude's output, or of a session's
// transcript, is a message to or from the model.
func isMessage(line []byte) bool {
	if !bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`"assistant"`)) {
		return false
	}
	var m struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(line, &m) == nil && (m.Type == "user" || m.Type == "assistant")
}

// taken are the consumed inputs.
func (in injected) taken() []domain.Event {
	var out []domain.Event
	for _, ev := range in.Events {
		if slices.Contains(in.Consumed, string(ev.ID)) {
			out = append(out, ev)
		}
	}
	return out
}

// workspaceRecord is the acquired resource's opaque lease reference and
// description, kept with the segment and reported in its result.
type workspaceRecord struct {
	Ref     string          `json:"ref"`
	Dir     string          `json:"dir,omitempty"`
	Schema  string          `json:"schema,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Kind    string          `json:"kind,omitempty"`
	Summary string          `json:"summary,omitempty"`
	// Site and Files are the resource's (extension.Resource): a workspace
	// at a site has no host directory, so a resumed segment takes the
	// files its acquisition read.
	Site  string            `json:"site,omitempty"`
	Files map[string]string `json:"files,omitempty"`
}

// historyWorkspace is the generic history record of the segment's resource
// (extension.Result.Workspace), read before the private copy drops Dir.
func (rn *run) historyWorkspace() *extension.WorkspaceRecord {
	var ws workspaceRecord
	if readJSON(filepath.Join(rn.records, "workspace.json"), &ws) != nil || ws.Ref == "" {
		return nil
	}
	return &extension.WorkspaceRecord{Kind: ws.Kind, Ref: ws.Ref, Dir: ws.Dir, Summary: ws.Summary, Data: domain.Payload{Schema: ws.Schema, Data: ws.Data}}
}

func newNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// launch persists recovery intent before anything else, so a crash can never
// leave an unacknowledged launch that recovery cannot find. prev is the
// parked attempt's metadata when resuming (its workspace is looked up, never
// created).
func (e *Executor) launch(ctx context.Context, r extension.RunRequest, prev domain.Payload) (extension.RunHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.PersistRecovery == nil || r.Execution.ID == "" || r.Work.ID == "" {
		return nil, extension.ErrInvalid
	}
	nonce, err := newNonce()
	if err != nil {
		return nil, err
	}
	key := hashKey(string(r.Execution.ID))
	if err = recordExecution(filepath.Join(e.o.StateDir, "runs", key), r.Execution.ID); err != nil {
		return nil, err
	}
	rn := e.segment(r.Execution.ID, nonce)
	rn.epoch, rn.attempt, rn.leaseOwner = r.Execution.Lease.Epoch, r.Execution.Attempt, r.Execution.Lease.Owner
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
		return e.preset(ctx, rn, ResultSchema, "invalid_config", "invalid claude code binding config")
	}
	cfg.Playbook = e.playbook(cfg)
	now := e.o.Now().UTC()
	errLog, err := os.OpenFile(filepath.Join(rn.records, "err.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
	}
	defer errLog.Close()
	// The workspace: the binding's resource (a work worktree the session's
	// transcript is tied to), the configured dir used as-is, or a private
	// directory stable for the Work.
	private := filepath.Join(e.o.StateDir, "work", hashKey(string(r.Work.ID)))
	workdir := private
	var layer map[string]string
	// A workspace at the launch's site isn't on the host, and one the agent
	// hasn't asked for is nowhere: the provider reads the files the turn needs.
	var site string
	var siteFiles map[string]string
	var held extension.Resource
	if cfg.Dir != "" && r.Context.Resources != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "invalid_config", "a binding with a resource cannot also set dir; remove one")
	}
	if cfg.Dir != "" {
		if !isDir(cfg.Dir) {
			return e.preset(ctx, rn, cfg.StatusSchema, "workspace_unavailable", "the binding's dir is not an existing directory")
		}
		workdir = cfg.Dir
	} else if r.Context.Resources != nil {
		res, err := e.workspace(ctx, r, cfg, prev, errLog)
		if res.Ref != "" {
			_ = writeJSON(filepath.Join(rn.records, "workspace.json"), workspaceRecord{Ref: res.Ref, Dir: res.Dir, Schema: res.Data.Schema, Data: res.Data.Data, Kind: res.Kind, Summary: res.Summary, Site: res.Site, Files: res.Files})
		}
		switch {
		case errors.Is(err, extension.ErrResourceSetup):
			return e.preset(ctx, rn, cfg.StatusSchema, "workspace_setup_failed", "workspace setup failed")
		case errors.Is(err, extension.ErrResourceExhausted):
			// Refused before anything was made (a full disk); the provider's
			// message says what to free.
			return e.preset(ctx, rn, cfg.StatusSchema, "workspace_no_space", err.Error())
		case errors.Is(err, extension.ErrInvalid):
			// The binding's resource is misconfigured (a checkout that is
			// not a work tree's root): every attempt would fail the same way.
			return e.presetWith(ctx, rn, cfg.StatusSchema, "workspace_unavailable", unavailable(err), true)
		case errors.Is(err, extension.ErrOutage):
			// The host holds the Work until the service answers.
			return e.preset(ctx, rn, cfg.StatusSchema, modelprovider.Unavailable, unavailable(err))
		case err != nil || res.Dir == "" && !res.Unmade:
			return e.preset(ctx, rn, cfg.StatusSchema, "workspace_unavailable", unavailable(err))
		}
		held, siteFiles = res, res.Files
		if res.Unmade {
			// A workspace made on demand isn't there until the agent asks for
			// it. Until then it runs where one without a workspace does, with
			// the project's instructions.
			if held.Files = nil; !held.Unread {
				if err = os.MkdirAll(private, 0o700); err == nil {
					held.Files, held.Unread, err = bringInstructions(ctx, r.Context.Resources, private)
				}
				if err != nil {
					return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
				}
			}
		} else {
			workdir, layer, site = res.Dir, res.Env, res.Site
		}
	}
	if workdir == private {
		if err = os.MkdirAll(workdir, 0o700); err != nil {
			return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
		}
	}
	env, err := e.environment(cfg, r, layer)
	if err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "invalid_config", "invalid claude code binding config")
	}
	rn.space, rn.answered, rn.render = newTaskSpace(r, cfg, workdir, env), r.Answered, withTasks(r.Render)
	if cfg.PluginDir == "" && cfg.Playbook != "-" {
		cfg.PluginDir = e.pluginDir(r)
	}
	// The operator's home is the daemon's, and a binding's env may name
	// another: a sandboxed claude reaches the claude config under neither.
	operator := homes(envHome(e.o.Environ()), envHome(env))
	// A container binding keeps claude's config in the Work's own home,
	// seeded on first use, and its credentials out of the environment.
	var secrets []string
	contained := r.Context.Container != nil
	if contained {
		if env, secrets, err = e.containerHome(cfg, r.Context.ContainerHome, env, r.Context.Secrets); err != nil {
			return e.preset(ctx, rn, cfg.StatusSchema, extension.ContainerReason(err), err.Error())
		}
	}
	configDir := claudeConfigDir(env)
	// A sandboxed claude keeps its config in a directory of its own: one the
	// operator's own claude reads would carry a hook, MCP server or plugin
	// the agent planted out of the sandbox (B09).
	if r.Context.Sandbox != nil {
		if err = ownConfigDir(env, configDir, operator); err != nil {
			return e.preset(ctx, rn, cfg.StatusSchema, "sandbox_denied", err.Error())
		}
	}
	// The sessions this turn may go on with are looked up here, as the agent
	// can write to their files, and every other Work's writes wait for the
	// transaction below. The attempt's lease keeps them the record's until then.
	last, err := e.lastRecord(ctx, r)
	if err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "continuity_unavailable", "claude code continuity unavailable")
	}
	e.adoptMovedSession(r, last, configDir, workdir, private, contained)
	filed, resumable := map[string]bool{}, map[string]bool{}
	for _, session := range last.sessions() {
		filed[session] = transcriptExists(configDir, workdir, session)
		resumable[session] = hasConversation(configDir, workdir, session)
	}
	attach := attachInfo{Dir: workdir, Binary: cfg.Binary, Model: cfg.model(r.Work), PermissionMode: cfg.PermissionMode, PluginDir: cfg.PluginDir, ExtraArgs: append(cfg.toolArgs(), cfg.ExtraArgs...), Container: contained}
	if real, err := filepath.EvalSymlinks(workdir); err == nil {
		attach.RealDir = real
	}

	playbook, digest := systemPlaybook(cfg), ""
	if playbook != "" {
		if err = writeFile(filepath.Join(dir, playbookFile), []byte(playbook)); err != nil {
			return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
		}
		digest = hashKey(playbook)
	}

	// Decide resume or fresh and record the decision before launch, fenced by
	// this attempt's lease, so a restart reuses the same decision.
	var d decision
	var rec record
	var informed bool
	err = e.o.Store.Transact(ctx, e.guard(r.Execution.ID, r.Execution.Lease), func(tx storage.Tx) error {
		var err error
		if rec, err = e.loadRecord(tx, r.Work); err != nil {
			return err
		}
		d = e.decide(rec, cfg, now, func(session string) bool { return resumable[session] })
		if !d.Resume && filed[d.Session] {
			// claude starts no session under an ID that has a transcript.
			d.Session = newSession()
		}
		beginTurn(&rec, d, r.Execution.ID, nonce, now, attach)
		if informed = rec.has(d, digest); !informed || !d.Resume {
			// Known only once claude has taken this turn's prompt in (settle).
			rec.Playbook = nil
		}
		rec.By = writer{Attempt: r.Execution.Attempt, Epoch: r.Execution.Lease.Epoch}
		if err = modelprovider.NoteSessions(tx, e.o.Namespace, r.Work.ID, rec.kept(configDir)...); err != nil {
			return err
		}
		return putJSON(tx, e.o.Namespace, workKey(r.Work.ID), rec)
	})
	if err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "continuity_unavailable", "claude code continuity unavailable")
	}

	if err = writeJSON(filepath.Join(rn.records, inputsFile), r.Inputs); err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
	}
	inputs := r.Inputs
	if len(inputs) == 0 && r.Trigger.ID != "" {
		inputs = []domain.Event{r.Trigger}
	}
	if !d.Resume {
		inputs = extension.MergeInputs(inputs, rec.Taken)
	}
	args, text := body(d.Kind, expand(cfg.Args, r.Work), rec.Handoff, extension.RenderInputs(ctx, rn.render, inputs))
	if d.Resume {
		text = strings.TrimSpace(cutOffNote(rec.Taken, inputs) + "\n\n" + text)
	}
	additions := projectAdditions(workdir, cfg.Playbook)
	if site != "" || held.Unmade {
		additions = siteAdditions(siteFiles, cfg.Playbook)
	}
	text = strings.TrimSpace(text + "\n\n" + held.AskNote(d.Resume))
	if held.Remade {
		text = strings.TrimSpace(text + "\n\n" + remadeNote(held.RemadeNote))
	}
	for _, note := range []string{held.MovedNote(), held.LatestNote(d.Resume)} {
		text = strings.TrimSpace(text + "\n\n" + note)
	}
	added := ""
	if additions != "" {
		added = hashKey(additions)
	}
	if !rec.hasAdditions(d, added) {
		text = withAdditions(text, additions)
	}
	first := prompt(cfg.Playbook, args, text)
	if informed {
		first = prompt("-", "ARGUMENTS: "+args, text)
	}
	model := cfg.model(r.Work)
	if e.o.DryRun {
		model = e.o.DryRunModel
		if model == "" {
			model = "haiku"
		}
		first = dryRunPrompt(first, cfg.structured())
	}
	asker := modelprovider.AskerOf(r.Work)
	if asker == modelprovider.AskedByPerson && cfg.Reply == ReplyText {
		// They are in a conversation, whose client shows them the turn's text.
		asker = modelprovider.AskedByNobody
	}
	turn := turnRecord{ExecutionID: string(r.Execution.ID), WorkID: string(r.Work.ID), ScopeID: string(r.Work.ScopeID), Nonce: nonce, StartedAt: now, Kind: d.Kind, HandoffReason: d.Reason, Resume: d.Resume, Structured: cfg.structured(), StatusSchema: cfg.StatusSchema, Asks: cfg.Asks, FollowUps: len(inputs), Service: e.service(cfg, r), Billing: e.billing(cfg, r), Asked: asker != modelprovider.AskedByNobody, Playbook: digest, Additions: added}
	if turn.PricesAt, turn.Elsewhere = e.endpoint(cfg, r); turn.Elsewhere {
		turn.Transcripts = transcriptPaths(configDir, workdir, d.Session)
	}
	for _, ev := range inputs {
		turn.InputTypes = append(turn.InputTypes, ev.Type)
	}
	if err = writeJSON(filepath.Join(rn.records, "turn.json"), turn); err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
	}
	argv := []string{cfg.Binary, "-p", "--model", model, "--permission-mode", cfg.PermissionMode,
		"--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--replay-user-messages"}
	if cfg.PluginDir != "" {
		argv = append(argv, "--plugin-dir", cfg.PluginDir)
	}
	if playbook != "" {
		argv = append(argv, "--append-system-prompt-file", filepath.Join(dir, playbookFile))
	}
	if cfg.structured() {
		schema, _ := json.Marshal(statusSchema(asker))
		argv = append(argv, "--json-schema", string(schema))
	}
	if d.Resume {
		argv = append(argv, "--resume", d.Session)
	} else {
		argv = append(argv, "--session-id", d.Session)
	}
	if mcp, err := e.mcpConfig(r, dir, contained); err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
	} else if mcp != "" {
		argv = append(argv, "--mcp-config", mcp)
	}
	argv = append(argv, cfg.toolArgs()...)
	argv = append(argv, cfg.ExtraArgs...)
	out, err := os.OpenFile(filepath.Join(rn.records, "out.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
	}
	defer out.Close()
	// A sandboxed binding wraps claude (B09). It needs its workspace, its
	// own config and sign-in, the API and its toolbelt, and never reaches
	// the operator's claude config; with /tmp out of reach its temporary
	// files go in the segment's own directory.
	// A container binding needs the same, its config being the Work's home.
	needs := extension.SandboxNeeds{Write: []string{workdir, configDir}, Read: []string{filepath.Join(dir, "mcp.json")}, Deny: operatorClaude(operator)}
	if cfg.PluginDir != "" {
		needs.Read = append(needs.Read, cfg.PluginDir)
	}
	if playbook != "" {
		needs.Read = append(needs.Read, filepath.Join(dir, playbookFile))
	}
	if r.Context.ToolbeltTokenFile != "" {
		needs.Read = append(needs.Read, filepath.Dir(r.Context.ToolbeltTokenFile))
	}
	// The host's toolbelt directory may be inside a directory the sandbox
	// otherwise hides (the daemon keeps a stable link to `os` in its state
	// directory); a container has its own `os`.
	if !contained && e.toolbeltDir(r) != "" && r.Context.ToolbeltToken != "" {
		needs.Read = append(needs.Read, e.toolbeltDir(r))
	}
	if sock, ok := strings.CutPrefix(r.Context.ToolbeltEndpoint, "unix://"); ok && r.Context.ToolbeltToken != "" {
		needs.Sockets = []string{sock}
	}
	var wrapperEnv []string
	if r.Context.Sandbox != nil {
		tmp := filepath.Join(dir, "tmp")
		if err = os.MkdirAll(tmp, 0o700); err != nil {
			return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
		}
		env = append(env, "TMPDIR="+tmp, "CLAUDE_CODE_TMPDIR="+tmp)
		// srt's own sockets go in the host's short temporary directory.
		wrapperEnv = []string{"TMPDIR=/tmp"}
	}
	belt := e.hasToolbelt(r, contained)
	// A run environment layer (the extensions') may call the toolbelt
	// through `os`, as git's transport (`os git-remote`) does: a host process
	// that has one gets the toolbelt client too. A container's comes below.
	if len(r.Context.Env) > 0 && belt && !contained {
		env = withToolbelt(env, e.toolbeltDir(r), r.Context.ToolbeltEndpoint, tokenFile(r, dir))
	}
	var plan extension.SandboxPlan
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if err = cfg.bindingVars(vars, r.Context.Secrets); err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "invalid_config", "invalid claude code binding config")
	}
	if contained {
		// A run in a container may outlive this host: the turn and
		// workspace it settles from go with its recovery metadata, in the
		// shared store, for a successor that reattaches to it (Recover).
		meta := recovery{Run: key + "/" + nonce, Turn: &turn}
		var ws workspaceRecord
		if readJSON(filepath.Join(rn.records, "workspace.json"), &ws) == nil && ws.Ref != "" {
			ws.Files = nil
			meta.Workspace = &ws
		}
		data, _ := json.Marshal(meta)
		if err = r.PersistRecovery(domain.Payload{Schema: RecoverySchema, Data: data}); err != nil {
			return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not record the turn for recovery")
		}
		if belt {
			// The MCP server inherits the endpoint, which the provider
			// moves to its forward, and the token file's path.
			env = append(env, "OS_ENDPOINT="+r.Context.ToolbeltEndpoint, "OS_TOKEN_FILE="+tokenFile(r, dir))
		}
		if plan, err = cfg.launchConfined(vars, needs, func(n extension.SandboxNeeds) (extension.SandboxPlan, error) {
			return r.Context.Container.Launch(ctx, n, extension.SandboxLaunch{Argv: argv, Dir: workdir, Env: env, RunDir: dir, Secrets: secrets})
		}); err != nil {
			return e.preset(ctx, rn, cfg.StatusSchema, extension.ContainerReason(err), err.Error())
		}
	} else if plan, err = cfg.launchConfined(vars, needs, func(n extension.SandboxNeeds) (extension.SandboxPlan, error) {
		return extension.WrapLaunch(ctx, r.Context.Sandbox, n, extension.SandboxLaunch{Argv: argv, Dir: workdir, Env: env, WrapperEnv: wrapperEnv, RunDir: dir})
	}); err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, extension.SandboxReason(err), err.Error())
	}
	argv, env = plan.Argv, plan.Env
	cmd := exec.Command("/bin/sh", append([]string{"-c", wrapper, marker + nonce, rn.records}, argv...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = workdir, env, out, errLog
	if plan.Dir != "" {
		cmd.Dir = plan.Dir
	}
	detach(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not prepare claude process")
	}
	if err = cmd.Start(); err != nil {
		return e.preset(ctx, rn, cfg.StatusSchema, "start_failed", "could not start claude process")
	}
	rn.pid, rn.done, rn.stdin, rn.open = cmd.Process.Pid, make(chan struct{}), pipe.NewWriter(stdin, nil), true
	rn.sending = make(chan struct{}, 1)
	rn.reply = cfg.Reply == ReplyText && !e.o.DryRun
	_ = writeJSON(filepath.Join(rn.records, "process.json"), processRecord{PID: rn.pid, Signals: plan.Signals})
	// The prompt may be more than the pipe holds; it goes in as claude reads
	// it, ahead of anything injected, and the run has started either way.
	rn.stdin.Post(userMessage(first))
	go func() {
		state, _ := cmd.Process.Wait()
		rn.mu.Lock()
		rn.state = state
		rn.mu.Unlock()
		close(rn.done)
	}()
	hold := testHookFollow
	go func() {
		if hold != nil {
			hold()
		}
		e.follow(rn)
	}()
	e.register(rn)
	return &handle{e: e, r: rn}, nil
}

// workspace acquires the binding's resource for a new segment, or looks up
// the parked attempt's lease when resuming (Lookup never creates).
func (e *Executor) workspace(ctx context.Context, r extension.RunRequest, cfg Config, prev domain.Payload, log io.Writer) (extension.Resource, error) {
	if parked, ok := e.recovered(r.Execution.ID, prev); ok {
		var ws workspaceRecord
		if readJSON(filepath.Join(parked.records, "workspace.json"), &ws) == nil && ws.Ref != "" {
			res, err := r.Context.Resources.Lookup(ctx, ws.Ref)
			if err == nil && res.Site != "" && res.Site == ws.Site && res.Files == nil {
				res.Files = ws.Files
			}
			// A workspace at a site the launch can no longer be placed at
			// (its machine is gone) can't be used: acquire again, where
			// the execution is placed now.
			if ws.Site == "" || !errors.Is(err, extension.ErrSandboxUnavailable) {
				return res, err
			}
		}
	}
	req := extension.ResourceRequest{Mode: cfg.WorkspaceMode, Log: log}
	if cfg.Playbook != "" && cfg.Playbook != "-" {
		req.Files = []string{additionsFile(cfg.Playbook)}
	}
	if cfg.Branch != "" {
		params, _ := json.Marshal(map[string]string{"branch": cfg.branch(r.Work)})
		req.Params = domain.Payload{Schema: "open-conduit.git.request.v1", Data: params}
	}
	return r.Context.Resources.Acquire(ctx, req)
}

// toolbeltDir is the directory holding the `os` a run reaches the toolbelt
// through: the one the host names for the run (the stable link in its
// state directory), else the executor's own (Options.ToolbeltDir).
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

// pluginDir is a run's default --plugin-dir: the playbook directory the
// host names for the run, else the executor's own (Options.PluginDir).
func (e *Executor) pluginDir(r extension.RunRequest) string {
	if r.Context.PlaybookDir != "" {
		return r.Context.PlaybookDir
	}
	return e.o.PluginDir
}

// mcpConfig writes the toolbelt's MCP server definition for this segment:
// `os mcp` with the endpoint and the replaceable credential file. Without a
// toolbelt token or `os` binary the segment gets no toolbelt. In a
// container, `os` is the container's own (first on its PATH) and the
// server inherits its endpoint and token file from claude's environment.
func (e *Executor) mcpConfig(r extension.RunRequest, dir string, contained bool) (string, error) {
	if !e.hasToolbelt(r, contained) {
		return "", nil
	}
	token := tokenFile(r, dir)
	if token != r.Context.ToolbeltTokenFile {
		if err := writeFile(token, []byte(r.Context.ToolbeltToken+"\n")); err != nil {
			return "", err
		}
	}
	server := map[string]any{
		"type":    "stdio",
		"command": filepath.Join(e.toolbeltDir(r), "os"),
		"args":    []string{"mcp"},
		"env":     map[string]string{"OS_ENDPOINT": r.Context.ToolbeltEndpoint, "OS_TOKEN_FILE": token},
	}
	if contained {
		server["command"] = "os"
		delete(server, "env")
	}
	doc := map[string]any{"mcpServers": map[string]any{MCPServerName: server}}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "mcp.json")
	return path, writeFile(path, append(b, '\n'))
}

// tokenFile is the toolbelt credential file the MCP server reads: the
// host-kept one, else the segment's own.
func tokenFile(r extension.RunRequest, dir string) string {
	if r.Context.ToolbeltTokenFile != "" {
		return r.Context.ToolbeltTokenFile
	}
	return filepath.Join(dir, "token")
}

// preset finishes a segment that never started a process with a structured
// failed result, so no uncertain resource hold is left behind.
func (e *Executor) preset(ctx context.Context, rn *run, schema, reason, summary string) (extension.RunHandle, error) {
	return e.presetWith(ctx, rn, schema, reason, summary, reason == "invalid_config")
}

// presetWith is preset, saying whether trying again could help: a
// misconfigured binding or resource fails the same way every time.
func (e *Executor) presetWith(ctx context.Context, rn *run, schema, reason, summary string, permanent bool) (extension.RunHandle, error) {
	f := resultFields{Reason: reason}
	var ws workspaceRecord
	if readJSON(filepath.Join(rn.records, "workspace.json"), &ws) == nil && ws.Ref != "" {
		ws.Dir, ws.Files = "", nil
		f.Workspace = &ws
	}
	res := extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: summary, Data: resultData(schema, f)}, Permanent: permanent, Workspace: rn.historyWorkspace()}
	if _, err := e.finalizeWith(ctx, rn, &res); err != nil {
		return nil, err
	}
	e.register(rn)
	return &handle{e: e, r: rn}, nil
}

// environment applies the B05 order: sanitized baseline → resource-provider
// layer → the extensions' run layer (ExecutionContext.Env) → binding env →
// selected secrets → provider → trusted execution identity, which no earlier layer can
// override. Toolbelt credentials enter claude's own environment only for a
// run with a run layer (withToolbelt) or in a container; otherwise only the
// MCP server receives them.
func (e *Executor) environment(cfg Config, r extension.RunRequest, layer map[string]string) ([]string, error) {
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if vars["PATH"] == "" {
		vars["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin"
	}
	extension.ApplyEnv(vars, layer)
	extension.ApplyEnv(vars, r.Context.Env)
	// auto_compact_tokens, unless the operator passes the variable through
	// themselves; env still overrides it.
	if n := cfg.AutoCompactTokens; n != nil && *n > 0 && !(slices.Contains(cfg.PassEnv, autoCompactVar) && vars[autoCompactVar] != "") {
		vars[autoCompactVar] = strconv.FormatInt(*n, 10)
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

// hostVars are the host's own variables that reach claude: the sanitized
// baseline and what the binding's pass_env names.
func (e *Executor) hostVars(cfg Config, hostEnv map[string]string) map[string]string {
	vars := map[string]string{}
	for _, kv := range e.o.Environ() {
		name, value, ok := strings.Cut(kv, "=")
		if ok && baseline(name, cfg.PassEnv) {
			vars[name] = value
		}
	}
	// The host's values of the variables the binding's pass_env names
	// (HostEnv, which the host authorized) win over this process's: out of
	// process, its environment is sanitized.
	for name, value := range hostEnv {
		if !reserved(name) {
			vars[name] = value
		}
	}
	return vars
}

// bindingVars sets the binding's own layers in vars, over the earlier ones:
// its env, then its selected secrets under their variables, then its
// provider. They are what decides the credential claude runs on, so
// doctor's credential probe (authCheck) and Account read them the same way.
func (c Config) bindingVars(vars, secrets map[string]string) error {
	for name, value := range c.Env {
		vars[name] = value
	}
	for secret, value := range secrets {
		if c.providerSecret(secret) {
			continue
		}
		name := c.secretVariable(secret)
		if reserved(name) || strings.ContainsRune(value, 0) {
			return refuse(extension.Invalid("/secret_env", "reserved_env", "a selected secret maps to a reserved OS_* variable; map it to another name in secret_env"))
		}
		vars[name] = value
	}
	c.applyProvider(vars, secrets)
	return nil
}

// baseline admits only safe process variables plus claude's own config
// location and any names the binding passes through. Unrelated credentials
// (ANTHROPIC_API_KEY among them, which comes only from a selected secret),
// nested-session markers (CLAUDECODE, CLAUDE_CODE_*), toolbelt variables and
// Open Conduit settings never reach claude.
func baseline(name string, pass []string) bool {
	switch name {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "TZ", "TMPDIR", "TERM", "CLAUDE_CONFIG_DIR":
		return true
	}
	for _, p := range pass {
		if p == name {
			return true
		}
	}
	return strings.HasPrefix(name, "LC_")
}

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

// hasEnv reports whether env sets name to something.
func hasEnv(env []string, name string) bool {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == name && v != "" {
			return true
		}
	}
	return false
}

// claudeConfigDir is where claude keeps its state for this environment.
func claudeConfigDir(env []string) string {
	for _, kv := range env {
		if name, value, _ := strings.Cut(kv, "="); name == "CLAUDE_CONFIG_DIR" && value != "" {
			return value
		}
	}
	return filepath.Join(envHome(env), ".claude")
}

// envHome is the home directory env names, else the process's.
func envHome(env []string) string {
	for _, kv := range env {
		if name, value, _ := strings.Cut(kv, "="); name == "HOME" && value != "" {
			return value
		}
	}
	home, _ := os.UserHomeDir()
	return home
}

// ownConfigDir refuses a sandboxed claude's config directory unless the
// environment sets one apart from the claude config under each of the
// operator's homes.
func ownConfigDir(env []string, configDir string, operator []string) error {
	if !hasEnv(env, "CLAUDE_CONFIG_DIR") {
		return errors.New(errOwnConfig)
	}
	if sharesConfig(configDir, operator) {
		return errors.New(errSharedConfig)
	}
	return nil
}

// TranscriptPath: claude keeps a session's transcript under
// <config>/projects/<cwd with every non-alphanumeric as "-">/<session>.jsonl.
func TranscriptPath(configDir, cwd, session string) string {
	return filepath.Join(configDir, "projects", nonAlnum.ReplaceAllString(cwd, "-"), session+".jsonl")
}

// transcriptPaths are where the session's transcript in this working directory
// would be (by the directory's literal and its resolved path).
func transcriptPaths(configDir, cwd, session string) []string {
	paths := []string{TranscriptPath(configDir, cwd, session)}
	if real, err := filepath.EvalSymlinks(cwd); err == nil && real != cwd {
		paths = append(paths, TranscriptPath(configDir, real, session))
	}
	return paths
}

// transcriptExists reports whether anything is in the place of the session's
// transcript in this working directory.
func transcriptExists(configDir, cwd, session string) bool {
	return slices.ContainsFunc(transcriptPaths(configDir, cwd, session), func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	})
}

// hasConversation reports whether the session's transcript in this working
// directory has a message in it. claude makes the file as it starts, before it
// saves its prompt there, and doesn't resume one that got no further.
func hasConversation(configDir, cwd, session string) bool {
	return slices.ContainsFunc(transcriptPaths(configDir, cwd, session), hasMessage)
}

// firstMessageLimit is how much of a transcript is read for its first message.
// That message is the turn's prompt, which fits the model's context of a few
// MB, and claude may have written it out once before, as it queued it.
const firstMessageLimit = 16 << 20

// hasMessage reports whether a transcript has a message near its start. The
// agent can write to the file and its directory, so nothing but a regular file
// is read, and no more of it than the limit. What can't be read that way has no
// message, and the turn goes on as it does when the file is gone.
func hasMessage(path string) bool {
	f, err := openUnfollowed(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return false
	}
	for r := bufio.NewReader(io.LimitReader(f, firstMessageLimit)); ; {
		line, err := r.ReadBytes('\n')
		if isMessage(line) {
			return true
		}
		if err != nil {
			return false
		}
	}
}

// userMessage is a user message as claude reads it on stdin.
func userMessage(text string) []byte {
	line, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	return line
}

// send hands the running turn one injected input. It waits for claude to
// read what is ahead of it on stdin only until ctx ends: an input none of
// which was written by then is withdrawn, and may be sent again.
func (rn *run) send(ctx context.Context, ev domain.Event, text string) error {
	rn.readNew()
	rn.mu.Lock()
	open := rn.open
	rn.mu.Unlock()
	if !open {
		return ErrNotAccepting
	}
	select {
	case rn.sending <- struct{}{}:
		defer func() { <-rn.sending }()
	case <-ctx.Done():
		return ctx.Err()
	}
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if !rn.open {
		return ErrNotAccepting
	}
	var in injected
	_ = readJSON(filepath.Join(rn.records, "injected.json"), &in)
	for _, a := range in.Accepted {
		if a == string(ev.ID) {
			// A retried ambiguous dispatch of the same Event: it is already
			// on claude's stdin, so it is not written (or echoed) twice.
			return nil
		}
	}
	// Waiting before it is written: claude may echo it at once.
	rn.waiting = append(rn.waiting, pendingInput{ev: ev, text: text})
	rn.mu.Unlock()
	begun, err := rn.stdin.Write(ctx, userMessage(text))
	rn.mu.Lock()
	if err == nil || begun && ctx.Err() != nil {
		// Part-written when ctx ended, it still reaches claude whole.
		return rn.recordInjected(ev, false)
	}
	rn.waiting = slices.DeleteFunc(rn.waiting, func(p pendingInput) bool { return p.ev.ID == ev.ID })
	if ctx.Err() != nil {
		return ctx.Err()
	}
	rn.open = false
	return ErrNotAccepting
}

// recordInjected records ev as accepted, or as consumed. claude may echo an
// input before it is recorded as accepted, so whichever comes first keeps
// the Event. The caller holds rn.mu.
func (rn *run) recordInjected(ev domain.Event, consumed bool) error {
	var in injected
	_ = readJSON(filepath.Join(rn.records, "injected.json"), &in)
	if consumed {
		in.Consumed = append(in.Consumed, string(ev.ID))
	} else {
		in.Accepted = append(in.Accepted, string(ev.ID))
	}
	in.Events = extension.MergeInputs(in.Events, []domain.Event{ev})
	return writeJSON(filepath.Join(rn.records, "injected.json"), in)
}

// testHookFollow, when a test sets it, runs before a launched turn's
// follower reads anything, so a test can hold the follower back and show
// that settling a turn does not depend on how far it got.
var testHookFollow func()

// follow reads what claude writes while this instance holds its stdin: the
// echoes of injected input and the result, after which stdin is closed so
// claude exits.
func (e *Executor) follow(rn *run) {
	ticker := time.NewTicker(min(e.o.PollInterval, 200*time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case <-rn.done:
			rn.readNew()
			rn.mu.Lock()
			if rn.open {
				rn.open = false
				_ = rn.stdin.Close()
			}
			rn.mu.Unlock()
			return
		case <-ticker.C:
			rn.readNew()
		}
	}
}

func (rn *run) readNew() {
	rn.mu.Lock()
	defer rn.mu.Unlock()
	f, err := os.Open(filepath.Join(rn.records, "out.jsonl"))
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(rn.offset, io.SeekStart); err != nil {
		return
	}
	data, _ := io.ReadAll(f)
	rn.offset += int64(len(data))
	rn.partial += string(data)
	lines := strings.Split(rn.partial, "\n")
	rn.partial = lines[len(lines)-1]
	for _, line := range lines[:len(lines)-1] {
		var m struct {
			Type     string `json:"type"`
			Subtype  string `json:"subtype"`
			IsError  bool   `json:"is_error"`
			IsReplay bool   `json:"isReplay"`
			Error    string `json:"error"`
			Message  struct {
				Model   string `json:"model"`
				Content any    `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		rn.final.feed(line)
		switch {
		case m.Type == "assistant":
			// What claude writes in the model's place, such as an error, isn't
			// an answer.
			if rn.answered != nil && m.Error == "" && m.Message.Model != syntheticModel {
				go rn.answered()
				rn.answered = nil
			}
		case m.Type == "user" && m.IsReplay:
			text, _ := m.Message.Content.(string)
			for i, p := range rn.waiting {
				if p.text == text {
					rn.waiting = append(rn.waiting[:i], rn.waiting[i+1:]...)
					_ = rn.recordInjected(p.ev, true)
					break
				}
			}
		case m.Type == "result":
			if m.Subtype == "success" && !m.IsError && rn.askReply() {
				continue
			}
			if rn.open {
				rn.open = false
				_ = rn.stdin.Close()
			}
		}
	}
}

// syntheticModel is the model claude names on a message it wrote itself.
const syntheticModel = "<synthetic>"

// replyAskedFile marks a segment whose turn was asked for its missing reply.
const replyAskedFile = "reply_asked"

// replyMissing is the message a turn that ended without its reply is given,
// once, so it writes one before it ends again.
const replyMissing = "## Your reply is missing\n\n" +
	"Your turn ended without a reply: you wrote no text after your last tool call, and your text is all the person in this conversation reads. " +
	"Your status and its summary reach nobody in the conversation. " +
	"Write your reply now as a text message, then end the turn as before."

// afterAsk settles a turn that was asked for its reply. The turn had already
// ended cleanly when it was asked, so a follow-up that ends without a clean
// result (a limit, an error, a stop, no result at all) does not undo it: the
// turn ends on the status it gave before the ask, with whatever final text it
// wrote, and reply_failed says why the follow-up failed. A usage limit the
// follow-up hit is left for the account's next turn to meet: this one has done
// its work.
func afterAsk(p parsed, stdout string, structured bool, now time.Time, f *resultFields) parsed {
	if p.OK {
		return p
	}
	before, ok := untilFirstSuccess(stdout)
	if !ok {
		return p
	}
	q := parse(before, "", nil, structured, now)
	if !q.OK {
		return p
	}
	f.ReplyFailed = truncate(p.Error, 300)
	q.Final = p.Final
	return q
}

// untilFirstSuccess is the output up to and including its first clean
// result: the turn as it ended before it was asked for its reply.
func untilFirstSuccess(stdout string) (string, bool) {
	lines := strings.Split(stdout, "\n")
	for i, line := range lines {
		if !strings.Contains(line, `"result"`) {
			continue
		}
		var m struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
		}
		if json.Unmarshal([]byte(line), &m) == nil && m.Type == "result" && m.Subtype == "success" && !m.IsError {
			return strings.Join(lines[:i+1], "\n"), true
		}
	}
	return "", false
}

// askReply asks a turn that ended without final text for its reply, once
// per segment, when the binding's reply is its text and nobody asked the
// turn to stop. It reports whether it asked, leaving stdin open for the
// answer. The caller holds rn.mu.
func (rn *run) askReply() bool {
	if !rn.reply || rn.replyAsked || !rn.open || rn.final.text() != "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(rn.records, "stop.json")); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	rn.replyAsked = true
	if writeFile(filepath.Join(rn.records, replyAskedFile), nil) != nil {
		return false
	}
	rn.stdin.Post(userMessage(replyMissing))
	return true
}

// load restores a segment from its files: the daemon's process record, or the
// PID the wrapper itself wrote, or a scan for the nonce when neither exists.
// An error says the process couldn't be looked for, not that there is none.
func (rn *run) load(procs processTable) error {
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

// matches confirms identity beyond PID: a session/group leader whose argument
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

// drainGroup waits for remaining group members after the leader has gone,
// escalating to SIGKILL after the grace period. Signals are only sent while
// the group is live, when its ID cannot have been reused.
func (e *Executor) drainGroup(ctx context.Context, rn *run) error {
	if rn.pid <= 1 {
		return nil
	}
	if err := e.owner(rn); err != nil {
		return err
	}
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
		if err = e.escalate(rn); err != nil && !errors.Is(err, ErrSuperseded) {
			return extension.Result{}, err
		}
		if rn.done == nil {
			// Nothing follows the output of a segment another daemon launched.
			rn.mu.Lock()
			untold := rn.answered != nil
			rn.mu.Unlock()
			if untold {
				rn.readNew()
			}
		}
		wake := e.o.PollInterval
		if rn.done == nil || exists(filepath.Join(rn.records, "stop.json")) {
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
	return e.finalizeWith(ctx, rn, nil)
}

// escalate applies SIGKILL after the grace period of a recorded stop, so it
// holds across daemon restart.
func (e *Executor) escalate(rn *run) error {
	var stop stopRecord
	err := readJSON(filepath.Join(rn.records, "stop.json"), &stop)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case e.o.Now().Sub(stop.At) >= e.o.Grace:
		return e.killVerified(rn)
	}
	return nil
}

// resultFields is the structured outcome data. It never carries the session,
// or the handoff note: those are private continuity.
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
	// Report is the status's write-up for the operator, shown with the turn.
	Report string `json:"report,omitempty"`
	// Result is the turn's answer to the Work that asked for this one
	// (domain.TurnDeclaration.Result): the status's result, or an
	// unstructured turn's final text.
	Result string `json:"result,omitempty"`
	// Text is the turn's final text (finalText), kept whole: what the
	// person in the conversation reads as its reply, so a client can show
	// it from the outcome (and the summary when there is none).
	Text string `json:"text,omitempty"`
	// ReplyAsked says the turn ended without final text and was asked for
	// its reply once (Config.Reply).
	ReplyAsked bool `json:"reply_asked,omitempty"`
	// ReplyFailed is why the follow-up to that ask failed, when it did: the
	// turn then ends on the status it gave before the ask (afterAsk).
	ReplyFailed string     `json:"reply_failed,omitempty"`
	Kind        string     `json:"kind,omitempty"`
	Models      []string   `json:"models,omitempty"`
	ModelCalls  int        `json:"model_calls,omitempty"`
	ToolCalls   int        `json:"tool_calls,omitempty"`
	Tokens      *Tokens    `json:"tokens,omitempty"`
	Limited     bool       `json:"limited,omitempty"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	// Interrupt says what an interrupted sandboxed turn received: term
	// (claude could finish its output) or kill.
	Interrupt string `json:"interrupt,omitempty"`
	Injected  *struct {
		Accepted int `json:"accepted"`
		Consumed int `json:"consumed"`
	} `json:"injected,omitempty"`
	Activity      string           `json:"activity,omitempty"`
	Transcript    string           `json:"transcript,omitempty"`
	Log           string           `json:"log,omitempty"`
	ArtifactError string           `json:"artifact_error,omitempty"`
	Workspace     *workspaceRecord `json:"workspace,omitempty"`
	// TasksUnwatched counts the Work's tasks still running when a turn
	// ended without parking on them (claude-code.task.wait): nothing will
	// tell the Work when they end (#556).
	TasksUnwatched int `json:"tasks_unwatched,omitempty"`
}

func resultData(schema string, f resultFields) domain.Payload {
	b, _ := json.Marshal(f)
	return domain.Payload{Schema: schema, Data: b}
}

// mapOutcome maps a parsed turn to the common structured outcome without any
// new core state: a finished status completes the Work; every other status
// (building, review, help, done) hands it back (handoff: Work returns to ready
// for the next accepted input); errors fail it, a usage limit with a retry
// hint, for a host that doesn't hold Work at its account's limit.
func mapOutcome(p parsed, f *resultFields) (domain.Outcome, *extension.RetryHint) {
	f.Models, f.ModelCalls, f.ToolCalls, f.Tokens = p.Models, p.ModelCalls, p.ToolCalls, p.Tokens
	if !p.OK {
		f.Reason = "error"
		var hint *extension.RetryHint
		if p.Limited {
			f.Reason, f.Limited, f.ResetsAt = "usage_limit", true, p.ResetsAt
			hint = limitHint(p.ResetsAt)
		} else if p.Refusal != "" {
			f.Reason, f.Detail = p.Refusal, truncate(modelprovider.Redact(p.Error), 1000)
			var summary string
			summary, f.Remedy = explain(p.Refusal, p.Error, p.Cloud)
			return domain.Outcome{Kind: domain.OutcomeFailed, Summary: summary}, nil
		}
		return domain.Outcome{Kind: domain.OutcomeFailed, Summary: truncate(p.Error, 300)}, hint
	}
	f.Text = p.Final
	if p.Status == nil {
		f.Reason = "result"
		if p.Asked {
			// An unstructured turn has no status to carry a result: its
			// final text is the only answer it gives.
			f.Result = strings.TrimSpace(p.Text)
		}
		return domain.Outcome{Kind: domain.OutcomeCompleted, Summary: truncate(strings.TrimSpace(p.Text), 300)}, nil
	}
	s := p.Status
	f.Reason, f.Status, f.Report, f.Result = "status", s.State, truncate(s.Report, maxReport), strings.TrimSpace(s.Result)
	kind := domain.OutcomeHandoff
	if s.State == StateFinished {
		kind = domain.OutcomeCompleted
	}
	return domain.Outcome{Kind: kind, Summary: truncate(s.Summary, 300)}, nil
}

// maxReport bounds a status report kept with the turn's outcome.
const maxReport = 20000

// usageOf is the turn's usage as extension.Usage defines it. Claude counts
// the input it read from the prompt cache and wrote to it apart from the
// rest, and all three are input.
func usageOf(p parsed) extension.Usage {
	var u extension.Usage
	if p.Tokens != nil {
		in, out, cached := uint64(max(p.Tokens.Input+p.Tokens.CacheRead+p.Tokens.CacheCreation, 0)), uint64(max(p.Tokens.Output, 0)), uint64(max(p.Tokens.CacheRead, 0))
		u.InputTokens, u.OutputTokens, u.CachedTokens = &in, &out, &cached
	}
	if p.Cost != nil && *p.Cost >= 0 {
		cost := *p.Cost
		u.Cost, u.Currency = &cost, "USD"
		u.Attribute(extension.AttributionPrice, p.Price)
	}
	if len(p.Models) > 0 {
		u.Attribute(extension.AttributionModel, strings.Join(slices.Sorted(slices.Values(p.Models)), ","))
	}
	return u
}

// finalizeWith applies the turn to the Work's continuity, publishes its
// artifacts and durably records the result exactly once across instances; a
// later Recover returns this identical result, unless output it lost can be
// published by then (republish). When ctx ends first nothing is recorded, so
// a later Recover finalizes it.
func (e *Executor) finalizeWith(ctx context.Context, rn *run, preset *extension.Result) (extension.Result, error) {
	if result, ok, err := readResult(rn.records); err != nil || ok {
		return result, err
	}
	var output resultFields
	var artifacts []domain.ArtifactRef
	var prices *modelprovider.PriceList
	if preset == nil {
		// Before the lock, as a provider that doesn't answer holds only this up.
		prices = e.providerPrices(ctx, rn)
	}
	if e.o.Artifacts != nil && preset == nil {
		// Before the lock and the turn's end: a store that is down holds
		// only this up.
		var err error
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
	var result extension.Result
	if preset != nil {
		result = *preset
	} else if result, err = e.settle(ctx, rn, output, artifacts, prices); err != nil {
		return extension.Result{}, err
	}
	if err = writeJSON(filepath.Join(rn.records, "result.json"), result); err != nil {
		return extension.Result{}, err
	}
	_ = dropToken(rn.dir)
	result, _, err = readResult(rn.records)
	return result, err
}

// publishOutput publishes the turn's rendered activity, raw transcript and
// stderr, but for those f names already, whose refs are in had, and returns
// every ref in order: the activity first, so an operator's log view shows
// it. f gets their IDs, and in ArtifactError what the store would not take.
// The only error is ctx's, once it has ended.
func (e *Executor) publishOutput(ctx context.Context, rn *run, f *resultFields, had []domain.ArtifactRef) ([]domain.ArtifactRef, error) {
	store := &storage.Publisher{Artifacts: e.o.Artifacts, Retry: e.o.PublishRetry}
	activity := func() (io.ReadCloser, error) {
		text := modelprovider.RenderActivity(readText(filepath.Join(rn.records, "out.jsonl")))
		if text == "" {
			return nil, os.ErrNotExist
		}
		return io.NopCloser(strings.NewReader(text)), nil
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
		{"the activity", modelprovider.ActivityMediaType, &f.Activity, activity},
		{"the transcript", TranscriptMediaType, &f.Transcript, file("out.jsonl")},
		{"the log", LogMediaType, &f.Log, file("err.log")},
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

// settle reads a finished process's output into its result, applying the
// turn to continuity (idempotently by segment). output and artifacts are
// what publishing the output came to, and prices what the turn's provider
// lists.
func (e *Executor) settle(ctx context.Context, rn *run, output resultFields, artifacts []domain.ArtifactRef, prices *modelprovider.PriceList) (extension.Result, error) {
	var turn turnRecord
	if err := readJSON(filepath.Join(rn.records, "turn.json"), &turn); err != nil {
		return extension.Result{}, err
	}
	var f resultFields
	f.Kind = string(turn.Kind)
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
		if ws, ok := state.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() {
			code := state.ExitCode()
			f.ExitCode = &code
		}
	}
	now := e.o.Now().UTC()
	stdout, stderr := readText(filepath.Join(rn.records, "out.jsonl")), readText(filepath.Join(rn.records, "err.log"))
	p := parse(stdout, stderr, f.ExitCode, turn.Structured, now)
	p.askedCloud(turn.Service, stdout)
	if stopped {
		p.OK, p.Status, p.Limited, p.Refusal, p.Permanent, p.Error = false, nil, false, "", false, "claude turn "+stop.Reason
		var proc processRecord
		_ = readJSON(filepath.Join(rn.records, "process.json"), &proc)
		if f.Interrupt = proc.Signals; f.Interrupt == extension.SandboxKill {
			p.Error += " (killed: its sandbox delivers no TERM)"
		}
	}
	if _, err := os.Stat(filepath.Join(rn.records, replyAskedFile)); err == nil {
		f.ReplyAsked = true
		p = afterAsk(p, stdout, turn.Structured, now, &f)
	}
	// The process has ended, so its output is complete. Read the rest of it
	// here rather than trusting the follower to have got there first: claude
	// can echo an injected input and end the turn within one poll, and the
	// follower's last read races this settle once done is closed. Missing
	// that echo would leave a consumed input unconsumed, and core would start
	// another attempt to present it again.
	rn.readNew()
	var in injected
	_ = readJSON(filepath.Join(rn.records, "injected.json"), &in)
	given := rn.given(stdout)
	if len(in.Accepted) > 0 {
		f.Injected = &struct {
			Accepted int `json:"accepted"`
			Consumed int `json:"consumed"`
		}{len(in.Accepted), len(in.Consumed)}
	}
	// Continuity first: the per-turn usage depends on the session's earlier
	// totals, and applying the same segment again changes nothing. A turn a
	// later attempt or epoch has superseded leaves the newer record alone
	// and still has its own result.
	var end turnEnd
	var rec record
	fresh := false
	err := e.transactEnd(ctx, rn, now, func(tx storage.Tx, by writer) error {
		var err error
		if rec, err = e.loadRecord(tx, domain.Work{ID: domain.ID(turn.WorkID), ScopeID: domain.ID(turn.ScopeID)}); err != nil {
			return err
		}
		fresh = rec.Applied != rn.nonce
		superseded := by.before(rec.By)
		end = finishTurn(&rec, rn.nonce, p, now)
		if !fresh {
			return nil
		}
		if superseded {
			return nil
		}
		// A turn that ended has dealt with what it took in. One that failed
		// has it in its session alone, and core won't present it again.
		if p.OK {
			rec.Taken = nil
		} else {
			rec.Taken = extension.MergeInputs(rec.Taken, slices.Concat(given, in.taken()))
		}
		if turn.Playbook != "" && readPrompt(stdout) {
			rec.Playbook = &heldPlaybook{Session: rec.Session, Digest: turn.Playbook}
		}
		if compacted(stdout) {
			rec.Additions = nil
		} else if readPrompt(stdout) {
			rec.Additions = &heldPlaybook{Session: rec.Session, Digest: turn.Additions}
		}
		rec.By = by
		return putJSON(tx, e.o.Namespace, workKey(rec.Work), rec)
	})
	if err != nil {
		return extension.Result{}, err
	}
	p = end.parsed
	p.Cost, p.Price = turn.cost(p, prices, now)
	end.parsed = p
	var outage *extension.Outage
	if p.Refusal == modelprovider.Unavailable {
		outage = &extension.Outage{Service: turn.Service}
	}
	var limit *extension.UsageLimit
	if p.Limited {
		limit = &extension.UsageLimit{ResetsAt: p.ResetsAt, Class: p.LimitClass}
	}
	if p.Limited && p.ResetsAt != nil && p.ResetsAt.Before(now) {
		// Core accepts a reset at most its margin in the past; one already
		// gone retries after the grace.
		p.ResetsAt = &now
	}
	p.Asked = turn.Asked
	outcome, hint := mapOutcome(p, &f)
	f.Asks = turn.Asks[f.Status]
	result := extension.Result{Outcome: outcome, Usage: usageOf(p), RetryHint: hint, Limit: limit, Outage: outage, Plan: planUsage(stdout, rn.outputEnded(now), now), Permanent: p.Permanent}
	billing := turn.Billing
	if billing == "" && result.Plan != nil {
		// Only a plan has limits to tell a turn of.
		billing = extension.BillingPlan
	}
	result.Usage.Attribute(extension.AttributionBilling, billing)
	// The turn took these in, so its session has them, or the record does for
	// a fresh one (Taken): core need not present them again. claude echoed
	// back the injected ones (--replay-user-messages).
	seen := map[domain.ID]bool{}
	for _, ev := range given {
		seen[ev.ID] = true
		result.ConsumedInputs = append(result.ConsumedInputs, ev.ID)
	}
	for _, id := range in.Consumed {
		if id != "" && !seen[domain.ID(id)] {
			seen[domain.ID(id)] = true
			result.ConsumedInputs = append(result.ConsumedInputs, domain.ID(id))
		}
	}
	f.Activity, f.Transcript, f.Log, f.ArtifactError = output.Activity, output.Transcript, output.Log, output.ArtifactError
	result.Artifacts, result.OutputError = artifacts, output.ArtifactError
	var ws workspaceRecord
	if readJSON(filepath.Join(rn.records, "workspace.json"), &ws) == nil && ws.Ref != "" {
		ws.Dir, ws.Files = "", nil
		f.Workspace = &ws
	}
	f.TasksUnwatched = e.unwatchedTasks(ctx, domain.ID(turn.WorkID), rn.id, rn.epoch)
	result.Outcome.Data = resultData(turn.StatusSchema, f)
	result.Workspace = rn.historyWorkspace()
	if fresh {
		e.reportTurn(turn, end, outcome, now, f)
	}
	return result, nil
}

// reportTurn sends one telemetry record per turn, outside core.
func (e *Executor) reportTurn(turn turnRecord, end turnEnd, outcome domain.Outcome, now time.Time, f resultFields) {
	p := end.parsed
	a := map[string]any{
		"scope": turn.ScopeID, "work": turn.WorkID, "execution": turn.ExecutionID,
		"ok": p.OK, "outcome": string(outcome.Kind), "error": p.Error,
		"duration_s": int(now.Sub(turn.StartedAt).Seconds()), "models": p.Models,
		"model_calls": p.ModelCalls, "tool_calls": p.ToolCalls, "kind": string(turn.Kind),
		"handoff": turn.Kind == kindHandoff, "session": end.session, "turn": end.turn,
		"events": turn.InputTypes, "limited": p.Limited,
	}
	if turn.HandoffReason != "" {
		a["handoff_reason"] = turn.HandoffReason
	}
	if f.TasksUnwatched > 0 {
		a["tasks_unwatched"] = f.TasksUnwatched
	}
	if f.ReplyAsked {
		a["reply_asked"] = true
	}
	if f.ReplyFailed != "" {
		a["reply_failed"] = f.ReplyFailed
	}
	if p.Context > 0 {
		a["context_tokens"] = p.Context
	}
	if p.Cost != nil {
		a["cost_usd"], a["price"] = *p.Cost, p.Price
	}
	if p.Status != nil {
		a["state"] = p.Status.State
	} else if !p.OK {
		a["state"] = "failed"
	}
	if p.Tokens != nil {
		a["input_tokens"], a["output_tokens"] = p.Tokens.Input, p.Tokens.Output
		a["cache_read_tokens"], a["cache_creation_tokens"] = p.Tokens.CacheRead, p.Tokens.CacheCreation
	}
	e.report("agent_turn", a)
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

func readText(file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return string(b)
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

// writeFile atomically and durably replaces an owner-only file.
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
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// Sync the directory too, or a power loss can undo the rename.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	err = dir.Sync()
	if cerr := dir.Close(); err == nil {
		err = cerr
	}
	return err
}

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
