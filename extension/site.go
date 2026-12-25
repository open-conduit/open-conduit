package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A site is a machine a container provider runs launches on, when that
// machine isn't the host. A container provider that chooses where a launch
// runs (one remote, a pool of them) implements ContainerPlacer: it places
// an execution before anything is acquired for it, and runs commands at
// the placement. The host hands the placement to the attempt's resource
// provider as a Site (ResourceAcquisition.Site), so a workspace can be made
// where the run executes rather than on the host's disk and copied there.
//
// The two providers never learn each other's business: the container
// provider knows nothing of what is run at its site (git, say), and the
// resource provider nothing of how it is reached (ssh, a pool). The host
// composes them.

// ErrSiteUnavailable means a command couldn't be run at a site: the site
// can't be reached, or its provider can't name it any more. A command that
// ran and failed is not an error but a SiteResult with its exit code.
var ErrSiteUnavailable = errors.New("site unavailable")

// ErrSiteGone means a site is gone for good, with everything on it: its
// provider knows the machine was destroyed and never gives the placement
// again. It is also ErrSiteUnavailable, for a caller that only asks whether
// the command ran. A resource provider told it has nothing left to clean up
// there and settles what it kept (ResourceReport.Lost), where plain
// ErrSiteUnavailable is worth another try. A provider that can't tell a
// destroyed machine from one it can't reach, or a placement it never gave,
// answers ErrSiteUnavailable.
var ErrSiteGone = fmt.Errorf("%w: it is gone for good", ErrSiteUnavailable)

// SiteCommand is one command to run at a site: its argv, the directory it
// runs in ("" for the site's home), its environment (nothing of the site's
// own but what its provider always sets, such as PATH), its stdin and how
// long it may take (0 for the provider's default). Toolbelt, set only by
// the host for a command run on an execution's behalf, is that execution's
// toolbelt socket, which the provider makes reachable at the same path for
// the command, as it does for a launch, so git there signs in through the
// toolbelt's transport and no credential crosses to the site. TokenFile,
// set with it, is the host's file holding the execution's toolbelt token:
// the provider puts a copy at the same path at the site, owner-only,
// before the command runs, as a launch's copy of what the host shares
// does.
type SiteCommand struct {
	Argv      []string
	Dir       string
	Env       []string
	Stdin     []byte
	Timeout   time.Duration
	Toolbelt  string
	TokenFile string
}

// SiteResult is a command's exit code and output. A provider may bound
// the output it returns; Truncated says it did.
type SiteResult struct {
	ExitCode       int
	Stdout, Stderr []byte
	Truncated      bool
}

// Site is a placement a resource provider may act at. ID names it stably,
// for the provider's own records (a lease kept at a site records it). Run
// runs one command there, within the same boundary and grant as a launch
// at that site.
type Site interface {
	ID() string
	Run(ctx context.Context, cmd SiteCommand) (SiteResult, error)
}

// Placement is where a container provider placed an execution: its ID,
// stable for as long as the machine is the same one, and the Daemon that
// a container created there reports (ContainerCreated.Daemon), so the host
// can prove the launch ran where the resource was made. Summary is a line
// for history. Store names the store the placement reaches
// (ContainerStorer), "" for none: placements that share one give the same
// name.
type Placement struct {
	ID, Daemon, Summary, Store string
}

// ContainerPlacer is an optional ContainerProvider capability: a provider
// that runs launches on a machine of its own choosing.
//
//   - Place chooses the machine for an execution under a binding's
//     container policy (ContainerPolicy.Paths is empty: nothing is acquired
//     yet). Prefer is the placement the Work last ran at, "" for none: a
//     provider places there when it still can, so the Work's workspace is
//     reused; when it can't (the machine is gone) it places elsewhere. A
//     provider whose machines are all full refuses with ErrNoCapacity (or a
//     NoCapacityError), which holds the Work without spending a retry; one
//     that can't place for any other reason refuses with
//     ErrSandboxUnavailable.
//   - SiteRun runs a command at a placement Place gave, for any binding
//     that uses the provider, after the execution too (a reconcile). A
//     placement the provider can't name or reach is ErrSiteUnavailable;
//     one whose machine it knows was destroyed (with the run's container,
//     say) is ErrSiteGone, which it goes on answering.
//
// Plan then plans on ContainerPolicy.Placement, and the container Create
// makes there reports the placement's Daemon.
type ContainerPlacer interface {
	Place(ctx context.Context, owner ResourceOwner, policy ContainerPolicy, prefer string) (Placement, error)
	SiteRun(ctx context.Context, placement string, cmd SiteCommand) (SiteResult, error)
}

