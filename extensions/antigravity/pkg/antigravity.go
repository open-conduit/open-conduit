// Package antigravityext packages the Antigravity CLI executor
// (extensions/antigravity) as an installable subprocess extension served over
// protocol version 1 through protocol/sdk, the way extensions/codex/pkg serves
// the Codex one. Nothing in the daemon knows about Antigravity: a binding names
// executor "antigravity" once this package is installed (or bundled beside the
// binary), and the host binds it from the capabilities its manifest declares.
//
// Across the boundary a turn's output is written through
// artifact.* (sdk.Artifacts), recovery metadata through
// execution.persist_recovery, the workspace through resource.*, the
// Works' conversations and handoff notes through kv.* (sdk.Store), and the
// segments live in the extension's state directory. Segments are detached
// process groups, so they outlive the extension process, and a restarted
// extension adopts them through executor.recover.
package antigravityext

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/antigravity"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Name is the package's and the executor's registration name.
const Name = antigravity.Name

// Version is this package build's own version.
const Version = "0.1.0"

// maintainTask releases the conversations of Work that is finished or gone.
const maintainTask = Name + "-maintain"

// Manifest declares the executor's capabilities (interrupt, inject,
// resume, workspace, the MCP toolbelt, a container), its stop, forget,
// sweep, live and interactive launch controls, and that it says which workspace mode a
// binding requests, which playbook it starts on and how to probe for agy
// in a container's image.
func Manifest() protocol.Manifest {
	c := antigravity.Capabilities()
	return protocol.Manifest{Protocol: []int{protocol.Version}, Name: Name, Version: Version, Title: "Antigravity",
		Summary: "Runs agent turns on Google's Antigravity CLI, with the toolbelt over MCP.",
		Command: protocol.HostRunCommand(Name),
		Provides: protocol.Provides{Executors: []protocol.ExecutorDecl{{Name: Name,
			Capabilities: protocol.FromCapabilities(c),
			Controls:     protocol.Controls{Stop: true, Forget: true, Sweep: true, Live: true, InteractiveLaunch: true, TakenIn: true, Account: true},
			ResourceMode: true, Playbook: true, VersionProbe: true, LaunchNeeds: true, SessionPaths: antigravity.SessionPaths(), LaunchNames: antigravity.LaunchNames(), Fields: antigravity.BindingFields()}},
			Setup:      protocol.DeclareSetup(antigravity.Setup.SetupInfo()),
			Tasks:      []protocol.TaskDecl{{Name: maintainTask, IntervalSeconds: 30}},
			Checks:     []protocol.CheckDecl{{Name: antigravity.InstalledCheckName, Offline: true}, {Name: antigravity.AuthCheckName, Deep: true}, {Name: antigravity.ConfigCheckName, Config: true}, {Name: antigravity.PlaybookCheckName, Offline: true}},
			WorkErased: true}}
}

// executor creates the antigravity executor on first use, once the host has
// configured the package. Its state directory is the one that Host was
// given at initialize: the Host serving the package knows it from the first
// request on, where a pointer to the server, set once the server is already
// serving, may still be nil when the first run arrives.
type executor struct {
	host *atomic.Pointer[sdk.Host]
	mu   sync.Mutex
	e    *antigravity.Executor
}

// get is the executor. A call that comes before configure, or one that
// can't make the executor, is refused and leaves nothing behind, so the
// next call tries again.
func (x *executor) get() (*antigravity.Executor, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.e != nil {
		return x.e, nil
	}
	host := x.host.Load()
	if host == nil || host.StateDir() == "" {
		return nil, errors.New("antigravity extension: not configured")
	}
	// The executor's state is in the directory the host names for it,
	// <state>/executors/antigravity, as in process: its runs are then under
	// the root the host's sandbox and container guards know.
	state := host.ExecutorDir(Name)
	if state == "" {
		state = filepath.Join(host.StateDir(), Name)
	}
	e, err := antigravity.New(antigravity.Options{StateDir: state, Store: hostStore{x.host}, Artifacts: hostArtifacts{x.host}})
	if err != nil {
		return nil, err
	}
	x.e = e
	return e, nil
}

// hostStore is sdk.Store over the connection's host, retrying a
// transaction whose keys moved under it.
type hostStore struct{ host *atomic.Pointer[sdk.Host] }

func (s hostStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return storage.Retry(sdk.NewStore(s.host.Load()), storage.DefaultRetry).Transact(ctx, g, fn)
}

// hostArtifacts is sdk.Artifacts over the connection's host.
type hostArtifacts struct{ host *atomic.Pointer[sdk.Host] }

func (a hostArtifacts) Create(ctx context.Context, media string) (storage.ArtifactWriter, error) {
	return sdk.NewArtifacts(a.host.Load()).Create(ctx, media)
}
func (a hostArtifacts) Open(ctx context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	return sdk.NewArtifacts(a.host.Load()).Open(ctx, ref)
}
func (a hostArtifacts) Delete(ctx context.Context, ref storage.ArtifactRef) error {
	return sdk.NewArtifacts(a.host.Load()).Delete(ctx, ref)
}

func (x *executor) Capabilities() domain.Capabilities { return antigravity.Capabilities() }

// InteractiveLaunch needs no state of the executor's: `init --with agy` asks
// for it before anything runs.
func (x *executor) InteractiveLaunch(_ context.Context, r extension.InteractiveLaunchRequest) (extension.InteractiveLaunchSpec, error) {
	return antigravity.InteractiveLaunch(r), nil
}
func (x *executor) LaunchNames() []string { return antigravity.LaunchNames() }
func (x *executor) ResourceMode(raw json.RawMessage) string {
	return antigravity.ResourceMode(raw)
}
func (x *executor) Playbook(raw json.RawMessage) string { return antigravity.Playbook(raw) }

