package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// recordingDocker is a docker CLI stand-in that records each call's
// arguments, one line each, and fails any call whose arguments contain
// fail, with Docker's words.
func recordingDocker(t *testing.T, fail string) (*Provider, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := `echo "$*" >> ` + log + `
case "$*" in *` + fail + `*) echo "Error response from daemon: all predefined address pools have been fully subnetted" >&2; exit 1;; esac`
	if fail == "" {
		script = `echo "$*" >> ` + log
	}
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return New(Options{Docker: bin, Host: "host-1", Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} }}), log
}

func calls(t *testing.T, log string) []string {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// TestRemoveTakesTheLaunchsOwnNetworks (#669): removing a segment's
// container removes its gateway, volume and the two networks named after
// the launch, never the execution's other segments' or the network
// releases before 6.7 shared between them, so reconcile can release a
// parked execution's while its wake's launch makes new ones.
func TestRemoveTakesTheLaunchsOwnNetworks(t *testing.T) {
	p, log := recordingDocker(t, "")
	labels := map[string]string{extension.ContainerLabelHost: "host-1", extension.ContainerLabelExecution: "x1", extension.ContainerLabelSegment: "2"}
	if err := p.Remove(context.Background(), extension.ContainerRef{ID: "default/abc", Labels: labels}); err != nil {
		t.Fatal(err)
	}
	launch := LaunchNetwork("host-1", "x1", "2")
	// Both containers go with the anonymous volumes their images declare
	// (#1362); the one named volume removed is the launch's own.
	for _, want := range []string{"rm --force --volumes abc", "rm --force --volumes " + launch + "-gw", "volume rm --force " + launch + "-tb"} {
		if !slices.Contains(calls(t, log), "--context default "+want) {
			t.Errorf("never ran %q:\n%s", want, strings.Join(calls(t, log), "\n"))
		}
	}
	var removed []string
	for _, c := range calls(t, log) {
		if rest, ok := strings.CutPrefix(c, "--context default network rm "); ok {
			removed = append(removed, rest)
		}
	}
	if len(removed) != 2 || removed[0] != launch || removed[1] != launch+"-egress" {
		t.Errorf("removed networks %v, want %s and its egress network", removed, launch)
	}
	for _, c := range calls(t, log) {
		if strings.Contains(c, LaunchNetwork("host-1", "x1", "3")) || strings.HasSuffix(c, " "+ExecutionNetwork("host-1", "x1")) {
			t.Errorf("%q touches another launch's", c)
		}
	}
	if args := networkArgs(launch, labels, true); !strings.Contains(strings.Join(args, " "), extension.ContainerLabelSegment+"=2") {
		t.Errorf("a launch's network isn't labelled with its segment: %v", args)
	}
}

// TestCreateFailureSaysWhy (#669): a create that Docker refuses is a
// sandbox refusal carrying Docker's own words, so the cause reaches the
// host across the protocol rather than an internal error with none.
func TestCreateFailureSaysWhy(t *testing.T) {
	p, _ := recordingDocker(t, "info")
	data, _ := json.Marshal(Plan{Context: "default", Argv: []string{"true"}, EnvFile: filepath.Join(t.TempDir(), "env")})
	_, err := p.Create(context.Background(), extension.ContainerPlan{Image: "img", Data: domain.Payload{Schema: PlanSchema, Data: data}},
		map[string]string{extension.ContainerLabelHost: "host-1", extension.ContainerLabelExecution: "x1", extension.ContainerLabelSegment: "1"})
	if !errors.Is(err, extension.ErrSandboxUnavailable) || !strings.Contains(err.Error(), "fully subnetted") {
		t.Errorf("create failed with %v, want sandbox_unavailable with Docker's words", err)
	}
}

// TestCreateFailureTakesItsVolumes (#1131): a container docker made before
// its create failed is removed with the anonymous volumes its image
// declares, which a plain forced rm leaves behind for good.
func TestCreateFailureTakesItsVolumes(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	p := stubDocker(t, `echo "$*" >> `+log+`
case "$*" in
*" info "*) echo "daemon-1|29.0.0|Linux";;
*"network inspect"*-egress) echo "false false ";;
*"network inspect"*) echo "true false true";;
*" inspect --type container "*) echo true;;
*" --cidfile "*) while [ "$1" != --cidfile ]; do shift; done; echo made-1 > "$2"; echo "Error response from daemon: no" >&2; exit 1;;
esac`, 0)
	data, _ := json.Marshal(Plan{Context: "default", Argv: []string{"true"}, EnvFile: filepath.Join(dir, "env"), Records: dir})
	_, err := p.Create(context.Background(), extension.ContainerPlan{Image: "img", Data: domain.Payload{Schema: PlanSchema, Data: data}},
		map[string]string{extension.ContainerLabelHost: "host-1", extension.ContainerLabelExecution: "x1", extension.ContainerLabelSegment: "1"})
	if err == nil {
		t.Fatal("the create didn't fail")
	}
	if got := calls(t, log); !slices.Contains(got, "--context default rm --force --volumes made-1") {
		t.Errorf("the container wasn't removed with its volumes:\n%s", strings.Join(got, "\n"))
	}
}
