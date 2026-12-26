package bootstrap

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/docker"
)

// removeAnswered is a container pass over one ended run's gateway, on a
// Docker that refuses to remove it with refusal and says its volume is in
// use. It returns the daemon and what it logged.
func removeAnswered(t *testing.T, refusal string) (*daemon, string) {
	t.Helper()
	d := containerDaemon(t, t.TempDir(), nil, nil)
	d.record(t, map[domain.ID]domain.ExecutionState{"x1": domain.ExecutionCancelled})
	var logged bytes.Buffer
	d.log = slog.New(slog.NewTextHandler(&logged, nil))
	bin := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
case "$3 $4" in
"info "*) echo 'daemon-1|29.4.0|linux';;
"ps "*) echo gw1;;
"inspect "*) echo '[{"ID":"gw1","Config":{"Labels":{"` + extension.ContainerLabelHost + `":"` + d.containerHost() + `","` + extension.ContainerLabelExecution + `":"x1","` + extension.ContainerLabelSegment + `":"1"}}}]';;
"rm "*) echo "Error response from daemon: ` + refusal + `" >&2; exit 1;;
"volume rm") echo "Error response from daemon: remove oc-1-tb: volume is in use - [gw1]" >&2; exit 1;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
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
