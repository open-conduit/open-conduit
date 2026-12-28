package otlp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
)

// quiet drops a test server's log of the handshakes it expects to fail.
func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

var secrets = map[string]string{"otlp-token": "Bearer abc"}

func sampleSpans() []observability.Span {
	return []observability.Span{{TraceID: "d5a9c4abca38a17bfdca8596df774e6f", SpanID: "0102030405060708", Name: "execution.started", Start: time.Unix(1, 0), End: time.Unix(2, 0)}}
}

// signals are the two exports, each with how many its collector took and
// that each arrived whole.
func signals(t *testing.T, run func(t *testing.T, collector http.Handler, export func(*state) error, received func() int)) {
	t.Run("metrics", func(t *testing.T) {
		c := &collector{}
		run(t, c, func(st *state) error { return st.ExportMetrics(context.Background(), sample()) }, func() int {
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, r := range c.requests {
				if len(r.ResourceMetrics) != 1 || len(r.ResourceMetrics[0].ScopeMetrics[0].Metrics) != len(sample()) {
					t.Fatalf("an export arrived incomplete: %v", r)
				}
			}
			return len(c.requests)
		})
	})
	t.Run("traces", func(t *testing.T) {
		c := &traceCollector{}
		run(t, c, func(st *state) error { return st.ExportSpans(context.Background(), sampleSpans()) }, func() int {
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, r := range c.requests {
				if len(r.ResourceSpans) != 1 || len(r.ResourceSpans[0].ScopeSpans[0].Spans) != 1 {
					t.Fatalf("an export arrived incomplete: %v", r)
				}
			}
			return len(c.requests)
		})
	})
}

// The collector closes each idle connection as the next export starts, so
// the two race as they do at its idle timeout. No export is lost.
func TestExportsSurviveTheCollectorsIdleTimeout(t *testing.T) {
	signals(t, func(t *testing.T, c http.Handler, export func(*state) error, received func() int) {
		const exports = 400
		idle := make(chan net.Conn, 2*exports)
		srv := httptest.NewUnstartedServer(c)
		srv.Config.ConnState = func(conn net.Conn, s http.ConnState) {
			if s == http.StateIdle {
				idle <- conn
			}
		}
		srv.Start()
		defer srv.Close()
		st := configuredWith(t, Settings{Endpoint: srv.URL, Traces: true}, secrets)
		for i := range exports {
			if err := export(st); err != nil {
				t.Fatalf("export %d: %v", i, err)
			}
			conn := <-idle
			go func() { _ = conn.Close() }()
		}
		if got := received(); got < exports {
			t.Fatalf("the collector took %d of %d exports", got, exports)
		}
	})
}

// The same with the race always lost: the collector drops every connection
// on its second request, unanswered.
func TestExportIsSentAgainOnANewConnection(t *testing.T) {
	type key struct{}
	signals(t, func(t *testing.T, c http.Handler, export func(*state) error, received func() int) {
		var dropped atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Context().Value(key{}).(*atomic.Int32).Add(1) > 1 {
				dropped.Add(1)
				panic(http.ErrAbortHandler)
			}
			c.ServeHTTP(w, r)
		}))
		srv.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, key{}, new(atomic.Int32))
		}
		srv.Start()
		defer srv.Close()
		st := configuredWith(t, Settings{Endpoint: srv.URL, Traces: true}, secrets)
		for i := range 10 {
			if err := export(st); err != nil {
				t.Fatalf("export %d: %v", i, err)
			}
		}
		if got := received(); got != 10 || dropped.Load() != 9 {
			t.Fatalf("the collector took %d exports and dropped %d, want 10 and 9", got, dropped.Load())
		}
	})
}

