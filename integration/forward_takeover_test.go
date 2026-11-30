package integration_test

// A takeover drill for a run that reaches its toolbelt through a TCP
// forward from a machine that shares no filesystem with either daemon
// (#1014). The run's client is the gateway, started once with the run and
// never restarted, following the host in the delivered toolbelt.host
// (--forward-host-file). The holder serves the execution's toolbelt at one
// address; it goes, and a successor serves it at another, under its own
// CA, port and token. The successor's reattach hands the run the new
// material through the provider, and the gateway dials the host the
// material names: the run's next call reaches the successor. The
// controls: a gateway pinned to the holder's address at its start, and a
// provider that delivers the material only at the launch, never reach it.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/gateway"
	"github.com/open-conduit/open-conduit/internal/management"
)

const forwardDrillImage = "drill.test/run@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// machineProvider runs each container on a machine of its own, a
// directory standing in for one: the host's paths aren't there, and the
// forward's material reaches the run only by delivery.
type machineProvider struct {
	machine string
	// once delivers only at the launch (the control).
	once      bool
	delivered int
	state     extension.ContainerState
}

func (p *machineProvider) Plan(_ context.Context, _ extension.ResourceOwner, pol extension.ContainerPolicy, _ extension.SandboxNeeds, _ extension.SandboxLaunch) (extension.ContainerPlan, error) {
	cfg, err := extension.ParseContainerConfig(pol.Config.Data)
	if err != nil {
		return extension.ContainerPlan{}, err
	}
	return extension.ContainerPlan{Image: cfg.Image, Summary: "on the machine", Data: domain.Payload{Schema: "drill.machine.v1", Data: json.RawMessage(`{}`)}}, nil
}

func (p *machineProvider) Create(_ context.Context, plan extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	ref := extension.ContainerRef{ID: "run-1", Labels: labels}
	p.state = extension.ContainerState{Ref: ref, Daemon: "machine-1", Image: plan.Image}
	return extension.ContainerCreated{Ref: ref, Daemon: "machine-1", Argv: []string{"machine", "run", ref.ID}}, nil
}

func (p *machineProvider) Signal(context.Context, extension.ContainerRef, string) error { return nil }
func (p *machineProvider) Stop(context.Context, extension.ContainerRef, time.Duration) error {
	return nil
}
func (p *machineProvider) Inspect(context.Context, extension.ContainerRef) (extension.ContainerState, error) {
	return p.state, nil
}
func (p *machineProvider) List(context.Context, extension.ResourceOwner) ([]extension.ContainerState, error) {
	return []extension.ContainerState{p.state}, nil
}
func (p *machineProvider) Remove(context.Context, extension.ContainerRef) error { return nil }

func (p *machineProvider) Forward(context.Context, domain.Payload) (string, error) {
	return "127.0.0.1", nil
}

func (p *machineProvider) Reattach(_ context.Context, ref extension.ContainerRef, _ extension.ContainerReattach) (extension.ContainerCreated, error) {
	return extension.ContainerCreated{Ref: ref, Daemon: "machine-1", Argv: []string{"machine", "attach", ref.ID}}, nil
}

// DeliverForward writes the material on the machine, where the run's
// gateway and client read it.
func (p *machineProvider) DeliverForward(_ context.Context, _ extension.ContainerRef, m extension.ForwardMaterial) error {
	if p.once && p.delivered > 0 {
		return nil
	}
	p.delivered++
	for name, content := range m.Files() {
		if err := os.WriteFile(filepath.Join(p.machine, "toolbelt", name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(p.machine, "token"), []byte(m.Token+"\n"), 0o600)
}

// drillDaemon is one daemon's side of the drill: its own state directory
// and its toolbelt for the execution, answering who it is to that
// execution's token.
type drillDaemon struct {
	state, runRoot, socket string
	endpoints              *management.Endpoints
}

func newDrillDaemon(t *testing.T, root, name, token, host string) *drillDaemon {
	t.Helper()
	d := &drillDaemon{state: filepath.Join(root, name)}
	d.runRoot = filepath.Join(d.state, "executors", "shell", "runs")
	e, err := management.NewEndpoints(nil, d.state, filepath.Join(root, name+"s"), func(domain.ID) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "not the execution's token", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, name)
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	d.endpoints = e
	endpoint, _, err := e.Serve(context.Background(), "drill", token)
	if err != nil {
		t.Fatal(err)
	}
	d.socket = strings.TrimPrefix(endpoint, "unix://")
	if _, err := e.ServeTCP("drill", host); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *drillDaemon) bind(p *machineProvider, segment int, instance string, pinned *extension.ContainerPin, pins *[]extension.ContainerPin) *extension.BoundContainer {
	return extension.BindContainer(extension.ContainerBinding{
		Provider: p, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "drill"},
		Config: domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + forwardDrillImage + `","write":["{workspace}"]}`)},
		Host:   "host-label", Segment: segment, Protected: []string{filepath.Join(d.state, "private")},
		Shared: []string{d.endpoints.Dir("drill"), filepath.Dir(d.socket)}, RunRoot: d.runRoot, Toolbelt: d.socket,
		TokenFile: d.endpoints.TokenFile("drill"), Records: filepath.Join(d.endpoints.Dir("drill"), "container"),
		Instance: instance, Pinned: pinned, Now: time.Now,
		Pin:     func(c extension.ContainerPin) error { *pins = append(*pins, c); return nil },
		Forward: func() (extension.ForwardMaterial, bool, error) { return d.endpoints.ForwardMaterial("drill") },
	})
}

