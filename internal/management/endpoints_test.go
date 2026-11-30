package management

import (
	"context"
	"crypto/tls"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

func openEndpoints(t *testing.T, state, short string) *Endpoints {
	t.Helper()
	lock, err := AcquireLock(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	e, err := NewEndpoints(lock, state, short, func(domain.ID) http.Handler { return http.NotFoundHandler() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	return e
}

func shortTemp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "oc-ep-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// A run directory too deep for a Unix socket path keeps its token there and
// puts the socket in an owner-only directory keyed by execution under the
// short root; with no short path either, Serve fails and names the limit.
func TestEndpointsSocketPathFallback(t *testing.T) {
	base := shortTemp(t)
	deep := filepath.Join(base, strings.Repeat("d", 60), strings.Repeat("e", 30))
	short := filepath.Join(shortTemp(t), "s")
	e := openEndpoints(t, deep, short)
	endpoint, tokenFile, err := e.Serve(context.Background(), "execution/one", "token-one")
	if err != nil {
		t.Fatal(err)
	}
	socket := strings.TrimPrefix(endpoint, "unix://")
	if filepath.Dir(filepath.Dir(socket)) != short || len(socket) > maxSocketPath {
		t.Fatalf("socket not in the short root: %s", socket)
	}
	if filepath.Dir(filepath.Dir(tokenFile)) != e.Dir("execution/one") {
		t.Fatalf("token left the run directory: %s", tokenFile)
	}
	for _, d := range []string{short, filepath.Dir(socket)} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s is not owner-only: %v %v", d, info.Mode(), err)
		}
	}
	if err = e.Close("execution/one"); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{filepath.Dir(socket), e.Dir("execution/one")} {
		if _, err = os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s kept after close: %v", gone, err)
		}
	}

	long := openEndpoints(t, filepath.Join(base, "long"+strings.Repeat("l", 70)), filepath.Join(base, strings.Repeat("s", 90)))
	if _, _, err = long.Serve(context.Background(), "execution/two", "token-two"); err == nil || !strings.Contains(err.Error(), "use a shorter state directory") {
		t.Fatalf("an over-long socket path did not fail clearly: %v", err)
	}
}

// A short root someone else made readable is refused, never used.
func TestEndpointsRefuseUnsafeShortRoot(t *testing.T) {
	base := shortTemp(t)
	short := filepath.Join(shortTemp(t), "s")
	if err := os.Mkdir(short, 0o755); err != nil {
		t.Fatal(err)
	}
	e := openEndpoints(t, filepath.Join(base, strings.Repeat("d", 90)), short)
	if _, _, err := e.Serve(context.Background(), "execution/one", "token"); err == nil {
		t.Fatal("served a socket in a group-readable directory")
	}
}

// Rotation replaces the token file inside its directory, and a run directory
// that names another execution is refused.
func TestEndpointsRotateAndClaim(t *testing.T) {
	e := openEndpoints(t, shortTemp(t), "")
	_, file, err := e.Serve(context.Background(), "execution/one", "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, again, err := e.Serve(context.Background(), "execution/one", "second"); err != nil || again != file {
		t.Fatalf("rotation: %s %v", again, err)
	}
	if b, _ := os.ReadFile(file); string(b) != "second\n" {
		t.Fatalf("token file after rotation: %q", b)
	}
	entries, _ := os.ReadDir(filepath.Dir(file))
	if len(entries) != 1 {
		t.Fatalf("token directory holds more than the token: %v", entries)
	}
	if err = os.MkdirAll(e.Dir("execution/two"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(e.Dir("execution/two"), endpointID), []byte("execution/other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err = e.Serve(context.Background(), "execution/two", "token"); err == nil {
		t.Fatal("served in a run directory that names another execution")
	}
}

// ServeTCP serves the execution's handler over mutual TLS on a port at
// the private address the provider named, with the port, the CA and the
// execution's client certificate beside its socket; keeps it on a second
// call; refuses a client in cleartext or without the certificate; and
// stops it with the socket on Close.
func TestEndpointsServeTCP(t *testing.T) {
	e := openEndpoints(t, shortTemp(t), "")
	// The machine has no 10.0.0.5: listen on loopback for it, so the
	// certificate still names the address the provider gave.
	var asked string
	e.listen = func(network, addr string) (net.Listener, error) {
		asked = addr
		return net.Listen(network, "127.0.0.1:0")
	}
	if _, err := e.ServeTCP("execution/tcp", "10.0.0.5"); err == nil {
		t.Fatal("served a port for an execution whose socket isn't served")
	}
	endpoint, _, err := e.Serve(context.Background(), "execution/tcp", "token")
	if err != nil {
		t.Fatal(err)
	}
	addr, err := e.ServeTCP("execution/tcp", "10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	if asked != "10.0.0.5:0" {
		t.Fatalf("listened at %q, not the provider's address", asked)
	}
	if again, err := e.ServeTCP("execution/tcp", "10.0.0.5"); err != nil || again != addr {
		t.Fatalf("a second call served %s %v, want %s kept", again, err, addr)
	}
	dir := filepath.Dir(strings.TrimPrefix(endpoint, "unix://"))
	file := filepath.Join(dir, "toolbelt.port")
	raw, err := os.ReadFile(file)
	if err != nil || !strings.HasSuffix(addr, ":"+strings.TrimSpace(string(raw))) {
		t.Fatalf("port file %q %v for %s", raw, err, addr)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, extension.ForwardHostFile)); err != nil || string(raw) != "10.0.0.5\n" {
		t.Fatalf("host file %q %v, want the provider's address", raw, err)
	}
	// The same material, with the execution's token, for a provider that
	// delivers it to a run on another machine.
	m, ok, err := e.ForwardMaterial("execution/tcp")
	if err != nil || !ok {
		t.Fatalf("forward material: %v %v", ok, err)
	}
	for name, content := range m.Files() {
		if raw, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(raw) != content {
			t.Errorf("%s: the material has %q, the file %q %v", name, content, raw, err)
		}
	}
	if m.Token != "token" || m.Check() != nil {
		t.Errorf("material token %q, check %v", m.Token, m.Check())
	}
	if _, ok, err := e.ForwardMaterial("execution/other"); ok || err != nil {
		t.Errorf("material for an execution with no forward: %v %v", ok, err)
	}
	for _, name := range []string{"toolbelt.port", extension.ForwardHostFile, extension.ForwardCAFile, extension.ForwardCertFile} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v, want owner-only", name, fi, err)
		}
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return extension.DialForward(ctx, file, "127.0.0.1")
	}}}
	resp, err := client.Get("http://toolbelt/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the port did not serve the execution's handler: %d", resp.StatusCode)
	}
	if resp, err := http.Get("http://" + addr + "/"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			t.Fatal("a client in cleartext reached the handler")
		}
	}
	skip := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if resp, err := skip.Get("https://" + addr + "/"); err == nil {
		resp.Body.Close()
		t.Fatal("a client without the execution's certificate reached the handler")
	}
	if err := e.Close("execution/tcp"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get("http://toolbelt/"); err == nil {
		t.Fatal("the port still serves after Close")
	}
}

