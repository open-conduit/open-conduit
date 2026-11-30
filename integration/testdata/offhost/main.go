// Command offhost-extension is a third-party container provider for the
// takeover drills (#953): the ssh provider's runs, on a fake remote that is
// a directory of this machine standing in for another one. Every path the
// remote holds sits under its root, so neither daemon of a drill shares a
// file with it, and its ssh client is the drill's fake, which forwards the
// run's toolbelt path to a host's socket as ssh's -R does. It uses only the
// public contract: the host binds, proves, reattaches and collects its runs
// as it would any package's.
//
// The remote is named by machine.json in the directory the host gives the
// type ({"root": …, "ssh": …}), written by the drill into each daemon's.
//
// It places launches on its remote too (extension.ContainerPlacer), so a
// workspace can be made there. The provider puts its own paths (a run's
// files, a command's directory) under the remote's root, but a site
// command's arguments are the resource provider's, and a launch's argv the
// executor's: each names paths as they are on a real machine, so a path in
// the host's state directory is moved under the root, as the machine
// would hold it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/ssh"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// Type is the container provider type the drill's bindings name.
const Type = "offhost"

type machine struct {
	Root string `json:"root"`
	SSH  string `json:"ssh"`
}

type provider struct {
	once sync.Once
	p    *ssh.Provider
	err  error
	// root is the remote's root and state the host's state directory.
	root, state string

	mu      sync.Mutex
	remotes []ssh.Settings
}

func (x *provider) get(ctx context.Context) (*ssh.Provider, error) {
	x.once.Do(func() {
		h := sdk.HostFrom(ctx)
		if h == nil || h.ContainerDir(Type) == "" || h.ContainerHost() == "" {
			x.err = errors.New("offhost: the host named no container directory or label")
			return
		}
		dir := h.ContainerDir(Type)
		var m machine
		raw, err := os.ReadFile(filepath.Join(dir, "machine.json"))
		if err == nil {
			err = json.Unmarshal(raw, &m)
		}
		if err != nil || !filepath.IsAbs(m.Root) || !filepath.IsAbs(m.SSH) {
			x.err = fmt.Errorf("offhost: no machine.json in %s: %v", dir, err)
			return
		}
		self, err := sdk.Self()
		if err != nil {
			x.err = err
			return
		}
		x.root, x.state = m.Root, filepath.Dir(filepath.Dir(dir))
		x.p = ssh.New(ssh.Options{SSH: m.SSH, Root: m.Root, Helper: append(self, "run"), Host: h.ContainerHost(), FormerHosts: h.ContainerFormerHosts(), Dir: dir, Remotes: x.configured})
	})
	return x.p, x.err
}

func (x *provider) configured() []ssh.Settings {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Clone(x.remotes)
}

// rooted is argv with each path in the host's state directory moved under
// the remote's root, where the remote holds it.
func (x *provider) rooted(argv []string) []string {
	out := slices.Clone(argv)
	state := extension.CanonicalPath(x.state)
	for i, a := range out {
		// Compared as the kernel sees them: the host names its state
		// through links (macOS's /tmp) in some paths and not in others.
		if filepath.IsAbs(a) && extension.Within(extension.CanonicalPath(a), []string{state}) {
			out[i] = x.root + a
		}
	}
	return out
}

func (x *provider) Plan(ctx context.Context, owner extension.ResourceOwner, policy extension.ContainerPolicy, needs extension.SandboxNeeds, l extension.SandboxLaunch) (extension.ContainerPlan, error) {
	p, err := x.get(ctx)
	if err != nil {
		return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	l.Argv = x.rooted(l.Argv)
	return p.Plan(ctx, owner, policy, needs, l)
}

func (x *provider) Place(ctx context.Context, owner extension.ResourceOwner, policy extension.ContainerPolicy, prefer string) (extension.Placement, error) {
	p, err := x.get(ctx)
	if err != nil {
		return extension.Placement{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	return p.Place(ctx, owner, policy, prefer)
}

func (x *provider) SiteRun(ctx context.Context, placement string, cmd extension.SiteCommand) (extension.SiteResult, error) {
	p, err := x.get(ctx)
	if err != nil {
		return extension.SiteResult{}, fmt.Errorf("%w: %v", extension.ErrSiteUnavailable, err)
	}
	cmd.Argv = x.rooted(cmd.Argv)
	return p.SiteRun(ctx, placement, cmd)
}

func (x *provider) Create(ctx context.Context, plan extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	p, err := x.get(ctx)
	if err != nil {
		return extension.ContainerCreated{}, err
	}
	return p.Create(ctx, plan, labels)
}

func (x *provider) Signal(ctx context.Context, ref extension.ContainerRef, signal string) error {
	p, err := x.get(ctx)
	if err != nil {
		return err
	}
	return p.Signal(ctx, ref, signal)
}

func (x *provider) Stop(ctx context.Context, ref extension.ContainerRef, grace time.Duration) error {
	p, err := x.get(ctx)
	if err != nil {
		return err
	}
	return p.Stop(ctx, ref, grace)
}

func (x *provider) Inspect(ctx context.Context, ref extension.ContainerRef) (extension.ContainerState, error) {
	p, err := x.get(ctx)
	if err != nil {
		return extension.ContainerState{}, err
	}
	return p.Inspect(ctx, ref)
}

func (x *provider) List(ctx context.Context, owner extension.ResourceOwner) ([]extension.ContainerState, error) {
	p, err := x.get(ctx)
	if err != nil {
		return nil, err
	}
	return p.List(ctx, owner)
}

func (x *provider) Remove(ctx context.Context, ref extension.ContainerRef) error {
	p, err := x.get(ctx)
	if err != nil {
		return err
	}
	return p.Remove(ctx, ref)
}

func (x *provider) Collect(ctx context.Context, ref extension.ContainerRef) error {
	p, err := x.get(ctx)
	if err != nil {
		return err
	}
	return p.Collect(ctx, ref)
}

func (x *provider) Reattach(ctx context.Context, ref extension.ContainerRef, at extension.ContainerReattach) (extension.ContainerCreated, error) {
	p, err := x.get(ctx)
	if err != nil {
		return extension.ContainerCreated{}, err
	}
	return p.Reattach(ctx, ref, at)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "run" {
		os.Exit(ssh.RunHelper(os.Args[2:], ssh.HelperOptions{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}))
	}
	x := &provider{}
	ext := &sdk.Extension{
		Manifest: protocol.Manifest{Protocol: []int{protocol.Version}, Name: "offhost", Version: "0.1.0", Command: []string{"offhost-extension"},
			Provides: protocol.Provides{Containers: []protocol.ContainerDecl{{Type: Type, Place: true, Collect: true, Reattach: true}}}},
		Configure: func(_ context.Context, _ *sdk.Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
			var remotes []ssh.Settings
			for _, u := range p.Containers {
				if _, s, err := ssh.ParseConfig(u.Config); u.Provider == Type && err == nil {
					remotes = append(remotes, s)
				}
			}
			x.mu.Lock()
			x.remotes = remotes
			x.mu.Unlock()
			return protocol.ConfigureResult{}, nil
		},
		Validate: func(_ context.Context, v protocol.ValidateParams) error {
			if v.Kind != protocol.ValidateContainer || v.Type != Type {
				return nil
			}
			return ssh.ValidateConfig(v.Config)
		},
		Containers: map[string]extension.ContainerProvider{Type: x},
	}
	if sdk.PackageCommand(os.Args[1:], ext.Manifest, nil, os.Stdout) {
		return
	}
	if err := sdk.Serve(ext); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
