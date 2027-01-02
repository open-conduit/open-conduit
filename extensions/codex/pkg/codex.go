// Package codexext packages the Codex CLI executor (extensions/codex) as an
// installable subprocess extension served over protocol version 1 through
// protocol/sdk, the way extensions/shell/pkg serves the shell executor. Nothing
// in the daemon knows about Codex: a binding names executor "codex" once
// this package is installed (or bundled beside the binary), and the host
// binds it from the capabilities its manifest declares.
//
// Across the boundary a turn's output is written through
// artifact.* (sdk.Artifacts), recovery metadata through
// execution.persist_recovery, the workspace through resource.*, the
// Works' threads and handoff notes through kv.* (sdk.Store), and the
// segments live in the extension's state directory.
// Segments are detached process groups, so they outlive the extension
// process, and a restarted extension adopts them through executor.recover.
package codexext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/codex"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Name is the package's and the executor's registration name.
const Name = codex.Name

// Version is this package build's own version.
const Version = "0.1.0"

// maintainTask releases the threads of Work that is finished or gone.
const maintainTask = Name + "-maintain"

// Manifest declares the executor's capabilities (interrupt, inject,
// resume, workspace, the MCP toolbelt, a container), its stop, forget,
// sweep, live and interactive launch controls, and that it says which workspace mode a
// binding requests, which playbook it starts on and how to probe for codex
// in a container's image.
func Manifest() protocol.Manifest {
	c := codex.Capabilities()
	return protocol.Manifest{Protocol: []int{protocol.Version}, Name: Name, Version: Version, Title: "Codex",
		Summary: "Runs agent turns on the Codex CLI, with the toolbelt over MCP.",
		Command: protocol.HostRunCommand(Name),
		Provides: protocol.Provides{Executors: []protocol.ExecutorDecl{{Name: Name,
			Capabilities: protocol.FromCapabilities(c),
			Controls:     protocol.Controls{Stop: true, Forget: true, Sweep: true, Live: true, InteractiveLaunch: true, TakenIn: true, Account: true},
			ResourceMode: true, Playbook: true, VersionProbe: true, LaunchNeeds: true, SessionPaths: codex.SessionPaths(), Fields: codex.BindingFields()}},
			Setup:      protocol.DeclareSetup(codex.Setup.SetupInfo()),
			Tasks:      []protocol.TaskDecl{{Name: maintainTask, IntervalSeconds: 30}},
			Checks:     []protocol.CheckDecl{{Name: codex.InstalledCheckName, Offline: true}, {Name: codex.AuthCheckName, Deep: true}, {Name: codex.ConfigCheckName, Config: true}, {Name: codex.PlaybookCheckName, Offline: true}},
			WorkErased: true}}
}

// executor creates the codex executor on first use, once the host has
// configured the package. Its state directory is the one that Host was
// given at initialize: the Host serving the package knows it from the first
// request on, where a pointer to the server, set once the server is already
// serving, may still be nil when the first run arrives.
type executor struct {
	host *atomic.Pointer[sdk.Host]
	mu   sync.Mutex
	e    *codex.Executor
}

// get is the executor. A call that comes before configure, or one that
// can't make the executor, is refused and leaves nothing behind, so the
// next call tries again.
func (x *executor) get() (*codex.Executor, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.e != nil {
		return x.e, nil
	}
	host := x.host.Load()
	if host == nil || host.StateDir() == "" {
		return nil, errors.New("codex extension: not configured")
	}
	self, err := sdk.Self()
	if err != nil {
		return nil, err
	}
	// The executor's state is in the directory the host names for it,
	// <state>/executors/codex, as in process: its runs are then under
	// the root the host's sandbox and container guards know.
	state := filepath.Join(host.StateDir(), "codex")
	if named := host.ExecutorDir(Name); named != "" {
		if err := moveState(state, named); err != nil {
			return nil, err
		}
		state = named
	}
	// Segments run this extension again, under the host's multicall
	// or from its own binary alike.
	e, err := codex.New(codex.Options{StateDir: state, Store: hostStore{x.host}, Artifacts: hostArtifacts{x.host}, Driver: append(self, codex.SegmentCommand)})
	if err != nil {
		return nil, err
	}
	x.e = e
	return e, nil
}

// moveState moves the state an earlier version kept in the package's own
// directory (old) to the executor's (dir), once, the first time dir
// doesn't exist: the Works' threads and the runs' directories go with it.
// A link is left at old, so a segment still running under its old path
// writes on into the same directory.
func moveState(old, dir string) error {
	info, err := os.Lstat(old)
	if err != nil || !info.IsDir() {
		return nil
	}
	if _, err := os.Lstat(dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := os.Rename(old, dir); err != nil {
		return fmt.Errorf("codex extension: move its state to %s: %v", dir, err)
	}
	return os.Symlink(dir, old)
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

func (x *executor) Capabilities() domain.Capabilities { return codex.Capabilities() }

// InteractiveLaunch needs no state of the executor's: `init --with codex`
// asks for it before anything runs.
func (x *executor) InteractiveLaunch(_ context.Context, r extension.InteractiveLaunchRequest) (extension.InteractiveLaunchSpec, error) {
	return codex.InteractiveLaunch(r), nil
}
func (x *executor) LaunchNames() []string { return nil }
func (x *executor) ResourceMode(raw json.RawMessage) string {
	return codex.ResourceMode(raw)
}
func (x *executor) Playbook(raw json.RawMessage) string { return codex.Playbook(raw) }

// VersionProbe is `codex --version` as a container launch runs it, which
// the container provider's doctor check runs in the binding's image.
func (x *executor) VersionProbe(raw json.RawMessage) ([]string, []string) {
	return codex.VersionProbe(raw)
}

// LaunchNeeds is what every confined launch of a binding config needs, so
// config check refuses a container grant that could never satisfy it.
func (x *executor) LaunchNeeds(raw json.RawMessage) extension.SandboxNeeds {
	return codex.LaunchNeeds(raw)
}
func (x *executor) ConfigWarnings(raw json.RawMessage) []string {
	return codex.ConfigWarnings(raw)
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
			return codex.ValidateConfigWithResource(p.Config, p.SecretNames, p.Resource)
		},
		Executors: map[string]extension.Executor{Name: x},
		WorkErased: func(ctx context.Context, _ *sdk.Host, erased extension.WorkErasure) ([]domain.CorrelationKey, error) {
			e, err := x.get()
			if err != nil {
				return nil, err
			}
			return nil, e.EraseWork(ctx, erased.Work)
		},
		Setups: map[string]extension.Setup{codex.Setup.SetupInfo().Type: codex.Setup},
		Tasks: map[string]func(context.Context, *sdk.Host) error{maintainTask: func(ctx context.Context, _ *sdk.Host) error {
			e, err := x.get()
			if err != nil {
				return err
			}
			return e.Maintain(ctx)
		}},
		// codex-auth runs only when doctor checks secrets (Deep), with the
		// secrets each binding's runs would be given.
		CheckRuns: map[string]func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error){
			codex.InstalledCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return codex.CheckInstalled(ctx, p.Config, nil), nil
			},
			codex.ConfigCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return modelprovider.RunCheck(ctx, codex.ConfigCheck(), p.Config), nil
			},
			codex.PlaybookCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return modelprovider.RunCheck(ctx, codex.PlaybookCheck(), p.Config), nil
			},
			codex.AuthCheckName: func(ctx context.Context, h *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return codex.CheckAuth(ctx, p.Config, codex.AuthOptions{Secrets: func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error) {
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