// FilesDir is in the token directory the run already reads, one directory
// per extension, only once the execution is served; WriteFiles replaces
// what was there, owner-only.
func TestEndpointsRunFiles(t *testing.T) {
	e := openEndpoints(t, shortTemp(t), "")
	if dir := e.FilesDir("execution/one", "aws"); dir != "" {
		t.Fatalf("files dir before the execution is served: %s", dir)
	}
	_, file, err := e.Serve(context.Background(), "execution/one", "first")
	if err != nil {
		t.Fatal(err)
	}
	dir := e.FilesDir("execution/one", "aws")
	if dir != filepath.Join(filepath.Dir(file), endpointFiles, "aws") {
		t.Fatalf("files dir %s, token file %s", dir, file)
	}
	for _, bad := range []string{"", "..", "a/b"} {
		if got := e.FilesDir("execution/one", bad); got != "" {
			t.Errorf("files dir for extension %q: %s", bad, got)
		}
	}
	if err = WriteFiles(dir, map[string]string{"config": "[profile read]\n", "stale": "x"}); err != nil {
		t.Fatal(err)
	}
	if err = WriteFiles(dir, map[string]string{"config": "[profile write]\n"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "config"))
	st, _ := os.Stat(filepath.Join(dir, "config"))
	if err != nil || string(b) != "[profile write]\n" || st.Mode().Perm() != 0o600 {
		t.Fatalf("config %q %v %v", b, st.Mode(), err)
	}
	if _, err = os.Stat(filepath.Join(dir, "stale")); !os.IsNotExist(err) {
		t.Fatal("a file the layer no longer carries was kept")
	}
	if err = WriteFiles(dir, map[string]string{"../escape": "x"}); err == nil {
		t.Fatal("wrote a file outside the directory")
	}
	if b, _ = os.ReadFile(file); string(b) != "first\n" {
		t.Fatalf("token after writing files: %q", b)
	}
}

// quietHandshakes drops only net/http's failed-handshake lines: a
// handler's panic and other errors still reach the log.
func TestQuietHandshakes(t *testing.T) {
	var out strings.Builder
	l := quietHandshakes(log.New(&out, "pfx ", 0))
	l.Printf("http: TLS handshake error from 10.0.0.9:5555: EOF")
	l.Printf("http: panic serving 10.0.0.9:5556: boom")
	l.Printf("http: Accept error: too many open files")
	if got := out.String(); strings.Contains(got, "handshake") || !strings.Contains(got, "pfx http: panic serving") || !strings.Contains(got, "Accept error") {
		t.Fatalf("logged %q", got)
	}
}
