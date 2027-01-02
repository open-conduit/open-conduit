package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

const attemptNamespace = "core.scheduler.attempts"

var ErrCapacity = errors.New("execution capacity exhausted")

// GlobalPool names the capacity pool GlobalLimit bounds in a CapacityError
// and in PoolUsage.
const GlobalPool = "global"

// CapacityError says which limit holds a start back. It matches ErrCapacity.
type CapacityError struct {
	// Pool is GlobalPool, a PoolLimits name, or "scope" for a scope limit
	// (Scope then names the scope).
	Pool         string
	Scope        domain.ID
	Running, Max int
	// FinishingSlots is how many more than Max a scope lets run when the
	// rest are finishing turns (SchedulerOptions.FinishingSlots). Finishing
	// says the start held back is one, so it was refused by the two together.
	FinishingSlots int
	Finishing      bool
}

// Limit is how many running attempts refuse this start.
func (e *CapacityError) Limit() int {
	if e.Finishing {
		return e.Max + e.FinishingSlots
	}
	return e.Max
}

func (e *CapacityError) Error() string {
	name := e.Pool
	if e.Scope != "" {
		name += " " + string(e.Scope)
	}
	return fmt.Sprintf("%s: %s limit %d reached (%d running)", ErrCapacity, name, e.Limit(), e.Running)
}
func (e *CapacityError) Is(target error) bool { return target == ErrCapacity }

var ErrResourceHeld = errors.New("previous attempt resource exclusion unresolved")

// ResourceHeldError is ErrResourceHeld naming the finished attempt whose
// unconfirmed stop holds the Work.
type ResourceHeldError struct{ ExecutionID domain.ID }

func (e *ResourceHeldError) Error() string {
	return fmt.Sprintf("%s: held by %s", ErrResourceHeld, e.ExecutionID)
}
func (e *ResourceHeldError) Is(target error) bool { return target == ErrResourceHeld }

var ErrExecutorCall = errors.New("executor operation failed")

// ErrExecutorCapacity is a launch the executor's extension refused as at its
// request limit: nothing ran, and the Work is held without spending a retry.
var ErrExecutorCapacity = errors.New("executor at capacity")
var ErrSecretUnavailable = errors.New("execution secrets unavailable")

// ErrNoToolbelt is a start refused because the attempt's binding requires a
// toolbelt and the host has none to give it (Options.NoToolbelt). A run
// without one can report nothing and declare no outcome, so nothing is
// claimed or charged: the Work stays ready until a host that has one starts it.
var ErrNoToolbelt = errors.New("no toolbelt for a binding that requires one")

// ErrExtensionNotRunning is a start refused because its launch takes something
// from an extension that isn't running now (Options.NotRunning). That says
// nothing about the Work, so nothing is claimed or charged: the Work stays
// ready until the extension runs.
var ErrExtensionNotRunning = errors.New("an extension the launch needs isn't running")

// NotRunningError is ErrExtensionNotRunning with what the Work waits for, in
// words safe to show an operator.
type NotRunningError struct{ Waiting string }

func (e *NotRunningError) Error() string {
	return ErrExtensionNotRunning.Error() + ": " + e.Waiting
}
func (e *NotRunningError) Is(target error) bool { return target == ErrExtensionNotRunning }

// ErrEnvironmentUnavailable is an extension's run environment layer that
// could not be had (Options.Environment).
var ErrEnvironmentUnavailable = errors.New("run environment unavailable")
var ErrResourceUnavailable = errors.New("execution resource provider unavailable")

// ErrIsolationRequired is a launch or recovery refused because the
// attempt's scope requires isolation (Options.Isolation) and neither a
// sandbox nor a container confines it.
var ErrIsolationRequired = errors.New("isolation required: the binding runs in neither a sandbox nor a container")

type SchedulerOptions struct {
	Owner               string
	LeaseDuration       time.Duration
	Generation          string
	Executors           map[string]extension.Executor
	HistoricalExecutors map[string]map[string]extension.Executor
	// GlobalLimit bounds running attempts whose executor has no pool in
	// ExecutorPools (default 4).
	GlobalLimit int
	// ExecutorPools gives an executor registration its own capacity pool,
	// bounded by PoolLimits[pool] (zero or absent: unbounded) instead of
	// GlobalLimit, so one kind of work cannot starve another (#13).
	ExecutorPools map[string]string
	PoolLimits    map[string]int
	ScopeLimits   map[domain.ID]int
	// FinishingSlots is how many attempts beyond its ScopeLimits entry a
	// scope lets run when the start is a finishing turn (finishing.go). A
	// scope without an entry has none. GlobalLimit and PoolLimits hold for
	// finishing turns as for any other.
	FinishingSlots map[domain.ID]int
	// AdmissionLimits caps the open Work each scope (with its descendants)
	// has admitted (#706, admission.go); none means no cap.
	AdmissionLimits map[domain.ID]int
	// StartFirst names the Work a host starts before the rest, in order
	// (StartOrderInTx); none means the longest waiting starts first.
	StartFirst []StartFirst
	// FinishFirst names the scopes that, with their descendants, finish
	// what they have started before they start new Work (finishfirst.go).
	FinishFirst map[domain.ID]bool
	// Pause is called between the pieces of housekeeping (SweepRetention,
	// CollectArtifacts), with no transaction open, so a host can give way
	// to other writers. Its error ends the housekeeping. Nil doesn't pause.
	Pause                func(context.Context) error
	Retry                RetryPolicy
	CausalLimits         CausalLimits
	AutoContinueHandoff  bool
	ControlErrorFallback map[string]string
	// Timeout is one turn's time limit when the binding sets none
	// (default an hour). It limits each segment, not the attempt (#564).
	Timeout        time.Duration
	AuthorizeAlias func(context.Context, AliasAuthorization) error
	// AliasFilter evaluates a subscription's opaque Filter with the filter its
	// namespace's extension declared (Toolbelt.DependencyFilter). Its answer
	// is pure and it runs inside coordination transactions. An error is no
	// answer: the subscription stops before that Event and asks again on a
	// later pass (ErrDependencyFilterUnavailable). A subscription with a
	// filter and no AliasFilter never matches.
	AliasFilter func(namespace string, filter domain.Payload, e domain.Event) (bool, error)
	// EventArchive holds Events retired from the live log. A dependency
	// catches up from it, read outside any transaction, so an already-met
	// state still counts after its Event has left the live log.
	EventArchive storage.EventArchive
	// Erasing is what the host does of a Work's erasure (Scheduler.Erase).
	Erasing ErasureHost
	// Toolbelt issues a fresh per-epoch credential after claim/recovery/resume
	// for executors advertising a toolbelt transport other than none.
	Toolbelt *Toolbelt
	// ToolbeltEndpoints serves the execution its own toolbelt endpoint and
	// writes the attempt's fresh token into a token directory there, after
	// every claim, recovery and resume. It returns the endpoint and token
	// file the executor receives. It is required whenever Toolbelt is set:
	// the management socket refuses execution tokens, so there is no shared
	// endpoint to fall back to.
	ToolbeltEndpoints func(ctx context.Context, execution domain.ID, token string) (endpoint, tokenFile string, err error)
	// ToolbeltDir is the directory holding the `os` binary, passed to
	// every attempt with a toolbelt token (ExecutionContext.ToolbeltDir).
	ToolbeltDir string
	// NoToolbelt says why the host can't give an attempt the toolbelt its
	// binding requires, or "" when it can or the binding requires none. A
	// start it gives a reason for is refused (ErrNoToolbelt) before its Work
	// is claimed; a recovery adopts what is already running whatever it says.
	// Nil refuses nothing.
	NoToolbelt func(AttemptState) string
	// NotRunning says which extensions launching an attempt needs and the host
	// isn't running now, or "" when it runs them all. A start it names any for
	// is refused (ErrExtensionNotRunning) before its Work is claimed, and so is
	// the relaunch of an attempt that had started nothing; a recovery that
	// adopts a run is never asked about. Nil refuses nothing.
	NotRunning func(context.Context, AttemptState) string
	// PlaybookDir is the host's playbook directory, passed to every attempt
	// (ExecutionContext.PlaybookDir).
	PlaybookDir string
	// LookupEnv reads the host's environment for the variables a binding's
	// pass_env names (ExecutionContext.HostEnv); os.LookupEnv when nil.
	LookupEnv func(string) (string, bool)
	// Secrets resolves only the attempt's binding-selected secrets immediately
	// before Run/Recover/Resume, outside coordination transactions. Values are
	// never persisted; failure blocks this attempt with a safe diagnostic, but
	// for a MissingSecretError, which holds the Work until it is stored. As
	// for every hook asked before Recover but Isolation, a failure there leaves
	// the run to be recovered again (ErrAdoptionPending).
	Secrets func(context.Context, AttemptState) (map[string]string, error)
	// Served is the record of secret values the toolbelt served each
	// execution (ToolbeltOptions.Served). When set, every attempt's result
	// is scrubbed of its execution's values (with Artifacts) before it is
	// recorded.
	Served *ServedSecrets
	// Environment gathers the run environment layer the extensions of the
	// attempt's scope contribute (extension.RunEnvironment) before Run and
	// Resume, outside coordination transactions; a recovery adopts a
	// process that already has its environment. Values are never persisted;
	// a failure fails the attempt before the executor is called. It is asked
	// after ToolbeltEndpoints, whose directory for the execution is where the
	// host writes the files a layer carries.
	Environment func(context.Context, AttemptState) (map[string]string, error)
	// Resources binds the attempt's optional resource provider immediately
	// before Run/Recover/Resume, outside coordination transactions. A nil
	// broker means the binding declares no resource. Core never inspects it.
	Resources func(context.Context, AttemptState) (extension.ResourceBroker, error)
	// Sandbox binds the attempt's optional process sandbox (B09) after
	// Resources, outside coordination transactions. It returns the broker
	// (nil: the binding declares none) and the resource broker the executor
	// gets in place of the one it was given. pin records a plan with the
	// attempt's open segment, fenced by the lease, before the plan reaches
	// the executor. Core never inspects either broker.
	Sandbox func(ctx context.Context, state AttemptState, resources extension.ResourceBroker, pin func(extension.SandboxPlan) error) (extension.SandboxBroker, extension.ResourceBroker, error)
	// Container binds the attempt's optional container after Resources,
	// as Sandbox does (a binding declares one or the other). env is the
	// run's environment layer (Environment), nil when recovering, for
	// what the binding runs on the run's behalf before it starts. pin
	// records a container with the open segment, fenced by the lease,
	// before its argv reaches the executor. Core never inspects the
	// binding.
	Container func(ctx context.Context, state AttemptState, resources extension.ResourceBroker, env map[string]string, pin func(extension.ContainerPin) error) (ContainerBinding, error)
	// Isolation names the scope whose authorization requires the
	// attempt's scope to run confined, in the current generation, or ""
	// when none does. It is asked after Sandbox and Container have bound,
	// for an executor that runs processes (domain.Capabilities.NoProcess
	// false), whenever neither bound a broker. A name or an error fails the
	// launch closed (ErrIsolationRequired) before the executor is called: a
	// recovery is then not adopted, and the host stops what it left. Nil
	// requires nothing.
	Isolation func(context.Context, AttemptState) (domain.ID, error)
	// Signalled is told, before the host asks an executor to interrupt an
	// execution, so a container's records hold every TERM the host sends.
	Signalled func(ctx context.Context, execution domain.ID, kind string)
	// KeptExecutions is the per-Work retention count shared by every executor
	// (B05 kept_executions, default 20). Artifacts receives content deletion
	// for expired attempts; nil keeps content and still records expiration.
	KeptExecutions int
	// KeptFinished is how long a finished (terminal) Work's attempts keep
	// their content after the Work last changed, whatever KeptExecutions
	// says (kept_finished_days, default 14 days). The records stay.
	KeptFinished time.Duration
	Artifacts    storage.Artifacts
	// WorkKinds are extension-registered lifecycle policies by Work kind
	// (05-01). Kinds without an entry keep the default lifecycle.
	WorkKinds map[string]WorkKindPolicy
	// Budgets are the usage limits admission enforces (#361); none means
	// no limit.
	Budgets []Budget
	// AccountKey is what the IDs of the accounts executors sign in with are
	// made with (extension.AccountRequest.ID), kept by the host so a hold
	// outlives a restart. Without one the scheduler makes its own, and a
	// restart reads as every credential having been replaced.
	AccountKey []byte
	// InContainer reports whether an attempt's binding runs in a container
	// (extension.AccountRequest.Container); nil means none does.
	InContainer func(AttemptState) bool
}

// ContainerBinding is what the Container hook binds to an attempt: the
// broker the executor gets, the resource broker in place of the one it was
// given, and Settle, the host's last word on the segment's result (an
// unrequested TERM makes it interrupted). A nil Broker: no container.
type ContainerBinding struct {
	Broker    extension.ContainerBroker
	Resources extension.ResourceBroker
	Settle    func(extension.Result) extension.Result
	// Home is the Work's container home (ExecutionContext.ContainerHome).
	Home string
	// SaveHome, when set, saves what the Work's session needs from Home
	// once the segment's process has ended, with scrub applied to each
	// file, and returns the content's reference, nil when the home holds
	// none of it. The scheduler records it as the Work's saved home
	// (HomeStateInTx) before the segment's result. On an error the Work
	// is left without one: an older save would resume the session as if
	// this turn hadn't happened.
	SaveHome func(ctx context.Context, scrub func([]byte) []byte) (*domain.ArtifactRef, error)
	// HomeSaved, when set, is told how SaveHome and its record went.
	HomeSaved func(*domain.ArtifactRef, error)
	// Refusal is the provider's ErrNoCapacity refusal of this launch, nil
	// when there was none or a container was launched after all. The host
	// asks it rather than trusting what the executor made of the error.
	Refusal func() *extension.NoCapacityError
}

