package docker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const testGateway = "ghcr.io/open-conduit/open-conduit-gateway@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// gatewayDocker is a docker CLI stand-in whose daemon has the gateway image
// once a pull has made the file have; each pull appends a line to pulls,
// and a pull fails while the file fail exists. It answers the rest of a
// health check as a healthy Docker 28 would: info, the shared-path write
// (the probe file, the run's last argument), and the preflight's network
// and probe containers. While the file vanish exists, a pull succeeds and
// leaves no image. Each call appends its arguments to calls.
func gatewayDocker(t *testing.T, o Options) (p *Provider, dir string, logs func() []string) {
	t.Helper()
	dir = t.TempDir()
	script := `d=` + dir + `
echo "$*" >> "$d/calls"
case "$3" in
image) [ -f "$d/have" ] && echo sha256:x && exit 0
  if [ -p "$d/entered" ] && mkdir "$d/gated" 2>/dev/null; then echo > "$d/entered"; read _ < "$d/release"; fi
  echo "No such image" >&2; exit 1;;
pull) echo "$4 $5" >> "$d/pulls"; [ -f "$d/fail" ] && { echo "net/http: TLS handshake timeout" >&2; exit 1; }; [ -f "$d/vanish" ] || touch "$d/have";;
info) echo 'daemon-1|28.0.0|linux';;
network) if [ "$4" = inspect ]; then echo 'false|172.30.0.0/16 172.30.0.1;'; fi;;
run) case "$*" in *--entrypoint*) for a; do last=$a; done; echo open-conduit > "$last";; esac;;
esac`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lines []string
	o.Docker, o.Host, o.Gateway = bin, "host-1", testGateway
	o.Environ = func() []string { return []string{"PATH=" + os.Getenv("PATH")} }
	o.Log = func(msg string) { mu.Lock(); lines = append(lines, msg); mu.Unlock() }
	return New(o), dir, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string{}, lines...) }
}

func pulls(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "pulls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// TestGatewayPulledWhenMissing: a context without the pinned gateway image
// gets it by digest from one pull, however many callers ask at once, and
// the pull is logged; once it is there, nothing is pulled again (issue
// #598). Health, doctor's view, only looks.
func TestGatewayPulledWhenMissing(t *testing.T) {
	p, dir, logs := gatewayDocker(t, Options{})
	if code, err := p.gatewayPresent(context.Background(), "default"); code != "gateway_missing" || !strings.Contains(err.Error(), "pulls it before the next run") {
		t.Fatalf("before a pull: %s %v", code, err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = p.EnsureGateway(context.Background(), "default") }()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("ensure: %v", err)
		}
	}
	if got := pulls(t, dir); len(got) != 1 || got[0] != "--quiet "+testGateway {
		t.Fatalf("pulls %q, want one by digest", got)
	}
	if err := p.EnsureGateway(context.Background(), "default"); err != nil || len(pulls(t, dir)) != 1 {
		t.Fatalf("a present image was pulled again: %v %q", err, pulls(t, dir))
	}
	if l := logs(); len(l) != 2 || !strings.Contains(l[0], "pulling the gateway image "+testGateway+" on docker context default") || !strings.HasPrefix(l[1], "pulled") {
		t.Fatalf("logs %q", l)
	}
}

// TestGatewayPullFailureIsRetried: a pull that fails (a network error) is
// reported in doctor's detail with the command to run, and the next call
// pulls again and succeeds.
func TestGatewayPullFailureIsRetried(t *testing.T) {
	p, dir, logs := gatewayDocker(t, Options{})
	if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := p.EnsureGateway(context.Background(), "default")
	if err == nil || !strings.Contains(err.Error(), "last pull failed") || !strings.Contains(err.Error(), "TLS handshake timeout") ||
		!strings.Contains(err.Error(), "docker --context default pull "+testGateway) {
		t.Fatalf("failed pull: %v", err)
	}
	if l := logs(); len(l) != 2 || !strings.HasPrefix(l[1], "could not pull") {
		t.Fatalf("logs %q", l)
	}
	if _, err := p.gatewayPresent(context.Background(), "default"); err == nil || !strings.Contains(err.Error(), "last pull failed") {
		t.Fatalf("doctor's detail after a failed pull: %v", err)
	}
	_ = os.Remove(filepath.Join(dir, "fail"))
	if err := p.EnsureGateway(context.Background(), "default"); err != nil || len(pulls(t, dir)) != 2 {
		t.Fatalf("retry: %v %q", err, pulls(t, dir))
	}
}

