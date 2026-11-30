package extension_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// TestForwardAddress: the host serves a toolbelt forward only on a literal
// loopback or private address a provider names.
func TestForwardAddress(t *testing.T) {
	for _, ok := range []string{"127.0.0.1", "172.17.0.1", "10.0.0.5", "::1"} {
		if err := extension.ForwardAddress(ok); err != nil {
			t.Fatalf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0", "::", "8.8.8.8", "localhost", "example.com", ""} {
		if err := extension.ForwardAddress(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

// forward serves a handler answering "ok" under creds on loopback and
// writes the run's files and port in a directory, returning the port file.
func forward(t *testing.T, creds *extension.ForwardCredentials) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return serveOn(t, creds.Listen(l), creds.Files())
}

func serveOn(t *testing.T, l net.Listener, files map[string]string) string {
	t.Helper()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })}
	srv.ErrorLog = log.New(io.Discard, "", 0)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	file := filepath.Join(dir, extension.ForwardPortFile)
	if err := os.WriteFile(file, []byte(port+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// get makes one HTTP call over c.
func get(c net.Conn) (string, error) {
	defer c.Close()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: toolbelt\r\nConnection: close\r\n\r\n"); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func port(t *testing.T, file string) string {
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort("127.0.0.1", strings.TrimSpace(string(raw)))
}

// TestForwardTLS: a forward to a private address is mutual TLS. A run
// with its files reaches it and verifies it; a client in cleartext, one
// that skips verification without a certificate, and one with another
// execution's certificate are refused; and the run's client refuses a
// forward served in cleartext or under another CA.
func TestForwardTLS(t *testing.T) {
	ctx := context.Background()
	ca, err := extension.NewForwardAuthority()
	if err != nil {
		t.Fatal(err)
	}
	creds, err := ca.Credentials("execution/one", net.ParseIP("10.0.0.5"))
	if err != nil {
		t.Fatal(err)
	}
	file := forward(t, creds)

	c, err := extension.DialForward(ctx, file, "127.0.0.1")
	if err != nil {
		t.Fatalf("the run's dial: %v", err)
	}
	if st := c.(*tls.Conn).ConnectionState(); st.Version != tls.VersionTLS13 || len(st.VerifiedChains) == 0 {
		t.Fatalf("the channel is not verified TLS 1.3: %+v", st)
	}
	if body, err := get(c); err != nil || body != "ok" {
		t.Fatalf("the run's call: %q %v", body, err)
	}

	// Refused by the host.
	plain, err := net.Dial("tcp", port(t, file))
	if err != nil {
		t.Fatal(err)
	}
	if body, err := get(plain); err == nil && body == "ok" {
		t.Fatal("a client in cleartext was served")
	}
	skip, err := tls.Dial("tcp", port(t, file), &tls.Config{InsecureSkipVerify: true})
	if err == nil {
		if body, err := get(skip); err == nil && body == "ok" {
			t.Fatal("a client that doesn't verify, with no certificate, was served")
		}
	}
	other, err := ca.Credentials("execution/two", net.ParseIP("10.0.0.5"))
	if err != nil {
		t.Fatal(err)
	}
	otherFile := forward(t, other)
	cfg, err := extension.ForwardClientConfig(filepath.Dir(otherFile))
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := tls.Dial("tcp", port(t, file), cfg)
	if err == nil {
		if body, err := get(wrong); err == nil && body == "ok" {
			t.Fatal("another execution's certificate was served")
		}
	}

	// Refused by the run: a forward in cleartext, or under another CA.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cleartext := serveOn(t, l, creds.Files())
	if c, err := extension.DialForward(ctx, cleartext, "127.0.0.1"); err == nil {
		if body, err := get(c); err == nil && body == "ok" {
			t.Fatal("the run's client called a forward served in cleartext")
		}
	}
	stranger, err := extension.NewForwardAuthority()
	if err != nil {
		t.Fatal(err)
	}
	impostor, err := stranger.Credentials("execution/one", net.ParseIP("10.0.0.5"))
	if err != nil {
		t.Fatal(err)
	}
	l, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unsigned := serveOn(t, impostor.Listen(l), creds.Files())
	if c, err := extension.DialForward(ctx, unsigned, "127.0.0.1"); err == nil {
		if body, err := get(c); err == nil && body == "ok" {
			t.Fatal("the run's client called a forward the CA didn't sign")
		}
	}
	// Without its files, the run's client never falls back to cleartext.
	if err := os.Remove(filepath.Join(filepath.Dir(file), extension.ForwardCAFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := extension.DialForward(ctx, file, "127.0.0.1"); err == nil {
		t.Fatal("dialled a forward without its CA")
	}
}
