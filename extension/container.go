package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// A container sandbox runs an executor's process in a container the host
// owns. It is a separate contract from the process sandbox (B09) and shares
// its rules: the binding's config is the grant, an executor's needs are only
// checked against it, the host's protected set always applies, and anything
// the host can't check or enforce refuses the launch.
//
// An executor sees a ContainerBroker with three calls: Launch, which
// creates the container (not started) and returns the argv its wrapper
// runs to start and attach to it, and Adopt and Reattach, in Recover. Stopping, reconciling,
// collecting and removing containers are the host's (StopContainer,
// ReconcileContainers, CollectContainer, RemoveContainers): executors never
// see them, and there is no Signal call for executors.

// The labels every container the host creates carries.
const (
	// ContainerLabelHost names the Open Conduit installation (a random ID
	// made once and kept in its state, ContainerHosts), so two daemons on
	// one container daemon never touch each other's containers.
	ContainerLabelHost = "dev.open-conduit.host"
	// ContainerLabelExecution is the execution the container belongs to.
	ContainerLabelExecution = "dev.open-conduit.execution"
	// ContainerLabelWork is the Work its execution is for, so a launch
	// can find what another execution of the Work left uncollected.
	ContainerLabelWork = "dev.open-conduit.work"
	// ContainerLabelSegment is the attempt segment it was created for.
	ContainerLabelSegment = "dev.open-conduit.segment"
	// ContainerLabelDigest is the digest of the plan it was created from.
	ContainerLabelDigest = "dev.open-conduit.digest"
)

// ContainerSegmentAttach is the ContainerLabelSegment of an operator's
// attach container. Reconcile leaves a running one alone; a segment's
// launch removes it.
const ContainerSegmentAttach = "attach"

// ContainerTermMarker is the file the container's entry stub writes in the
// launch's run directory when the container is sent TERM. A TERM the host
// didn't send makes the segment's result interrupted, whatever its code.
const ContainerTermMarker = ".open-conduit-term"

var (
	// ErrContainerRunning means a container of the execution is still
	// running, so no other may launch beside it (container_running).
	ErrContainerRunning = errors.New("a container of the execution is running")
	// ErrContainerUnconfirmed means the host couldn't confirm a container's
	// state: its daemon is unreachable, or is not the daemon the container
	// was pinned on. Replacement stays blocked until it can.
	ErrContainerUnconfirmed = errors.New("container state unconfirmed")
	// ErrContainerFailed means a provider couldn't do what the host asked of
	// containers it already has (Signal, Stop, Inspect, List, Remove,
	// Collect), and says why in words meant for the operator: a provider
	// wraps it with its reason, on one line, which the daemon's log and doctor
	// show. The reason is never a credential. An error that wraps none of the
	// contract's own is taken as not written for the operator, and from a
	// package's process only "internal error" reaches the host.
	ErrContainerFailed = errors.New("container operation failed")
	// ErrNoCapacity means a container provider has nowhere to put the launch
	// now (its pool is full) and nothing about the launch is wrong. Place,
	// Plan or Create may refuse with it, or with a NoCapacityError that says
	// when to ask again, as long as nothing has started. The host returns
	// the claim and holds the Work: no retry is spent.
	ErrNoCapacity = errors.New("no container capacity")
)

// NoCapacityError is ErrNoCapacity with the provider's account of it.
// Reason is a line for the Work's history, so it carries no credential.
// RetryAt, when set, is when to ask again; nil leaves that to the host's
// backoff. It is a hint: the host bounds it.
//
// InUse says the containers the host already has from the provider are why
// there is no room, so removing one may make some. The host then tries the
// Work that has waited longest as soon as it removes one, and RetryAt is
// only for room that comes free where the host can't see it. A provider
// leaves it false for a reason a removal doesn't fix (a quota used up, a
// platform short of machines): the Work waits for its time.
//
// ReasonCode is the provider's own word for why, for a reason worth telling
// the person who asked, such as a quota used up: a lower-case word in the
// shape of a turn status (domain.ValidTurnStatus), or the host ignores it.
// The host keeps no list of them. Naming one says that Reason is fit to show
// to that person. A pool that is only busy names none.
//
// EndsAt, when set, is when the cause ends, however far off. It is apart from
// RetryAt, since something else may lift the cause sooner; nil says nobody
// knows.
type NoCapacityError struct {
	Reason     string
	RetryAt    *time.Time
	InUse      bool       `json:",omitempty"`
	ReasonCode string     `json:",omitempty"`
	EndsAt     *time.Time `json:",omitempty"`
	// Provider is the type of the container provider that refused. The host
	// sets it (BoundContainer); a provider's own is ignored.
	Provider string `json:",omitempty"`
	// Executor marks a refusal by the executor's extension rather than a
	// container provider, so the Work's history names the right capacity.
	Executor bool `json:",omitempty"`
}

