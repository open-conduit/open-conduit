package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

const (
	ToolbeltNone = "none"
	ToolbeltCLI  = "cli"
	ToolbeltMCP  = "mcp"
	ToolbeltSDK  = "sdk"
)

type ExecutionContext struct {
	Config  domain.Payload
	Secrets map[string]string
	// Resources is nil unless the binding declares a resource provider. An
	// executor acquires what it needs through it (see resource.go); absence is
	// valid and every executor must operate without it.
	Resources ResourceBroker
	// Sandbox is nil unless the binding declares a process sandbox (B09).
	// An executor that advertises Capabilities.Sandbox wraps its launch
	// through it (WrapLaunch) and proves a recovered segment still runs in
	// it (AdoptSandboxed); see sandbox.go.
	Sandbox SandboxBroker
	// Container is nil unless the binding declares a container. An
	// executor that advertises Capabilities.Container launches through it
	// and calls its Adopt in Recover; see container.go.
	Container ContainerBroker
	// ContainerHome is set with Container: the Work's own home directory,
	// host-owned and kept across its segments (so a session resumes), and
	// mounted read-write at the same path. The executor points the
	// process's HOME and its own config there.
	ContainerHome                   string
	ToolbeltEndpoint, ToolbeltToken string
	// ToolbeltTokenFile, when set, is the host-kept file holding the current
	// ToolbeltToken, in a token directory the host rotates it in on recovery.
	// An executor points its process at it (OS_TOKEN_FILE) instead of
	// writing a token file of its own.
	ToolbeltTokenFile string
	// ToolbeltDir, when set with a toolbelt token, is the host's directory
	// holding the `os` binary (the toolbelt CLI and its MCP server, `os
	// mcp`). An executor running outside the host's own directory (an
	// installed package) points its process or MCP config at it rather than
	// guessing where `os` lives.
	ToolbeltDir string
	// PlaybookDir is the directory the host writes its playbooks to, one
	// per skill as <dir>/skills/<name>/SKILL.md, so an executor outside the
	// host (an installed package) can start a turn on one a binding names.
	PlaybookDir string
	// Env is the run's environment layer from the extensions of the Work's
	// scope (RunEnvironment), merged. An executor applies it with ApplyEnv
	// after its resource's layer and before the binding's own env, and
	// gives the process the toolbelt client (OS_ENDPOINT, OS_TOKEN_FILE and
	// `os` on PATH) so the layer can call it.
	Env map[string]string
	// HostEnv are the host's own values of the variables the binding's
	// pass_env names (domain.Binding.PassEnv), those the host has set. The
	// operator names them in the binding and the host validates and
	// resolves them, so an executor never chooses which of the host's
	// variables it sees. An executor adds them to its sanitized baseline
	// (an executor out of process has a sanitized environment of its own).
	HostEnv map[string]string
}
type RunRequest struct {
	Work      domain.Work
	Execution domain.Execution
	Trigger   domain.Event
	// Inputs retains the acceptance-ordered batch, including context preceding a
	// wake. Trigger remains the selected event; recovery restores the same batch.
	// A retry has the inputs the failed attempt's result didn't name as consumed
	// (Result.ConsumedInputs) before anything newer, and Trigger is the failed
	// attempt's when it is one of them; Execution.TriggerID is the retry's own.
	Inputs  []domain.Event
	Context ExecutionContext
	// PersistRecovery durably saves opaque executor-owned metadata before launch
	// is acknowledged. It is fenced by this execution's current lease.
	PersistRecovery func(domain.Payload) error
	// Answered, when the host sets it, tells it that the service the run's
	// account is with has answered this turn, so that Work held because it
	// didn't (Result.Outage) goes on now rather than when the turn ends. An
	// executor calls it at the first answer. Calling it again, or late,
	// changes nothing; an executor that never does is known by its result.
	Answered func()
	// Render words an Event as the extension that owns its family does. The
	// host sets it. An executor that shows Events to an agent hands it to
	// RenderInputs, for the inputs and for what is injected later alike.
	Render RenderFunc
}

