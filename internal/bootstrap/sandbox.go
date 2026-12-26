package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/protocol"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// SandboxConfigSchema labels the opaque binding sandbox config handed to a
// provider.
const SandboxConfigSchema = "core.config.sandbox.v1"

// sandboxState is the host side of the process sandbox providers (B09):
// the packages' declared ones (manifest sandboxes), by type.
type sandboxState struct {
	providers providerSet[extension.SandboxProvider]
}

func (d *daemon) openSandboxes() {
	// The processes packages ran for their entries ran under the last
	// daemon's packages, which have gone with it.
	_ = os.RemoveAll(d.entriesDir())
}

// entriesDir holds, per package, the directories of the processes it runs
// for its entries in a sandbox (entrySandbox) and their plans' records:
// <package>/runs/<dir> and <package>/records.
func (d *daemon) entriesDir() string { return filepath.Join(d.o.StateDir, "entries") }

// entrySandbox is sandbox.entry_plan for package m: a launch of one of
// its own processes for its entry in a scope, planned with the provider
// and policy that entry's sandbox names, with the host's protected set
// denied, in a fresh directory beneath the package's runs. Only an entry
// of a type m declares a sandbox for, in a scope where it is in effect,
// has one; nothing else may run.
func (d *daemon) entrySandbox(m protocol.Manifest) extension.EntrySandbox {
	types := map[string]bool{}
	for _, x := range m.Provides.Extensions {
		if x.Sandbox != "" {
			types[x.Type] = true
		}
	}
	return func(ctx context.Context, scope domain.ID, entry string, needs extension.SandboxNeeds, launch extension.SandboxLaunch) (extension.SandboxPlan, string, error) {
		var desc *config.Sandbox
		if s, _ := d.extensionSnapshot(); s != nil {
			if sc := s.Scopes[scope]; sc != nil && sc.Enabled {
				for _, e := range sc.Extensions {
					if e.Name == entry && types[e.Type] {
						desc = e.Sandbox
					}
				}
			}
		}
		if desc == nil {
			return extension.SandboxPlan{}, "", fmt.Errorf("%w: entry %s names no sandbox in scope %s", extension.ErrSandboxUnavailable, entry, scope)
		}
		p := d.sandboxes.providers.all()[desc.Provider]
		if p == nil {
			return extension.SandboxPlan{}, "", fmt.Errorf("%w: sandbox provider %s", extension.ErrSandboxUnavailable, desc.Provider)
		}
		root := filepath.Join(d.entriesDir(), m.Name)
		runs := filepath.Join(root, "runs")
		if err := os.MkdirAll(runs, 0o700); err != nil {
			return extension.SandboxPlan{}, "", fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
		}
		dir, err := os.MkdirTemp(runs, entry+"-")
		if err != nil {
			return extension.SandboxPlan{}, "", fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
		}
		b := extension.BindSandbox(extension.SandboxBinding{
			Provider:  p,
			Owner:     extension.ResourceOwner{ScopeID: scope},
			Config:    domain.Payload{Schema: SandboxConfigSchema, Data: append([]byte(nil), desc.Config...)},
			Protected: d.protectedPaths(),
			Held:      d.heldPaths,
			RunRoot:   runs,
			Records:   filepath.Join(root, "records"),
			// An entry's process is no attempt's segment: its plan is
			// kept in the records and logged, and never adopted, since
			// it ends with the package that launched it.
			Pin: func(plan extension.SandboxPlan) error {
				d.log.Info("entry process sandboxed", "extension", m.Name, "scope", scope, "entry", entry, "provider", desc.Provider, "digest", plan.Digest, "summary", plan.Summary)
				return nil
			},
		})
		launch.Dir, launch.RunDir = dir, dir
		plan, err := b.Plan(ctx, needs, launch)
		if err != nil {
			_ = os.RemoveAll(dir)
			return extension.SandboxPlan{}, "", err
		}
		return plan, dir, nil
	}
}

// protectedPaths are what no sandboxed or containerised process may read or
// write, whatever its policy grants (ProtectedPaths).
func (d *daemon) protectedPaths() []string {
	short := ""
	if d.endpoints != nil {
		short = d.endpoints.ShortRoot()
	}
	return ProtectedPaths(d.o.StateDir, short, d.o.ConfigPath)
}