// WorkKindPolicy is the lifecycle an extension declares for the Work kind it
// creates (05-01, first used by scheduled jobs).
type WorkKindPolicy struct {
	// Standing Work is an objective that outlives its attempts: a completed
	// attempt leaves it ready and idle (it waits quietly for its next input,
	// as handed-back Work does) instead of completing it, and a failed attempt
	// arms no automatic retry, because the next routed input is its next
	// attempt. Only cancellation makes standing Work terminal.
	Standing bool
	// RunOnce Work does all its work in one attempt: nothing arrives to
	// continue a turn it hands back, so a handoff outcome settles as
	// completed (with standing, the attempt completes and the Work waits for
	// its next input; otherwise, with no pending input, the Work completes).
	RunOnce bool
	// Trigger optionally selects which pending input triggers an attempt
	// from the acceptance-ordered batch the attempt takes (the attempt still
	// receives the whole batch as RunRequest.Inputs). It must be pure and
	// deterministic; an index outside the batch selects the first input. A
	// wake winner always takes precedence.
	Trigger func(inputs []domain.Event) int
}
type Scheduler struct {
	store   storage.Store
	now     func() time.Time
	router  *Router
	options SchedulerOptions
	// renewals batches lease renewals (Renew).
	renewals renewals
	// erasing is held by the one erasure at a time (Erase), archiving by
	// whatever moves or erases Events, and releasing by the one release of an
	// attempt's content at a time (releaseAttempt).
	erasing, archiving, releasing sync.Mutex
	// endedAttempts is what the archive passes have read of finished attempts
	// (RetirementGuard). archiving guards it.
	endedAttempts endedAttempts
	// subscriptionsIndexed is set once this Scheduler has completed the
	// active subscription index (indexSubscriptions).
	subscriptionsIndexed atomic.Bool
	limits               limitWatch
	accounts             accountCache
	plans                planSweep
}

// Attempt is a claimed attempt. Claim and ClaimRecovery return it before
// its launch (Handle is nil); Launch, Start and Recover return it launched.
type Attempt struct {
	Lease   domain.LeaseRef
	Handle  extension.RunHandle
	Request extension.RunRequest
	pending *pendingLaunch
	claimed AttemptState
}

// pendingLaunch is what a claim leaves for its launch: the attempt state
// the launch binds, its executor and how it is launched.
type pendingLaunch struct {
	state              AttemptState
	executor           extension.Executor
	resume, recovering bool
	relaunch           bool
}

// Launched reports whether the attempt has been launched (it has a handle).
func (a Attempt) Launched() bool { return a.Handle != nil }

// Claimed is the attempt's state as its claim left it, before its launch has
// pinned anything. A recovery's names what the run was pinned to already.
func (a Attempt) Claimed() AttemptState { return a.claimed }

// Relaunch reports whether a claimed recovery launches the attempt afresh
// rather than adopting a process: its launch had started nothing.
func (a Attempt) Relaunch() bool { return a.pending != nil && a.pending.relaunch }

type AttemptState struct {
	ExecutionID, WorkID, ScopeID      domain.ID
	Generation, Executor, LaunchState string
	Binding                           domain.Binding
	// Grants are the binding grants the Work opted into that the binding
	// offered when the attempt started; Binding.Config has them applied.
	Grants               []string `json:",omitempty"`
	Recovery             domain.Payload
	RecoveryRecorded     bool
	Excluded             bool
	Epoch                uint64
	Result               *extension.Result
	Retry                RetryPolicy
	ControlErrorFallback string
	AutoContinueHandoff  bool
	Capabilities         domain.Capabilities
	Deadline             time.Time
	CurrentTriggerID     domain.ID
	CausalTriggerID      domain.ID
	WaitID, WakeEventID  domain.ID
	// RetriedTriggerID is the Event the failed attempt this one retries was
	// for, when that attempt left it for this one: what the executor is told
	// triggered the turn. The attempt's own trigger stays what started it.
	RetriedTriggerID domain.ID `json:",omitempty"`
	// InterruptEventID is the Event whose interrupt fenced the attempt,
	// set when DispatchControl fences it.
	InterruptEventID domain.ID `json:",omitempty"`
	ObservedSequence uint64
	InputEventIDs    []domain.ID
	// StartCharge is what the current claim took for its start.
	StartCharge *StartCharge `json:",omitempty"`
	// NoCapacity is the provider's refusal of this launch for capacity,
	// until its claim is returned (holdForCapacity). CapacityRefusals is
	// how many launches in a row were refused, for the backoff, and
	// CapacityRetryAt when the last of them was to be tried again.
	NoCapacity       *extension.NoCapacityError `json:",omitempty"`
	CapacityRefusals int                        `json:",omitempty"`
	CapacityRetryAt  *time.Time                 `json:",omitempty"`
	// Account is what the current segment signed in with, as its executor
	// told it, nil when it couldn't.
	Account *extension.Account `json:",omitempty"`
	// MetOutage is the service the current launch's resource provider found
	// not answering, or its container provider's engine, nil once what met it
	// goes on without it (outage.go).
	MetOutage *MetOutage `json:",omitempty"`
	// Adoption is why the running attempt, being recovered or lost by its
	// handle, isn't adopted yet, nil once it is. One left on a finished
	// attempt says it ended unadopted.
	Adoption *PendingAdoption `json:",omitempty"`
	// TurnTimeout is the open segment's time limit, pinned when it began:
	// the binding's timeout_seconds, else the runtime default. Deadline is
	// the segment's start plus it; recovery keeps both.
	TurnTimeout time.Duration `json:",omitempty"`
	Declaration *ToolbeltDeclaration
	// Origin is whose the attempt's outcome is, recorded as it is decided. It
	// is nil until the attempt ends, and on one that ended before origins
	// were recorded.
	Origin *OutcomeOrigin `json:",omitempty"`
	// Segments are the attempt's active stretches, the time it held a lease:
	// the first start (with the waking event's ID when a wake started it),
	// each resume after a wake, each recovery by a new owner (no gap:
	// recovery keeps the segment's deadline), each ended by a park. The last stays open while the attempt runs and ends
	// when the execution finishes. Only the last MaxSegments are kept; DroppedActive
	// is the active time of the ones dropped, DroppedSegments their count.
	Segments        []Segment     `json:",omitempty"`
	DroppedSegments int           `json:",omitempty"`
	DroppedActive   time.Duration `json:",omitempty"`
	// Attaches are the containers operators attached to the attempt's
	// session in after it ended (open-conduit container attach), each
	// pinned as a segment's container is. Only the last MaxAttaches are kept.
	Attaches []extension.ContainerPin `json:",omitempty"`
	// Losses are what the attempt left in a resource whose site has since
	// gone (extension.ResourceLoss). Only the last MaxLosses are kept.
	Losses []WorkspaceLoss `json:",omitempty"`
	// Served are the resource providers the host gave the attempt at a
	// site, so only they can say what was lost there. Only the last
	// MaxLosses are kept.
	Served []SiteProvider `json:",omitempty"`
	// EarlierUsage sums the usage of the segments before the current one.
	// Result holds only the latest segment's result, so a resume, or a
	// timeout replacing a parked result, moves its usage here; Usage reports the two together as the attempt's usage.
	EarlierUsage *extension.Usage `json:",omitempty"`
	// Charged is the attempt's usage in named units already staged for the
	// budget ledgers (stageUsageInTx), so each amount is charged once.
	Charged map[string]float64 `json:",omitempty"`
	// UsageRecorded is the attempt's usage already published in usage
	// records, by unit, and UsageRecords how many (recordUsageInTx).
	UsageRecorded map[string]float64 `json:",omitempty"`
	UsageRecords  int                `json:",omitempty"`
	// landedAt is when the result being written landed, for its usage
	// record. It is not stored.
	landedAt time.Time
	// StoppedTurnRecorded says the attempt ended while its turn ran and
	// the stopped turn's result has since been recorded (RecordStopped):
	// its last segment's artifacts are final.
	StoppedTurnRecorded bool `json:",omitempty"`
}

// OutcomeOrigin says whose an attempt's outcome is. Nothing in the outcome
// does: an agent may declare any summary, schema and code, the host's own
// included.
type OutcomeOrigin struct {
	// HostSaid says the host failed the attempt itself and the summary is
	// its own. Any other is what the attempt's agent, or the executor that
	// ran it, reported.
	HostSaid bool `json:",omitempty"`
	// AgentData says the data is what the agent declared (declare_outcome),
	// so the code in it is the agent's word.
	AgentData bool `json:",omitempty"`
}

// byHost is the origin of a failure the host records itself.
var byHost = OutcomeOrigin{HostSaid: true}

// Usage is the attempt's usage across all its segments.
func (state AttemptState) Usage() extension.Usage {
	var u extension.Usage
	if state.EarlierUsage != nil {
		u = *state.EarlierUsage
	}
	if state.Result != nil {
		u = addUsage(u, state.Result.Usage)
	}
	return u
}

// clone is a copy of state that shares nothing carryUsage, beginSegment
// or endSegment change in place, so a transaction that may run again can
// start each run from the same state.
func (state AttemptState) clone() AttemptState {
	state.Segments = slices.Clone(state.Segments)
	state.InputEventIDs = slices.Clone(state.InputEventIDs)
	state.Charged = maps.Clone(state.Charged)
	state.UsageRecorded = maps.Clone(state.UsageRecorded)
	if state.Result != nil {
		r := *state.Result
		state.Result = &r
	}
	if state.EarlierUsage != nil {
		u := *state.EarlierUsage
		state.EarlierUsage = &u
	}
	return state
}

// carryUsage moves the finished segment's usage into EarlierUsage, so the
// resumed segment's result adds to it rather than replacing it.
func (state *AttemptState) carryUsage() {
	if state.Result == nil {
		return
	}
	u := state.Usage()
	if !usageEmpty(u) {
		state.EarlierUsage = &u
	}
	state.Result.Usage = extension.Usage{}
}

// addUsage sums two measurements. A count either side lacks is the other
// side's; costs in different currencies cannot be summed, so their sum is
// unknown.
func addUsage(a, b extension.Usage) extension.Usage {
	count := func(x, y *uint64) *uint64 {
		if x == nil {
			return y
		}
		if y == nil {
			return x
		}
		n := *x + *y
		return &n
	}
	out := extension.Usage{InputTokens: count(a.InputTokens, b.InputTokens), OutputTokens: count(a.OutputTokens, b.OutputTokens), CachedTokens: count(a.CachedTokens, b.CachedTokens)}
	switch {
	case a.Cost == nil:
		out.Cost, out.Currency = b.Cost, b.Currency
	case b.Cost == nil:
		out.Cost, out.Currency = a.Cost, a.Currency
	case a.Currency == b.Currency:
		c := *a.Cost + *b.Cost
		out.Cost, out.Currency = &c, a.Currency
	}
	if len(a.Attribution)+len(b.Attribution) > 0 {
		out.Attribution = maps.Clone(a.Attribution)
		if out.Attribution == nil {
			out.Attribution = map[string]string{}
		}
		maps.Copy(out.Attribution, b.Attribution)
	}
	if len(a.Units)+len(b.Units) > 0 {
		out.Units = map[string]float64{}
		for k, v := range a.Units {
			out.Units[k] += v
		}
		for k, v := range b.Units {
			out.Units[k] += v
		}
	}
	return out
}

func usageEmpty(u extension.Usage) bool {
	return u.InputTokens == nil && u.OutputTokens == nil && u.CachedTokens == nil && u.Cost == nil && len(u.Units) == 0
}

// MaxSegments bounds the segments an attempt keeps; a standing turn can
// resume hundreds of times.
const MaxSegments = 50

// Segment is one active stretch of an attempt. WakeEventID names the event
// that woke it; Parked says it ended in a park; Recovered says it began
// when a new owner recovered the attempt.
type Segment struct {
	StartedAt   time.Time
	EndedAt     *time.Time `json:",omitempty"`
	WakeEventID domain.ID  `json:",omitempty"`
	Parked      bool       `json:",omitempty"`
	Recovered   bool       `json:",omitempty"`
	// Sandbox is the plan the segment's process was launched under, when
	// its binding declared a sandbox (B09). A recovered segment carries the
	// plan of the process it adopted.
	Sandbox *SegmentSandbox `json:",omitempty"`
	// Container is the container the segment's process ran in, when its
	// binding declared one. A recovered segment carries the pin of the
	// container it adopted.
	Container *extension.ContainerPin `json:",omitempty"`
	// Invoke is how far the segment's launch got towards its executor:
	// InvokePending from the claim that began the segment, InvokeCalled
	// from the fenced write just before the executor is called. A segment
	// without it (one written before it was recorded) proves nothing, so
	// recovery adopts it. Isolated says the launch bound a sandbox or a
	// container first, so no process of it can run until one is pinned
	// (Sandbox, Container).
	Invoke   string `json:",omitempty"`
	Isolated bool   `json:",omitempty"`
	// Unmetered says the segment's time is not charged to budgets: its
	// launch was refused for capacity, so its start was refunded too.
	Unmetered bool `json:",omitempty"`
	// Relaunched says a new owner recovered the attempt while its launch
	// had started nothing, and launched it afresh (Recovered is set too).
	Relaunched bool `json:",omitempty"`
	// Artifacts are the ones the segment's turn published: its result's, a
	// park's or the attempt's final one (#592). The execution keeps them
	// all (domain.Execution.AllArtifacts); this names the turn of each.
	Artifacts []domain.ArtifactRef `json:",omitempty"`
	// OutputError says what the segment's turn wrote that Artifacts leaves
	// out, and why (extension.Result.OutputError).
	OutputError string `json:",omitempty"`
	// Launch is the segment's launch, phase by phase, as it went: each
	// phase is recorded as it begins and again as it ends.
	Launch []LaunchPhase `json:",omitempty"`
	// ArtifactsPending is history's, never stored: the segment has ended
	// but its turn's artifacts may still be recorded, because the run
	// ended while the turn ran and its stop is not yet confirmed. Without
	// it, an ended segment's artifacts are final.
	ArtifactsPending bool `json:"-"`
}

// A segment's Invoke: its launch hasn't called its executor yet, or has.
const (
	InvokePending = "pending"
	InvokeCalled  = "called"
)

// MaxLaunchPhases bounds the phases a segment's launch records.
const MaxLaunchPhases = 32

// LaunchPhase is one step of a segment's launch: the toolbelt, secrets,
// the run environment, a resource (a workspace), the sandbox or container
// and its plan, creation and pin, and the executor's own launch. A phase
// still running has no EndedAt; Outcome is "ok", "failed" or "cancelled".
// With Step, it is a part of the phase Name, in the words of what ran it
// (extension.ResourceRequest.Step).
type LaunchPhase struct {
	Name      string
	Step      string `json:",omitempty"`
	StartedAt time.Time
	EndedAt   *time.Time `json:",omitempty"`
	Outcome   string     `json:",omitempty"`
}