func (e *NoCapacityError) Error() string {
	if e.Reason == "" {
		return ErrNoCapacity.Error()
	}
	return ErrNoCapacity.Error() + ": " + e.Reason
}

// Is makes a NoCapacityError match ErrNoCapacity.
func (e *NoCapacityError) Is(target error) bool { return target == ErrNoCapacity }

// ContainerRef identifies a container: the provider's ID and its labels.
type ContainerRef struct {
	ID     string
	Labels map[string]string
}

// ContainerState is a provider's view of one container. Daemon is the ID of
// the container daemon that answered. Gone means that daemon was reached
// and holds no such container; an error, not Gone, means it couldn't be
// asked. Mounts are the host paths the container mounts.
type ContainerState struct {
	Ref       ContainerRef
	Daemon    string
	Image     string
	Running   bool
	Gone      bool
	ExitCode  int
	StartedAt time.Time
	Mounts    []string
}

// ContainerPolicy is the operator's policy for one launch: the binding's
// container config (ContainerConfigSchema, the grant) and this attempt's
// paths.
//
// Placement is the placement the provider gave the execution
// (ContainerPlacer.Place), "" when it places nothing: the provider plans
// and creates there.
type ContainerPolicy struct {
	Config    domain.Payload
	Paths     SandboxPaths
	Placement string
}

// ContainerPlan is what a provider will create: the image pinned by digest,
// a one-line Summary and Data, the effective policy (mounts, network,
// limits), for history. Digest pins the plan: the host computes it from
// Image and Data.
type ContainerPlan struct {
	Image, Digest, Summary string
	Data                   domain.Payload
}

// ContainerCreated is a container created and not started: its reference,
// the daemon it was created on, and the argv and environment the
// executor's wrapper runs to start it, attached, and wait for its exit.
//
// Argv and Env reach the run: the wrapper runs with them, beside the
// executor. A credential the provider resolves for its connection
// (ContainerConfig.Connection) never goes in them, nor in the plan, the
// labels or the reference: a helper that must reach the provider's API
// from there reads a short-lived, narrow credential the provider writes to
// its own owner-only records. The host refuses a launch that carries one
// (ContainerBinding.Withheld).
//
// Record, when set, is the provider's own record of the container: what
// it needs to reattach to the container from another host
// (ContainerReattacher), which its records there, kept on the host that
// created it, don't survive. The host pins it with the segment, in the
// shared store, and hands it back to Reattach. It is the host's record,
// so a provider trusts it as it trusts its own; it carries no credential
// (the host refuses one it resolved, as for Argv and Env) and is at most
// MaxContainerRecord bytes.
//
// Size, when set, is the machine the provider actually provisioned for the
// container: what a platform rounded the binding's limits up to, the
// instance type a VM provider picked, or its own default when the binding
// set no limits. The host pins it with the segment and the usage record
// carries it in place of the binding's limits. A provider that can't tell
// leaves it nil, and the record falls back to the limits and says so. The
// host refuses a size that is incomplete (a reported size gives both CPUs
// and MemoryBytes). Reattach's is ignored: the container keeps the size it
// was pinned with.
//
// Replays, on Reattach's answer only, says the new wrapper writes the
// run's whole output from its start (ContainerReattacher), so an executor
// starts its copy of it afresh. Without it the new wrapper relays only
// what the run writes from the reattach on, and an executor keeps what it
// has and adds to it.
type ContainerCreated struct {
	Ref       ContainerRef
	Daemon    string
	Argv, Env []string
	Record    *domain.Payload
	Size      *ContainerSize
	Replays   bool
}

// ContainerSize is a machine's size: CPUs, which may be fractional, and
// memory in bytes.
type ContainerSize struct {
	CPUs        float64 `json:",omitempty"`
	MemoryBytes int64   `json:",omitempty"`
}

