package dockerext

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/docker"
	"github.com/open-conduit/open-conduit/protocol"
)

func config(dctx string) json.RawMessage {
	return json.RawMessage(`{"image":"alpine@sha256:` + strings.Repeat("0", 64) + `","provider":{"context":"` + dctx + `"}}`)
}

// TestConfiguredContexts: the provider lists on the contexts the last
// configure's docker bindings name, once each, and nothing of another
// provider's or an invalid config.
func TestConfiguredContexts(t *testing.T) {
	x := &provider{}
	x.configure([]protocol.ContainerUse{
		{Provider: docker.Type, Config: config("a")},
		{Provider: docker.Type, Config: config("b")},
		{Provider: docker.Type, Config: config("a")},
		{Provider: "ssh", Config: config("c")},
		{Provider: docker.Type, Config: json.RawMessage(`{"image":"x"}`)},
	})
	if got := x.configured(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("contexts %v", got)
	}
	x.configure(nil)
	if got := x.configured(); len(got) != 0 {
		t.Fatalf("contexts after a configure with none: %v", got)
	}
}

// TestForward: a unix forward needs no address (the gateway mounts the
// socket); a tcp one is refused for a config that names no context.
func TestForward(t *testing.T) {
	cfg := domain.Payload{Data: config("default")}
	if addr, err := docker.New(docker.Options{Forward: docker.ForwardUnix}).Forward(context.Background(), cfg); err != nil || addr != "" {
		t.Fatalf("unix forward: %q %v", addr, err)
	}
	if _, err := docker.New(docker.Options{Forward: docker.ForwardTCP}).Forward(context.Background(), domain.Payload{Data: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("a tcp forward for an invalid config was answered")
	}
}

// TestCheckNotConfigured: with no docker binding the check says so and
// asks nothing of Docker.
func TestCheckNotConfigured(t *testing.T) {
	x := &provider{}
	got := x.check(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "s", Bindings: []protocol.CheckBinding{{Name: "b", Executor: "shell"}}}}})
	if !got.OK || got.Code != "not_configured" {
		t.Fatalf("check %+v", got)
	}
}

// TestCheckProbes: each binding's version probe runs once per context,
// image and probe; one that runs is reported with its image, and one
// that fails fails the check naming the image and its bindings. A binding
// with no probe runs nothing.
func TestCheckProbes(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "docker")
	calls := filepath.Join(t.TempDir(), "calls")
	script := `#!/bin/sh
echo "$@" >> ` + calls + `
case "$*" in *"good@"*) echo '2.1.0 (Claude Code)';; *) echo 'claude: not found' >&2; exit 127;; esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := docker.New(docker.Options{Docker: bin, Host: "h", Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} }})
	probe := &protocol.Probe{Argv: []string{"claude", "--version"}, Env: []string{"PATH=/usr/bin"}}
	x := &provider{}

	out := protocol.CheckRunResult{OK: true, Status: "ok", Code: "ok"}
	x.probe(context.Background(), p, []use{{"s/a", "default", "good@sha256:1", probe}, {"s/b", "default", "good@sha256:1", probe}, {"s/c", "default", "good@sha256:1", nil}}, &out)
	if !out.OK || !slices.Equal(out.Items, []string{"claude in image good@sha256:1: 2.1.0 (Claude Code)"}) {
		t.Fatalf("an image with claude: %+v", out)
	}
	if b, _ := os.ReadFile(calls); strings.Count(string(b), "\n") != 1 {
		t.Errorf("docker ran %q, want one probe", b)
	}

	out = protocol.CheckRunResult{OK: true, Status: "ok", Code: "ok"}
	x.probe(context.Background(), p, []use{{"s/a", "default", "bare@sha256:2", probe}, {"s/b", "default", "bare@sha256:2", probe}}, &out)
	if out.OK || out.Status != "fail" || out.Code != "probe_failed" || len(out.Items) != 1 ||
		!strings.Contains(out.Items[0], "bare@sha256:2") || !strings.Contains(out.Items[0], "s/a, s/b") {
		t.Fatalf("an image without claude: %+v", out)
	}
}

// TestCheckGatewayMissing (issue #1696): doctor warns, and doesn't say that
// nothing runs, when the daemon pulls a missing gateway image itself: before
// any pull, and once the image is removed after one. It fails when the
// daemon can't: with pulls off, with a local image and after a failed pull.
// One context's failure outranks another's warning, whichever comes first.
func TestCheckGatewayMissing(t *testing.T) {
	remote, local := "ghcr.io/o/g@sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("1", 64)
	const nothing = "run nothing until this is fixed"
	for _, tc := range []struct {
		name, gateway string
		noPull        bool
		// ensure pulls on context a before the check, and the image a
		// successful pull brought is then removed; fail names a context
		// whose pulls fail.
		ensure   bool
		fail     string
		contexts []string
		status   string
		detail   string
	}{
		{name: "never pulled", gateway: remote, contexts: []string{"a"}, status: "warn", detail: "pulls it before the next run"},
		{name: "removed after a pull", gateway: remote, ensure: true, contexts: []string{"a"}, status: "warn", detail: "pulls it before the next run"},
		{name: "pulls off", gateway: remote, noPull: true, contexts: []string{"a"}, status: "fail", detail: "pulls are off"},
		{name: "local image", gateway: local, contexts: []string{"a"}, status: "fail", detail: "it is a local image ID"},
		{name: "failed pull", gateway: remote, ensure: true, fail: "a", contexts: []string{"a"}, status: "fail", detail: "last pull failed"},
		{name: "a failure, then a warning", gateway: remote, ensure: true, fail: "a", contexts: []string{"a", "b"}, status: "fail", detail: "last pull failed"},
		{name: "a warning, then a failure", gateway: remote, ensure: true, fail: "a", contexts: []string{"b", "a"}, status: "fail", detail: "last pull failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "docker")
			script := `#!/bin/sh