// Duration is how long the phase took, or has taken by now.
func (p LaunchPhase) Duration(now time.Time) time.Duration {
	end := now
	if p.EndedAt != nil {
		end = *p.EndedAt
	}
	if end.Before(p.StartedAt) {
		return 0
	}
	return end.Sub(p.StartedAt)
}

// SegmentSandbox pins a segment's sandbox: the plan's digest, and its
// summary for history.
type SegmentSandbox struct {
	Digest, Summary string
}

// SandboxPin is the sandbox plan the attempt's latest segment was launched
// under, or nil.
func (state AttemptState) SandboxPin() *SegmentSandbox {
	if n := len(state.Segments); n > 0 {
		return state.Segments[n-1].Sandbox
	}
	return nil
}

// AtSite is whether the attempt has, or may have, its resource at a site
// rather than on the host. A container's pin says which
// (extension.ContainerPin.Site). A launch makes the resource first and pins
// its container last, so an attempt cut off between the two has no pin: one
// whose provider was given a site (Served) may have made something there.
func (state AttemptState) AtSite() bool {
	pinned := false
	for _, g := range state.Segments {
		if g.Container == nil {
			continue
		}
		if g.Container.Site != "" {
			return true
		}
		pinned = true
	}
	return !pinned && len(state.Served) > 0
}

// ContainerPin is the container the attempt's latest segment was launched
// in, or nil.
func (state AttemptState) ContainerPin() *extension.ContainerPin {
	if n := len(state.Segments); n > 0 {
		return state.Segments[n-1].Container
	}
	return nil
}

// meteredActive is the attempt's active time in seconds as budgets count it:
// its ended segments, the last ended at the execution's finish once it is
// terminal, as history counts them, without any that are Unmetered. A
// recovery splits a segment with no gap or overlap, so time across it counts
// once.
func (state AttemptState) meteredActive(x domain.Execution) float64 {
	recorded, _ := segments(state.Segments, x)
	active := state.DroppedActive
	for _, g := range recorded {
		if g.EndedAt != nil && !g.Unmetered && g.EndedAt.After(g.StartedAt) {
			active += g.EndedAt.Sub(g.StartedAt)
		}
	}
	return active.Seconds()
}

// SegmentNumber is the open (or last) segment's number, counting those
// dropped beyond MaxSegments, from 1.
func (state AttemptState) SegmentNumber() int {
	return state.DroppedSegments + len(state.Segments)
}

// endSegment ends the open segment, if any, at end (never before it began).
func (state *AttemptState) endSegment(end time.Time, parked bool) {
	n := len(state.Segments)
	if n == 0 || state.Segments[n-1].EndedAt != nil {
		return
	}
	if end.Before(state.Segments[n-1].StartedAt) {
		end = state.Segments[n-1].StartedAt
	}
	state.Segments[n-1].EndedAt, state.Segments[n-1].Parked = &end, parked
}

// beginSegment appends a segment, dropping the oldest beyond MaxSegments
// into DroppedActive so the active time stays exact.
func (state *AttemptState) beginSegment(g Segment) {
	state.Segments = append(state.Segments, g)
	for len(state.Segments) > MaxSegments {
		if old := state.Segments[0]; old.EndedAt != nil {
			state.DroppedActive += old.EndedAt.Sub(old.StartedAt)
		}
		state.DroppedSegments++
		state.Segments = state.Segments[1:]
	}
}

func attemptState(tx storage.Tx, id domain.ID) (state AttemptState, err error) {
	err = getJSON(tx, attemptNamespace, identity(string(id)), &state)
	normalizePayload(&state.Recovery)
	normalizePayload(&state.Binding.Config)
	if state.Result != nil {
		normalizePayload(&state.Result.Outcome.Data)
	}
	if d := state.Declaration; d != nil {
		if d.Outcome != nil {
			normalizePayload(&d.Outcome.Data)
		}
		if d.Timer != nil {
			normalizePayload(&d.Timer.Event.Data)
		}
	}
	return
}
func normalizePayload(p *domain.Payload) {
	if p.Schema == "" && string(p.Data) == "null" {
		p.Data = nil
	}
}
func putAttemptState(tx storage.Tx, state AttemptState) error {
	if err := stageUsageInTx(tx, &state); err != nil {
		return err
	}
	key := identity(string(state.ExecutionID))
	if err := putJSON(tx, attemptNamespace, key, state); err != nil {
		return err
	}
	// Keep the index of attempts whose resource exclusion is unconfirmed,
	// which held reads instead of every attempt ever made.
	if state.Excluded {
		if err := dropStopFollowupInTx(tx, key); err != nil {
			return err
		}
		return tx.Delete(unexcludedNamespace, key)
	}
	return putJSON(tx, unexcludedNamespace, key, state.ExecutionID)
}

// unexcludedNamespace indexes the attempts whose resource exclusion is not
// confirmed (AttemptState.Excluded false), keyed like attemptNamespace with
// the execution ID as value. indexNamespace's unexcludedReady key records
// that the index is complete: a store written before it existed is indexed
// once by indexUnexcluded, and until then held reads every attempt.
const (
	unexcludedNamespace = "core.scheduler.unexcluded"
	indexNamespace      = "core.scheduler.index"
	unexcludedReady     = "unexcluded"
)

// indexUnexcluded builds the unexcluded index from every attempt state, once.
func indexUnexcluded(tx storage.Tx) error {
	if _, err := tx.Get(indexNamespace, unexcludedReady); err == nil || !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	rows, err := tx.List(attemptNamespace, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var state AttemptState
		if err = json.Unmarshal(row.Value, &state); err != nil {
			return err
		}
		if !state.Excluded && state.ExecutionID != "" {
			if err = putJSON(tx, unexcludedNamespace, row.Key, state.ExecutionID); err != nil {
				return err
			}
		}
	}
	return putJSON(tx, indexNamespace, unexcludedReady, true)
}
func NewScheduler(store storage.Store, now func() time.Time, router *Router, o SchedulerOptions) (*Scheduler, error) {
	if store == nil || now == nil || router == nil || o.Owner == "" || o.Generation == "" || o.GlobalLimit < 0 {
		return nil, storage.ErrInvalid
	}
	if o.Toolbelt != nil && o.ToolbeltEndpoints == nil {
		return nil, storage.ErrInvalid
	}
	if o.Timeout == 0 {
		o.Timeout = time.Hour
	}
	if o.Timeout < 0 || o.Timeout > time.Duration(2147483647)*time.Second {
		return nil, storage.ErrInvalid
	}
	if o.GlobalLimit == 0 {
		o.GlobalLimit = 4
	}
	if o.KeptExecutions == 0 {
		o.KeptExecutions = DefaultKeptExecutions
	}
	if o.KeptExecutions < 1 || o.KeptExecutions > 2147483647 {
		return nil, storage.ErrInvalid
	}
	if o.KeptFinished == 0 {
		o.KeptFinished = DefaultKeptFinished
	}
	if o.KeptFinished < 0 {
		return nil, storage.ErrInvalid
	}
	if o.LeaseDuration == 0 {
		o.LeaseDuration = time.Minute
	}
	if o.LeaseDuration <= 0 || o.LeaseDuration > 24*time.Hour {
		return nil, storage.ErrInvalid
	}
	retry, err := normalizeRetryPolicy(o.Retry)
	if err != nil {
		return nil, err
	}
	o.Retry = retry
	kinds := map[string]WorkKindPolicy{}
	for kind, policy := range o.WorkKinds {
		if kind == "" {
			return nil, storage.ErrInvalid
		}
		kinds[kind] = policy
	}
	o.WorkKinds = kinds
	if _, err = normalizeCausalLimits(o.CausalLimits); err != nil {
		return nil, err
	}
	copyExecutors := func(src map[string]extension.Executor) (map[string]extension.Executor, error) {
		out := map[string]extension.Executor{}
		for name, e := range src {
			if name == "" || e == nil {
				return nil, extension.ErrInvalid
			}
			if err := extension.ValidateBinding(domain.Binding{Name: name}, e); err != nil {
				return nil, err
			}
			out[name] = e
		}
		return out, nil
	}
	o.Executors, err = copyExecutors(o.Executors)
	if err != nil {
		return nil, err
	}
	history := map[string]map[string]extension.Executor{}
	for generation, executors := range o.HistoricalExecutors {
		if generation == "" || generation == o.Generation {
			return nil, storage.ErrInvalid
		}
		history[generation], err = copyExecutors(executors)
		if err != nil {
			return nil, err
		}
	}
	o.HistoricalExecutors = history
	limits := map[domain.ID]int{}
	for scope, limit := range o.ScopeLimits {
		if scope == "" || limit < 1 {
			return nil, storage.ErrInvalid
		}
		limits[scope] = limit
	}
	o.ScopeLimits = limits
	slots := map[domain.ID]int{}
	for scope, n := range o.FinishingSlots {
		if n < 1 || limits[scope] == 0 {
			return nil, storage.ErrInvalid
		}
		slots[scope] = n
	}
	o.FinishingSlots = slots
	admission := map[domain.ID]int{}
	for scope, limit := range o.AdmissionLimits {
		if scope == "" || limit < 1 {
			return nil, storage.ErrInvalid
		}
		admission[scope] = limit
	}
	o.AdmissionLimits = admission
	finish := map[domain.ID]bool{}
	for scope, on := range o.FinishFirst {
		if scope == "" {
			return nil, storage.ErrInvalid
		}
		if on {
			finish[scope] = true
		}
	}
	o.FinishFirst = finish
	pools := map[string]string{}
	for executor, pool := range o.ExecutorPools {
		if executor == "" || pool == "" || pool == GlobalPool {
			return nil, storage.ErrInvalid
		}
		pools[executor] = pool
	}
	o.ExecutorPools = pools
	poolLimits := map[string]int{}
	for pool, limit := range o.PoolLimits {
		if pool == "" || pool == GlobalPool || limit < 0 {
			return nil, storage.ErrInvalid
		}
		poolLimits[pool] = limit
	}
	o.PoolLimits = poolLimits
	fallbacks := map[string]string{}
	for name, fallback := range o.ControlErrorFallback {
		if fallback != "queue" && fallback != "drop" {
			return nil, extension.ErrInvalid
		}
		fallbacks[name] = fallback
	}
	o.ControlErrorFallback = fallbacks
	if len(o.AccountKey) == 0 {
		if o.AccountKey, err = newAccountKey(); err != nil {
			return nil, err
		}
	}
	return &Scheduler{store: store, now: now, router: router, options: o, endedAttempts: endedAttempts{}}, nil
}
func (s *Scheduler) transact(ctx context.Context, ref *domain.LeaseRef, fn func(storage.Tx) error) error {
	return s.store.Transact(ctx, storage.Guard{Now: s.now(), Lease: ref}, fn)
}

// turnTimeout is one turn's time limit under a binding (05-02, #564): the
// binding's own timeout when it sets one, else the runtime default. Every
// executor has the same deadline model.
func (s *Scheduler) turnTimeout(b domain.Binding) time.Duration {
	if seconds := b.TimeoutSeconds; seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return s.options.Timeout
}

// executorFor is the executor the attempt is pinned to, from the generation
// that started it. One that generation no longer has is unsupported: another
// generation's executor of the same name may not know the attempt's process
// or metadata, so none stands in for it.
func (s *Scheduler) executorFor(state AttemptState) (extension.Executor, error) {
	registry := s.options.Executors
	if state.Generation != s.options.Generation {
		registry = s.options.HistoricalExecutors[state.Generation]
	}
	e := registry[state.Executor]
	if e == nil {
		return nil, extension.ErrUnsupported
	}
	return e, nil
}
func (s *Scheduler) InspectAttempt(ctx context.Context, id domain.ID) (state AttemptState, err error) {
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error { var e error; state, e = attemptState(tx, id); return e })
	return
}

// Holding reports which of ids may still have a process the host must keep
// serving: an execution that is not terminal, or one that is terminal but
// whose physical stop is not yet confirmed (AttemptState.Excluded false). A
// timeout or cancel ends an execution before its process is stopped, and
// until the stop is confirmed the process can still call its toolbelt; those
// calls should reach the host and be refused there, on the record. An
// unknown execution, or one that never had an attempt, holds nothing.
//
// The host lets go of what holds nothing, so that is only said from a guarded
// transaction. A View also reads what a successor wrote, and a successor on
// another host confirms a stop because it finds nothing of the run there. A
// superseded daemon gets storage.ErrInstanceFenced instead.
func (s *Scheduler) Holding(ctx context.Context, ids []domain.ID) (map[domain.ID]bool, error) {
	var out map[domain.ID]bool
	read := func(tx storage.Tx) error {
		out = map[domain.ID]bool{}
		for _, id := range ids {
			x, err := tx.Execution(id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !x.State.Terminal() {
				out[id] = true
				continue
			}
			state, err := attemptState(tx, id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			out[id] = !state.Excluded
		}
		return nil
	}
	if err := storage.View(ctx, s.store, s.now(), read); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(ids, func(id domain.ID) bool { return !out[id] }) {
		return out, nil
	}
	if err := s.transact(ctx, nil, read); err != nil {
		return nil, err
	}
	return out, nil
}

// OpenWorks reports which of works are there and haven't ended.
func (s *Scheduler) OpenWorks(ctx context.Context, works []domain.ID) (map[domain.ID]bool, error) {
	var out map[domain.ID]bool
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		out = map[domain.ID]bool{}
		for _, id := range works {
			w, err := tx.Work(id)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			out[id] = err == nil && !w.State.Terminal()
		}
		return nil
	})
	return out, err
}

// Adoptable reports whether an attempt whose holder lost its lease is still
// running and so belongs to recovery rather than to a stop: its Execution
// is running and its Work is open, whether the lease merely lapsed (a
// laptop slept past it; Poll recovers and adopts the same process) or a
// newer epoch has already adopted it. Only an attempt that is no longer
// running (cancelled, timed out, failed, parked) needs the old holder to
// stop its process. A read that fails reports false, so the caller stops.
func (s *Scheduler) Adoptable(ctx context.Context, ref domain.LeaseRef) bool {
	adoptable := false
	_ = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		adoptable = false
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		w, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		adoptable = x.State == domain.ExecutionRunning && !w.State.Terminal() && x.Lease.Epoch >= ref.Epoch
		return nil
	})
	return adoptable
}