// MaxContainerRecord is the largest ContainerCreated.Record the host pins.
const MaxContainerRecord = 64 << 10

// ContainerProvider is an optional extension that runs launches in
// containers. Core never calls it; the host binds it to an attempt.
//
//   - Plan applies the policy and checks every need against it, as a
//     SandboxProvider does. It never widens the policy.
//   - Create creates the plan's container with labels and never starts it.
//   - Signal sends a signal to a running container; Stop stops it within
//     grace, then kills it.
//   - Inspect reports one container (Gone when its daemon holds none).
//   - List reports every container carrying the owner's labels; an owner
//     with no ExecutionID lists every container of the host and then, as
//     stopped entries carrying the execution's labels, anything else the
//     provider made for an execution that would outlive it (a network, a
//     volume), so reconcile removes what a launch or removal cut short
//     left. A listing that fails is an error, never an empty list.
//   - Remove removes the container and what the provider made for it (a
//     gateway, a network). Removing one that is gone, or that is already
//     being removed, is not an error: only Inspect or List says it is gone.
//
// A failure of any but Plan and Create says why as ErrContainerFailed.
//
// When the engine the containers run on can't be reached or doesn't answer in
// time, any of them fails with an OutageError that names it, which the error may
// wrap: a launch it stops is held until the engine answers, and spends no retry.
// An engine that refused what it was asked, or one that is set up wrong, has
// answered.
type ContainerProvider interface {
	Plan(ctx context.Context, owner ResourceOwner, policy ContainerPolicy, needs SandboxNeeds, launch SandboxLaunch) (ContainerPlan, error)
	Create(ctx context.Context, plan ContainerPlan, labels map[string]string) (ContainerCreated, error)
	Signal(ctx context.Context, ref ContainerRef, signal string) error
	Stop(ctx context.Context, ref ContainerRef, grace time.Duration) error
	Inspect(ctx context.Context, ref ContainerRef) (ContainerState, error)
	List(ctx context.Context, owner ResourceOwner) ([]ContainerState, error)
	Remove(ctx context.Context, ref ContainerRef) error
}

// ContainerForwarder is an optional ContainerProvider capability: a
// provider whose containers can't reach a host socket (Docker on macOS,
// where the socket can't cross the VM) reach the execution's toolbelt
// through a TCP address the host serves for that execution instead.
// Forward names the address to listen on for a binding's container config,
// or "" when its containers reach the socket itself. The host asks before
// each launch and recovery and serves the toolbelt there itself.
type ContainerForwarder interface {
	Forward(ctx context.Context, config domain.Payload) (string, error)
}

// ContainerForwardDeliverer is an optional ContainerForwarder capability:
// a provider whose runs share no filesystem with the host (another
// machine, a VM or task of their own) is handed the forward's material
// (ForwardMaterial) by the host instead of finding it in the run
// directory. The host delivers it whenever it changes for a running
// container: once the launch's container is created (before its wrapper
// starts it), and on each recovery, after a daemon restart or takeover
// has served the forward again under a new CA, port and possibly
// address, both when the container's wrapper is still alive (Adopt) and
// when a new one takes over (Reattach). DeliverForward must put the
// material where the run's client reads it, replacing what was there,
// before it returns: the files beside the run's toolbelt path
// (ForwardMaterial.Files) and the token at the run's token file. It never
// goes in argv, the environment, ContainerCreated.Record or anything else
// the host pins or records. An error fails the launch, or leaves the
// recovered segment to be adopted on a later try (ErrAdoptionUnavailable).
type ContainerForwardDeliverer interface {
	DeliverForward(ctx context.Context, ref ContainerRef, m ForwardMaterial) error
}

// ContainerForwardDelivering is optional beside ContainerForwardDeliverer,
// as ContainerCollecting is beside ContainerCollector: Delivering false
// means the provider's runs read the material from the host's files.
type ContainerForwardDelivering interface {
	ForwardDelivering() bool
}

// DeliversForward reports whether p is handed the forward's material.
func DeliversForward(p ContainerProvider) bool {
	if _, ok := p.(ContainerForwardDeliverer); !ok {
		return false
	}
	if d, ok := p.(ContainerForwardDelivering); ok {
		return d.ForwardDelivering()
	}
	return true
}

