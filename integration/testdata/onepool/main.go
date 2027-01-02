// Command onepool-extension is a third-party container provider for tests: a
// pool of one place, or as many as its places setting says, each taken by Create
// and freed by Remove. A launch with no place left is refused because they are
// in use, and told to come back in an hour. While the file its refuse setting
// names exists, every launch is refused with what the file says, and while its
// state directory holds a file named away, its engine doesn't answer a listing.
// Its "containers" are processes of the host.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

type launch struct {
	Argv   []string `json:"argv"`
	Env    []string `json:"env"`
	Refuse string   `json:"refuse"`
	Places int      `json:"places"`
}

type pool struct {
	mu   sync.Mutex
	next int
	// in are the containers in the places taken.
	in map[string]extension.ContainerState
}

func (*pool) Plan(_ context.Context, _ extension.ResourceOwner, policy extension.ContainerPolicy, _ extension.SandboxNeeds, l extension.SandboxLaunch) (extension.ContainerPlan, error) {
	c, err := extension.ParseContainerConfig(policy.Config.Data)
	if err != nil {
		return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	var settings struct {
		Refuse string `json:"refuse"`
		Places int    `json:"places"`
	}
	settings.Places = 1
	if len(c.Provider) > 0 {
		if err = json.Unmarshal(c.Provider, &settings); err != nil {
			return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
		}
	}
	data, err := json.Marshal(launch{l.Argv, l.Env, settings.Refuse, settings.Places})
	return extension.ContainerPlan{Image: c.Image, Summary: "onepool", Data: domain.Payload{Schema: "onepool.plan.v1", Data: data}}, err
}

func (p *pool) Create(_ context.Context, plan extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	var l launch
	if err := json.Unmarshal(plan.Data.Data, &l); err != nil {
		return extension.ContainerCreated{}, err
	}
	if raw, err := os.ReadFile(l.Refuse); err == nil {
		var refusal extension.NoCapacityError
		if err = json.Unmarshal(raw, &refusal); err != nil {
			return extension.ContainerCreated{}, err
		}
		return extension.ContainerCreated{}, &refusal
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.in) >= l.Places {
		later := time.Now().Add(time.Hour)
		return extension.ContainerCreated{}, &extension.NoCapacityError{Reason: "the only place is in use", RetryAt: &later, InUse: true}
	}
	p.next++
	ref := extension.ContainerRef{ID: "place-" + strconv.Itoa(p.next), Labels: labels}
	p.in[ref.ID] = extension.ContainerState{Ref: ref, Daemon: "onepool", Image: plan.Image}
	return extension.ContainerCreated{Ref: ref, Daemon: "onepool", Argv: l.Argv, Env: l.Env}, nil
}

func (*pool) Signal(context.Context, extension.ContainerRef, string) error      { return nil }
func (*pool) Stop(context.Context, extension.ContainerRef, time.Duration) error { return nil }

func (p *pool) Inspect(_ context.Context, ref extension.ContainerRef) (extension.ContainerState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.in[ref.ID]; ok {
		return st, nil
	}
	return extension.ContainerState{Ref: ref, Daemon: "onepool", Gone: true}, nil
}

func (p *pool) List(ctx context.Context, owner extension.ResourceOwner) ([]extension.ContainerState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := os.Stat(filepath.Join(sdk.HostFrom(ctx).ContainerDir("onepool"), "away")); err == nil {
		return nil, fmt.Errorf("%w: %w", extension.ErrContainerFailed, &extension.OutageError{Service: "Onepool", Reason: "no answer within 30s"})
	}
	var out []extension.ContainerState
	for _, st := range p.in {
		if owner.ExecutionID == "" || st.Ref.Labels[extension.ContainerLabelExecution] == string(owner.ExecutionID) {
			out = append(out, st)
		}
	}
	return out, nil
}

func (p *pool) Remove(_ context.Context, ref extension.ContainerRef) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.in, ref.ID)
	return nil
}

func main() {
	ext := &sdk.Extension{Manifest: protocol.Manifest{Protocol: []int{protocol.Version}, Name: "onepool", Version: "0.1.0", Command: []string{"onepool-extension"},
		Provides: protocol.Provides{Containers: []protocol.ContainerDecl{{Type: "onepool"}}}},
		Containers: map[string]extension.ContainerProvider{"onepool": &pool{in: map[string]extension.ContainerState{}}}}
	if sdk.PackageCommand(os.Args[1:], ext.Manifest, nil, os.Stdout) {
		return
	}
	if err := sdk.Serve(ext); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