// StopStands reports whether a stop of the attempt at epoch is still this
// host's to finish: the store has nothing later for the attempt, and no other
// host runs it. What the host stops itself, a container say, may be the one a
// host that has since adopted the attempt runs it in, so it asks this first.
func (s *Scheduler) StopStands(ctx context.Context, id domain.ID, epoch uint64) (bool, error) {
	stands := false
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		stands = false
		x, err := tx.Execution(id)
		if err != nil {
			return err
		}
		state, err := attemptState(tx, id)
		if err != nil {
			return err
		}
		// One that isn't running has no holder. A running one with none was
		// released for the next daemon to adopt.
		stands = state.Epoch == epoch && x.Lease.Epoch == epoch && (x.State != domain.ExecutionRunning || x.Lease.Owner == s.options.Owner)
		return nil
	})
	return stands, err
}

func (s *Scheduler) Release(ctx context.Context, ref domain.LeaseRef) error {
	return s.transact(ctx, &ref, func(tx storage.Tx) error { return tx.Release(ref) })
}

// ErrLeaseLost is the cause of a held context that ended because its
// lease was lost (context.Cause); it matches storage.ErrLeaseLost.
var ErrLeaseLost = fmt.Errorf("%w: renewal refused", storage.ErrLeaseLost)

// Hold holds an attempt's lease from its claim until it is released: it
// renews ref on every tick until ctx ends or the lease is lost. The
// returned context ends with the hold, with cause ErrLeaseLost when the
// lease was lost, so a launch or an observation under it stops at once;
// lost is closed only then, after that cause is set. A renewal that fails
// for any other reason, storage.ErrTransient included, is passed to report
// and retried on the next tick. stop ends the hold and waits for its
// renewer. A host takes ticks every LeaseDuration/3 or so.
func (s *Scheduler) Hold(parent context.Context, ref domain.LeaseRef, ticks <-chan time.Time, report func(error)) (ctx context.Context, lost <-chan struct{}, stop func()) {
	held, cancel := context.WithCancelCause(parent)
	gone := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-held.Done():
				return
			case <-ticks:
			}
			err := s.Renew(held, ref)
			if err == nil || held.Err() != nil {
				continue
			}
			// A transient abort (storage.ErrTransient) says nothing about
			// the lease: the store committed nothing, so the lease is
			// unchanged. It is reported and the next tick renews again,
			// so contention never ends a healthy attempt.
			if errors.Is(err, storage.ErrLeaseLost) || errors.Is(err, storage.ErrConflict) || errors.Is(err, storage.ErrInvalid) || errors.Is(err, storage.ErrNotFound) {
				// The cause is set before lost closes, so whoever sees
				// lost (and may stop the hold at once) reads ErrLeaseLost,
				// never a later stop's context.Canceled.
				cancel(ErrLeaseLost)
				close(gone)
				return
			}
			if report != nil {
				report(err)
			}
		}
	}()
	return held, gone, func() {
		cancel(context.Canceled)
		<-done
	}
}

func scopeChain(tx storage.Tx, id domain.ID) ([]domain.ID, error) {
	var chain []domain.ID
	seen := map[domain.ID]bool{}
	for id != "" {
		if seen[id] {
			return nil, storage.ErrInvalid
		}
		seen[id] = true
		scope, err := tx.Scope(id)
		if err != nil {
			return nil, err
		}
		chain = append(chain, id)
		id = scope.ParentID
	}
	return chain, nil
}

// pool is the capacity pool an executor's attempts count against.
func (s *Scheduler) pool(executor string) string {
	if p := s.options.ExecutorPools[executor]; p != "" {
		return p
	}
	return GlobalPool
}

// poolLimit is the limit of a pool; zero is unbounded.
func (s *Scheduler) poolLimit(pool string) int {
	if pool == GlobalPool {
		return s.options.GlobalLimit
	}
	return s.options.PoolLimits[pool]
}

// held lists the attempts holding capacity: every nonterminal, unparked
// attempt and every finished one without confirmed exclusion.
func held(tx storage.Tx, fn func(x domain.Execution, executor string) error) error {
	xs, err := heldCandidates(tx)
	if err != nil {
		return err
	}
	for _, x := range xs {
		state, e := attemptState(tx, x.ID)
		if e != nil && !errors.Is(e, storage.ErrNotFound) {
			return e
		}
		holds := e == nil && !state.Excluded
		if !x.State.Terminal() && x.State != domain.ExecutionParked {
			holds = true
		}
		if !holds {
			continue
		}
		if err = fn(x, state.Executor); err != nil {
			return err
		}
	}
	return nil
}

// heldCandidates lists, in ID order, the attempts that can hold capacity:
// the unfinished ones and those in the unexcluded index. Before the index is
// complete it lists every attempt.
// HeldExecutionsInTx are the attempts that still need their executor: live
// or parked ones, and finished ones whose resource exclusion isn't yet
// confirmed, which the stop follow-up asks the executor about. The host
// keeps the extension package of each one's executor running for them.
func HeldExecutionsInTx(tx storage.Tx) ([]domain.Execution, error) {
	xs, err := heldCandidates(tx)
	if err != nil {
		return nil, err
	}
	out := xs[:0]
	for _, x := range xs {
		needs, err := needsExecutorInTx(tx, x)
		if err != nil {
			return nil, err
		}
		if needs {
			out = append(out, x)
		}
	}
	return out, nil
}

// needsExecutorInTx is whether x is one of HeldExecutionsInTx, for a caller that
// asks of a few attempts and needn't read the rest.
func needsExecutorInTx(tx storage.Tx, x domain.Execution) (bool, error) {
	if !x.State.Terminal() {
		return true, nil
	}
	state, err := attemptState(tx, x.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil && !state.Excluded, err
}

func heldCandidates(tx storage.Tx) ([]domain.Execution, error) {
	if _, err := tx.Get(indexNamespace, unexcludedReady); errors.Is(err, storage.ErrNotFound) {
		return tx.ListExecutions("")
	} else if err != nil {
		return nil, err
	}
	xs, err := tx.LiveExecutions()
	if err != nil {
		return nil, err
	}
	seen := make(map[domain.ID]bool, len(xs))
	for _, x := range xs {
		seen[x.ID] = true
	}
	rows, err := tx.List(unexcludedNamespace, "")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var id domain.ID
		if err = json.Unmarshal(row.Value, &id); err != nil {
			return nil, err
		}
		if seen[id] {
			continue
		}
		x, err := tx.Execution(id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		seen[id] = true
		xs = append(xs, x)
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i].ID < xs[j].ID })
	return xs, nil
}

// checkCapacity is capacityFor on what storage holds now.
func (s *Scheduler) checkCapacity(tx storage.Tx, work domain.Work, executor string, recovering domain.ID, finishing bool) (domain.ID, error) {
	slots, err := heldSlotsInTx(tx)
	if err != nil {
		return "", err
	}
	chain, err := scopeChain(tx, work.ScopeID)
	if err != nil {
		return "", err
	}
	return s.capacityFor(slots, work.ID, chain, executor, recovering, finishing)
}

// heldSlot is an attempt holding capacity: its Work, its executor and its
// Work's scope chain, which capacityFor counts against.
type heldSlot struct {
	work     domain.ID
	executor string
	chain    []domain.ID
}

// heldSlotsInTx reads every attempt holding capacity, by execution.
func heldSlotsInTx(tx storage.Tx) (map[domain.ID]heldSlot, error) {
	slots := map[domain.ID]heldSlot{}
	err := held(tx, func(x domain.Execution, executor string) error {
		w, e := tx.Work(x.WorkID)
		if e != nil {
			return e
		}
		chain, e := scopeChain(tx, w.ScopeID)
		if e != nil {
			return e
		}
		slots[x.ID] = heldSlot{work: x.WorkID, executor: executor, chain: chain}
		return nil
	})
	return slots, err
}