// ContainerCollector is an optional ContainerProvider capability: a
// provider whose containers write somewhere other than the host's own
// paths (another machine) brings back what an exited container wrote, as
// the container's wrapper does when the run ends. The host collects an
// exited container before Adopt returns its exit and before it removes it
// (a launch removing what an earlier one left, RemoveContainers,
// reconcile, an attach's detach), so a run whose wrapper died, with the
// daemon that ran it, still brings its work back.
//
// Collect brings back only what the run was granted to write, with what a
// normal end leaves out left out (a read-only need such as .git/config,
// what the host protects). Collecting a container already collected, by
// its wrapper or by Collect, changes nothing, so a change the host made
// since is never undone; one with nothing to collect (gone, never
// started, something the provider made beside a container) is nil. A
// running container is an error. Any error keeps the container: it is
// neither adopted nor removed, and the host collects it again next time.
type ContainerCollector interface {
	Collect(ctx context.Context, ref ContainerRef) error
}

// ContainerCollecting is optional beside ContainerCollector, for an
// adapter that implements Collect whether or not its provider collects (a
// package's, whose manifest says): Collecting false means it collects
// nothing, and the host treats it as a provider that doesn't collect.
type ContainerCollecting interface {
	Collecting() bool
}

// Collects reports whether p collects its containers' output.
func Collects(p ContainerProvider) bool {
	if _, ok := p.(ContainerCollector); !ok {
		return false
	}
	if c, ok := p.(ContainerCollecting); ok {
		return c.Collecting()
	}
	return true
}

// ErrContainerUncollected means an exited container's output could not be
// collected (ContainerCollector), so the host keeps the container.
var ErrContainerUncollected = errors.New("container output not collected")

// CollectContainer collects ref's output when p is a ContainerCollector,
// and is nil for any other provider. Its error is ErrContainerUncollected.
func CollectContainer(ctx context.Context, p ContainerProvider, ref ContainerRef) error {
	if !Collects(p) {
		return nil
	}
	if err := p.(ContainerCollector).Collect(ctx, ref); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrContainerUncollected, ref.ID, outageOrText(err))
	}
	return nil
}

// RemoveContainer is how the host removes a container: collected first
// (CollectContainer), and kept when that fails.
func RemoveContainer(ctx context.Context, p ContainerProvider, ref ContainerRef) error {
	if err := CollectContainer(ctx, p, ref); err != nil {
		return err
	}
	return p.Remove(ctx, ref)
}

// ContainerReattacher is an optional ContainerProvider capability: a
// provider whose containers outlive the wrapper that started them, because
// they run off the host and the wrapper only watches them (the ssh
// provider's runs), gives a recovered segment a new wrapper for its pinned
// container, so the segment carries on instead of being stopped and
// retried. The host calls it once it has proved the container is the one
// pinned (Inspect), for a segment whose wrapper is gone: the daemon that
// ran it restarted, or another host took the state over.
//
// The new wrapper does what the first did from the run's attach on: it
// re-establishes the run's way back to the toolbelt (at.Paths.Toolbelt,
// reached from the path the run was launched with), gives the run the
// execution's current token (at.TokenFile, in place of the one it was
// launched with, which the host has revoked), relays the host's signals,
// waits for the run's exit, brings back what it wrote to this host's
// paths (at.Map) and exits with its status. A container that has exited
// already is collected the same way, and the wrapper exits with its
// status at once.
//
// The new wrapper writes on its own standard output and error what the
// run writes to each from the reattach on, until it exits. A provider
// that keeps the run's output where the run is, never only on the
// wrapper's connection, writes everything the run has written since its
// start first, and says so (ContainerCreated.Replays): an executor whose
// result is the run's output (a transcript on stdout) then has all of it
// from the new wrapper alone, even on a host that never had the first
// wrapper's, and starts its own copy afresh. Without Replays, the
// executor keeps the copy it has and adds to it.
//
// What comes back to this host's paths is what the run changed, and what
// this host lacks of what the run has. A path this host has that the run
// didn't change is this host's own (an executor's file in its run
// directory, made again here), and is left as it is.
//
// Only one wrapper may act for a run: once a new one attaches, an earlier
// wrapper still alive (its host cut off rather than gone) neither signals,
// stops nor collects the run. Reattach changes nothing on a refusal, and
// its error is the reason the segment is retried instead.
type ContainerReattacher interface {
	Reattach(ctx context.Context, ref ContainerRef, at ContainerReattach) (ContainerCreated, error)
}