// SiteID is the ID the host gives the site of a placement: the container
// provider's name and the placement's own ID, so two providers' placements
// never share one. SplitSiteID reverses it.
func SiteID(provider, placement string) string { return provider + "/" + placement }

// SplitSiteID returns the provider and placement a SiteID names.
func SplitSiteID(id string) (provider, placement string, ok bool) {
	provider, placement, ok = strings.Cut(id, "/")
	return provider, placement, ok && provider != "" && placement != ""
}

// PlacedSite is a placement bound as a Site. The host makes one; a
// resource provider only uses it.
type PlacedSite struct {
	Provider string
	Placer   ContainerPlacer
	At       Placement
	// Toolbelt and TokenFile, when set, are given to every command
	// (SiteCommand.Toolbelt and TokenFile), which also gets the toolbelt's
	// OS_ENDPOINT and OS_TOKEN_FILE, after its own environment, so `os`
	// there reaches the execution's toolbelt.
	Toolbelt, TokenFile string
	// Env, when set, is the run's environment layer from the extensions
	// (ExecutionContext.Env): every command gets it under its own
	// environment (ApplyEnv), so git there reaches the repository as the
	// run's git will, through the toolbelt's git transport.
	Env map[string]string
	// StoreSpace and StoreFor say whose the site's store is (StoreRun): the
	// installation and scope, and the resource provider's type. Without both
	// the site has none.
	StoreSpace, StoreFor string
}

func (s PlacedSite) ID() string { return SiteID(s.Provider, s.At.ID) }

func (s PlacedSite) Run(ctx context.Context, cmd SiteCommand) (SiteResult, error) {
	if len(cmd.Argv) == 0 {
		return SiteResult{}, errors.New("site command: empty argv")
	}
	return s.Placer.SiteRun(ctx, s.At.ID, s.command(cmd))
}

// command is cmd with the execution's toolbelt and the run's environment
// layer.
func (s PlacedSite) command(cmd SiteCommand) SiteCommand {
	cmd.Toolbelt, cmd.TokenFile = s.Toolbelt, s.TokenFile
	if len(s.Env) > 0 {
		cmd.Env = layered(s.Env, cmd.Env)
	}
	if s.Toolbelt != "" && s.TokenFile != "" {
		cmd.Env = append(append([]string{}, cmd.Env...), "OS_ENDPOINT=unix://"+s.Toolbelt, "OS_TOKEN_FILE="+s.TokenFile)
	}
	return cmd
}

// layered is a command's environment over the run's layer: the layer's
// variables, then the command's own (ApplyEnv, so git config the command
// sets extends the layer's), sorted.
func layered(layer map[string]string, env []string) []string {
	vars := map[string]string{}
	ApplyEnv(vars, layer)
	own := map[string]string{}
	for _, kv := range env {
		if name, value, ok := strings.Cut(kv, "="); ok {
			own[name] = value
		}
	}
	ApplyEnv(vars, own)
	out := make([]string, 0, len(vars))
	for name, value := range vars {
		out = append(out, name+"="+value)
	}
	slices.Sort(out)
	return out
}

// SiteResolver gives the Site an ID names (Resource.Site), for a resource
// provider to act on what it made there after the acquisition: a
// reconcile or sweep removing a workspace. A command run through it gets
// no toolbelt and no run environment. The host resolves only a site it
// gave the resource provider's type in an acquisition, of a container
// provider a binding still pairs with that type, and refuses any other
// with ErrSiteUnavailable, as it does a site whose provider can't be
// reached. A site whose provider says it is gone for good answers a command
// with ErrSiteGone.
type SiteResolver func(ctx context.Context, id string) (Site, error)

// ResourceSiteUser is an optional ResourceProvider capability: one that
// makes resources at sites. The host gives it its SiteResolver once,
// before it is first reconciled or swept, and asks it whether a resource
// config can only be made at a site (NeedsSite), so config check can
// refuse a binding whose container provider doesn't place launches.
type ResourceSiteUser interface {
	UseSites(SiteResolver)
	NeedsSite(config json.RawMessage) bool
}