// TestGatewayCheckPredatingAPull forces the race in issue #879: one caller's
// image check finds the image missing and is held there while another
// caller's pull finishes. A successful pull satisfies the held caller, with
// no second pull. A failed one doesn't, so the held caller tries again.
func TestGatewayCheckPredatingAPull(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  bool
		pulls int
	}{
		{name: "successful pull is not repeated", pulls: 1},
		{name: "failed pull is retried", fail: true, pulls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, dir, _ := gatewayDocker(t, Options{})
			entered, release := filepath.Join(dir, "entered"), filepath.Join(dir, "release")
			for _, fifo := range []string{entered, release} {
				if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
					t.Fatalf("mkfifo: %v: %s", err, out)
				}
			}
			if tc.fail {
				if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			held := make(chan error, 1)
			go func() { held <- p.EnsureGateway(context.Background(), "default") }()
			// The held caller's check has seen the image missing.
			if _, err := os.ReadFile(entered); err != nil {
				t.Fatal(err)
			}
			if err := p.EnsureGateway(context.Background(), "default"); (err != nil) != tc.fail {
				t.Fatalf("the other caller: %v", err)
			}
			if got := pulls(t, dir); len(got) != 1 {
				t.Fatalf("pulls before release %q, want one", got)
			}
			if err := os.WriteFile(release, []byte("\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := <-held; (err != nil) != tc.fail {
				t.Fatalf("the held caller: %v", err)
			}
			if got := pulls(t, dir); len(got) != tc.pulls {
				t.Fatalf("pulls %q, want %d", got, tc.pulls)
			}
		})
	}
}

// TestGatewayRemovedAfterAPullIsPulledAgain is the control on the fix for
// issue #879: a pull that finished before the check began says nothing about
// that check, so an image removed since then is pulled again.
func TestGatewayRemovedAfterAPullIsPulledAgain(t *testing.T) {
	p, dir, _ := gatewayDocker(t, Options{})
	if err := p.EnsureGateway(context.Background(), "default"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "have")); err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureGateway(context.Background(), "default"); err != nil {
		t.Fatal(err)
	}
	if got := pulls(t, dir); len(got) != 2 {
		t.Fatalf("pulls %q, want a second after the image was removed", got)
	}
}

// TestGatewayNoPull is the negative control: with pulls off, or a local
// image ID that names no repository, nothing is pulled and the error says
// what the operator does instead.
func TestGatewayNoPull(t *testing.T) {
	p, dir, _ := gatewayDocker(t, Options{NoPull: true})
	if err := p.EnsureGateway(context.Background(), "default"); err == nil || !strings.Contains(err.Error(), "pulls are off") ||
		!strings.Contains(err.Error(), "docker --context default pull "+testGateway) {
		t.Fatalf("pulls off: %v", err)
	}
	local, ldir, _ := gatewayDocker(t, Options{})
	local.o.Gateway = "sha256:" + strings.Repeat("a", 64)
	if err := local.EnsureGateway(context.Background(), "default"); err == nil || !strings.Contains(err.Error(), "make gateway-image") {
		t.Fatalf("local image: %v", err)
	}
	if got := append(pulls(t, dir), pulls(t, ldir)...); len(got) != 0 {
		t.Fatalf("pulled with pulls off or nothing to pull: %q", got)
	}
}

