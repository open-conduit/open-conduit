package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/docker"
	dockerext "github.com/open-conduit/open-conduit/extensions/docker/pkg"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// refusingDocker is a docker CLI whose daemon holds one ended run's gateway,
// refuses to remove it with refusal and says its volume is in use.
func refusingDocker(t *testing.T, host, refusal string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
case "$3 $4" in
"info "*) echo 'daemon-1|29.4.0|linux';;
"ps "*) echo gw1;;
"inspect "*) echo '[{"ID":"gw1","Config":{"Labels":{"` + extension.ContainerLabelHost + `":"` + host + `","` + extension.ContainerLabelExecution + `":"x1","` + extension.ContainerLabelSegment + `":"1"}}}]';;
"rm "*) echo "Error response from daemon: ` + refusal + `" >&2; exit 1;;
"volume rm") echo "Error response from daemon: remove oc-1-tb: volume is in use - [gw1]" >&2; exit 1;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// removeAnswered is a container pass over one ended run's gateway, on a
// Docker that refuses to remove it with refusal (refusingDocker). It returns
// the daemon and what it logged.
func removeAnswered(t *testing.T, refusal string) (*daemon, string) {
	t.Helper()
	d := containerDaemon(t, t.TempDir(), nil, nil)
	d.record(t, map[domain.ID]domain.ExecutionState{"x1": domain.ExecutionCancelled})
	var logged bytes.Buffer
	d.log = slog.New(slog.NewTextHandler(&logged, nil))
	bin := refusingDocker(t, d.containerHost(), refusal)
	d.containers.providers.set(map[string]extension.ContainerProvider{"docker": docker.New(docker.Options{Docker: bin, Host: d.containerHost(),
		Contexts: func() []string { return []string{"default"} }, Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} }})})
	d.reconcileContainersPass(context.Background())
	return d, logged.String()
}

// A pass that finds a container already being removed logs no failure, and
// doctor has none to show (#1729). The control: any other refusal is both.
func TestRemovalUnderWayIsNotAFailedPass(t *testing.T) {
	d, logged := removeAnswered(t, "removal of container oc-1-gw is already in progress")
	if err := d.containers.reconcileFailed(); err != nil || strings.Contains(logged, "reconcile_failed") {
		t.Errorf("the pass failed with %v and logged:\n%s", err, logged)
	}
	d, logged = removeAnswered(t, "cannot remove container: device or resource busy")
	if err := d.containers.reconcileFailed(); err == nil || !strings.Contains(logged, "code=reconcile_failed") || !strings.Contains(logged, "device or resource busy") {
		t.Errorf("control: another refusal left %v and logged:\n%s", err, logged)
	}
}

// What Docker said of a failed removal reaches the daemon's log and doctor
// from the Docker package's own process (#1810). The control: an error the
// package didn't write for the operator, here that the host named it no
// container label, is still only "internal error".
func TestFailedRemovalSaysWhyFromThePackagesProcess(t *testing.T) {
	for _, c := range []struct{ name, host, want, never string }{
		{name: "docker's words", host: "set", want: "docker: protocol: container_failed: container operation failed: docker rm --force: Error response from daemon: cannot remove container: device or resource busy", never: "internal error"},
		{name: "control: not for the operator", want: "docker: protocol: internal: internal error", never: "label"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			d := containerDaemon(t, t.TempDir(), nil, nil)
			d.record(t, map[domain.ID]domain.ExecutionState{"x1": domain.ExecutionCancelled})
			var logged bytes.Buffer
			d.log = slog.New(slog.NewTextHandler(&logged, nil))
			bin := refusingDocker(t, d.containerHost(), "cannot remove container: device or resource busy")
			o := extproc.Options{StateDir: t.TempDir(), HandshakeTimeout: time.Minute,
				ContainerDirs: map[string]string{docker.Type: t.TempDir()},
				Env:           []string{providerEnv + "=docker", "PATH=" + filepath.Dir(bin) + ":" + os.Getenv("PATH")},
				Configure: func() protocol.ConfigureParams {
					return protocol.ConfigureParams{Containers: []protocol.ContainerUse{{Provider: docker.Type,
						Config: json.RawMessage(`{"image":"alpine@sha256:` + strings.Repeat("0", 64) + `","provider":{"context":"default"}}`)}}}
				}}
			if c.host != "" {
				o.ContainerHost = d.containerHost()
			}
			r, err := extproc.Load(ctx, extproc.Found{Dir: t.TempDir(), Manifest: dockerext.Manifest()}, extproc.Deps{Now: time.Now}, o)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = r.Process().Close() })
			p, ok := r.Container(docker.Type)
			if !ok {
				t.Fatal("the package serves no docker containers")
			}
			d.containers.providers.set(map[string]extension.ContainerProvider{docker.Type: p})
			d.reconcileContainersPass(ctx)
			if out := logged.String(); !strings.Contains(out, "code=reconcile_failed") || !strings.Contains(out, c.want) || strings.Contains(out, c.never) {
				t.Errorf("logged:\n%s\nwant %q", out, c.want)
			}
			check := d.resourceCheck(ctx)
			if check.Code != "container_reconcile_failed" || len(check.Items) != 1 || check.Items[0] != "container "+c.want {
				t.Errorf("doctor: %s %q, want %q", check.Code, check.Items, c.want)
			}
		})
	}
}