// runForwardTakeover runs the drill and returns what the run's call
// answered after the takeover, or its error.
func runForwardTakeover(t *testing.T, pinGateway, deliverOnce bool) (string, error) {
	t.Helper()
	if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Skip("no IPv6 loopback to stand in for the holder's address")
	} else {
		l.Close()
	}
	root, err := os.MkdirTemp("/tmp", "ocfw")
	if err != nil {
		t.Fatal(err)
	}
	root, _ = filepath.EvalSymlinks(root)
	t.Cleanup(func() { os.RemoveAll(root) })
	machine := filepath.Join(root, "machine")
	if err := os.MkdirAll(filepath.Join(machine, "toolbelt"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := &machineProvider{machine: machine, once: deliverOnce}
	ctx := context.Background()

	// The holder serves the forward at its address and launches the run.
	holder := newDrillDaemon(t, root, "holder", "epoch-1", "::1")
	var pins []extension.ContainerPin
	run := filepath.Join(holder.runRoot, "k", "1")
	ws := filepath.Join(run, "work")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	needs := extension.SandboxNeeds{Write: []string{ws}, Sockets: []string{holder.socket}}
	if _, err := holder.bind(p, 1, "holder-instance", nil, &pins).Launch(ctx, needs, extension.SandboxLaunch{Argv: []string{"/bin/true"}, Dir: ws, RunDir: run}); err != nil {
		t.Fatal(err)
	}
	p.state.Running, p.state.StartedAt = true, time.Now().Add(time.Second)

	// The run's gateway on the machine, started once.
	o := gateway.Options{Listen: "127.0.0.1:0", Socket: filepath.Join(machine, "gw.sock"), Forward: "tcp:" + filepath.Join(machine, "toolbelt", extension.ForwardPortFile), Log: io.Discard}
	if pinGateway {
		o.ForwardHost = "::1"
	} else {
		o.ForwardHostFile = filepath.Join(machine, "toolbelt", extension.ForwardHostFile)
	}
	g, err := gateway.Start(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	call := func() (string, error) {
		token, _ := os.ReadFile(filepath.Join(machine, "token"))
		c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", o.Socket)
		}}}
		req, _ := http.NewRequest(http.MethodPost, "http://toolbelt/v1/toolbelt/call", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		resp, err := c.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("%s: %s", resp.Status, b)
		}
		return string(b), nil
	}
	if got, err := call(); err != nil || got != "holder" {
		t.Fatalf("before the takeover the run reached %q %v, want the holder", got, err)
	}

	// The holder goes; a successor on another address takes over and
	// reattaches the run.
	holder.endpoints.Shutdown(ctx)
	successor := newDrillDaemon(t, root, "successor", "epoch-2", "127.0.0.1")
	pin := pins[0]
	succRun := filepath.Join(successor.runRoot, "k", "2")
	if err := os.MkdirAll(succRun, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := successor.bind(p, 2, "successor-instance", &pin, &pins).Reattach(ctx, succRun); err != nil {
		t.Fatal(err)
	}
	return call()
}

func TestForwardTakeoverReachesTheSuccessor(t *testing.T) {
	got, err := runForwardTakeover(t, false, false)
	if err != nil || got != "successor" {
		t.Fatalf("after the takeover the run reached %q %v, want the successor", got, err)
	}
}

// The controls: a gateway pinned to the holder's address at its start,
// and a run given the material only at its launch, keep dialling a
// forward that's gone.
func TestForwardTakeoverControls(t *testing.T) {
	for name, c := range map[string][2]bool{"a pinned forward host": {true, false}, "material delivered only at the launch": {false, true}} {
		if got, err := runForwardTakeover(t, c[0], c[1]); err == nil && got == "successor" {
			t.Errorf("%s: the run reached the successor", name)
		}
	}
}