// capacityFor refuses a start of work, with executor, in the scopes of
// chain, that the held attempts slots leave no room for. recovering is an
// attempt the start would take over, which holds nothing against it.
// finishing says the start is a finishing turn, which a full scope's
// finishing slots may still take; used is the first scope whose slot it takes.
func (s *Scheduler) capacityFor(slots map[domain.ID]heldSlot, work domain.ID, chain []domain.ID, executor string, recovering domain.ID, finishing bool) (used domain.ID, err error) {
	ids := make([]domain.ID, 0, len(slots))
	for id := range slots {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	pool := s.pool(executor)
	total := 0
	counts := map[domain.ID]int{}
	for _, id := range ids {
		slot := slots[id]
		if id == recovering {
			continue
		}
		if slot.work == work {
			return "", &ResourceHeldError{ExecutionID: id}
		}
		if s.pool(slot.executor) == pool {
			total++
		}
		for _, scope := range slot.chain {
			counts[scope]++
		}
	}
	if limit := s.poolLimit(pool); limit > 0 && total >= limit {
		return "", &CapacityError{Pool: pool, Running: total, Max: limit}
	}
	for _, scope := range chain {
		if full, ok := s.scopeFull(scope, counts[scope], finishing); ok {
			return "", &full
		}
		if limit := s.options.ScopeLimits[scope]; used == "" && limit > 0 && counts[scope] >= limit {
			used = scope
		}
	}
	return used, nil
}

// scopeFull is whether scope, with running attempts, has no room for a start.
func (s *Scheduler) scopeFull(scope domain.ID, running int, finishing bool) (CapacityError, bool) {
	limit := s.options.ScopeLimits[scope]
	e := CapacityError{Pool: "scope", Scope: scope, Running: running, Max: limit, FinishingSlots: s.options.FinishingSlots[scope], Finishing: finishing}
	return e, limit > 0 && running >= e.Limit()
}

// CapacityPlan is the capacity a pass of starts reads once, in a View,
// rather than once in each start's transaction (#1033). ClaimWithin refuses
// a start the plan leaves no room for before it takes the writer, and adds
// each start it makes. A start the plan allows still checks capacity in the
// transaction that claims, so a plan that has gone stale only lets through
// a start that is then refused, or holds one back until the next pass.
type CapacityPlan struct {
	slots map[domain.ID]heldSlot
}

// PlanCapacity reads the attempts holding capacity now.
func (s *Scheduler) PlanCapacity(ctx context.Context) (*CapacityPlan, error) {
	plan := &CapacityPlan{}
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		var e error
		plan.slots, e = heldSlotsInTx(tx)
		return e
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// PoolUsage is one capacity pool's running attempts against its limit
// (zero: unbounded).
type PoolUsage struct {
	Pool           string
	Running, Limit int
}

// Capacity reports every pool's usage, GlobalPool first, then the
// configured pools by name.
func (s *Scheduler) Capacity(ctx context.Context) ([]PoolUsage, error) {
	r, err := s.ReadCapacity(ctx)
	if err != nil {
		return nil, err
	}
	return r.Usage(), nil
}

// CapacityReading is one reading of the attempts holding capacity and of the
// ready Work asked about, so what it says of a Work's wait and the counts it
// gives agree.
type CapacityReading struct {
	s     *Scheduler
	slots map[domain.ID]heldSlot
	// chains are the scope chains of the Work asked about that is ready, and
	// finishing the Work among it whose next turn is a finishing one.
	chains    map[domain.ID][]domain.ID
	finishing map[domain.ID]bool
}

// ReadCapacity reads the attempts holding capacity, and which of works are
// ready, in one View.
func (s *Scheduler) ReadCapacity(ctx context.Context, works ...domain.ID) (*CapacityReading, error) {
	r := &CapacityReading{s: s}
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (e error) {
		r.chains, r.finishing = map[domain.ID][]domain.ID{}, map[domain.ID]bool{}
		if r.slots, e = heldSlotsInTx(tx); e != nil {
			return e
		}
		for _, id := range works {
			w, e := tx.Work(id)
			if errors.Is(e, storage.ErrNotFound) {
				continue
			}
			if e != nil {
				return e
			}
			if w.State != domain.WorkReady {
				continue
			}
			if r.chains[id], e = scopeChain(tx, w.ScopeID); e != nil {
				return e
			}
			if r.finishing[id], e = s.finishingTurnInTx(tx, w, r.chains[id]); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Ready reports whether the Work was asked about and is ready.
func (r *CapacityReading) Ready(work domain.ID) bool {
	_, ok := r.chains[work]
	return ok
}

// ScopeFull is the first scope of the Work's chain at its limit, if any is.
func (r *CapacityReading) ScopeFull(work domain.ID) (full CapacityError, ok bool) {
	counts := map[domain.ID]int{}
	for _, slot := range r.slots {
		for _, scope := range slot.chain {
			counts[scope]++
		}
	}
	for _, scope := range r.chains[work] {
		if full, ok := r.s.scopeFull(scope, counts[scope], r.finishing[work]); ok {
			return full, true
		}
	}
	return CapacityError{}, false
}

// Usage is every pool's usage, as Capacity reports it.
func (r *CapacityReading) Usage() []PoolUsage {
	s := r.s
	counts := map[string]int{}
	for _, slot := range r.slots {
		counts[s.pool(slot.executor)]++
	}
	names := map[string]bool{}
	for _, p := range s.options.ExecutorPools {
		names[p] = true
	}
	for p := range s.options.PoolLimits {
		names[p] = true
	}
	sorted := make([]string, 0, len(names))
	for p := range names {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)
	out := []PoolUsage{{GlobalPool, counts[GlobalPool], s.options.GlobalLimit}}
	for _, p := range sorted {
		out = append(out, PoolUsage{p, counts[p], s.options.PoolLimits[p]})
	}
	return out
}
func effectiveBinding(tx storage.Tx, scope domain.ID, name string) (domain.Binding, error) {
	seen := map[domain.ID]bool{}
	for scope != "" {
		if seen[scope] {
			return domain.Binding{}, storage.ErrInvalid
		}
		seen[scope] = true
		level, err := tx.Scope(scope)
		if err != nil {
			return domain.Binding{}, err
		}
		var found *domain.Binding
		for _, b := range level.Bindings {
			if b.Name == name {
				if found != nil {
					return domain.Binding{}, extension.ErrInvalid
				}
				copy := b
				found = &copy
			}
		}
		if found != nil {
			return *found, nil
		}
		scope = level.ParentID
	}
	return domain.Binding{}, extension.ErrInvalid
}
func (s *Scheduler) requestInTx(tx storage.Tx, state AttemptState, ref domain.LeaseRef, triggerOverride domain.ID) (req extension.RunRequest, err error) {
	req.Work, err = tx.Work(state.WorkID)
	if err != nil {
		return
	}
	req.Execution, err = tx.Execution(ref.ExecutionID)
	if err != nil {
		return
	}
	trigger := req.Execution.TriggerID
	if state.CurrentTriggerID != "" {
		trigger = state.CurrentTriggerID
	}
	if triggerOverride != "" {
		trigger = triggerOverride
	}
	if state.RetriedTriggerID != "" {
		trigger = state.RetriedTriggerID
	}
	a, err := tx.Event(trigger)
	if err != nil {
		return req, err
	}
	req.Trigger = a.Event
	for _, eventID := range state.InputEventIDs {
		input, er := tx.Event(eventID)
		if er != nil {
			return req, er
		}
		req.Inputs = append(req.Inputs, input.Event)
	}
	req.Context.Config = state.Binding.Config
	return req, nil
}

// Start claims ready Work's next attempt and launches it (Claim, then
// Launch). A host that must not block on a launch claims and launches
// separately, holding the lease from the claim (Hold).
func (s *Scheduler) Start(ctx context.Context, id domain.ID) (Attempt, error) {
	attempt, err := s.Claim(ctx, id)
	if err != nil {
		return attempt, err
	}
	return s.Launch(ctx, attempt)
}

// Launch launches a claimed attempt: a fresh Run, a parked attempt's
// Resume or a recovery's Recover, as its claim decided. It runs outside
// coordination transactions, under the claim's lease; every write it makes
// is fenced by that lease, so a launch whose lease is lost stops at its
// next write. ctx should end when the lease is lost (Hold), so slow launch
// work stops at once.
func (s *Scheduler) Launch(ctx context.Context, attempt Attempt) (Attempt, error) {
	p := attempt.pending
	if p == nil {
		return attempt, storage.ErrInvalid
	}
	attempt.pending = nil
	return s.launch(ctx, attempt, p.state, p.executor, p.resume, p.recovering)
}

// Claim claims ready Work's next attempt: it selects ordered pending
// input, creates the attempt (or takes the parked one to resume), claims
// its lease and records the launch intent, but launches nothing. The
// returned attempt is launched with Launch.
func (s *Scheduler) Claim(ctx context.Context, id domain.ID) (attempt Attempt, err error) {
	return s.claim(ctx, id, nil)
}

// ClaimWithin is Claim for a pass of starts sharing plan: a start plan
// leaves no room for is refused as Claim would refuse it, without taking
// the writer, and a start made is added to plan. A nil plan is Claim.
func (s *Scheduler) ClaimWithin(ctx context.Context, id domain.ID, plan *CapacityPlan) (Attempt, error) {
	return s.claim(ctx, id, plan)
}

func (s *Scheduler) claim(ctx context.Context, id domain.ID, plan *CapacityPlan) (attempt Attempt, err error) {
	var pinned domain.Binding
	var chain []domain.ID
	var granted []string
	var scopeRevisions []domain.Scope
	var ready domain.Work
	var input QueuedInput
	var parked, retried domain.ID
	var wake wakeReady
	var budgetHeld bool
	// gated: the start gates are asked (Work's first attempt, with gates
	// registered and no settlement passing it); gatePassed: a settlement
	// lets it through without asking them.
	var gated, gatePassed, gateHeld bool
	var gateInput domain.Event
	// limits: some account is at its usage limit, so the one this start
	// signs in with is asked for; limitPass: an operator's release lets the
	// start past whatever it is at. outages: some account's service isn't
	// answering, so it is asked for too.
	var limits, outages bool
	var limitPass domain.ID
	// Resolve/validate plugin metadata outside the claim transaction. It
	// only reads, and the claim checks what it read again, so it reads a
	// View, off the writer lock (#1033).
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		pinned, granted, scopeRevisions, input, parked, wake = domain.Binding{}, nil, nil, QueuedInput{}, "", wakeReady{}
		retried = ""
		gated, gatePassed, gateInput = false, false, domain.Event{}
		limits, outages, limitPass = false, false, ""
		var e error
		ready, e = tx.Work(id)
		if e != nil {
			return e
		}
		if ready.State != domain.WorkReady {
			return storage.ErrConflict
		}
		if e = refuseWhileDraining(tx); e != nil {
			return e
		}
		if e = requireScopeActive(tx, ready.ScopeID); e != nil {
			return e
		}
		inputs, e := PendingInputsInTx(tx, id)
		if e != nil {
			return e
		}
		if len(inputs) == 0 {
			return storage.ErrInvalid
		}
		failed, _, e := RetryStateInTx(tx, id)
		if e != nil {
			return e
		}
		input, retried = startsAttempt(inputs, failed)
		if pick := s.options.WorkKinds[ready.Kind].Trigger; pick != nil && len(inputs) > 1 {
			events := make([]domain.Event, 0, len(inputs))
			for _, in := range inputs {
				a, e := tx.Event(in.EventID)
				if e != nil {
					return e
				}
				events = append(events, a.Event)
			}
			i := pick(events)
			if i < 0 || i >= len(inputs) {
				i = 0
			}
			input, retried = inputs[i], ""
		}
		wakeErr := getJSON(tx, wakeReadyNamespace, identity(string(id)), &wake)
		if wakeErr != nil && !errors.Is(wakeErr, storage.ErrNotFound) {
			return wakeErr
		}
		if wakeErr == nil {
			found := false
			for _, candidate := range inputs {
				if candidate.EventID == wake.EventID {
					input, retried = candidate, ""
					found = true
					break
				}
			}
			if !found {
				return storage.ErrConflict
			}
		}
		pinned, e = effectiveBinding(tx, ready.ScopeID, input.Binding)
		if e != nil {
			return e
		}
		// The Work's grants change the config it runs on; the toolbelt
		// grant reads the names from the attempt state.
		pinned, granted = pinned.Granted(ready.Grants)
		chain, e = scopeChain(tx, ready.ScopeID)
		if e != nil {
			return e
		}
		for _, scopeID := range chain {
			scope, e := tx.Scope(scopeID)
			if e != nil {
				return e
			}
			scopeRevisions = append(scopeRevisions, scope)
		}
		latest, e := latestAttemptInTx(tx, id)
		if e != nil {
			return e
		}
		if latest != nil && latest.State == domain.ExecutionParked {
			parked = latest.ID
		}
		if e = s.checkAdmittedInTx(tx, ready, latest != nil); e != nil {
			return e
		}
		if limits, e = limitsStandInTx(tx, s.now()); e != nil {
			return e
		}
		if outages, e = accountOutagesStandInTx(tx, s.now()); e != nil {
			return e
		}
		if e = getJSON(tx, limitPassNamespace, identity(string(id)), &limitPass); e != nil && !errors.Is(e, storage.ErrNotFound) {
			return e
		}
		if latest == nil && s.options.Toolbelt != nil && s.options.Toolbelt.StartGated() {
			// Held Work is not asked again; settled Work is not asked.
			if e = heldInTx(tx, id); e != nil {
				return e
			}
			if gatePassed, e = gatePassedInTx(tx, id); e != nil || gatePassed {
				return e
			}
			// Asking can have effects (a request a person sees), so the
			// gates are asked only about a start capacity allows now.
			if _, e = s.checkCapacity(tx, ready, pinned.Executor, parked, false); e != nil {
				return e
			}
			a, e := tx.Event(input.EventID)
			if e != nil {
				return e
			}
			gated, gateInput = true, a.Event
		}
		if plan != nil && !gated {
			// What the claim's transaction refuses first, refused here
			// from the plan instead.
			if e = retryEligibleInTx(tx, id); e != nil {
				return e
			}
			finishing, e := s.finishingTurnInTx(tx, ready, chain)
			if e != nil {
				return e
			}
			_, e = s.capacityFor(plan.slots, id, chain, pinned.Executor, parked, finishing)
			return e
		}
		return nil
	})
	if err != nil {
		return attempt, err
	}
	// Before a gate is asked: a person shouldn't be asked to let in Work that
	// can't start.
	if atLimit := limits && limitPass == ""; atLimit || outages || s.options.NoToolbelt != nil || s.options.NotRunning != nil {
		next := AttemptState{WorkID: id, ScopeID: ready.ScopeID, Generation: s.options.Generation, Executor: pinned.Executor, Binding: pinned, Grants: granted}
		if parked != "" {
			if next, err = s.InspectAttempt(ctx, parked); err != nil {
				return attempt, err
			}
		}
		if why := s.noToolbelt(next); why != "" {
			return attempt, fmt.Errorf("%w: %s", ErrNoToolbelt, why)
		}
		if err = s.notRunning(ctx, next); err != nil {
			return attempt, err
		}
		if atLimit || outages {
			a, known := s.accountOf(ctx, next, ready)
			if known && atLimit {
				if held, err := s.holdAtLimit(ctx, ready, next, a); err != nil {
					return attempt, err
				} else if held {
					return attempt, ErrUsageLimitHeld
				}
			}
			if known && outages {
				if held, err := s.holdAtOutage(ctx, ready, next, a); err != nil {
					return attempt, err
				} else if held {
					return attempt, ErrOutageHeld
				}
			}
		}
	}
	var gateHold *extension.StartHold
	var gateName string
	if gated {
		if gateHold, gateName, err = s.admitStart(ctx, ready, input.Binding, gateInput); err != nil {
			return attempt, err
		}
	}
	var state AttemptState
	var executor extension.Executor
	if parked != "" {
		state, err = s.InspectAttempt(ctx, parked)
		if err != nil {
			return attempt, err
		}
		executor, err = s.executorFor(state)
		if err != nil {
			return attempt, err
		}
		if _, ok := executor.(extension.ResumeExecutor); !ok || !executor.Capabilities().Resume {
			return attempt, extension.ErrUnsupported
		}
	} else {
		state = AttemptState{WorkID: id, ScopeID: ready.ScopeID, Generation: s.options.Generation, Executor: pinned.Executor, Binding: pinned, Grants: granted, LaunchState: "launching", Retry: s.options.Retry, ControlErrorFallback: s.options.ControlErrorFallback[pinned.Executor], AutoContinueHandoff: s.options.AutoContinueHandoff}
		executor, err = s.executorFor(state)
		if err != nil {
			return attempt, err
		}
		if err = extension.ValidateBinding(pinned, executor); err != nil {
			return attempt, err
		}
		state.Capabilities = executor.Capabilities()
	}
	base := state
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		state, attempt, gateHeld, budgetHeld = base.clone(), Attempt{}, false, false
		current, e := tx.Work(id)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(current, ready) {
			return storage.ErrConflict
		}
		for _, old := range scopeRevisions {
			scope, e := tx.Scope(old.ID)
			if e != nil {
				return e
			}
			if !reflect.DeepEqual(old, scope) {
				return storage.ErrConflict
			}
		}
		if e = retryEligibleInTx(tx, id); e != nil {
			return e
		}
		// Asked again here: input that asks for more may have come since.
		finishing, e := s.finishingTurnInTx(tx, current, chain)
		if e != nil {
			return e
		}
		finishingSlot, e := s.checkCapacity(tx, current, state.Executor, parked, finishing)
		if e != nil {
			return e
		}
		if gateHold != nil {
			// Held before it counts against a budget: the hold commits and
			// the start is refused.
			gateHeld = true
			return holdForGateInTx(tx, s.now(), current, gateName, gateHold.Reason)
		}
		var budgetPass domain.ID
		if e = getJSON(tx, budgetPassNamespace, identity(string(id)), &budgetPass); e != nil && !errors.Is(e, storage.ErrNotFound) {
			return e
		}
		if budgetHeld, e = admitBudgetInTx(tx, s.now(), s.options.Budgets, current, pinned.Name, parked == ""); e != nil || budgetHeld {
			// Over budget: commit the hold, then refuse the start. A gate's
			// pass stays for the start the budget's release lets through.
			return e
		}
		outagePass, e := takeOutagePassInTx(tx, id)
		if e != nil {
			return e
		}
		state.StartCharge = &StartCharge{At: s.now(), NewAttempt: parked == "", BudgetPass: budgetPass, LimitPass: limitPass, OutagePass: outagePass, FinishingSlot: finishingSlot}
		state.NoCapacity, state.Account, state.MetOutage = nil, nil, nil
		if limitPass != "" {
			if e = tx.Delete(limitPassNamespace, identity(string(id))); e != nil {
				return e
			}
		}
		if gatePassed {
			if e = tx.Delete(gatePassNamespace, identity(string(id))); e != nil {
				if errors.Is(e, storage.ErrNotFound) {
					return storage.ErrConflict
				}
				return e
			}
		}
		if len(s.options.FinishFirst) > 0 && parked == "" {
			if e = tx.Delete(finishFirstPassNamespace, identity(string(id))); e != nil {
				return e
			}
		}
		inputs, e := PendingInputsInTx(tx, id)
		if e != nil {
			return e
		}
		foundInput := false
		for _, candidate := range inputs {
			if candidate == input {
				foundInput = true
			}
		}
		if !foundInput {
			return storage.ErrConflict
		}
		executionID := parked
		if executionID == "" {
			last, e := latestAttemptInTx(tx, id)
			if e != nil {
				return e
			}
			var latest uint32
			if last != nil {
				latest = last.Attempt
			}
			if latest == ^uint32(0) {
				return storage.ErrInvalid
			}
			executionID = domain.ID(fmt.Sprintf("%s/attempt/%d", id, latest+1))
			x := domain.Execution{ID: executionID, WorkID: id, Attempt: latest + 1, State: domain.ExecutionPending, ExecutorBinding: pinned.Name, Executor: pinned.Executor, TriggerID: input.EventID, TraceID: identity(string(id), string(input.EventID))}
			if e = tx.PutExecution(x, 0); e != nil {
				return e
			}
		}
		// Checked again in the transaction that claims, so no attempt starts
		// after a drain, or a generation that disables its scope, has
		// committed.
		if e := refuseWhileDraining(tx); e != nil {
			return e
		}
		if e := requireScopeActive(tx, current.ScopeID); e != nil {
			return e
		}
		ref, e := tx.Claim(executionID, s.options.Owner, s.options.LeaseDuration)
		if e != nil {
			return e
		}
		attempt.Lease = ref
		// The deadline limits one turn, not the attempt (#564): a fresh
		// start and every resume after a wake get the turn's full limit.
		state.TurnTimeout = s.turnTimeout(state.Binding)
		state.Deadline = s.now().Add(state.TurnTimeout)
		state.InputEventIDs = make([]domain.ID, 0, len(inputs))
		for _, pending := range inputs {
			state.InputEventIDs = append(state.InputEventIDs, pending.EventID)
		}
		state.CurrentTriggerID, state.RetriedTriggerID = input.EventID, retried
		if parked == "" {
			state.CausalTriggerID = input.EventID
		}
		if wake.EventID != "" {
			state.WakeEventID = wake.EventID
		}
		if e = tx.Delete(wakeReadyNamespace, identity(string(id))); e != nil {
			return e
		}
		state.ExecutionID, state.Epoch, state.Excluded = executionID, ref.Epoch, false
		state.LaunchState = "launching"
		if parked != "" {
			state.LaunchState = "resuming"
			state.carryUsage()
		}
		// A parked attempt from before segments were recorded stays without
		// them: one resume-to-finish segment would understate its active time.
		if parked == "" || len(state.Segments) > 0 {
			state.beginSegment(Segment{StartedAt: s.now(), WakeEventID: wake.EventID, Invoke: InvokePending})
		}
		if input.Sequence > state.ObservedSequence {
			state.ObservedSequence = input.Sequence
		}
		if e = putAttemptState(tx, state); e != nil {
			return e
		}
		if e = ArmExecutionDeadlineInTx(tx, s.now(), state, ref); e != nil {
			return e
		}
		if _, e = ConsumeInputsInTx(tx, id, executionID); e != nil {
			return e
		}
		attempt.Request, e = s.requestInTx(tx, state, ref, input.EventID)
		return e
	})
	if err != nil {
		return Attempt{}, err
	}
	if gateHeld {
		return Attempt{}, ErrGateHeld
	}
	if budgetHeld {
		return Attempt{}, ErrBudgetHeld
	}
	if plan != nil {
		plan.slots[attempt.Lease.ExecutionID] = heldSlot{work: id, executor: state.Executor, chain: chain}
	}
	attempt.pending, attempt.claimed = &pendingLaunch{state: state, executor: executor, resume: parked != ""}, state
	return attempt, nil
}
func validRecovery(p domain.Payload) bool {
	if p.Schema == "" {
		return len(p.Data) == 0
	}
	return strings.Contains(p.Schema, ".") && json.Valid(p.Data) && len(p.Data) <= 8<<20
}

// noToolbelt is why the host can't give the attempt the toolbelt its binding
// requires, "" when nothing is missing.
func (s *Scheduler) noToolbelt(state AttemptState) string {
	if s.options.NoToolbelt == nil {
		return ""
	}
	return s.options.NoToolbelt(state)
}

// notRunning is a NotRunningError when launching the attempt needs an extension
// the host isn't running.
func (s *Scheduler) notRunning(ctx context.Context, state AttemptState) error {
	if s.options.NotRunning == nil {
		return nil
	}
	if waiting := s.options.NotRunning(ctx, state); waiting != "" {
		return &NotRunningError{Waiting: waiting}
	}
	return nil
}

func (s *Scheduler) launch(ctx context.Context, attempt Attempt, state AttemptState, executor extension.Executor, resume, recovering bool) (Attempt, error) {
	if err := s.transact(ctx, &attempt.Lease, func(tx storage.Tx) error { return nil }); err != nil {
		return attempt, err
	}
	trail := &launchTrail{s: s, ctx: ctx, ref: attempt.Lease}
	defer trail.closed.Store(true)
	ctx = context.WithValue(ctx, phaseKey{}, trail)
	var persisted atomic.Bool
	attempt.Request.PersistRecovery = func(payload domain.Payload) error {
		if !validRecovery(payload) {
			return storage.ErrInvalid
		}
		err := s.transact(ctx, &attempt.Lease, func(tx storage.Tx) error {
			current, e := attemptState(tx, state.ExecutionID)
			if e != nil {
				return e
			}
			current.Recovery = payload
			current.RecoveryRecorded = true
			return putAttemptState(tx, current)
		})
		if err == nil {
			persisted.Store(true)
		}
		return err
	}
	lease := attempt.Lease
	attempt.Request.Answered = func() {
		// Best effort, and not the launch's context: the turn is answered long
		// after it. Its result says so again.
		_ = s.answered(context.WithoutCancel(ctx), lease)
	}
	// unavailable ends a launch that couldn't look up what it is given. A
	// recovery's run is already going, so it is left for another try.
	unavailable := func(code, summary string, cause error) error {
		if recovering {
			return s.deferAdoption(ctx, attempt.Lease, code, cause)
		}
		return errors.Join(cause, s.fail(ctx, attempt.Lease, extension.Result{Outcome: domain.FailedOutcome(code, summary)}, byHost, true, nil))
	}
	var handle extension.RunHandle
	var err error
	if !recovering {
		// The claim refuses such a start, so this is a relaunch: the host
		// that claimed it had a toolbelt and this one has none.
		if why := s.noToolbelt(state); why != "" {
			return attempt, unavailable(domain.FailureToolbelt, "no toolbelt: "+why, fmt.Errorf("%w: %s", ErrNoToolbelt, why))
		}
	}
	if s.options.Toolbelt != nil && state.Capabilities.Toolbelt != "" && state.Capabilities.Toolbelt != extension.ToolbeltNone {
		endToolbelt := trail.begin("toolbelt")
		token, issueErr := s.options.Toolbelt.issueForAttempt(ctx, attempt.Lease, state)
		if issueErr != nil {
			endToolbelt(issueErr)
			return attempt, unavailable(domain.FailureToolbelt, "toolbelt authority unavailable", extension.ErrUnauthorized)
		}
		endpoint, tokenFile, serveErr := s.options.ToolbeltEndpoints(ctx, state.ExecutionID, token)
		endToolbelt(serveErr)
		if serveErr != nil {
			return attempt, unavailable(domain.FailureToolbelt, "toolbelt endpoint unavailable", errors.Join(extension.ErrUnauthorized, serveErr))
		}
		attempt.Request.Context.ToolbeltEndpoint, attempt.Request.Context.ToolbeltToken, attempt.Request.Context.ToolbeltTokenFile = endpoint, token, tokenFile
		attempt.Request.Context.ToolbeltDir = s.options.ToolbeltDir
	}
	attempt.Request.Context.PlaybookDir = s.options.PlaybookDir
	attempt.Request.Context.HostEnv = s.hostEnv(state.Binding.PassEnv)
	if s.options.Secrets != nil {
		var secrets map[string]string
		secretErr := trail.phase("secrets", func() (e error) { secrets, e = s.options.Secrets(ctx, state); return e })
		var missing *MissingSecretError
		if errors.As(secretErr, &missing) && !recovering {
			return attempt, errors.Join(ErrSecretHeld, s.holdForSecret(ctx, attempt.Lease, missing.Name))
		}
		if secretErr != nil {
			return attempt, unavailable(domain.FailureSecret, "secret resolution failed", ErrSecretUnavailable)
		}
		attempt.Request.Context.Secrets = secrets
	}
	if s.options.Environment != nil && !recovering {
		var env map[string]string
		envErr := trail.phase("environment", func() (e error) { env, e = s.options.Environment(ctx, state); return e })
		if envErr != nil {
			failure := extension.Result{Outcome: domain.FailedOutcome(domain.FailureEnvironment, "run environment unavailable")}
			return attempt, errors.Join(ErrEnvironmentUnavailable, envErr, s.fail(ctx, attempt.Lease, failure, byHost, true, nil))
		}
		attempt.Request.Context.Env = env
	}
	if s.options.Resources != nil {
		broker, resourceErr := s.options.Resources(ctx, state)
		if resourceErr != nil {
			return attempt, unavailable(domain.FailureResource, "resource provider unavailable", ErrResourceUnavailable)
		}
		attempt.Request.Context.Resources = broker
	}
	if s.options.Sandbox != nil {
		pin := func(plan extension.SandboxPlan) error {
			return trail.phase("sandbox pin", func() error {
				return s.transact(ctx, &attempt.Lease, func(tx storage.Tx) error {
					current, e := attemptState(tx, state.ExecutionID)
					if e != nil {
						return e
					}
					n := len(current.Segments)
					if n == 0 || current.Segments[n-1].EndedAt != nil {
						return storage.ErrInvalid
					}
					current.Segments[n-1].Sandbox = &SegmentSandbox{Digest: plan.Digest, Summary: plan.Summary}
					return putAttemptState(tx, current)
				})
			})
		}
		// The hook is told a recovery as the state now records it: the
		// recovered segment adopts the process its pin was made for.
		bound := state
		if recovering {
			bound.LaunchState = "recovering"
		}
		var sandbox extension.SandboxBroker
		var resources extension.ResourceBroker
		sandboxErr := trail.phase("sandbox", func() (e error) {
			sandbox, resources, e = s.options.Sandbox(ctx, bound, attempt.Request.Context.Resources, pin)
			return e
		})
		if sandboxErr != nil {
			return attempt, unavailable(domain.FailureSandbox, "sandbox unavailable", errors.Join(extension.ErrSandboxUnavailable, sandboxErr))
		}
		if sandbox != nil {
			sandbox = heardSandbox{sandbox, &atomic.Bool{}}
		}
		attempt.Request.Context.Sandbox, attempt.Request.Context.Resources = sandbox, resources
	}
	watch := &launchWatch{s: s, lease: attempt.Lease}
	if c := state.StartCharge; c != nil {
		watch.past = c.OutagePass
	}
	var settle func(extension.Result) extension.Result
	var refusal func() *extension.NoCapacityError
	var saveHome func(context.Context)
	if s.options.Container != nil {
		pin := func(c extension.ContainerPin) error {
			return trail.phase("container pin", func() error {
				return s.transact(ctx, &attempt.Lease, func(tx storage.Tx) error {
					current, e := attemptState(tx, state.ExecutionID)
					if e != nil {
						return e
					}
					n := len(current.Segments)
					if n == 0 || current.Segments[n-1].EndedAt != nil {
						return storage.ErrInvalid
					}
					current.Segments[n-1].Container = &c
					return putAttemptState(tx, current)
				})
			})
		}
		bound := state
		if recovering {
			bound.LaunchState = "recovering"
		}
		var c ContainerBinding
		containerErr := trail.phase("container", func() (e error) {
			c, e = s.options.Container(ctx, bound, attempt.Request.Context.Resources, attempt.Request.Context.Env, pin)
			return e
		})
		if containerErr != nil && !recovering && watch.outage(ctx, containerErr) {
			// Its engine was asked something before the launch, and nothing
			// has run.
			return attempt, errors.Join(extension.ErrSandboxUnavailable, containerErr, s.Complete(ctx, attempt.Lease, extension.Result{Outcome: domain.FailedOutcome(extension.ReasonOutage, "container unavailable")}))
		}
		if containerErr != nil {
			return attempt, unavailable(domain.FailureContainer, "container unavailable", errors.Join(extension.ErrSandboxUnavailable, containerErr))
		}
		if c.Broker != nil {
			broker := c.Broker
			if !recovering {
				broker = watchedContainer{broker, watch}
			}
			attempt.Request.Context.Container, attempt.Request.Context.Resources, settle = heardContainer{broker, &atomic.Bool{}}, c.Resources, c.Settle
			attempt.Request.Context.ContainerHome = c.Home
			if c.SaveHome != nil {
				lease := attempt.Lease
				saveHome = func(ctx context.Context) { s.saveHome(ctx, lease, c) }
			}
			// A recovery adopts what is running and places nothing.
			if !recovering {
				refusal = c.Refusal
			}
		}
	}
	if s.options.Isolation != nil && attempt.Request.Context.Sandbox == nil && attempt.Request.Context.Container == nil && !executor.Capabilities().NoProcess {
		var required domain.ID
		isolationErr := trail.phase("isolation", func() (e error) {
			if required, e = s.options.Isolation(ctx, state); e == nil && required != "" {
				e = fmt.Errorf("%w (scope %s requires isolation)", ErrIsolationRequired, required)
			}
			return e
		})
		if isolationErr != nil {
			// A recovered segment ran unconfined: it is not adopted, and,
			// unconfirmed, the host stops it. A launch has run nothing.
			summary := "isolation required"
			if required != "" {
				summary = "scope " + string(required) + " requires a sandbox or container"
			}
			failure := extension.Result{Outcome: domain.FailedOutcome(domain.FailureIsolation, summary)}
			return attempt, errors.Join(ErrIsolationRequired, isolationErr, s.fail(ctx, attempt.Lease, failure, byHost, !recovering, nil))
		}
	}
	if b := attempt.Request.Context.Resources; b != nil && !recovering {
		attempt.Request.Context.Resources = watchedResources{b, watch}
	}
	if !recovering {
		// Recorded before the executor is called: a lost lease with the
		// executor never called, or with nothing pinned by a sandbox or
		// container that holds every process until it is pinned, is known
		// to have run nothing (relaunchable).
		isolated := attempt.Request.Context.Sandbox != nil || attempt.Request.Context.Container != nil
		// The account it signs in with is told with the same secrets, so
		// whatever the turn meets is known to be that one's.
		var account *extension.Account
		if a, ok := s.account(ctx, state, attempt.Request.Work, attempt.Request.Context.Secrets); ok {
			account = &a
		}
		if err = s.transact(ctx, &attempt.Lease, func(tx storage.Tx) error {
			current, e := attemptState(tx, state.ExecutionID)
			if e != nil {
				return e
			}
			current.Account = account
			if n := len(current.Segments); n > 0 && current.Segments[n-1].EndedAt == nil {
				current.Segments[n-1].Invoke, current.Segments[n-1].Isolated = InvokeCalled, isolated
			} else if account == nil {
				return nil
			}
			return putAttemptState(tx, current)
		}); err != nil {
			return attempt, err
		}
	}
	err = trail.phase("executor", func() (e error) {
		if recovering {
			handle, e = executor.Recover(ctx, attempt.Request, state.Recovery)
		} else if resume {
			handle, e = executor.(extension.ResumeExecutor).Resume(ctx, attempt.Request, state.Recovery)
		} else {
			handle, e = executor.Run(ctx, attempt.Request)
		}
		return e
	})
	if err != nil && refusal != nil {
		if r := refusal(); r != nil {
			return attempt, errors.Join(ErrContainerCapacity, s.holdForCapacity(ctx, attempt.Lease, r))
		}
	}
	var busy *extension.NoCapacityError
	if err != nil && !recovering && errors.As(err, &busy) && busy.Executor {
		return attempt, errors.Join(ErrExecutorCapacity, s.holdForCapacity(ctx, attempt.Lease, busy))
	}
	if err != nil && !recovering && errors.Is(err, extension.ErrOutage) {
		// It passes on what its resource or container provider said
		// (launchWatch), so it started nothing.
		return attempt, errors.Join(ErrExecutorCall, s.Complete(ctx, attempt.Lease, extension.Result{Outcome: domain.FailedOutcome(extension.ReasonOutage, err.Error())}))
	}
	if recovering && extension.AdoptionUnavailable(err) {
		return attempt, s.deferAdoption(ctx, attempt.Lease, undecided(attempt.Request.Context), err)
	}
	if err != nil {
		failure := extension.Result{Outcome: domain.FailedOutcome(domain.FailureExecutor, "executor operation failed")}
		commitErr := s.fail(ctx, attempt.Lease, failure, byHost, false, err)
		if errors.Is(err, extension.ErrNotAdoptable) {
			return attempt, errors.Join(extension.ErrNotAdoptable, commitErr)
		}
		failed := ErrExecutorCall
		if cause := ExecutorCause(err); cause != "" {
			failed = errors.Join(ErrExecutorCall, failureCause(cause))
		}
		return attempt, errors.Join(failed, commitErr)
	}
	if handle == nil || !persisted.Load() {
		commitErr := s.fail(ctx, attempt.Lease, extension.Result{Outcome: domain.FailedOutcome(domain.FailureExecutor, "executor did not durably acknowledge launch")}, byHost, false, nil)
		return attempt, errors.Join(extension.ErrInvalid, commitErr)
	}
	err = s.transact(ctx, &attempt.Lease, func(tx storage.Tx) error {
		current, e := attemptState(tx, state.ExecutionID)
		if e != nil {
			return e
		}
		// A refused launch stays launching or resuming: nothing ran, so
		// if this daemon goes before the claim is returned it is relaunched.
		var refused *extension.NoCapacityError
		if refusal != nil {
			refused = refusal()
		}
		if refused != nil {
			recordRefusal(&current, refused)
		} else {
			current.LaunchState, current.Adoption = "running", nil
			// A launch that got a container ends the Work's run of refusals.
			if pin := current.ContainerPin(); pin != nil {
				current.CapacityRefusals, current.CapacityRetryAt = 0, nil
			}
		}
		return putAttemptState(tx, current)
	})
	if err != nil {
		return attempt, err
	}
	if settle != nil {
		lease := attempt.Lease
		handle = &settledHandle{RunHandle: handle, settle: settle, save: saveHome, refused: refusal, note: func(ctx context.Context, r *extension.NoCapacityError) error {
			return s.transact(ctx, &lease, func(tx storage.Tx) error {
				current, e := attemptState(tx, lease.ExecutionID)
				if e != nil {
					return e
				}
				recordRefusal(&current, r)
				return putAttemptState(tx, current)
			})
		}}
	}
	if served := s.options.Served; served != nil {
		// Outermost, so what the host settles is scrubbed too.
		id := state.ExecutionID
		handle = &scrubbedHandle{RunHandle: handle, scrub: func(ctx context.Context, r extension.Result) extension.Result {
			var artifacts storage.Artifacts
			if s.options.Artifacts != nil {
				artifacts = releaseGuarded{s.options.Artifacts, s}
			}
			return scrubResult(ctx, artifacts, storage.DefaultPublishRetry, r, served.Values(id))
		}}
	}
	attempt.Handle = handle
	return attempt, nil
}

// settledHandle passes a container segment's result through the host's
// Settle before it is completed.
type settledHandle struct {
	extension.RunHandle
	settle func(extension.Result) extension.Result
	// save saves the Work's home, once, before the result is given.
	save func(context.Context)
	once sync.Once
	// refused and note record a capacity refusal the launch met after its
	// executor call returned, for Complete: a failed result with one means
	// the launch was refused and nothing ran.
	refused func() *extension.NoCapacityError
	note    func(context.Context, *extension.NoCapacityError) error
}

func (h *settledHandle) Wait(ctx context.Context) (extension.Result, error) {
	r, err := h.RunHandle.Wait(ctx)
	if err != nil {
		return r, err
	}
	r = h.settle(r)
	if h.save != nil {
		h.once.Do(func() { h.save(ctx) })
	}
	if h.refused != nil && r.Outcome.Kind == domain.OutcomeFailed {
		if refusal := h.refused(); refusal != nil {
			if err := h.note(ctx, refusal); err != nil {
				return r, err
			}
		}
	}
	return r, nil
}

// Recover claims a running attempt whose lease was lost and launches it
// (ClaimRecovery, then Launch). ErrAdoptionPending leaves it running, to be
// recovered again once the lease lapses or is released.
func (s *Scheduler) Recover(ctx context.Context, id domain.ID) (Attempt, error) {
	attempt, err := s.claimRecovery(ctx, id, true)
	if err != nil {
		return attempt, err
	}
	return s.Launch(ctx, attempt)
}

// ClaimRecovery claims a running attempt whose lease was lost at a higher
// epoch, without launching it. Usually the claim adopts: Launch calls the
// executor's Recover on the process the attempt was running. An attempt
// whose launch had started nothing (Relaunch) is launched afresh instead:
// still launching (or resuming), nothing pinned with its open segment and
// either never handed to its executor or bound to a sandbox or container
// first (relaunchable). Nothing ran, so it isn't failed and doesn't count towards its
// retries; the old epoch's writes are already fenced, so its launch can
// only stop.
func (s *Scheduler) ClaimRecovery(ctx context.Context, id domain.ID) (Attempt, error) {
	return s.claimRecovery(ctx, id, true)
}

// relaunchable reports whether a lost attempt's launch had started
// nothing: still launching (or resuming), nothing pinned with its open
// segment, and either known never to have been handed to its executor
// (InvokePending) or bound to a sandbox or container first (Isolated),
// which holds every process until it is pinned. An executor called without
// isolation may have started a process before recording any metadata, so
// that launch is adopted (and fails closed when it can't be), never
// relaunched; so is a segment that doesn't say (no Invoke), such as one an
// earlier release began.
func relaunchable(state AttemptState) bool {
	n := len(state.Segments)
	if n == 0 {
		return false
	}
	g := state.Segments[n-1]
	if g.EndedAt != nil || g.Sandbox != nil || g.Container != nil {
		return false
	}
	if state.LaunchState != "launching" && state.LaunchState != "resuming" {
		return false
	}
	return g.Invoke == InvokePending || g.Invoke == InvokeCalled && g.Isolated
}

func (s *Scheduler) claimRecovery(ctx context.Context, id domain.ID, mayRelaunch bool) (attempt Attempt, err error) {
	state, err := s.InspectAttempt(ctx, id)
	if err != nil {
		return attempt, err
	}
	if mayRelaunch && relaunchable(state) {
		// Nothing runs yet, so it waits as a start does, unclaimed: launched
		// now it would fail, and spend a retry.
		if err = s.notRunning(ctx, state); err != nil {
			return attempt, err
		}
	}
	executor, err := s.executorFor(state)
	if err != nil {
		return attempt, err
	}
	var relaunch bool
	var claimed AttemptState
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		current, e := attemptState(tx, id)
		if e != nil {
			return e
		}
		if current.Epoch != state.Epoch {
			return storage.ErrConflict
		}
		execution, e := tx.Execution(id)
		if e != nil {
			return e
		}
		if execution.State != domain.ExecutionRunning {
			return storage.ErrInvalid
		}
		relaunch = mayRelaunch && relaunchable(current)
		// A segment is lease-held time, measured as the deadline budget
		// measures it: recovery keeps the deadline, so the lost-lease gap
		// stays in the segment it interrupted. The split only marks where a
		// new owner took over, so another try at a recovery that adopted
		// nothing (Adoption) goes on in the segment the first one began. An
		// attempt that isn't recovering lost a run it had (Await), so the
		// first try is still to come.
		again := current.Adoption != nil && current.LaunchState == "recovering"
		if n := len(current.Segments); n > 0 && current.Segments[n-1].EndedAt == nil && !again {
			now := s.now()
			pin, container := current.Segments[n-1].Sandbox, current.Segments[n-1].Container
			current.endSegment(now, false)
			if relaunch {
				current.beginSegment(Segment{StartedAt: now, Recovered: true, Relaunched: true, Invoke: InvokePending})
			} else {
				current.beginSegment(Segment{StartedAt: now, Recovered: true, Sandbox: pin, Container: container})
			}
		}
		ref, e := tx.Claim(id, s.options.Owner, s.options.LeaseDuration)
		if e != nil {
			return e
		}
		attempt.Lease = ref
		current.Epoch, current.Excluded = ref.Epoch, false
		if relaunch {
			// Asked again, the provider answers for now.
			current.NoCapacity = nil
			// The launch starts again: a fresh launch records its metadata
			// anew, a resume keeps the parked metadata it resumes from.
			if current.LaunchState == "launching" {
				current.Recovery, current.RecoveryRecorded = domain.Payload{}, false
			}
		} else {
			current.LaunchState = "recovering"
		}
		// An unapplied toolbelt declaration belongs to the segment being
		// adopted (wait registration clears it before any resume). A crash
		// between the declaration and the host's handshake must not drop
		// it, so it moves to the recovering epoch.
		if current.Declaration != nil {
			current.Declaration.Epoch = ref.Epoch
		}
		if e = putAttemptState(tx, current); e != nil {
			return e
		}
		if e = ArmExecutionDeadlineInTx(tx, s.now(), current, ref); e != nil {
			return e
		}
		claimed = current
		attempt.Request, e = s.requestInTx(tx, current, ref, "")
		return e
	})
	if err != nil {
		return Attempt{}, err
	}
	if relaunch {
		attempt.pending = &pendingLaunch{state: claimed, executor: executor, resume: claimed.LaunchState == "resuming", relaunch: true}
	} else {
		attempt.pending = &pendingLaunch{state: state, executor: executor, recovering: true}
	}
	attempt.claimed = claimed
	return attempt, nil
}