// VersionProbe is `agy --version` as a container launch runs it, which
// the container provider's doctor check runs in the binding's image.
func (x *executor) VersionProbe(raw json.RawMessage) ([]string, []string) {
	return antigravity.VersionProbe(raw)
}

// LaunchNeeds is what every confined launch of a binding config needs, so
// config check refuses a container grant that could never satisfy it.
func (x *executor) LaunchNeeds(raw json.RawMessage) extension.SandboxNeeds {
	return antigravity.LaunchNeeds(raw)
}
func (x *executor) ConfigWarnings(raw json.RawMessage) []string {
	return antigravity.ConfigWarnings(raw)
}
func (x *executor) Run(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	e, err := x.get()
	if err != nil {
		return nil, err
	}
	return e.Run(ctx, r)
}
func (x *executor) Resume(ctx context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	e, err := x.get()
	if err != nil {
		return nil, err
	}
	return e.Resume(ctx, r, state)
}
func (x *executor) Recover(ctx context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	e, err := x.get()
	if err != nil {
		return nil, err
	}
	return e.Recover(ctx, r, state)
}
func (x *executor) Interrupt(ctx context.Context, id domain.ID) error {
	e, err := x.get()
	if err != nil {
		return err
	}
	return e.Interrupt(ctx, id)
}
func (x *executor) Inject(ctx context.Context, id domain.ID, ev domain.Event) error {
	e, err := x.get()
	if err != nil {
		return err
	}
	return e.Inject(ctx, id, ev)
}
func (x *executor) TakenIn(ctx context.Context, id domain.ID) ([]domain.ID, error) {
	e, err := x.get()
	if err != nil {
		return nil, err
	}
	return e.TakenIn(ctx, id)
}
func (x *executor) Live(ctx context.Context, id domain.ID, tail int64) ([]extension.LiveOutput, error) {
	e, err := x.get()
	if err != nil {
		return nil, err
	}
	return e.Live(ctx, id, tail)
}
func (x *executor) Account(ctx context.Context, r extension.AccountRequest) (extension.Account, error) {
	e, err := x.get()
	if err != nil {
		return extension.Account{}, err
	}
	return e.Account(ctx, r)
}
func (x *executor) Stop(ctx context.Context, id domain.ID, epoch uint64) error {
	e, err := x.get()
	if err != nil {
		return err
	}
	return e.Stop(ctx, id, epoch)
}
func (x *executor) Forget(ctx context.Context, id domain.ID) error {
	e, err := x.get()
	if err != nil {
		return err
	}
	return e.Forget(ctx, id)
}
func (x *executor) SweepState(ctx context.Context, known extension.ExecutionKnownFunc) (extension.StateSweepReport, error) {
	e, err := x.get()
	if err != nil {
		return extension.StateSweepReport{}, err
	}
	return e.SweepState(ctx, known)
}

// Build returns the served extension.
func Build() *sdk.Extension {
	host := &atomic.Pointer[sdk.Host]{}
	x := &executor{host: host}
	return &sdk.Extension{Manifest: Manifest(),
		Configure: func(_ context.Context, h *sdk.Host, _ protocol.ConfigureParams) (protocol.ConfigureResult, error) {
			host.Store(h)
			return protocol.ConfigureResult{}, nil
		},
		Validate: func(_ context.Context, p protocol.ValidateParams) error {
			if p.Kind != protocol.ValidateExecutor {
				return nil
			}
			return antigravity.ValidateConfigWithResource(p.Config, p.SecretNames, p.Resource)
		},
		Executors: map[string]extension.Executor{Name: x},
		WorkErased: func(ctx context.Context, _ *sdk.Host, erased extension.WorkErasure) ([]domain.CorrelationKey, error) {
			e, err := x.get()
			if err != nil {
				return nil, err
			}
			return nil, e.EraseWork(ctx, erased.Work)
		},
		Setups: map[string]extension.Setup{antigravity.Setup.SetupInfo().Type: antigravity.Setup},
		Tasks: map[string]func(context.Context, *sdk.Host) error{maintainTask: func(ctx context.Context, _ *sdk.Host) error {
			e, err := x.get()
			if err != nil {
				return err
			}
			return e.Maintain(ctx)
		}},
		// antigravity-auth runs only when doctor checks secrets (Deep), with the
		// secrets each binding's runs would be given.
		CheckRuns: map[string]func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error){
			antigravity.InstalledCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return antigravity.CheckInstalled(ctx, p.Config, antigravity.CLI{}), nil
			},
			antigravity.ConfigCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return modelprovider.RunCheck(ctx, antigravity.ConfigCheck(), p.Config), nil
			},
			antigravity.PlaybookCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return modelprovider.RunCheck(ctx, antigravity.PlaybookCheck(), p.Config), nil
			},
			antigravity.AuthCheckName: func(ctx context.Context, h *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return antigravity.CheckAuth(ctx, p.Config, antigravity.AuthOptions{Secrets: func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error) {
					return h.BindingSecrets(ctx, scope, binding, names...)
				}}), nil
			},
		}}
}

var _ interface {
	extension.Executor
	extension.InterruptExecutor
	extension.InjectExecutor
	extension.ResumeExecutor
	extension.StopExecutor
	extension.IntakeExecutor
	extension.LiveExecutor
	extension.AccountExecutor
	extension.ForgetExecutor
	extension.StateSweeper
	extension.ResourceModer
	extension.ConfigWarner
	extension.VersionProber
	extension.LaunchNeeder
} = (*executor)(nil)
