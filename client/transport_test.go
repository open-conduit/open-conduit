package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

// A request that never reaches the daemon is ErrUnreachable; one that ran out
// of the caller's time, or whose connection broke mid-answer, is not, so a
// slow operation is never reported as a daemon that is down.
func TestTransportErrorsSayWhatFailed(t *testing.T) {
	dir, err := os.MkdirTemp("", "occl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	dial := func(t *testing.T, socket string) *Client {
		t.Helper()
		c, err := New("unix://"+socket, "tok")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	serve := func(t *testing.T, name string, h http.HandlerFunc) string {
		t.Helper()
		socket := filepath.Join(dir, name)
		ln, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: h}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })
		return socket
	}

	t.Run("no_socket", func(t *testing.T) {
		err := dial(t, filepath.Join(dir, "missing")).Do(context.Background(), "POST", "toolbelt/call", nil, map[string]string{}, "", nil)
		if !errors.Is(err, ErrUnreachable) || !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("err = %v, want ErrUnreachable wrapping ENOENT", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		// The handler is never reached: the context has already ended, as
		// it has when an operation outlasts the caller's deadline.
		socket := serve(t, "slow", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
		defer cancel()
		err := dial(t, socket).Do(ctx, "POST", "toolbelt/call", nil, map[string]string{}, "", nil)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnreachable) {
			t.Fatalf("err = %v, want DeadlineExceeded and not ErrUnreachable", err)
		}
	})
	t.Run("broken_mid_answer", func(t *testing.T) {
		socket := serve(t, "broken", func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		})
		err := dial(t, socket).Do(context.Background(), "POST", "toolbelt/call", nil, map[string]string{}, "", nil)
		if !errors.Is(err, ErrInterrupted) || errors.Is(err, ErrUnreachable) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want ErrInterrupted, and neither unreachable nor a deadline", err)
		}
	})
	// Each of these is what a dropped connection has been seen to give, on Linux
	// or macOS; which one comes is a race, so they are also checked by name.
	t.Run("however_it_broke", func(t *testing.T) {
		for _, op := range []string{"read", "write"} {
			for _, cause := range []error{syscall.ECONNRESET, syscall.EPIPE, syscall.ENOTCONN, net.ErrClosed} {
				broke := &url.Error{Op: "Post", URL: "http://localhost/v1/toolbelt/call", Err: &net.OpError{Op: op, Net: "unix", Err: cause}}
				if err := transportError(context.Background(), broke); !errors.Is(err, ErrInterrupted) || !errors.Is(err, cause) {
					t.Errorf("%s: %v: err = %v, want ErrInterrupted wrapping it", op, cause, err)
				}
			}
		}
	})
	// A file that can't be read, or a certificate that doesn't verify, is no
	// broken connection: making the request again would not help.
	t.Run("not_the_connection", func(t *testing.T) {
		socket := serve(t, "reading", func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) })
		_, err := dial(t, socket).PutToolbeltFile(context.Background(), "f", "", iotest.ErrReader(&os.PathError{Op: "read", Path: "f", Err: syscall.EIO}), -1)
		if !errors.Is(err, syscall.EIO) || errors.Is(err, ErrInterrupted) || errors.Is(err, ErrUnreachable) {
			t.Errorf("unreadable file: err = %v, want only its own error", err)
		}
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.StartTLS()
		defer srv.Close()
		c, err := New(srv.URL, "tok")
		if err != nil {
			t.Fatal(err)
		}
		err = c.Do(context.Background(), "GET", "status", nil, nil, "", nil)
		var unverified *tls.CertificateVerificationError
		if !errors.As(err, &unverified) || errors.Is(err, ErrInterrupted) || errors.Is(err, ErrUnreachable) {
			t.Errorf("unknown certificate: err = %v, want only its own error", err)
		}
	})
	// A daemon that stops drops the connections it has taken and not read. What
	// that looks like depends on how far the request had got, so it is tried
	// often enough to meet several.
	t.Run("dropped_unread", func(t *testing.T) {
		socket := filepath.Join(dir, "dropped")
		ln, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				conn.Close()
			}
		}()
		for range 200 {
			err := dial(t, socket).Do(context.Background(), "POST", "toolbelt/call", nil, map[string]string{}, "", nil)
			if !errors.Is(err, ErrInterrupted) || errors.Is(err, ErrUnreachable) {
				t.Fatalf("err = %v, want ErrInterrupted", err)
			}
		}
	})
}