// ContainerReattaching is optional beside ContainerReattacher, as
// ContainerCollecting is beside ContainerCollector: Reattaching false means
// the provider can't reattach.
type ContainerReattaching interface {
	Reattaching() bool
}

// Reattaches reports whether p can reattach to its containers.
func Reattaches(p ContainerProvider) bool {
	if _, ok := p.(ContainerReattacher); !ok {
		return false
	}
	if r, ok := p.(ContainerReattaching); ok {
		return r.Reattaching()
	}
	return true
}

// ContainerReattach is what a reattach is given: the segment's pin, with
// the paths the run was launched with (Pin.Paths) and the provider's
// record (Pin.Record), and this host's paths for the same roles. The run
// keeps the paths it was launched with for its whole life; Map says where
// each is on this host.
type ContainerReattach struct {
	Pin ContainerPin
	// Paths are this host's: Run is the executor's run directory for the
	// segment here, Toolbelt the execution's socket, Records its container
	// records and Home the Work's home. Workspace and Site are the pin's
	// when the workspace is at the site.
	Paths SandboxPaths
	// TokenFile holds the execution's token for the lease epoch that
	// adopts the segment.
	TokenFile string
	// SameHost says the host reattaching is the one that launched the
	// container (the pin's Instance is its own), so a path the run was
	// launched with that Map doesn't move is still this host's. Two
	// machines whose state directories share a path are not the same host.
	SameHost bool
}

// Map is where a path the run was launched with is on this host: beneath
// the pinned run directory, Work home, records directory, toolbelt socket
// or token file, the same place beneath this host's, and ok. A path under
// none of them is returned as it is, with ok false, and the provider
// decides: a grant the operator named by an absolute path is the same on
// every host that has it, as the config is, but what the old host made in
// its own state directory isn't here.
func (r ContainerReattach) Map(path string) (string, bool) {
	from := r.Pin.Paths
	if from == nil {
		return path, false
	}
	pairs := [][2]string{{from.Run, r.Paths.Run}, {from.Home, r.Paths.Home}, {from.Records, r.Paths.Records}, {from.Toolbelt, r.Paths.Toolbelt}, {r.Pin.TokenFile, r.TokenFile}}
	best := -1
	for i, p := range pairs {
		if p[0] == "" || p[1] == "" || !Within(path, []string{p[0]}) {
			continue
		}
		if best < 0 || len(p[0]) > len(pairs[best][0]) {
			best = i
		}
	}
	if best < 0 {
		return path, false
	}
	p := pairs[best]
	return filepath.Join(p[1], strings.TrimPrefix(path, p[0])), true
}

// ContainerExit is what Adopt found when a recovered segment's wrapper was
// dead and its container had exited: the container's exit code, and
// whether it was stopped by a TERM the host didn't send.
type ContainerExit struct {
	Exited      bool
	ExitCode    int
	Interrupted bool
}

// ContainerBroker is what an executor sees in ExecutionContext.Container: a
// provider bound to the attempt by the host. It is nil unless the binding
// declares a container.
type ContainerBroker interface {
	// Launch creates the launch's container and returns the argv and
	// environment its wrapper runs in place of the executor's, with
	// Signals SandboxTerm. Any error means nothing may run.
	Launch(ctx context.Context, needs SandboxNeeds, launch SandboxLaunch) (SandboxPlan, error)
	// Adopt proves a recovered segment's container is the one pinned. With
	// its wrapper alive (alive), the segment is adopted as it runs. With
	// the wrapper dead, an exited container's exit is returned as the
	// segment's result, once its output is collected (ContainerCollector).
	// Anything else is ErrNotAdoptable, but for a provider that couldn't
	// answer, collect or deliver the forward: that says nothing against the
	// run, and is ErrAdoptionUnavailable.
	Adopt(ctx context.Context, alive bool) (ContainerExit, error)
	// Reattach gives a recovered segment whose wrapper is gone a new one
	// for its pinned container, when the provider can reattach
	// (ContainerReattacher): the plan's argv and environment are what the
	// executor's new wrapper runs, with Signals SandboxTerm, and what the
	// run changed in its run directory comes back to run, the executor's
	// for the segment on this host. When the plan's Replays is set, the new
	// wrapper writes the run's whole output, from its start, on its own
	// standard output and error, so the executor starts its copy afresh;
	// otherwise it writes only what the run writes from now on, and the
	// executor adds that to the copy it has (ContainerReattacher). The
	// container must be the one pinned, and running or exited but not
	// removed. Anything else is ErrNotAdoptable, and the segment is
	// stopped and retried as before, or ErrAdoptionUnavailable as Adopt's.
	Reattach(ctx context.Context, run string) (SandboxPlan, error)
}

