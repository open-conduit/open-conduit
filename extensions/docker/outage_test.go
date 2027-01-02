package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// What docker 29.4 writes for an engine it can't reach, and what earlier
// releases did, is the engine's outage; an engine or a remote that refused the
// CLI, a context that isn't there and a command that failed are not.
func TestUnansweredIsTheEngineNotAnswering(t *testing.T) {
	for stderr, want := range map[string]bool{
		"failed to connect to the docker API at unix:///x.sock; check if the path is correct and if the daemon is running: dial unix /x.sock: connect: no such file or directory": true,
		"failed to connect to the docker API at tcp://engine.test:2375: lookup engine.test: no such host":                                                                         true,
		"Cannot connect to the Docker daemon at tcp://127.0.0.1:1. Is the docker daemon running?":                                                                                 true,
		`error during connect: Get "http://%2Fx.sock/v1.54/info": EOF`:                                                                                                            true,
		`error during connect: Get "http://docker.example.com/v1.54/containers/json": command [ssh -- engine.test docker system dial-stdio] has exited with exit status 255, make sure the URL is valid: stderr=ssh: connect to host engine.test port 22: Connection refused`: true,
		`error during connect: Get "http://docker.example.com/v1.54/containers/json": command [ssh -- engine.test docker system dial-stdio] has exited with exit status 255, make sure the URL is valid: stderr=user@engine.test: Permission denied (publickey).`:             false,
		`error during connect: Get "http://docker.example.com/v1.54/containers/json": command [ssh -- engine.test docker system dial-stdio] has exited with exit status 127, make sure the URL is valid: stderr=sh: docker: not found`:                                        false,
		`error during connect: Get "https://engine.test:2376/v1.54/info": tls: failed to verify certificate: x509: certificate signed by unknown authority`:                                                                                                                   false,
		"permission denied while trying to connect to the docker API at unix:///x.sock":                                                         false,
		`Failed to initialize: unable to resolve docker endpoint: context "x": context not found: open /x/meta.json: no such file or directory`: false,
		"Error response from daemon: all predefined address pools have been fully subnetted":                                                    false,
		"curl: (7) Failed to connect to registry.test port 443: Connection refused":                                                             false,
	} {
		if got := unanswered(stderr); got != want {
			t.Errorf("unanswered %v, want %v: %s", got, want, stderr)
		}
	}
}

// outageOf is the service err says didn't answer, "" when it says none.
func outageOf(err error) string {
	var outage *extension.OutageError
	if !errors.As(err, &outage) {
		return ""
	}
	return outage.Service
}

// Each call of a launch says it when the engine doesn't answer (#2072): one
// that hangs past the query deadline, one that can't be reached and one whose
// stand-in answers with an error. The controls: an engine that answers and
// refuses, and a CLI that isn't there.
func TestALaunchSaysTheEngineDidntAnswer(t *testing.T) {
	const unreachable = `echo "failed to connect to the docker API at unix:///x.sock; check if the path is correct and if the daemon is running" >&2; exit 1`
	// Only the one that hangs is to meet the deadline.
	const ample = 30 * time.Second
	for _, c := range []struct {
		name, script, want string
		deadline           time.Duration
	}{
		{"hangs", `exec sleep 600`, "Docker", 50 * time.Millisecond},
		{"unreachable", unreachable, "Docker", ample},
		{"no ID", `case "$3" in info) echo "||"; echo "Error response from daemon: engine starting" >&2;; esac`, "Docker", ample},
		{"refuses", `echo "permission denied while trying to connect to the docker API at unix:///x.sock" >&2; exit 1`, "", ample},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := stubDocker(t, c.script, c.deadline)
			p.o.Gateway = testGateway
			for call, err := range launchCalls(t, p) {
				if err == nil || outageOf(err) != c.want {
					t.Errorf("%s: %v, want an outage of %q", call, err, c.want)
				}
			}
		})
	}
	missing := stubDocker(t, "", ample)
	missing.o.Docker, missing.o.Gateway = filepath.Join(t.TempDir(), "docker"), testGateway
	for call, err := range launchCalls(t, missing) {
		if err == nil || errors.Is(err, extension.ErrOutage) {
			t.Errorf("no CLI: %s: %v, want a failure that is no outage", call, err)
		}
	}
	// An engine other than the default context's is told from it.
	p := stubDocker(t, unreachable, ample)
	p.o.Contexts = func() []string { return []string{"colima"} }
	if _, err := p.List(context.Background(), extension.ResourceOwner{}); outageOf(err) != "Docker (context colima)" || !strings.Contains(err.Error(), "failed to connect to the docker API") {
		t.Errorf("list on another context: %v", err)
	}
}

// launchCalls is what each call a launch makes of p fails with.
func launchCalls(t *testing.T, p *Provider) map[string]error {
	t.Helper()
	dir, ctx := t.TempDir(), context.Background()
	owner := extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x1"}
	out := map[string]error{}
	_, out["list"] = p.List(ctx, owner)
	config := domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + testGateway + `","provider":{"context":"default"}}`)}
	_, out["plan"] = p.Plan(ctx, owner, extension.ContainerPolicy{Config: config, Paths: extension.SandboxPaths{Workspace: dir, Run: dir, Records: dir}},
		extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"true"}, Dir: dir, RunDir: dir})
	data, _ := json.Marshal(Plan{Context: "default", Argv: []string{"true"}, EnvFile: filepath.Join(dir, "env"), Records: dir})
	_, out["create"] = p.Create(ctx, extension.ContainerPlan{Image: "img", Data: domain.Payload{Schema: PlanSchema, Data: data}},
		map[string]string{extension.ContainerLabelHost: "host-1", extension.ContainerLabelExecution: "x1", extension.ContainerLabelSegment: "1"})
	return out
}

// An engine that goes away while the gateway image is looked for isn't taken
// for one that lacks the image, and nothing is pulled.
func TestGatewayCheckMeetsAnOutage(t *testing.T) {
	pulled := filepath.Join(t.TempDir(), "pulled")
	p := stubDocker(t, `case "$3" in pull) touch `+pulled+`;; *) echo "Cannot connect to the Docker daemon at unix:///x.sock. Is the docker daemon running?" >&2; exit 1;; esac`, 30*time.Second)
	p.o.Gateway = testGateway
	if err := p.EnsureGateway(context.Background(), "default"); outageOf(err) != "Docker" {
		t.Errorf("gateway: %v, want Docker's outage", err)
	}
	if _, err := os.Stat(pulled); err == nil {
		t.Error("the gateway image was pulled from an engine that isn't there")
	}
}

func TestDockerConformsInAnOutage(t *testing.T) {
	down := filepath.Join(t.TempDir(), "down")
	p := stubDocker(t, `[ -f `+down+` ] && { echo "Cannot connect to the Docker daemon at unix:///x.sock. Is the docker daemon running?" >&2; exit 1; }
case "$3" in info) echo 'daemon-1|28.0.0|linux';; esac`, 30*time.Second)
	if err := conformance.CheckContainerOutage(conformance.ContainerOutageFixture{Provider: p, Ref: extension.ContainerRef{ID: "default/abc"},
		Down: func() { _ = os.WriteFile(down, nil, 0o600) }, Up: func() { _ = os.Remove(down) }}); err != nil {
		t.Error(err)
	}
}
