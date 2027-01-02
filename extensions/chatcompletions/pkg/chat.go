// Package chatcompletionsext packages the Chat Completions executor
// (extensions/chatcompletions) as an installable subprocess extension
// served over protocol version 1 through protocol/sdk. Nothing in the
// daemon knows about it: a binding names executor chat-completions once
// this package is installed (or bundled beside the binary), and the host
// binds it from the capabilities its manifest declares.
//
// Across the boundary the transcript is written through artifact.*
// (sdk.Artifacts), recovery metadata through execution.persist_recovery,
// and the Works' conversations and the attempts' results are kept in the
// extension's KV (sdk.Store), so a daemon on another host or an empty state
// directory has them. An attempt is a loop in this process, so
// it ends with the process: a restarted extension returns a recorded
// result through executor.recover, and the runtime's next attempt carries
// the Work's conversation on.
package chatcompletionsext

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
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Name is the package's and the executor's registration name.
const Name = chatcompletions.Name

// Version is this package build's own version.
const Version = "0.1.0"

// maintainTask is the housekeeping task: it releases the conversations of
// finished Work (chatcompletions.Executor.Maintain).
const maintainTask = Name + "-maintain"

// Manifest declares the executor's capabilities (interrupt, inject,
// resume and the toolbelt it calls itself), its stop, forget, live and
// continuity controls, its housekeeping task, and that it says which playbook a binding starts on.
func Manifest() protocol.Manifest {
	c := chatcompletions.Capabilities()
	return protocol.Manifest{Protocol: []int{protocol.Version}, Name: Name, Version: Version, Title: "Chat Completions",
		Summary: "Runs toolbelt-only turns as a Chat Completions tool loop against an OpenAI-compatible endpoint.",
		Command: protocol.HostRunCommand(Name),
		Provides: protocol.Provides{Executors: []protocol.ExecutorDecl{{Name: Name,
			Capabilities: protocol.Capabilities{Interrupt: c.Interrupt, Inject: c.Inject, Resume: c.Resume, Workspace: c.Workspace, Toolbelt: c.Toolbelt, NoProcess: c.NoProcess},
			Controls:     protocol.Controls{Stop: true, Forget: true, Live: true, Continuity: true, TakenIn: true, Account: true},
			Playbook:     true, Fields: chatcompletions.BindingFields()}},
			Tasks:      []protocol.TaskDecl{{Name: maintainTask, IntervalSeconds: 300}},
			Checks:     []protocol.CheckDecl{{Name: chatcompletions.AuthCheckName, Deep: true}, {Name: chatcompletions.ConfigCheckName, Config: true}, {Name: chatcompletions.PlaybookCheckName, Offline: true}},
			WorkErased: true}}
}

// executor creates the executor on first use, once the host has configured
// the package. Its state directory is the one that Host was given at
// initialize: the Host serving the package knows it from the first request
// on, where a pointer to the server, set once the server is already
// serving, may still be nil when the first run arrives.
type executor struct {
	host *atomic.Pointer[sdk.Host]
	mu   sync.Mutex
	e    *chatcompletions.Executor
}

// get is the executor. A call that comes before configure is refused and
// leaves nothing behind, so the first call after it makes the executor.
func (x *executor) get() (*chatcompletions.Executor, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.e != nil {
		return x.e, nil
	}
	host := x.host.Load()
	if host == nil || host.StateDir() == "" {
		return nil, errors.New("chat-completions extension: not configured")
	}
	e, err := chatcompletions.New(chatcompletions.Options{Store: sdk.NewStore(host), StateDir: filepath.Join(host.StateDir(), "chat-completions"), Artifacts: hostArtifacts{x.host}})
	if err != nil {
		return nil, err
	}
	x.e = e
	return e, nil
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

func (x *executor) Capabilities() domain.Capabilities { return chatcompletions.Capabilities() }
func (x *executor) Playbook(raw json.RawMessage) string {
	return chatcompletions.Playbook(raw)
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
func (x *executor) Live(ctx context.Context, id domain.ID, tail int64) ([]extension.LiveOutput, error) {
	e, err := x.get()
	if err != nil {
		return nil, err
	}
	return e.Live(ctx, id, tail)
}

func (x *executor) Continuity(ctx context.Context, work domain.ID, tail int64) ([]extension.LiveOutput, error) {
	e, err := x.get()
	if err != nil {
		return nil, err
	}
	return e.Continuity(ctx, work, tail)
}
func (x *executor) ClearContinuity(ctx context.Context, work domain.ID) error {
	e, err := x.get()
	if err != nil {
		return err
	}
	return e.ClearContinuity(ctx, work)
}

// maintain runs the housekeeping, then waits for Work to change: only
// Work's end gives it anything to do.
func (x *executor) maintain(ctx context.Context, _ *sdk.Host) (protocol.TaskRunResult, error) {
	e, err := x.get()
	if err != nil {
		return protocol.TaskRunResult{}, err
	}
	if err := e.Maintain(ctx); err != nil {
		return protocol.TaskRunResult{}, err
	}
	return protocol.TaskRunResult{Wake: &protocol.TaskWake{Work: true}}, nil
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
			return chatcompletions.ValidateConfig(p.Config, p.SecretNames)
		},
		Executors: map[string]extension.Executor{Name: x},
		// All it keeps of Work is the conversation it would resume.
		WorkErased: func(ctx context.Context, _ *sdk.Host, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
			return nil, x.ClearContinuity(ctx, e.Work)
		},
		TaskPlans: map[string]func(context.Context, *sdk.Host) (protocol.TaskRunResult, error){maintainTask: x.maintain},
		// chat-completions-auth runs only when doctor checks secrets
		// (Deep), with the key each binding's turns would send.
		CheckRuns: map[string]func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error){
			chatcompletions.ConfigCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return modelprovider.RunCheck(ctx, chatcompletions.ConfigCheck(), p.Config), nil
			},
			chatcompletions.PlaybookCheckName: func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return modelprovider.RunCheck(ctx, chatcompletions.PlaybookCheck(), p.Config), nil
			},
			chatcompletions.AuthCheckName: func(ctx context.Context, h *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				return chatcompletions.CheckAuth(ctx, p.Config, chatcompletions.AuthOptions{Secrets: func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error) {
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
	extension.AccountExecutor
	extension.ForgetExecutor
	extension.LiveExecutor
	extension.ContinuityExecutor
	extension.PlaybookNamer
} = (*executor)(nil)

// Main serves the package over protocol version 1 on stdin and stdout, as
// `open-conduit extension-run chat-completions` does. Its subcommands:
// package-manifest and package-certification print the package files, and
// certify-fixture serves the conformance runner's fixture and the fake
// endpoint it names. It returns the process's exit status.
func Main(args []string) int {
	if sdk.PackageCommand(args, Manifest(), Certification(), os.Stdout) {
		return 0
	}
	if len(args) > 0 && args[0] == "certify-fixture" {
		if err := ServeFixture(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if err := sdk.Serve(Build()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