d=` + dir + `
case "$3" in
info) echo 'daemon-1|28.0.0|linux';;
image) [ -f "$d/have-$2" ];;
pull) [ "$2" = "` + tc.fail + `" ] && { echo "TLS handshake timeout" >&2; exit 1; }; touch "$d/have-$2";;
run) for a; do last=$a; done; echo open-conduit > "$last";;
esac
`
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			p := docker.New(docker.Options{Docker: bin, Host: "h", Gateway: tc.gateway, NoPull: tc.noPull,
				Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} }})
			if tc.ensure {
				if err := p.EnsureGateway(context.Background(), "a"); (err != nil) != (tc.fail == "a") {
					t.Fatalf("the pull: %v", err)
				}
				if err := os.Remove(filepath.Join(dir, "have-a")); (err != nil) != (tc.fail == "a") {
					t.Fatalf("removing the image: %v", err)
				}
			}
			x := &provider{p: p, dir: filepath.Join(dir, "shared")}
			x.once.Do(func() {})
			var bindings []protocol.CheckBinding
			for _, c := range tc.contexts {
				bindings = append(bindings, protocol.CheckBinding{Name: c, Container: &protocol.CheckContainer{Provider: docker.Type, Config: config(c)}})
			}
			got := x.check(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "s", Bindings: bindings}}})
			fails := tc.status == "fail"
			if got.OK == fails || got.Status != tc.status || got.Code != "gateway_missing" || !strings.Contains(got.Detail, tc.detail) || strings.Contains(got.Detail, nothing) != fails {
				t.Fatalf("check %+v, want %s with %q", got, tc.status, tc.detail)
			}
		})
	}
}

// TestPullOff: OPEN_CONDUIT_GATEWAY_PULL turns the gateway pull off only
// when it says so; unset or anything else leaves pulls on.
func TestPullOff(t *testing.T) {
	for v, want := range map[string]bool{"": false, "on": false, "true": false, "off": true, "OFF": true, "false": true, "0": true, "never": true} {
		if got := pullOff(v); got != want {
			t.Errorf("pullOff(%q) = %v, want %v", v, got, want)
		}
	}
}

// TestConfigureStartsPulls: configure's pulls run on every configured
// context without the caller waiting and outlive its cancelled context,
// one pull per context; once they finish the image is there, and nothing
// pulls again. A startPulls that pulled nothing leaves pulls empty.
func TestConfigureStartsPulls(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\nd=" + dir + "\ncase \"$3\" in\nimage) [ -f \"$d/have-$2\" ] && exit 0; exit 1;;\npull) echo \"$2\" >> \"$d/pulls\"; touch \"$d/have-$2\";;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := docker.New(docker.Options{Docker: bin, Host: "h", Gateway: "ghcr.io/o/g@sha256:" + strings.Repeat("1", 64),
		Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} }})
	ctx, cancel := context.WithCancel(context.Background())
	wg := startPulls(ctx, p, []string{"a", "b"})
	cancel()
	wg.Wait()
	b, _ := os.ReadFile(filepath.Join(dir, "pulls"))
	got := strings.Fields(string(b))
	slices.Sort(got)
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("pulls %q, want one on each context", got)
	}
	if err := p.EnsureGateway(context.Background(), "a"); err != nil || len(strings.Fields(string(mustRead(t, filepath.Join(dir, "pulls"))))) != 2 {
		t.Fatalf("after configure's pulls: %v, pulled again", err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