// ContainerPin is what the host records with a segment for its container:
// the provider, the plan's digest and summary, the image digest, the
// container daemon's ID, the container's ID, the run directory and when it
// was pinned. The container must start after At. A segment whose workspace
// was at its site (Resource.Site) also records the workspace's path there
// and the site, so an attach to the Work's session goes back to it. CPUs
// and Memory are the limits the binding planned for the container, in its
// config's terms; zero says it set none and the provider's default applied.
// Size is the size the provider reported it provisioned
// (ContainerCreated.Size), nil when it reported none.
//
// Paths are the host paths the container was launched with (its workspace,
// run directory, toolbelt socket, records and the Work's home) and
// TokenFile the token file it was given: the run keeps them for its whole
// life, so a reattach on another host maps them to its own
// (ContainerReattach.Map). Record is the provider's own record of the
// container (ContainerCreated.Record). Instance is the launching host's
// identity (ContainerBinding.Instance). A pin from before they were kept
// has none, and its container can't be reattached.
type ContainerPin struct {
	Provider, Digest, Summary, Image, Daemon, ID, Run string
	At                                                time.Time
	Workspace, Site                                   string          `json:",omitempty"`
	CPUs                                              float64         `json:",omitempty"`
	Memory                                            string          `json:",omitempty"`
	Size                                              *ContainerSize  `json:",omitempty"`
	Paths                                             *SandboxPaths   `json:",omitempty"`
	TokenFile                                         string          `json:",omitempty"`
	Record                                            *domain.Payload `json:",omitempty"`
	Instance                                          string          `json:",omitempty"`
}

// ContainerEgress is how a provider holds a binding's network.allow. Every
// provider says which in the same words (Describe), in its plan's summary
// and in doctor, so an operator reads the same guarantee whichever
// provider runs the launch.
type ContainerEgress string

const (
	// EgressEnforced: the run's only way out is the egress gateway (the
	// gateway package or its released image), which reaches only the hosts
	// network.allow lists and refuses a name that resolves inward.
	EgressEnforced ContainerEgress = "enforced"
	// EgressAdvisory: network.allow is checked against the hosts the
	// executor declares (ContainerBinding), but the run reaches whatever
	// its own network lets it.
	EgressAdvisory ContainerEgress = "advisory"
)

// Describe is the egress as an operator reads it: "network.allow
// enforced: <how>" or "network.allow advisory: <how>", how being the
// provider's own account of the run's way out.
func (e ContainerEgress) Describe(how string) string {
	return "network.allow " + string(e) + ": " + how
}

// ContainerConfigSchema labels a binding's container config.
const ContainerConfigSchema = "core.config.container.v1"

// ContainerConfig is a binding's container config: the grant. Image must be
// pinned by digest. Write and Read are host paths the container may write
// or read ({workspace}, {run} and ~ expand); Network.Allow the outbound
// hosts; Limits its resources. Provider holds the provider's own settings.
//
// Connection names the connection the provider reaches its API with (a
// cloud account, a registry login, a cluster): one of a type the
// provider's package declares, granted by the binding's scope. The
// provider resolves its secrets with secret.resolve, in the owner's scope,
// when it needs them; the host gives them to no one else, and never to the
// run (ContainerCreated).
type ContainerConfig struct {
	Image      string   `json:"image"`
	Connection string   `json:"connection,omitempty"`
	Write      []string `json:"write,omitempty"`
	Read       []string `json:"read,omitempty"`
	Network    struct {
		Allow []string `json:"allow,omitempty"`
	} `json:"network,omitzero"`
	Limits   ContainerLimits `json:"limits,omitzero"`
	Provider json.RawMessage `json:"provider,omitempty"`
}

