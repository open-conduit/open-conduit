package cli

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A daemon that says it is still starting hasn't failed to start.
func TestServiceStartOfADaemonStillStarting(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "oc-cli")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	state := filepath.Join(root, "state")
	if err := errors.Join(os.MkdirAll(filepath.Join(state, "private"), 0o700), os.WriteFile(filepath.Join(state, "private", "operator.token"), []byte(`{"token_id":"t","token":"x"}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(state, "management.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"starting","message":"the daemon is starting: verifying it","request_id":"r"}}`))
	})}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	fake := &fakeServiceManager{}
	var slept time.Duration
	host := &ServiceHost{GOOS: "linux", Executable: "/opt/oc/open-conduit", Run: fake.run, Sleep: func(d time.Duration) { slept += d }, LookPath: func(string) (string, error) { return "/usr/bin/x", nil }}
	run := func(args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		code := RunOperator("test", "abc", append([]string{"--data-dir", state}, args...), Env{Getenv: func(k string) string { return map[string]string{"HOME": root}[k] }, Cwd: root, Service: host}, &out, &errOut)
		return out.String(), errOut.String(), code
	}
	out, errOut, code := run("service", "install", "--config", "cfg.json")
	if code != 0 || !strings.Contains(out, "the daemon is starting: verifying it") || !strings.Contains(out, "service status") || slept != serviceStartWait {
		t.Fatalf("install and start: %d %q %q after %s", code, out, errOut, slept)
	}
	if out, _, code := run("service", "status"); code != 0 || !strings.Contains(out, "starting:  the daemon is starting: verifying it") {
		t.Fatalf("status: %d %q", code, out)
	}
	if _, errOut, code := run("health"); code != 1 || errOut != "open-conduit: the daemon is starting: verifying it\n" {
		t.Fatalf("health: %d %q", code, errOut)
	}
}
