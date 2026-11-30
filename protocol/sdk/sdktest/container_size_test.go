package sdktest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

const gib = int64(1) << 30

// roundingVM is a container provider that provisions the smallest of its
// machines that holds what the binding asked for, and reports it.
type roundingVM struct{}

func (roundingVM) Plan(_ context.Context, _ extension.ResourceOwner, p extension.ContainerPolicy, _ extension.SandboxNeeds, _ extension.SandboxLaunch) (extension.ContainerPlan, error) {
	cfg, err := extension.ParseContainerConfig(p.Config.Data)
	if err != nil {
		return extension.ContainerPlan{}, err
	}
	return extension.ContainerPlan{Image: cfg.Image, Summary: "vm", Data: domain.Payload{Schema: "acme.vm.v1", Data: json.RawMessage(`{"machine":"4x16"}`)}}, nil
}
func (roundingVM) Create(_ context.Context, _ extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	return extension.ContainerCreated{Ref: extension.ContainerRef{ID: "vm-1", Labels: labels}, Daemon: "pool-a", Argv: []string{"acme-vm", "run", "vm-1"},
		Size: &extension.ContainerSize{CPUs: 4, MemoryBytes: 16 * gib}}, nil
}
func (roundingVM) Signal(context.Context, extension.ContainerRef, string) error { return nil }
func (roundingVM) Stop(context.Context, extension.ContainerRef, time.Duration) error {
	return nil
}
func (roundingVM) Inspect(context.Context, extension.ContainerRef) (extension.ContainerState, error) {
	return extension.ContainerState{Gone: true}, nil
}
func (roundingVM) List(context.Context, extension.ResourceOwner) ([]extension.ContainerState, error) {
	return nil, nil
}
func (roundingVM) Remove(context.Context, extension.ContainerRef) error { return nil }

// wireContainers is the extension's provider of typ as a host reaches it:
// each call one container_provider.* over the test host's connection.
type wireContainers struct {
	roundingVM
	h   *sdktest.Host
	typ string
}

func (w wireContainers) Plan(ctx context.Context, owner extension.ResourceOwner, policy extension.ContainerPolicy, needs extension.SandboxNeeds, launch extension.SandboxLaunch) (extension.ContainerPlan, error) {
	var out protocol.ContainerPlan
	err := w.h.Call(ctx, "container_provider.plan", protocol.ContainerProviderPlanParams{Type: w.typ, Owner: protocol.FromOwner(owner), Config: protocol.FromPayload(policy.Config),
		Paths: protocol.FromSandboxPaths(policy.Paths), Needs: protocol.FromSandboxNeeds(needs), Launch: protocol.FromSandboxLaunch(launch)}, &out)
	return out.Extension(), err
}
func (w wireContainers) Create(ctx context.Context, plan extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	var out protocol.ContainerCreated
	err := w.h.Call(ctx, "container_provider.create", protocol.ContainerProviderCreateParams{Type: w.typ, Plan: protocol.FromContainerPlan(plan), Labels: labels}, &out)
	return out.Extension(), err
}

// reportedSize says whether pin carries want as the size its provider
// reported.
func reportedSize(pin extension.ContainerPin, want extension.ContainerSize) error {
	if pin.Size == nil || *pin.Size != want {
		return fmt.Errorf("pin %+v (size %+v), want the reported size %+v", pin, pin.Size, want)
	}
	return nil
}

// The size a provider served by the SDK reports it provisioned crosses the
// wire and is pinned with the segment beside the limits the binding asked
// for, which the provider rounded up.
func TestContainerReportedSizeIsPinned(t *testing.T) {
	m := manifest()
	m.Provides.Containers = []protocol.ContainerDecl{{Type: "acme-vm"}}
	h := sdktest.New(t, &sdk.Extension{Manifest: m, Containers: map[string]extension.ContainerProvider{"acme-vm": roundingVM{}}})

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, runRoot, state := filepath.Join(root, "ws"), filepath.Join(root, "runs"), filepath.Join(root, "state")
	run := filepath.Join(runRoot, "k")
	for _, d := range []string{ws, run, state} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	image := "registry.example/agent@sha256:" + fmt.Sprintf("%064d", 0)
	config := domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + image + `","write":["{workspace}"],"limits":{"cpus":3,"memory":"12g"}}`)}
	var pins []extension.ContainerPin
	b := extension.BindContainer(extension.ContainerBinding{Provider: wireContainers{h: h, typ: "acme-vm"}, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: config, Host: "host-a", Segment: 1, Protected: []string{state}, RunRoot: runRoot, Records: filepath.Join(state, "records"),
		Pin: func(p extension.ContainerPin) error { pins = append(pins, p); return nil }})
	if _, err := b.Launch(context.Background(), extension.SandboxNeeds{Write: []string{ws}}, extension.SandboxLaunch{Argv: []string{"agent"}, Dir: ws, RunDir: run}); err != nil {
		t.Fatal(err)
	}
	if len(pins) != 1 {
		t.Fatalf("pins %+v", pins)
	}
	want := extension.ContainerSize{CPUs: 4, MemoryBytes: 16 * gib}
	if err := reportedSize(pins[0], want); err != nil {
		t.Fatal(err)
	}
	if pins[0].CPUs != 3 || pins[0].Memory != "12g" {
		t.Errorf("pin %+v, want the binding's limits kept as written", pins[0])
	}
	// Negative control: a pin that carries only what the binding asked
	// for, as before providers reported a size, is caught.
	requested := pins[0]
	requested.Size = nil
	if reportedSize(requested, want) == nil {
		t.Fatal("a pin without the reported size passed")
	}
	requested.Size = &extension.ContainerSize{CPUs: 3, MemoryBytes: 12 * gib}
	if reportedSize(requested, want) == nil {
		t.Fatal("a pin carrying the requested size passed as the reported one")
	}
}