// ContainerLimits are a container's resource limits; zero is the
// provider's default.
type ContainerLimits struct {
	CPUs   float64 `json:"cpus,omitempty"`
	Memory string  `json:"memory,omitempty"`
	PIDs   int     `json:"pids,omitempty"`
}

var imageDigest = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// connectionID is the shape of a connection's id in config.
var connectionID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// ParseContainerConfig reads a binding's container config strictly. An
// image not pinned by digest is refused, as is a path that isn't absolute
// or a placeholder, or a negative limit. Its refusal is a *ConfigError
// naming every field that is wrong, for a provider to return as its own.
func ParseContainerConfig(raw []byte) (ContainerConfig, error) {
	var c ContainerConfig
	if err := DecodeConfig(raw, &c); err != nil {
		return ContainerConfig{}, err
	}
	ce := &ConfigError{}
	if !imageDigest.MatchString(c.Image) {
		ce.Add("/image", "invalid_image", "container image must be pinned by digest (name@sha256:<64 hex digits>)")
	}
	for _, l := range []struct {
		field string
		paths []string
	}{{"write", c.Write}, {"read", c.Read}} {
		for i, p := range l.paths {
			if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "~/") && p != "~" && !strings.HasPrefix(p, "{workspace}") && !strings.HasPrefix(p, "{run}") {
				ce.Add(ConfigPointer(l.field, i), "invalid_path", "a container path must be absolute, under ~, or start with {workspace} or {run}")
			}
		}
	}
	if c.Connection != "" && !connectionID.MatchString(c.Connection) {
		ce.Add("/connection", "invalid_connection", "connection must be a connection id")
	}
	for i, h := range c.Network.Allow {
		if h == "" || strings.ContainsAny(h, "/ ") {
			ce.Add(ConfigPointer("network", "allow", i), "invalid_host", "network.allow takes hosts, each a host or host:port without a scheme or path")
		}
	}
	if c.Limits.CPUs < 0 {
		ce.Add("/limits/cpus", "out_of_range", "limits.cpus must not be negative")
	}
	if c.Limits.PIDs < 0 {
		ce.Add("/limits/pids", "out_of_range", "limits.pids must not be negative")
	}
	if err := ce.Err(); err != nil {
		return ContainerConfig{}, err
	}
	return c, nil
}

// memoryLimit is a memory limit as Docker reads one (go-units'
// RAMInBytes): a number, an optional space and an optional unit.
var memoryLimit = regexp.MustCompile(`^(?i)([0-9]+(?:\.[0-9]+)?) ?([kmgtp])?i?b?$`)

// ParseMemory reads a memory limit as a binding writes it (ContainerLimits)
// into bytes, as Docker reads one: a number, which may be fractional, with
// an optional unit, k, m, g, t or p, each a power of 1024, case-insensitive
// and optionally followed by i, b or ib ("8g", "8192m", "8Gi", "8 GiB" and
// "8gb" are all 8 GiB; "1.5g" is 1.5 GiB, rounded down to a whole byte).
// The host never refuses a limit it can't read: limits.memory is the
// provider's to read, and a usage record leaves out a size it can't convert.
func ParseMemory(s string) (int64, error) {
	m := memoryLimit.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("memory %q must be a number with an optional unit (k, m, g, t or p)", s)
	}
	shift := map[string]int{"": 0, "k": 10, "m": 20, "g": 30, "t": 40, "p": 50}[strings.ToLower(m[2])]
	n, ok := new(big.Float).SetPrec(256).SetString(m[1])
	if !ok {
		return 0, fmt.Errorf("memory %q must be a number with an optional unit (k, m, g, t or p)", s)
	}
	bytes, _ := n.SetMantExp(n, shift).Int(nil)
	if !bytes.IsInt64() {
		return 0, fmt.Errorf("memory %q is too large", s)
	}
	return bytes.Int64(), nil
}

// ContainerReason is the structured failure reason for a Launch error:
// container_running, no_capacity, provider_unavailable (ReasonOutage),
// sandbox_denied or sandbox_unavailable.
func ContainerReason(err error) string {
	if errors.Is(err, ErrContainerRunning) {
		return "container_running"
	}
	if errors.Is(err, ErrNoCapacity) {
		return "no_capacity"
	}
	if errors.Is(err, ErrOutage) {
		return ReasonOutage
	}
	return SandboxReason(err)
}