// Observe waits for the attempt's result (Await) and applies it (Complete).
func (s *Scheduler) Observe(ctx context.Context, attempt Attempt) error {
	result, err := s.Await(ctx, attempt)
	if err != nil {
		return err
	}
	return s.Complete(ctx, attempt.Lease, result)
}

// Await waits outside storage for the attempt's one structured result. A
// handle returns its outcome once (an out-of-process executor forgets the
// handle as it answers), so a caller that must apply the result again passes
// the same result to Complete rather than awaiting again. When the handle
// fails, the failure is applied to the attempt and returned. One that can't
// tell what its run is doing, or whether one it lost can be adopted again
// (extension.ErrAdoptionUnavailable), ends nothing: Await returns
// ErrAdoptionPending, and the run is recovered as after a restart.
func (s *Scheduler) Await(ctx context.Context, attempt Attempt) (extension.Result, error) {
	if attempt.Handle == nil {
		return extension.Result{}, storage.ErrInvalid
	}
	result, err := attempt.Handle.Wait(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return extension.Result{}, ctx.Err()
		}
		if extension.AdoptionUnavailable(err) {
			return extension.Result{}, s.deferAdoption(ctx, attempt.Lease, undecided(attempt.Request.Context), err)
		}
		summary, failed := "executor observation failed", ErrExecutorCall
		if cause := FailureCause(err); cause != "" {
			summary += ": " + cause
			failed = errors.Join(ErrExecutorCall, failureCause(cause))
		}
		return extension.Result{}, errors.Join(failed, s.fail(ctx, attempt.Lease, extension.Result{Outcome: domain.FailedOutcome(domain.FailureExecutor, summary)}, byHost, false, err))
	}
	return result, nil
}