// Usage is what one segment of an attempt consumed, as its executor counts
// it. Budgets (runtime budgets) are charged in named units: Units holds any
// the executor reports ("usd", "tokens", "minutes", or its own), and Amounts
// derives the rest from the typed fields. What counts as a cost stays with
// each executor; core only adds the amounts up and compares them with limits.
type Usage struct {
	// InputTokens is every token the segment's model calls read, cached or
	// not: those served from a prompt cache and those written to one count
	// in full. OutputTokens is every token they produced, reasoning
	// included. CachedTokens is the part of InputTokens served from a
	// cache, never an addition to it. All are the segment's own: an executor
	// whose tool reports a conversation's running total reports what the
	// segment added to it. conformance.CheckExecutorUsage checks this.
	InputTokens, OutputTokens, CachedTokens *uint64
	Cost                                    *float64
	Currency                                string
	// Units are amounts in named units (UnitPattern), each finite and not
	// negative. The names core counts itself (ReservedUnits) are refused.
	Units map[string]float64 `json:",omitempty"`
	// Attribution is the executor's opaque description of what did the
	// work ("model", "provider"), carried on the usage record so a reader
	// can price it. Keys match UnitPattern; the core reads no meaning in it.
	Attribution map[string]string `json:",omitempty"`
}

// The attribution keys the executors here share, so that a reader can add runs
// up across them: the model the work ran on (several joined with commas), and
// how it is paid for, and whose prices its cost is worked out from. An executor
// leaves out what it can't tell, and never guesses: usage whose price it doesn't
// know has no cost. The core reads none of them.
const (
	AttributionModel   = "model"
	AttributionBilling = "billing"
	AttributionPrice   = "price"
	// BillingPlan is a turn on a subscription (a Claude or ChatGPT plan). A
	// cost it reports is what the turn would have cost at API prices: nobody
	// was charged it.
	BillingPlan = "plan"
	// BillingMetered is a turn on a key or a provider that charges by use.
	BillingMetered = "metered"
	// PriceProvider is a cost worked out from the tokens at the prices the model's
	// provider lists, and PriceAgent one at the prices the agent itself knows the
	// models by. PriceProviderMax is the most the provider's list allows, where its
	// price depends on something about a request that isn't known.
	PriceProvider    = "provider"
	PriceProviderMax = "provider-max"
	PriceAgent       = "agent"
)

// Attribute records what did a usage's work under key, leaving out a value that
// is empty or too long, and usage that has no amounts to describe.
func (u *Usage) Attribute(key, value string) {
	if value == "" || len(value) > MaxAttributionValue || len(u.Amounts()) == 0 {
		return
	}
	if u.Attribution == nil {
		u.Attribution = map[string]string{}
	}
	u.Attribution[key] = value
}

// MaxAttribution bounds a usage's attribution entries, and
// MaxAttributionValue the length of each value.
const (
	MaxAttribution      = 8
	MaxAttributionValue = 256
)

