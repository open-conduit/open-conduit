// Command onepool-extension is a third-party container provider for tests: a
// pool of one place, taken by Create and freed by Remove. A second launch is
// refused because the place is in use, and told to come back in an hour. While
// the file its refuse setting names exists, every launch is refused with what
// the file says. Its "containers" are processes of the host.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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
}

type pool struct {
	mu   sync.Mutex
	next int
	// in is the container in the place, nil when it is free.
	in *extension.ContainerState
}

func (*pool) Plan(_ context.Context, _ extension.ResourceOwner, policy extension.ContainerPolicy, _ extension.SandboxNeeds, l extension.SandboxLaunch) (extension.ContainerPlan, error) {
	c, err := extension.ParseContainerConfig(policy.Config.Data)
	if err != nil {
		return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	var settings struct {
		Refuse string `json:"refuse"`
	}
	if len(c.Provider) > 0 {
		if err = json.Unmarshal(c.Provider, &settings); err != nil {
			return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
		}
	}
	data, err := json.Marshal(launch{l.Argv, l.Env, settings.Refuse})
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
	if p.in != nil {
		later := time.Now().Add(time.Hour)
		return extension.ContainerCreated{}, &extension.NoCapacityError{Reason: "the only place is in use", RetryAt: &later, InUse: true}
	}
	p.next++
	ref := extension.ContainerRef{ID: "place-" + strconv.Itoa(p.next), Labels: labels}
	p.in = &extension.ContainerState{Ref: ref, Daemon: "onepool", Image: plan.Image}
	return extension.ContainerCreated{Ref: ref, Daemon: "onepool", Argv: l.Argv, Env: l.Env}, nil
}

func (*pool) Signal(context.Context, extension.ContainerRef, string) error      { return nil }
func (*pool) Stop(context.Context, extension.ContainerRef, time.Duration) error { return nil }

func (p *pool) Inspect(_ context.Context, ref extension.ContainerRef) (extension.ContainerState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.in != nil && p.in.Ref.ID == ref.ID {
		return *p.in, nil
	}
	return extension.ContainerState{Ref: ref, Daemon: "onepool", Gone: true}, nil
}

func (p *pool) List(_ context.Context, owner extension.ResourceOwner) ([]extension.ContainerState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.in == nil || owner.ExecutionID != "" && p.in.Ref.Labels[extension.ContainerLabelExecution] != string(owner.ExecutionID) {
		return nil, nil
	}
	return []extension.ContainerState{*p.in}, nil
}

func (p *pool) Remove(_ context.Context, ref extension.ContainerRef) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.in != nil && p.in.Ref.ID == ref.ID {
		p.in = nil
	}
	return nil
}

func main() {
	ext := &sdk.Extension{Manifest: protocol.Manifest{Protocol: []int{protocol.Version}, Name: "onepool", Version: "0.1.0", Command: []string{"onepool-extension"},
		Provides: protocol.Provides{Containers: []protocol.ContainerDecl{{Type: "onepool"}}}},
		Containers: map[string]extension.ContainerProvider{"onepool": &pool{}}}
	if sdk.PackageCommand(os.Args[1:], ext.Manifest, nil, os.Stdout) {
		return
	}
	if err := sdk.Serve(ext); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