// TestGatewayPulledByPlanNotByHealth: on a context without the gateway
// image, doctor's view (Health) only warns that it is missing and pulls
// nothing, itself or by running the image (the preflight), while a launch's
// plan pulls it once and goes on to plan. Flipping either path's pull flag
// fails this test.
func TestGatewayPulledByPlanNotByHealth(t *testing.T) {
	paths, _ := layout(t)
	p, dir, _ := gatewayDocker(t, Options{Home: filepath.Dir(paths.Workspace) + "/home"})
	if h := p.Health(context.Background(), "default", image, paths.Records, false); h.Status != "warn" || h.Code != "gateway_missing" {
		t.Fatalf("health on a missing gateway: %+v", h)
	}
	if got := pulls(t, dir); len(got) != 0 {
		t.Fatalf("doctor's health check pulled: %q", got)
	}
	if calls, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || strings.Contains(string(calls), testGateway+" serve") {
		t.Fatalf("doctor's health check ran the missing image: %v\n%s", err, calls)
	}
	if err := planOn(p, paths); err != nil {
		t.Fatalf("plan with the gateway pulled: %v", err)
	}
	if got := pulls(t, dir); len(got) != 1 {
		t.Fatalf("plan pulled %q, want once", got)
	}
	// The control: with pulls off the same plan is refused and pulls nothing.
	off, offDir, _ := gatewayDocker(t, Options{NoPull: true, Home: filepath.Dir(paths.Workspace) + "/home"})
	if err := planOn(off, paths); !errors.Is(err, extension.ErrSandboxUnavailable) || len(pulls(t, offDir)) != 0 {
		t.Fatalf("plan with pulls off: %v, pulls %q", err, pulls(t, offDir))
	}
}

// TestGatewayRemovedAfterALaunchIsPulledByTheNext (issue #1696): doctor
// warns that an image removed since a launch passed its checks is pulled
// before the next run, and the next run does pull it, though the first
// launch's pass would otherwise still stand.
func TestGatewayRemovedAfterALaunchIsPulledByTheNext(t *testing.T) {
	paths, _ := layout(t)
	p, dir, _ := gatewayDocker(t, Options{Home: filepath.Dir(paths.Workspace) + "/home"})
	if err := planOn(p, paths); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "have")); err != nil {
		t.Fatal(err)
	}
	h := p.Health(context.Background(), "default", image, paths.Records, false)
	if h.Status != "warn" || h.Code != "gateway_missing" || !strings.Contains(h.Detail, "pulls it before the next run") {
		t.Fatalf("health once the image was removed: %+v", h)
	}
	if err := planOn(p, paths); err != nil {
		t.Fatal(err)
	}
	if got := pulls(t, dir); len(got) != 2 {
		t.Fatalf("pulls %q, want one for each launch", got)
	}
}

// TestGatewayBeingPulledIsAWarning: doctor warns while a pull is under way.
func TestGatewayBeingPulledIsAWarning(t *testing.T) {
	p, dir, _ := gatewayDocker(t, Options{})
	p.pulls["default"] = &pull{done: make(chan struct{})}
	if h := p.Health(context.Background(), "default", image, dir, false); h.Status != "warn" || h.Code != "gateway_missing" || !strings.Contains(h.Detail, "is pulling it now") {
		t.Fatalf("health during a pull: %+v", h)
	}
}

// TestLaunchRefusedWhenItsPullLeavesNoImage: what is a warning to doctor
// still refuses a launch, whose own pull has been and gone.
func TestLaunchRefusedWhenItsPullLeavesNoImage(t *testing.T) {
	paths, _ := layout(t)
	p, dir, _ := gatewayDocker(t, Options{Home: filepath.Dir(paths.Workspace) + "/home"})
	if err := os.WriteFile(filepath.Join(dir, "vanish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := planOn(p, paths); !errors.Is(err, extension.ErrSandboxUnavailable) || len(pulls(t, dir)) != 1 {
		t.Fatalf("plan with no image after its pull: %v, pulls %q", err, pulls(t, dir))
	}
}

// planOn plans a launch on the context default.
func planOn(p *Provider, paths extension.SandboxPaths) error {
	config := `{"image":"` + image + `","write":["{workspace}"],"provider":{"context":"default"}}`
	policy := extension.ContainerPolicy{Config: domain.Payload{Data: []byte(config)}, Paths: paths}
	launch := extension.SandboxLaunch{Argv: []string{"true"}, Dir: paths.Workspace, RunDir: paths.Run}
	_, err := p.Plan(context.Background(), extension.ResourceOwner{ExecutionID: "x"}, policy, extension.SandboxNeeds{}, launch)
	return err
}