// ProtectedPaths are the host's protected set for a daemon with this state
// directory, fallback toolbelt socket root and config file (either may be
// ""): the state directory (the operator token, the management socket, the
// database, every other execution's run directory and workspace), the
// socket root, and the config file with what the daemon keeps beside it:
// the last-good copy, the secrets file file: references read in plaintext,
// and the installed packages root, whose packages the daemon starts
// unconfined. A path that doesn't exist yet is protected all the same, so a
// run can't create it.
func ProtectedPaths(stateDir, shortRoot, configPath string) []string {
	out := []string{stateDir}
	if shortRoot != "" {
		out = append(out, shortRoot)
	}
	if configPath != "" {
		out = append(out, configPath, config.LastGoodPath(configPath), config.SecretsPath(configPath), extensionsRoot(configPath))
	}
	return out
}

// heldPaths are what every confined run may work beside but not change: the
// included folders' own configuration (config.HeldPaths). They are worked out
// at each launch, so a folder included since the last one is held, and one
// they can't be worked out for is refused.
func (d *daemon) heldPaths() ([]extension.HeldPath, error) {
	var s *config.Snapshot
	if d.configs != nil {
		s, _ = d.configs.Current()
	}
	// From the manifests of every package found, running or not: a folder's
	// playbooks are held whether or not its executor is in use.
	playbooks := map[string][]string{}
	for _, x := range d.catalogued() {
		for _, e := range x.m.Provides.Executors {
			for _, f := range e.Fields {
				if f.Playbooks {
					playbooks[e.Name] = append(playbooks[e.Name], f.Name)
				}
			}
		}
	}
	return config.HeldPaths(s, d.o.ConfigPath, playbooks)
}

// sandboxRecords is the host-owned directory an execution's sandbox plans are
// kept in, outside every grant.
func (d *daemon) sandboxRecords(id domain.ID) string {
	return filepath.Join(d.endpoints.Dir(id), "sandbox")
}

// bindSandbox gives an attempt its binding's sandbox, bound to the attempt's
// trusted owner, this execution's own toolbelt and run directories, and the
// host's protected set. A binding without one gets none: a segment launched
// in a sandbox before its binding dropped it is adopted as it runs, which
// is no wider than the binding now allows.
func (d *daemon) bindSandbox(ctx context.Context, state runtime.AttemptState, resources extension.ResourceBroker, pin func(extension.SandboxPlan) error) (extension.SandboxBroker, extension.ResourceBroker, error) {
	desc, err := d.configs.Sandbox(state)
	if err != nil {
		return nil, nil, err
	}
	if desc == nil {
		return nil, resources, nil
	}
	if !state.Capabilities.Sandbox {
		return nil, nil, fmt.Errorf("%w: executor %s can't run in a sandbox", extension.ErrSandboxUnavailable, state.Executor)
	}
	p := d.sandboxes.providers.all()[desc.Provider]
	if p == nil {
		return nil, nil, fmt.Errorf("%w: sandbox provider %s", extension.ErrSandboxUnavailable, desc.Provider)
	}
	run := d.endpoints.Dir(state.ExecutionID)
	shared := []string{run, d.pluginDir()}
	// The stable link to `os` is first on a run's PATH, so the executor
	// asks to read it; it holds nothing but that link.
	if d.o.ToolbeltDir != "" {
		shared = append(shared, d.o.ToolbeltDir)
	}
	socket := d.endpoints.Socket(state.ExecutionID)
	if socket != "" {
		shared = append(shared, filepath.Dir(socket))
	}
	var pinned string
	if pin := state.SandboxPin(); pin != nil && state.LaunchState == "recovering" {
		pinned = pin.Digest
	}
	b := extension.BindSandbox(extension.SandboxBinding{
		Provider:  p,
		Owner:     extension.ResourceOwner{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: state.ExecutionID},
		Config:    domain.Payload{Schema: SandboxConfigSchema, Data: append([]byte(nil), desc.Config...)},
		Protected: d.protectedPaths(),
		Held:      d.heldPaths,
		Shared:    shared,
		RunRoot:   filepath.Join(d.o.StateDir, "executors", state.Executor, "runs"),
		Toolbelt:  socket,
		Records:   d.sandboxRecords(state.ExecutionID),
		Pin: func(plan extension.SandboxPlan) error {
			if err := pin(plan); err != nil {
				return err
			}
			d.hosted.confined(state.ExecutionID, func(g *runtime.Segment) {
				g.Sandbox = &runtime.SegmentSandbox{Digest: plan.Digest, Summary: plan.Summary}
			})
			return nil
		},
		Pinned: pinned,
		Phase:  runtime.LaunchPhases(ctx),
	})
	return b, b.Resources(resources), nil
}
