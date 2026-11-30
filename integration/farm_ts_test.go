package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// farmBinary is the packaged TypeScript example farm
// (protocol/examples/farm), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_FARM names (`make ts-containers-check`). It needs Node,
// so the tests skip without it.
func farmBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_FARM")
	if dir == "" {
		t.Skip("run with make ts-containers-check")
	}
	return filepath.Join(dir, "farm-extension")
}

// farmProvider starts the package in mode under a real host, with a
// container directory and label, and returns its farm type as the host
// reaches it (each call one container_provider.* to the process) and the
// directory its machines live under.
func farmProvider(t *testing.T, bin string, mode ...string) (extension.ContainerProvider, string) {
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	o := e.options(m.Name)
	o.Configure = nil
	o.ContainerDirs = map[string]string{"farm": dir}
	o.ContainerHost = "host-a"
	r := e.load(e.install(m, bin), e.deps(), o)
	p, ok := r.Container("farm")
	if !ok {
		t.Fatal("farm declares no farm container type")
	}
	return p, dir
}

const farmImage = "registry.example/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000"

func farmConfig(t *testing.T, settings map[string]any) domain.Payload {
	t.Helper()
	provider := map[string]any{"machines": []string{"m1", "m2"}}
	for k, v := range settings {
		provider[k] = v
	}
	raw, err := json.Marshal(map[string]any{"image": farmImage, "write": []string{"{workspace}"}, "provider": provider})
	if err != nil {
		t.Fatal(err)
	}
	return domain.Payload{Schema: extension.ContainerConfigSchema, Data: raw}
}

// startFarm runs a created container's argv as the executor's wrapper
// does, to its exit.
func startFarm(t *testing.T) func(extension.ContainerCreated) int {
	return func(c extension.ContainerCreated) int {
		cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
		cmd.Env = append(os.Environ(), c.Env...)
		cmd.Stderr = os.Stderr
		err := cmd.Run()
		var exit *exec.ExitError
		switch {
		case errors.As(err, &exit):
			return exit.ExitCode()
		case err != nil:
			t.Errorf("start the container: %v", err)
			return -1
		}
		return 0
	}
}

// The TypeScript provider, served by the SDK in its own process, keeps
// the container contract the host's lifecycle relies on.
func TestTSFarmContainer(t *testing.T) {
	p, dir := farmProvider(t, farmBinary(t))
	ws := filepath.Join(dir, "workspace")
	if err := conformance.CheckContainerProvider(conformance.ContainerFixture{
		Provider: p,
		Host:     "host-a",
		Policy:   extension.ContainerPolicy{Config: farmConfig(t, nil), Paths: extension.SandboxPaths{Workspace: ws, Run: filepath.Join(dir, "run")}},
		Needs:    extension.SandboxNeeds{Write: []string{filepath.Join(ws, "out")}},
		Launch:   extension.SandboxLaunch{Argv: []string{"/bin/sh", "-c", "exit 3"}, Dir: dir},
		Code:     3,
		Start:    startFarm(t),
	}); err != nil {
		t.Fatal(err)
	}
}

// It places launches: a command runs at a placement in the machine's own
// filesystem, and a container planned there is created on its machine.
func TestTSFarmPlacer(t *testing.T) {
	p, dir := farmProvider(t, farmBinary(t))
	placer, ok := p.(interface {
		extension.ContainerProvider
		extension.ContainerPlacer
	})
	if !ok {
		t.Fatal("farm is not a placer")
	}
	if err := conformance.CheckContainerPlacer(conformance.PlacerFixture{
		Provider: placer,
		Policy:   extension.ContainerPolicy{Config: farmConfig(t, nil), Paths: extension.SandboxPaths{Workspace: dir}},
		Launch:   extension.SandboxLaunch{Argv: []string{"/bin/true"}, Dir: dir},
		Dir:      "/tmp",
		Pwd:      filepath.Join(dir, "machines", "m1", "site", "tmp"),
	}); err != nil {
		t.Fatal(err)
	}
}

// farmForwarder is the forward fixture: the provider names 10.0.0.5, which
// isn't this machine, so the check listens on loopback and the package's
// own client (farm-extension call, its relay's dial) dials there.
func farmForwarder(t *testing.T, p extension.ContainerProvider, bin string, mode ...string) conformance.ForwarderFixture {
	f, ok := p.(extension.ContainerForwarder)
	if !ok {
		t.Fatal("farm is not a forwarder")
	}
	return conformance.ForwarderFixture{
		Provider: f,
		Config:   farmConfig(t, map[string]any{"forward": "10.0.0.5"}),
		Listen:   func(network, _ string) (net.Listener, error) { return net.Listen(network, "127.0.0.1:0") },
		Call: func(ctx context.Context, portFile string) (string, error) {
			out, err := exec.CommandContext(ctx, bin, append([]string{"call", portFile, "127.0.0.1"}, mode...)...).Output()
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(out)), nil
		},
	}
}

// Its runs reach the toolbelt over the host's mutual TLS, never in
// cleartext or to a host its CA didn't sign (#956).
func TestTSFarmForwarder(t *testing.T) {
	bin := farmBinary(t)
	p, _ := farmProvider(t, bin)
	if err := conformance.CheckContainerForwarder(farmForwarder(t, p, bin)); err != nil {
		t.Fatal(err)
	}
}

// The negative control: a provider whose client falls back to cleartext,
// forwarding to a private address, calls a forward served in cleartext and
// fails the check.
func TestTSFarmCleartextForwarderFails(t *testing.T) {
	bin := farmBinary(t)
	p, _ := farmProvider(t, bin, "cleartext")
	err := conformance.CheckContainerForwarder(farmForwarder(t, p, bin, "cleartext"))
	if err == nil || !strings.Contains(err.Error(), "cleartext") {
		t.Fatalf("the cleartext farm passed the forward check: %v", err)
	}
}