// A failed export says which class of failure it was, to the host and in
// the check, and nothing the collector said.
func TestFailureClasses(t *testing.T) {
	var requests atomic.Int32
	serve := func(h http.HandlerFunc) func(t *testing.T) string {
		return func(t *testing.T) string {
			requests.Store(0)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				h(w, r)
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		}
	}
	for name, tc := range map[string]struct {
		endpoint func(t *testing.T) string
		code     string
		text     string
		requests int32
	}{
		"closed": {serve(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }), "connection_closed", "closed before", 2},
		"reset": {serve(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				panic(err)
			}
			// Closing with nothing to linger for sends a reset.
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}), "connection_closed", "closed before", 2},
		"status": {serve(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "secret-bearing collector detail", http.StatusUnauthorized)
		}), "export_status", "status 401", 1},
		"refused": {func(t *testing.T) string {
			srv := httptest.NewServer(http.NotFoundHandler())
			srv.Close()
			return srv.URL
		}, "connection_refused", "refused", 0},
		"tls": {func(t *testing.T) string {
			srv := httptest.NewUnstartedServer(http.NotFoundHandler())
			srv.Config.ErrorLog = quiet()
			srv.StartTLS()
			t.Cleanup(srv.Close)
			return srv.URL
		}, "tls_failed", "TLS", 0},
	} {
		t.Run(name, func(t *testing.T) {
			requests.Store(0)
			url := tc.endpoint(t) + "/secret-path"
			st := configuredWith(t, Settings{Endpoint: url, TracesEndpoint: url}, secrets)
			for _, export := range []func() error{
				func() error { return st.ExportMetrics(context.Background(), sample()) },
				func() error { return st.ExportSpans(context.Background(), sampleSpans()) },
			} {
				requests.Store(0)
				err := export()
				var op *extension.OperationError
				if !errors.As(err, &op) || op.Code != tc.code || !strings.Contains(op.Message, tc.text) || strings.Contains(op.Message, "secret-") {
					t.Fatalf("err = %v, want %s", err, tc.code)
				}
				if got := requests.Load(); got != tc.requests {
					t.Fatalf("sent %d request(s), want %d", got, tc.requests)
				}
			}
			if _, err := st.check(context.Background(), nil, false); err == nil || strings.Count(err.Error(), tc.text) != 2 {
				t.Fatalf("check = %v", err)
			}
		})
	}
}

func TestClassifyWithoutAnAnswer(t *testing.T) {
	for want, err := range map[string]error{
		"export_timeout":    fmt.Errorf("export: %w", context.DeadlineExceeded),
		"host_not_found":    &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", IsNotFound: true}},
		"connection_closed": errors.New("http: server closed idle connection"),
		"export_failed":     errors.New("secret-bearing detail"),
	} {
		if got := newTransport(metricsSignal).classify(err); got.code != want || strings.Contains(got.text, "secret-") {
			t.Errorf("%v: got %+v, want %s", err, got, want)
		}
	}
}

func TestJoinedRefusalsCarryEveryMessage(t *testing.T) {
	if err := joinRefusals([]error{nil, nil}); err != nil {
		t.Fatal(err)
	}
	err := joinRefusals([]error{nil, errSecret.refusal("a"), errEndpoint.refusal("b")})
	var op *extension.OperationError
	if !errors.As(err, &op) || op.Code != errSecret.code || !strings.Contains(op.Message, "a: ") || !strings.Contains(op.Message, "b: ") {
		t.Fatalf("err = %v", err)
	}
}

// The standard certificate and timeout variables still apply now that the
// exporters are given their HTTP client, which makes them ignore their own
// reading of them.
func TestEnvironmentCertificatesAndTimeout(t *testing.T) {
	signals(t, func(t *testing.T, c http.Handler, export func(*state) error, received func() int) {
		srv := httptest.NewUnstartedServer(c)
		srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
		srv.Config.ErrorLog = quiet()
		srv.StartTLS()
		defer srv.Close()
		dir := t.TempDir()
		write := func(name, kind string, der []byte) string {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
		key, err := x509.MarshalPKCS8PrivateKey(srv.TLS.Certificates[0].PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		cert := write("cert.pem", "CERTIFICATE", srv.Certificate().Raw)
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", cert)
		if err := export(configuredWith(t, Settings{Endpoint: srv.URL, Traces: true}, secrets)); err == nil {
			t.Fatal("exported without the client certificate the collector requires")
		}
		t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", cert)
		t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_KEY", write("key.pem", "PRIVATE KEY", key))
		if err := export(configuredWith(t, Settings{Endpoint: srv.URL, Traces: true}, secrets)); err != nil {
			t.Fatal(err)
		}
		if received() != 1 {
			t.Fatal("the collector got no export")
		}
	})
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "2000")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "3000")
	if m, tr := environmentTimeout(metricsSignal), environmentTimeout(tracesSignal); m != 2*time.Second || tr != 3*time.Second {
		t.Fatalf("timeouts %s and %s", m, tr)
	}
}

func TestIdleConnectionsAreDroppedBeforeCollectorsDo(t *testing.T) {
	if got := newTransport(tracesSignal).base.IdleConnTimeout; got != 30*time.Second {
		t.Fatalf("idle timeout = %s", got)
	}
}
