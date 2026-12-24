package integration_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A drill never picks a port for its daemon by binding one and closing it:
// the port is anyone's again until the daemon binds it, and on a busy
// machine another process's listener or outgoing connection does take it
// (the daemon then can't bind, or a view that "keeps running without it"
// refuses the test's connection). The daemon binds port 0 and the drill
// reads the address it logged.
var (
	startMarker    = regexp.MustCompile(`(?m)^--- (?:restart-always )?start \d+`)
	probeListening = regexp.MustCompile(`probe listener serving" address=(\S+)`)
	webSignIn      = regexp.MustCompile(`http://127\.0\.0\.1:\d+/login\?token=[0-9a-f]+`)
)

// sinceStart is what the drill's daemon has logged since its latest start.
func (d *drill) sinceStart() []byte {
	log, _ := os.ReadFile(d.log.Name())
	if starts := startMarker.FindAllIndex(log, -1); len(starts) > 0 {
		return log[starts[len(starts)-1][0]:]
	}
	return log
}

// probeAddr is the address the running daemon's probe listener is bound to
// (--probe-addr 127.0.0.1:0), or "" before it has logged one.
func (d *drill) probeAddr() string {
	if m := probeListening.FindSubmatch(d.sinceStart()); m != nil {
		return string(m[1])
	}
	return ""
}

// webSignInURL is the running daemon's web view's sign-in URL by address
// (--web-addr 127.0.0.1:0), or "" before the view has printed one. Only
// that view signs a browser in at it: the token in it is the view's own.
func (d *drill) webSignInURL() string {
	return string(webSignIn.Find(d.sinceStart()))
}

// TestDaemonProbes runs the daemon with --probe-addr: /livez and /readyz
// answer an orchestrator with no credential and a one-word body, the
// listener serves nothing else (never the management API), and GET
// /v1/health reports the host loop, configuration, packages and reconcile
// components beside the database.
func TestDaemonProbes(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	d := newDrill(t)
	d.extra = []string{"--probe-addr", "127.0.0.1:0"}
	d.start("")
	addr := d.probeAddr()
	if addr == "" {
		t.Fatal("the daemon serves but logged no probe listener")
	}
	get := func(method, path string) (int, string) {
		req, _ := http.NewRequest(method, "http://"+addr+path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	d.until("ready", 20*time.Second, func() bool { code, _ := get("GET", "/readyz"); return code == http.StatusOK })
	if code, body := get("GET", "/readyz"); code != http.StatusOK || body != "ready\n" {
		t.Fatalf("readyz: %d %q", code, body)
	}
	if code, body := get("GET", "/livez"); code != http.StatusOK || body != "ok\n" {
		t.Fatalf("livez: %d %q", code, body)
	}
	if code, body := get("HEAD", "/livez"); code != http.StatusOK || body != "" {
		t.Fatalf("livez HEAD: %d %q", code, body)
	}
	for _, path := range []string{"/v1/health", "/v1/capacity", "/", "/metrics"} {
		if code, _ := get("GET", path); code != http.StatusNotFound {
			t.Fatalf("%s on the probe listener: %d", path, code)
		}
	}
	if code, _ := get("POST", "/readyz"); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST readyz: %d", code)
	}
	h, err := d.c.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"database", "host_loop", "configuration", "packages", "reconcile"} {
		if h.Components[c] != "ready" {
			t.Fatalf("health component %s: %+v", c, h)
		}
	}
	if h.State != "ready" {
		t.Fatalf("health: %+v", h)
	}
	// A stopping daemon is not ready: once SIGTERM arrives, it leaves
	// service before its listener closes.
	if err = d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("daemon ignored SIGTERM")
	}
	if code, body := get("GET", "/readyz"); code != 0 || !strings.Contains(body, "refused") {
		t.Fatalf("probe listener still answering after stop: %d %q", code, body)
	}
}