// UnitPattern is the form of a usage unit's name.
var UnitPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,31}$`)

// UnitActiveSeconds is the unit of an attempt's active time: the seconds its
// segments held a lease, parked time excluded. Core measures it, whatever the
// executor is and whether or not it reports usage.
const UnitActiveSeconds = "active_seconds"

// ReservedUnits are the units core counts itself, which no executor may
// report: every start of a turn (turns), every new attempt (attempts) and
// the time segments held a lease (active_seconds).
var ReservedUnits = []string{"attempts", "turns", UnitActiveSeconds}

// MaxUnits bounds the named units one result reports.
const MaxUnits = 16

// Amounts is the usage in named units: Units, then the cost in its
// currency's lower-case code ("usd") and the input plus output tokens
// ("tokens"), unless Units already names them. A currency that names a
// reserved unit is never charged as one.
func (u Usage) Amounts() map[string]float64 {
	out := map[string]float64{}
	for k, v := range u.Units {
		out[k] = v
	}
	if u.Cost != nil && u.Currency != "" {
		if unit := strings.ToLower(u.Currency); UnitPattern.MatchString(unit) && !slices.Contains(ReservedUnits, unit) {
			if _, ok := out[unit]; !ok {
				out[unit] = *u.Cost
			}
		}
	}
	if _, ok := out["tokens"]; !ok && (u.InputTokens != nil || u.OutputTokens != nil) {
		var n uint64
		if u.InputTokens != nil {
			n += *u.InputTokens
		}
		if u.OutputTokens != nil {
			n += *u.OutputTokens
		}
		out["tokens"] = float64(n)
	}
	return out
}

func validAttribution(a map[string]string) bool {
	if len(a) > MaxAttribution {
		return false
	}
	for k, v := range a {
		if !UnitPattern.MatchString(k) || len(v) > MaxAttributionValue {
			return false
		}
	}
	return true
}

func validUnits(units map[string]float64) bool {
	if len(units) > MaxUnits {
		return false
	}
	for k, v := range units {
		if !UnitPattern.MatchString(k) || slices.Contains(ReservedUnits, k) || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	return true
}

type Result struct {
	Outcome   domain.Outcome
	Usage     Usage
	Artifacts []domain.ArtifactRef
	// OutputError says, in one line for people, what the attempt wrote that
	// Artifacts leaves out and why (the artifact store stayed down), ""
	// when nothing is missing. The run's history shows it with the turn's
	// artifacts, whatever the outcome and whoever declared it: an executor
	// never leaves output out without it.
	OutputError string `json:",omitempty"`
	// RetryHint optionally classifies a structured failed outcome as a
	// retryable executor limit (for example a usage limit with its reset).
	// Core treats it like a RetryHintProvider error, except that the observed
	// result also establishes that the attempt finished. Only failed outcomes
	// may carry it.
	RetryHint *RetryHint
	// Limit says a failed outcome is the account the run signed in with
	// (AccountExecutor) reaching its usage limit. Nothing is wrong with the
	// Work: core holds it, with what the turn was given back in its queue,
	// until the limit lifts, and spends no retry. Core holds the other Work on
	// the account too. A hint beside it is for a host that knows no limits;
	// one that does ignores it. Only failed outcomes may carry it.
	Limit *UsageLimit `json:",omitempty"`
	// Outage says a failed outcome is the service the run's account is with
	// (AccountExecutor) not answering. As for a Limit, nothing is wrong with
	// the Work: core holds it, with what the turn was given back in its
	// queue, and spends no retry. It tries again by itself, one Work of the
	// account at a time, until the service answers or has been away for a
	// day. Only failed outcomes may carry it, and never with a Limit.
	Outage *Outage `json:",omitempty"`
	// Plan is how much of its account's plan the turn was told is used, nil
	// when it wasn't told. Any outcome may carry it, and nothing in it is a
	// reason to refuse the result.
	Plan *PlanUsage `json:",omitempty"`
	// Permanent says a failed outcome is one trying again cannot cure: the
	// binding, its resource or the executor's own config is wrong, and the
	// next attempt would fail the same way. Core arms no retry and spends the
	// Work's retry budget at once, so the operator sees the failure at the
	// first attempt; a manual retry after fixing the config still runs. Only
	// failed outcomes may carry it, and never with a RetryHint.
	Permanent bool
	// ConsumedInputs is the generic inject acknowledgement (B04, 04-02). It
	// names Events core delivered to this attempt through Inject that the
	// executor has evidence the running process took in (an echo of the
	// injected message, a read of its inbox). It may accompany any outcome
	// (completed, handoff, waiting or failed) and is applied atomically with
	// that result. Core consumes such an input only when it holds an inject
	// intent for this execution whose dispatch was attempted, and the input is
	// still pending; any other ID is ignored, so the field grants no
	// authority. A consumed input is never presented again (not to attempt
	// N+1, not as the wake of a parked wait). Without proof an injected input
	// stays pending and is presented again, explicitly, to the next attempt
	// or wake. An attempt that declared a wait or an outcome consumes only
	// what it had taken in by then (IntakeExecutor). An executor whose next
	// attempt may start without the conversation that took an input in (it
	// failed, and grew too long to go on with) keeps the input itself and
	// shows it to the new one (MergeInputs). A turn stopped by a Limit or an
	// Outage consumes nothing: everything it was given is presented again.
	//
	// It names those of RunRequest.Inputs too, when the turn was given them
	// and the Work's next attempt will still have them. That is how core
	// knows what a retry needs: the inputs a failed attempt doesn't name go
	// back to the Work, in their order, and its retry has them in its own
	// Inputs. So an executor that can't tell, or whose next attempt remembers
	// nothing (a new process), leaves them out, and one that failed before it
	// gave them to anything names none. It may name them whatever the
	// outcome, which the attempt's own declaration can still turn into a
	// failure; only a failed attempt's are ever presented again.
	ConsumedInputs []domain.ID
	// Workspace describes the resource the attempt ran in, when its binding
	// declared one (B07, 05-02). An executor that acquired a resource reports
	// the provider's description here, so history shows the workspace for
	// every executor without interpreting executor payloads.
	Workspace *WorkspaceRecord
}

// WorkspaceRecord is the history description of an acquired resource: the
// provider's kind, opaque lease reference, working location, one-line
// human summary and opaque description data.
type WorkspaceRecord struct {
	Kind, Ref, Dir, Summary string
	Data                    domain.Payload
}

// RetryHint classifies a retryable executor limit without provider-specific
// fields. ResetAt is when the limit lifts; one already past has lifted. Core
// retries a margin after it: a quarter of the wait, from two seconds to two
// minutes, or the whole two minutes when the Work's previous attempt failed too.
// A nil reset means a limit whose end is unknown, such as a usage limit, and
// waits thirty minutes; for a passing refusal that names no time, give no hint,
// so the configured retry delays apply. They also apply to a hint core can't use
// (a zero reset, or one a year or more away), which never refuses the result. A
// hint never grants authority or an immediate retry.
type RetryHint struct{ ResetAt *time.Time }

// RetryHintProvider may be implemented by an executor error. Runtime calls it
// outside coordination transactions and persists only validated policy data.
type RetryHintProvider interface{ RetryHint() RetryHint }

// Wait returns one structured outcome or a transport/process error. Cancellation
// of observation does not imply termination of a detached execution. A handle
// that can't tell what its run is doing, or whether one it lost can be adopted
// again, returns ErrAdoptionUnavailable, and the run is recovered
// (Executor.Recover).
type RunHandle interface {
	Wait(context.Context) (Result, error)
}
type Executor interface {
	Capabilities() domain.Capabilities
	Run(context.Context, RunRequest) (RunHandle, error)
	// Recover must never launch replacement work. It returns the existing handle,
	// a finished result via that handle, or ErrNotAdoptable. When it couldn't
	// find out (AdoptionError), it returns ErrAdoptionUnavailable with the run
	// and its state as they were, and is asked again with a later lease.
	Recover(context.Context, RunRequest, domain.Payload) (RunHandle, error)
}

// AdoptionUnavailable reports whether err leaves a recovered run undecided:
// it is ErrAdoptionUnavailable, and nothing in it refuses the run.
func AdoptionUnavailable(err error) bool {
	return errors.Is(err, ErrAdoptionUnavailable) && !errors.Is(err, ErrNotAdoptable)
}

// AdoptionError is what an executor's Recover returns once the brokers it
// asked about a segment answered errs and none of them adopted it: the first
// that leaves the run undecided, as it is, and otherwise ErrNotAdoptable with
// all of them.
func AdoptionError(errs ...error) error {
	for _, err := range errs {
		if AdoptionUnavailable(err) {
			return err
		}
	}
	return errors.Join(append([]error{ErrNotAdoptable}, errs...)...)
}

type InterruptExecutor interface {
	Interrupt(context.Context, domain.ID) error
}

// InjectExecutor delivers an accepted Event to the running attempt.
//
//   - nil means accepted for delivery, never proof that the process took it
//     in. Consumption is proved only by the finished result's ConsumedInputs.
//   - ErrNotAccepting means the Event was definitely not delivered: no live
//     process of this execution can take input here (it finished, it was
//     adopted without an input channel, or this executor instance does not
//     hold it). Core stops dispatching that intent and keeps the input
//     pending for the next attempt or wake; it is not retried.
//   - Any other error is ambiguous (the Event may have been delivered). Core
//     retries with the same intent and Event identity, or applies the
//     binding's configured error fallback.
//
// Delivering one Event identity twice (a retried ambiguous dispatch) must not
// make the executor report it consumed twice.
type InjectExecutor interface {
	Inject(context.Context, domain.ID, domain.Event) error
}

// ErrNotAccepting is the definitive "not delivered" answer of Inject.
var ErrNotAccepting = errors.New("execution is not accepting input")

type ResumeExecutor interface {
	Resume(context.Context, RunRequest, domain.Payload) (RunHandle, error)
}

// ForgetExecutor is optional. Forget releases executor-private state (for
// example a run directory) for a terminal execution whose resource exclusion is
// confirmed and whose history runtime retention has expired. Runtime never
// calls it for an attempt that could still be recovered or resumed. It must be
// idempotent and must never signal or adopt processes.
type ForgetExecutor interface {
	Forget(context.Context, domain.ID) error
}

// StateSweeper is optional, for an executor that keeps private state per
// execution (a run directory). SweepState releases the state of every
// execution the host's coordination state doesn't know, as Forget would
// release it, so state outlives no record of it: after an in-place restore
// the executions from after the bundle are in that position, and so is one
// whose record went before its Forget succeeded. The executor maps its own
// layout back to execution IDs and asks known about them; it releases only
// those known leaves out, and never one whose process still runs. State it
// cannot map to an execution is kept and reported. A failing known call
// fails the sweep with nothing more released (fail closed). It must be
// idempotent and must never signal or adopt processes. The host calls it
// when the daemon starts; it may run beside attempts, since the host
// records an execution before it launches one.
type StateSweeper interface {
	SweepState(context.Context, ExecutionKnownFunc) (StateSweepReport, error)
}

// ExecutionKnownFunc reports which of ids the host's coordination state
// holds: an ID the map leaves out (or maps to false) is unknown. It takes
// at most MaxKnownBatch IDs a call; KnownExecutions splits a longer list.
type ExecutionKnownFunc func(ctx context.Context, ids []domain.ID) (map[domain.ID]bool, error)

// MaxKnownBatch bounds the IDs one ExecutionKnownFunc call asks about.
const MaxKnownBatch = 256

// KnownExecutions asks known about ids in batches of MaxKnownBatch and
// merges the answers.
func KnownExecutions(ctx context.Context, known ExecutionKnownFunc, ids []domain.ID) (map[domain.ID]bool, error) {
	out := map[domain.ID]bool{}
	for start := 0; start < len(ids); start += MaxKnownBatch {
		batch := ids[start:min(start+MaxKnownBatch, len(ids))]
		got, err := known(ctx, batch)
		if err != nil {
			return nil, err
		}
		for _, id := range batch {
			if got[id] {
				out[id] = true
			}
		}
	}
	return out, nil
}

// StateSweepReport is what one SweepState did: the executions whose state
// it released, and the state it kept although known left it out or it
// could not ask (Kept: in_use, a process still runs; unmapped, it names no
// execution the executor can read; remove_failed).
type StateSweepReport struct {
	Removed []domain.ID
	Kept    []StateKept
}

// StateKept is state a sweep kept: its execution when known, the
// executor's own reference to it (a path) and why.
type StateKept struct {
	Execution domain.ID
	Ref, Kept string
}

// StopExecutor is optional trusted host cleanup for a fenced attempt (for
// example after operator cancel, a deadline, ErrNotAdoptable or a failed
// observation). Stop terminates any verified live part of the execution at
// that lease epoch and returns nil only once nothing of it can still run, so
// the host may confirm physical exclusion. A newer adopting epoch must make
// it fail. Without it the host cannot prove a stop and replacement stays
// blocked. Promoted from the daemon's private interface in 07-01; shell and
// claude-code implement it.
type StopExecutor interface {
	Stop(ctx context.Context, execution domain.ID, epoch uint64) error
}

// AttachExecutor is optional. Attach returns an interactive command an
// operator runs locally to take over a Work's executor-private continuity
// (for example an agent conversation), for Work the operator holds with no
// attempt running. It carries no environment: the operator's own shell
// supplies it. ErrNothingToAttach means the Work has nothing to attach to
// yet; an executor without this interface does not support attach. Derived
// from the operator attach control (03-05) in 07-01.
type AttachExecutor interface {
	Attach(context.Context, domain.ID) (AttachSpec, error)
}

// AttachSpec is an attach command: argv and an optional working directory.
type AttachSpec struct {
	Argv []string
	Dir  string
}

// ContainerAttachExecutor is optional, for an executor whose Work ran in a
// container: its Attach returns `open-conduit container attach <work>`, and
// ContainerAttach is what that command runs inside a new container of the
// binding, with the Work's home and workspace, so nothing the agent wrote is
// ever read or run on the host. ErrNothingToAttach applies as in Attach.
type ContainerAttachExecutor interface {
	ContainerAttach(ctx context.Context, r ContainerAttachRequest) (ContainerAttachSpec, error)
}

// ContainerAttachRequest is the Work to attach to, its binding's config and
// secrets as a launch would get them, and the Work's container home.
type ContainerAttachRequest struct {
	Work    domain.Work
	Config  domain.Payload
	Secrets map[string]string
	Home    string
}

// ContainerAttachSpec is an interactive launch for the attach container:
// the needs and launch (Dir is the workspace) a ContainerBroker plans.
type ContainerAttachSpec struct {
	Needs  SandboxNeeds
	Launch SandboxLaunch
}

// VersionProber is optional, for an executor whose launches run a program
// that may be missing where they run: VersionProbe is the command that
// shows it is there and which version it is (`claude --version`) for a
// binding config, with the variables it runs with in a container, or no
// argv for none. The host gives it to the doctor check of the binding's
// container provider, which runs it in the binding's image, so a binding
// that runs in a container is checked where it runs, not on the host. It
// runs with no network, mounts or secrets, and its first line of output is
// what doctor shows.
type VersionProber interface {
	VersionProbe(config json.RawMessage) (argv, env []string)
}

// SessionKeeper is optional, for an executor whose session is in files
// under the Work's container home (ExecutionContext.ContainerHome).
// SessionPaths names them: files or directories, slash-separated and
// relative to the home (ValidSessionPath). The host saves them as each
// container segment ends and puts them back in a home that lacks them, so
// a session resumes on a host with an empty disk. They should hold what
// resuming needs and nothing else: never a credential, a cache or anything
// the executor can make again. A home whose executor names none is kept
// only on its host.
type SessionKeeper interface {
	SessionPaths() []string
}

// ValidSessionPath reports whether p may be one of a SessionKeeper's
// paths: relative, clean, and beneath the home rather than the home itself.
func ValidSessionPath(p string) bool {
	return p != "." && p == path.Clean(p) && filepath.IsLocal(filepath.FromSlash(p)) && !strings.Contains(p, "\\")
}

// LaunchNeeder is optional, for an executor that can tell from a binding
// config alone some of what every confined launch of it needs: the hosts it
// reaches (its model's API) and the paths it writes or reads: beneath
// {workspace} (the launch's working directory) or {run}, or absolute. The
// Work's home, which is HOME in a container, is always granted, so it is
// left out; a ~ path is ignored, since ~ in a grant is the daemon's own
// home on the host, which the executor never writes in a container.
// Config check compares them with
// a binding's container grant (ContainerShortfall) and has its sandbox's
// provider do so (SandboxShortfaller), so a binding whose
// grant could never satisfy its executor is refused at validate rather than
// at its first launch with sandbox_denied. It reports only what holds for
// every launch, and nothing for a config it can't read: a need it leaves
// out is still checked at launch.
type LaunchNeeder interface {
	LaunchNeeds(config json.RawMessage) SandboxNeeds
}

// PassedEnvLaunchNeeder is optional, for a LaunchNeeder whose needs can turn on
// a variable of the daemon's that the binding's pass_env names, such as one
// that moves its model's API to another host. passEnv are those names. Config
// check can't see their values, which only a launch has, so a need that one of
// them could change doesn't hold for every launch and is left out.
type PassedEnvLaunchNeeder interface {
	LaunchNeeder
	LaunchNeedsPassing(config json.RawMessage, passEnv []string) SandboxNeeds
}

// LaunchNeedsOf asks n what every confined launch of a binding config needs,
// with the names in the binding's pass_env when n goes by them.
func LaunchNeedsOf(n LaunchNeeder, config json.RawMessage, passEnv []string) SandboxNeeds {
	if p, ok := n.(PassedEnvLaunchNeeder); ok {
		return p.LaunchNeedsPassing(config, passEnv)
	}
	return n.LaunchNeeds(config)
}

// InteractiveLauncher is optional. InteractiveLaunch returns the command
// that starts an interactive session of the executor's own CLI on a
// playbook in the operator's terminal, outside any Work (`init --with`
// starts the setup playbook this way). The host decides everything with
// authority (the playbook, the commands the session may run without asking,
// the working directory and the environment); the executor only expresses
// them in its CLI's terms. It never sees the operator's environment: it
// names only the variables to add, and the host refuses a launch that would
// set one the host decides (the toolbelt credentials, the config path). LaunchNames are other names an operator
// may give the executor where it picks one to launch (`init --with claude`
// for claude-code); nil for none.
type InteractiveLauncher interface {
	InteractiveLaunch(context.Context, InteractiveLaunchRequest) (InteractiveLaunchSpec, error)
	LaunchNames() []string
}

// InteractiveLaunchRequest is what the host asks an interactive session to
// start on.
type InteractiveLaunchRequest struct {
	// Playbook is the playbook's text, as a playbook skill is written
	// (frontmatter and all), and Name is its name.
	Playbook string
	Name     string
	// Summary is a line describing the playbook.
	Summary string
	// Allow are the command prefixes the session may run without asking
	// (for example "open-conduit config"); every other command is the
	// CLI's own default, normally asking the operator. An executor whose CLI
	// has no such list leaves them to ask.
	Allow []string
	// Dir is the session's working directory.
	Dir string
	// FilesDir is a host directory the executor may create and write the
	// files its launch needs into (a plugin, a prompt file); it may not
	// exist yet, and what was in it may be replaced.
	FilesDir string
	// Program is the operator's choice of the CLI to run, "" for the
	// executor's default.
	Program string
}

// InteractiveLaunchSpec is the command to exec: argv, its working
// directory ("" for the request's) and the variables to add to the
// environment the host gives the session.
type InteractiveLaunchSpec struct {
	Argv   []string
	Dir    string
	SetEnv map[string]string
}

// ErrNothingToAttach is the definitive "nothing to attach to yet" answer of
// Attach.
var ErrNothingToAttach = errors.New("nothing to attach to")

func ValidateBinding(b domain.Binding, e Executor) error {
	c, r := e.Capabilities(), b.Requires
	valid := func(s string) bool {
		return s == ToolbeltNone || s == ToolbeltCLI || s == ToolbeltMCP || s == ToolbeltSDK
	}
	if !valid(c.Toolbelt) || (r.Toolbelt != "" && !valid(r.Toolbelt)) {
		return fmt.Errorf("%w: toolbelt transport", ErrInvalid)
	}
	if c.Interrupt {
		if _, ok := e.(InterruptExecutor); !ok {
			return fmt.Errorf("%w: interrupt implementation", ErrInvalid)
		}
	}
	if c.Inject {
		if _, ok := e.(InjectExecutor); !ok {
			return fmt.Errorf("%w: inject implementation", ErrInvalid)
		}
	}
	if c.Resume {
		if _, ok := e.(ResumeExecutor); !ok {
			return fmt.Errorf("%w: resume implementation", ErrInvalid)
		}
	}
	if c.OnDemand && (!c.Resume || !c.Workspace || c.Toolbelt == "" || c.Toolbelt == ToolbeltNone) {
		// Without a toolbelt a run can't ask, and without the others there is
		// nothing to start again in what it asked for.
		return fmt.Errorf("%w: on demand needs a toolbelt, resume and workspace", ErrInvalid)
	}
	if r.Interrupt && !c.Interrupt || r.Inject && !c.Inject || r.Resume && !c.Resume || r.Workspace && !c.Workspace || r.Toolbelt != "" && r.Toolbelt != c.Toolbelt {
		return fmt.Errorf("%w: binding %s", ErrUnsupported, b.Name)
	}
	return nil
}

// MergeInputs is inputs with those of taken it doesn't have, in the order
// they occurred: what an executor shows a conversation it starts afresh in
// place of one whose turn failed. taken are the inputs that turn had taken in
// (Result.ConsumedInputs), which core presents to no later attempt.
func MergeInputs(inputs, taken []domain.Event) []domain.Event {
	out := slices.Clone(inputs)
	for _, ev := range taken {
		if !slices.ContainsFunc(out, func(have domain.Event) bool { return have.ID == ev.ID }) {
			out = append(out, ev)
		}
	}
	if len(out) > len(inputs) {
		slices.SortStableFunc(out, func(a, b domain.Event) int { return a.OccurredAt.Compare(b.OccurredAt) })
	}
	return out
}

func ValidateResult(r Result) error {
	switch r.Outcome.Kind {
	case domain.OutcomeCompleted, domain.OutcomeFailed, domain.OutcomeWaiting, domain.OutcomeHandoff:
	default:
		return fmt.Errorf("%w: outcome", ErrInvalid)
	}
	if r.RetryHint != nil && r.Outcome.Kind != domain.OutcomeFailed {
		return fmt.Errorf("%w: retry hint on a non-failed outcome", ErrInvalid)
	}
	if r.Permanent && r.Outcome.Kind != domain.OutcomeFailed {
		return fmt.Errorf("%w: permanent on a non-failed outcome", ErrInvalid)
	}
	if r.Permanent && r.RetryHint != nil {
		return fmt.Errorf("%w: a permanent failure with a retry hint", ErrInvalid)
	}
	if r.Limit != nil && (r.Outcome.Kind != domain.OutcomeFailed || r.Permanent) {
		return fmt.Errorf("%w: a usage limit on an outcome that isn't a failure to try again", ErrInvalid)
	}
	if r.Limit != nil && (len(r.Limit.Class) > MaxAccountField || !plainText(r.Limit.Class)) {
		return fmt.Errorf("%w: usage limit class", ErrInvalid)
	}
	if r.Outage != nil && (r.Outcome.Kind != domain.OutcomeFailed || r.Permanent || r.Limit != nil) {
		return fmt.Errorf("%w: an outage on an outcome that isn't a failure to try again", ErrInvalid)
	}
	if r.Outage != nil && !shownText(r.Outage.Service) {
		return fmt.Errorf("%w: outage service", ErrInvalid)
	}
	seen := map[domain.ID]bool{}
	for _, id := range r.ConsumedInputs {
		if id == "" || seen[id] {
			return fmt.Errorf("%w: consumed inputs", ErrInvalid)
		}
		seen[id] = true
	}
	if r.Usage.Cost != nil && (math.IsNaN(*r.Usage.Cost) || math.IsInf(*r.Usage.Cost, 0) || *r.Usage.Cost < 0 || r.Usage.Currency == "") {
		return fmt.Errorf("%w: cost", ErrInvalid)
	}
	if slices.Contains(ReservedUnits, strings.ToLower(r.Usage.Currency)) {
		return fmt.Errorf("%w: currency names a unit core counts", ErrInvalid)
	}
	if !validUnits(r.Usage.Units) {
		return fmt.Errorf("%w: usage units", ErrInvalid)
	}
	if !validAttribution(r.Usage.Attribution) {
		return fmt.Errorf("%w: usage attribution", ErrInvalid)
	}
	return nil
}

// IntakeExecutor is optional, for an executor that takes injected input.
// TakenIn answers which injected Events the running attempt has taken in so
// far, on the same evidence as Result.ConsumedInputs. Core asks as the attempt
// declares a wait or an outcome, before it records the declaration, so what is
// answered was taken in while the attempt could still act on it. Input the
// answer leaves out, and all input when the executor doesn't implement this,
// can't answer or fails, stays pending when the attempt ends even if its
// result says it was consumed: it wakes the wait or starts the next attempt.
//
// The attempt is inside its declaring toolbelt call while this runs, so
// TakenIn must not wait for the attempt. An execution this instance does not
// hold has taken nothing in.
type IntakeExecutor interface {
	TakenIn(ctx context.Context, execution domain.ID) ([]domain.ID, error)
}

// LiveExecutor is optional. Live returns what a running execution has
// written so far, in the same order and media types as the artifacts its
// result will publish (for example rendered activity, then the raw
// transcript), so an operator can follow an attempt before it ends. Each
// output's Content holds at most its last tail bytes (all of it when tail
// is not positive); Size is the whole output's length. ErrNotLive means no
// segment of the execution is running here: its output is, or will be, in
// its artifacts.
type LiveExecutor interface {
	Live(ctx context.Context, execution domain.ID, tail int64) ([]LiveOutput, error)
}

// LiveOutput is one output of a running execution.
type LiveOutput struct {
	Name, MediaType string
	Size            int64
	Content         []byte
}

// ConversationMediaType is the media type of an output, live or an artifact,
// that says what an agent said and did in the form the web view shows as a
// chat. An executor whose agent's own transcript is in another form publishes
// this beside it, after it. Without one the view reads the transcript, which it
// can show only if that is in this form too.
//
// It is JSON lines, each a line of the conversation and final once written:
//
//	{"type":"system","subtype":"init","model":M}
//	{"type":"assistant","message":{"content":[{"type":"text","text":T}]}}
//	{"type":"assistant","message":{"content":[{"type":"thinking","thinking":T}]}}
//	{"type":"assistant","message":{"content":[{"type":"tool_use","id":ID,"name":N,"input":{…}}]}}
//	{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":ID,"content":T,"is_error":false}]}}
//	{"type":"result","subtype":"success"}
//
// A user line with text is something the agent was told. A tool of an MCP server
// is named mcp__<server>__<tool>. Another subtype of result is a word for how a
// turn failed, with the reason in "result". Any line may have a "timestamp"
// (RFC 3339), and one about an agent that a call started names the call in
// "parent_tool_use_id". A reader skips what it doesn't know.
const ConversationMediaType = "application/vnd.open-conduit.conversation+jsonl"

// ErrNotLive is the definitive "not running here" answer of Live.
var ErrNotLive = errors.New("execution is not running")

// ContinuityExecutor is optional, for an executor that keeps something of
// its own for a Work between attempts (a conversation, a session, a
// checkpoint) that an operator may need to see, or to be rid of. Core never
// reads it or gives it a meaning.
//
// Continuity returns what is kept for the Work, as outputs a person can
// read, each output's Content at most its last tail bytes (all of it when
// tail is not positive) and Size its whole length. ErrNoContinuity means
// nothing is kept.
//
// ClearContinuity discards it, so the Work's next attempt starts as its
// first did; clearing nothing succeeds. It fails with storage.ErrConflict
// while an attempt of the Work is running here, and an attempt running
// anywhere else must not bring back what was cleared.
type ContinuityExecutor interface {
	Continuity(ctx context.Context, work domain.ID, tail int64) ([]LiveOutput, error)
	ClearContinuity(ctx context.Context, work domain.ID) error
}

// ErrNoContinuity is the definitive "nothing is kept for this Work" answer
// of Continuity.
var ErrNoContinuity = errors.New("the executor keeps nothing for this work")