// failureCause carries a failed observation's safe cause on the error
// Observe returns, so the host's diagnostic can say it too; it wraps no
// executor error, which callers must not classify.
type failureCause string

func (c failureCause) Error() string { return string(c) }

// maxFailureCause bounds the cause a failed attempt's summary carries.
const maxFailureCause = 500

// FailureCause is what an executor's error says went wrong, when it says so
// in a form safe to show: an extension.OperationError's code and message
// (a refusal, written for the reader). Any other error yields "", since its
// text may carry provider output or credentials.
func FailureCause(err error) string {
	var known failureCause
	if errors.As(err, &known) {
		return string(known)
	}
	var op *extension.OperationError
	if !errors.As(err, &op) || op.Code == "" {
		return ""
	}
	cause := strings.ToValidUTF8(op.Code+": "+op.Message, "")
	if len(cause) > maxFailureCause {
		cause = strings.ToValidUTF8(cause[:maxFailureCause], "")
	}
	return cause
}

// ExecutorCause is the safe account of a failed executor call for a
// diagnostic: an authored error's code and message, or that the connection
// closed. An unauthored error's text stays in the extension's log.
func ExecutorCause(err error) string {
	if cause := FailureCause(err); cause != "" {
		return cause
	}
	var p *protocol.Error
	if errors.As(err, &p) {
		cause := strings.ToValidUTF8(p.Code+": "+p.Message, "")
		if len(cause) > maxFailureCause {
			cause = strings.ToValidUTF8(cause[:maxFailureCause], "")
		}
		return cause
	}
	if errors.Is(err, protocol.ErrTransport) {
		return "transport closed"
	}
	return ""
}

// fail ends the attempt as failed. origin says whose result.Outcome is: byHost
// only for one the host made itself, never for one that was reported to it.
func (s *Scheduler) fail(ctx context.Context, ref domain.LeaseRef, result extension.Result, origin OutcomeOrigin, excluded bool, cause error) error {
	var hint *RetryHint
	var provider RetryHintProvider
	if errors.As(cause, &provider) {
		value := provider.RetryHint()
		hint = &value
	}
	return s.transact(ctx, &ref, func(tx storage.Tx) error {
		result := result
		if err := withoutReleased(tx, ref.ExecutionID, &result); err != nil {
			return err
		}
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		state, err := attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		if err = CancelExecutionDeadlineInTx(tx, x.ID); err != nil {
			return err
		}
		state.Excluded = excluded
		// Whatever failed it came after its lookups.
		state.LaunchState, state.Adoption = "failed", nil
		state.Origin = &origin
		state.Result, state.landedAt = &result, s.now()
		state.turnOutput(result)
		if err = putAttemptState(tx, state); err != nil {
			return err
		}
		// A failed attempt's proved injections were taken in like its
		// claimed inputs: the retry does not see them again either.
		if err = consumeInjectedInTx(tx, x, state.Declaration, result.ConsumedInputs); err != nil {
			return err
		}
		if err = endOutageTryInTx(tx, s.now(), x.WorkID); err != nil {
			return err
		}
		if hint != nil {
			return s.failureWithHintInTx(tx, x, result, s.now(), hint)
		}
		return s.failureInTx(tx, x, result, s.now())
	})
}

// Fail applies a failure the attempt's executor reported.
func (s *Scheduler) Fail(ctx context.Context, ref domain.LeaseRef, result extension.Result) error {
	return s.failReported(ctx, ref, result, OutcomeOrigin{})
}
func (s *Scheduler) failReported(ctx context.Context, ref domain.LeaseRef, result extension.Result, origin OutcomeOrigin) error {
	if result.Outcome.Kind != domain.OutcomeFailed {
		return extension.ErrInvalid
	}
	if err := extension.ValidateResult(result); err != nil {
		return err
	}
	var cause error
	if result.RetryHint != nil {
		cause = resultHint{*result.RetryHint}
	}
	return s.fail(ctx, ref, result, origin, true, cause)
}

// resultHint presents a structured result's retry hint to the failure path
// exactly as an executor error's RetryHintProvider would be.
type resultHint struct{ hint RetryHint }

func (h resultHint) Error() string        { return "executor retry hint" }
func (h resultHint) RetryHint() RetryHint { return h.hint }

// UnstorableResultSummary is the summary of an attempt failed because the
// store refuses the data it ended with (outcomeData).
const UnstorableResultSummary = "The result's data couldn't be stored: its schema isn't a namespaced name such as core.turn.v1, or its JSON is missing, malformed or nested too deeply."

// withStorableData is o with data in place of its own, which the store would
// refuse each time, so that the attempt would never end. An attempt that was
// to complete or hand back fails instead, and failed says so: the retry policy
// runs it again or whoever asked hears that it failed, never an answer with
// nothing in it.
func withStorableData(o domain.Outcome, data domain.Payload) (_ domain.Outcome, failed bool) {
	o.Data = data
	if o.Kind != domain.OutcomeCompleted && o.Kind != domain.OutcomeHandoff {
		return o, false
	}
	o.Kind, o.Summary = domain.OutcomeFailed, UnstorableResultSummary
	return o, true
}

// Complete applies the attempt's result. Accepted input not yet routed never
// holds it back: the Work stays ready for that input, and completes once
// none of it turned out to be for it (SettleCompleted). A result the attempt
// can no longer take, because it ended while its turn ran (a fence took the
// lease), still keeps what that turn wrote up to the stop (RecordStopped,
// #647), and the refusal is returned.
func (s *Scheduler) Complete(ctx context.Context, ref domain.LeaseRef, result extension.Result) error {
	// Best effort: the next turn on the account is told again. Only the
	// account's latest reading is kept, so the run's record has none.
	_ = s.notePlanUsage(ctx, ref, result.Plan)
	result.Plan = nil
	var origin OutcomeOrigin
	if data, err := outcomeData(result.Outcome.Data); err != nil {
		result.Outcome, origin.HostSaid = withStorableData(result.Outcome, domain.Payload{})
	} else {
		result.Outcome.Data = data
	}
	var met *MetOutage
	if result.Outcome.Kind == domain.OutcomeFailed {
		var refused *extension.NoCapacityError
		if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
			state, e := attemptState(tx, ref.ExecutionID)
			if e == nil && state.Epoch == ref.Epoch {
				refused, met = state.NoCapacity, state.MetOutage
			}
			return e
		}); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if refused != nil {
			return s.holdForCapacity(ctx, ref, refused)
		}
	}
	if result.Outcome.Kind != domain.OutcomeFailed || result.Permanent {
		result.Limit, result.Outage, met = nil, nil, nil
	}
	if result.Limit != nil {
		result.Outage = nil
	} else if result.Outage != nil || met != nil {
		held, err := s.completeOutage(ctx, ref, result, met)
		if err != nil {
			return s.recordLate(ctx, ref, result, err)
		}
		if held {
			if s.options.Toolbelt != nil {
				s.options.Toolbelt.options.CutOffs.forget(ref.ExecutionID)
			}
			return nil
		}
		result.Outage = nil
	}
	if result.Limit != nil {
		held, err := s.completeLimited(ctx, ref, result)
		if err != nil {
			return s.recordLate(ctx, ref, result, err)
		}
		if held {
			if s.options.Toolbelt != nil {
				s.options.Toolbelt.options.CutOffs.forget(ref.ExecutionID)
			}
			return nil
		}
		result.Limit = nil
	} else if result.Outcome.Kind != domain.OutcomeFailed {
		// Best effort: a limit nobody forgot lifts at its time.
		_ = s.answered(ctx, ref)
	}
	retried, err := s.retryCutOff(ctx, ref, result)
	if err == nil && !retried {
		err = s.complete(ctx, ref, result, origin)
	}
	if err != nil {
		return s.recordLate(ctx, ref, result, err)
	}
	if s.options.Toolbelt != nil {
		s.options.Toolbelt.options.CutOffs.forget(ref.ExecutionID)
	}
	return nil
}

// complete applies a result that ends the attempt or parks it. origin is whose
// its outcome is so far: a declared outcome, or the host's refusal of one
// without the result it owes, takes its place here.
func (s *Scheduler) complete(ctx context.Context, ref domain.LeaseRef, result extension.Result, origin OutcomeOrigin) error {
	if result.Outcome.Kind != domain.OutcomeFailed || result.Permanent {
		// A hint where it means nothing is the executor's mistake, but it
		// is no reason to lose the result.
		result.RetryHint = nil
	}
	if err := extension.ValidateResult(result); err != nil {
		return err
	}
	var declared *ToolbeltDeclaration
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error { var e error; declared, e = declarationInTx(tx, ref); return e }); err != nil {
		return err
	}
	if declared != nil && declared.Wait != nil {
		// The finished/suspended segment is the trusted handshake that turns
		// the earlier toolbelt wait request into durable registration.
		result.Outcome = domain.Outcome{Kind: domain.OutcomeWaiting, Summary: result.Outcome.Summary, Data: result.Outcome.Data}
		// How to retry a failure says nothing about a turn that waits.
		result.RetryHint, result.Permanent, result.Limit, result.Outage = nil, false, nil, nil
		if err := extension.ValidateResult(result); err != nil {
			return err
		}
		if err := s.registerDeclaredWait(ctx, ref, *declared, result); err != nil {
			return err
		}
		if len(declared.Subscriptions) > 0 {
			// Best effort: a failure leaves the durable pending entry for the
			// next ReconcileSubscriptions pass.
			_ = s.installPendingSubscriptions(ctx, 20, func() bool { return true })
		}
		return nil
	}
	if declared != nil && declared.Outcome != nil {
		// An outcome the agent declared keeps the turn data the executor
		// reported (its status, report and result) unless it gave its own,
		// so it has the same shape whoever declared it.
		outcome := *declared.Outcome
		origin = OutcomeOrigin{AgentData: true}
		if data, err := outcomeData(outcome.Data); err != nil {
			// A release before #1938 recorded it unchecked, and the
			// attempt has been recovered ever since.
			outcome, origin.HostSaid = withStorableData(outcome, result.Outcome.Data)
			origin.AgentData = false
		} else if data.Schema == "" {
			outcome.Data, origin.AgentData = result.Outcome.Data, false
		}
		result.Outcome = outcome
	}
	if result.Outcome.Kind == domain.OutcomeCompleted {
		var missing bool
		if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
			var e error
			missing, e = s.resultMissingInTx(tx, ref, result.Outcome)
			return e
		}); err != nil {
			return err
		}
		if missing {
			// The parent would hear an empty success: fail the attempt
			// instead, so the retry policy runs it again or the Work fails.
			result.Outcome = domain.Outcome{Kind: domain.OutcomeFailed, Summary: MissingResultSummary, Data: result.Outcome.Data}
			origin.HostSaid = true
		}
	}
	if result.Outcome.Kind == domain.OutcomeWaiting {
		return s.acknowledgeWaiting(ctx, ref, result)
	}
	if result.Outcome.Kind == domain.OutcomeFailed {
		return s.failReported(ctx, ref, result, origin)
	}
	return s.transact(ctx, &ref, func(tx storage.Tx) error {
		result := result
		if err := withoutReleased(tx, ref.ExecutionID, &result); err != nil {
			return err
		}
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		w, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		if result.Outcome.Kind == domain.OutcomeHandoff && s.options.WorkKinds[w.Kind].RunOnce {
			result.Outcome.Kind = domain.OutcomeCompleted
		}
		if err = CancelExecutionDeadlineInTx(tx, x.ID); err != nil {
			return err
		}
		x.State = domain.ExecutionCompleted
		if result.Outcome.Kind == domain.OutcomeHandoff {
			x.State = domain.ExecutionHandoff
		}
		x.Outcome = &result.Outcome
		publishArtifacts(&x, result.Artifacts)
		if err = tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		state, err := attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		state.Excluded = true
		state.LaunchState = string(x.State)
		state.Origin = &origin
		state.Result, state.landedAt = &result, s.now()
		state.turnOutput(result)
		if err = putAttemptState(tx, state); err != nil {
			return err
		}
		if err = consumeInjectedInTx(tx, x, state.Declaration, result.ConsumedInputs); err != nil {
			return err
		}
		w.State = domain.WorkReady
		if result.Outcome.Kind == domain.OutcomeCompleted && !s.options.WorkKinds[w.Kind].Standing {
			if w.State, err = completedWorkInTx(tx, w, x.ID); err != nil {
				return err
			}
		}
		if err = tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		if err = workEndedInTx(tx, s.now(), w); err != nil {
			return err
		}
		if err = resetRetryInTx(tx, w.ID); err != nil {
			return err
		}
		if err = s.turnEndedInTx(tx, x, s.now()); err != nil {
			return err
		}
		if result.Outcome.Kind == domain.OutcomeHandoff && state.AutoContinueHandoff {
			return s.handoffContinuationInTx(tx, x, s.now())
		}
		return nil
	})
}
func (s *Scheduler) Handoff(ctx context.Context, ref domain.LeaseRef, outcome domain.Outcome) error {
	if outcome.Kind != domain.OutcomeHandoff {
		return extension.ErrInvalid
	}
	return s.Complete(ctx, ref, extension.Result{Outcome: outcome})
}

// Timeout applies the open segment's deadline under the attempt's lease, as
// the deadline's Timer would: it accepts the same core.execution.timeout
// Event and settles it (ProcessExecutionTimeout). An attempt that can be
// interrupted and resumed has its turn ended; any other fails.
func (s *Scheduler) Timeout(ctx context.Context, ref domain.LeaseRef) error {
	var intent string
	err := s.transact(ctx, &ref, func(tx storage.Tx) error {
		intent = ""
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil {
			return err
		}
		if state.Deadline.IsZero() || s.now().Before(state.Deadline) {
			return storage.ErrInvalid
		}
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		parent, err := executionTriggerInTx(tx, x)
		if err != nil {
			return err
		}
		event := executionTimeoutEvent(state, parent)
		event.ReceivedAt = s.now()
		accepted, _, err := AcceptDerivedInTx(tx, s.now(), s.options.CausalLimits, state.ScopeID, parent, event)
		if errors.Is(err, ErrCausalRejected) {
			if err = CancelExecutionDeadlineInTx(tx, x.ID); err != nil {
				return err
			}
			return rejectExecutionTimeoutInTx(tx, s.now(), event)
		}
		if err != nil {
			return err
		}
		if accepted.Routed {
			return storage.ErrConflict
		}
		intent, err = s.expireInTx(tx, x, state, accepted)
		return err
	})
	if err == nil && intent != "" {
		_ = s.DispatchControl(ctx, intent)
	}
	return err
}
func (s *Scheduler) Cancel(ctx context.Context, id domain.ID) error { return s.router.Cancel(ctx, id) }

// ConfirmStopped is trusted host authority after verified process/resource
// exclusion, never an executor-facing acknowledgement. The expected epoch fences
// a delayed confirmation from a process that has since been adopted again.
func (s *Scheduler) ConfirmStopped(ctx context.Context, id domain.ID, expectedEpoch uint64) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		state, err := attemptState(tx, id)
		if err != nil {
			return err
		}
		if state.Epoch != expectedEpoch {
			return storage.ErrConflict
		}
		x, err := tx.Execution(id)
		if err != nil {
			return err
		}
		if !x.State.Terminal() {
			return storage.ErrInvalid
		}
		state.Excluded = true
		return putAttemptState(tx, state)
	})
}

// hostEnv is the host's values of the variables the binding's pass_env
// names (validated with the configuration), those set. A reserved name
// never crosses, whatever the configuration says.
func (s *Scheduler) hostEnv(names []string) map[string]string {
	lookup := s.options.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	var out map[string]string
	for _, name := range names {
		if domain.ReservedEnv(name) {
			continue
		}
		if value, ok := lookup(name); ok {
			if out == nil {
				out = map[string]string{}
			}
			out[name] = value
		}
	}
	return out
}
