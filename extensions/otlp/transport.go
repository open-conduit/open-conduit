package otlp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

const (
	// idleTimeout is how long an exporter keeps an idle connection: well
	// under the minute or so after which servers and load balancers commonly
	// close one, so that an export seldom starts on a connection the
	// collector is closing.
	idleTimeout = 30 * time.Second
	// requestTimeout bounds one request, unless OTEL_EXPORTER_OTLP_TIMEOUT or
	// the signal's own variable says otherwise: the OTLP default.
	requestTimeout = 10 * time.Second
	// exportTimeout bounds an export with its retries. It is under the host's
	// own 10 second bound on the call, so the host still hears why it failed.
	exportTimeout = 9 * time.Second
)

// transport sends one exporter's requests. It sends a request again, once
// and on a new connection, when the connection failed before an answer came:
// a collector may close an idle connection just as an export starts on it,
// and net/http doesn't replay a POST. A collector that did take the first
// request gets the same data twice, which OTLP allows for: the metrics are
// cumulative and the spans keep their IDs.
type transport struct {
	base *http.Transport

	mu     sync.Mutex
	status int // the last attempt's response status, 0 when it got none
}

// newTransport is the transport for a signal's exporter. An exporter given
// its own HTTP client ignores the standard certificate variables, so they
// are read here.
func newTransport(sig signal) *transport {
	return &transport{base: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       idleTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       environmentTLS(sig),
	}}
}

// client is the HTTP client an exporter sends through.
func (t *transport) client(sig signal) *http.Client {
	return &http.Client{Transport: t, Timeout: environmentTimeout(sig)}
}

// RoundTrip implements http.RoundTripper.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.setStatus(0)
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	// The metrics exporter's own GetBody returns an empty body, so each
	// attempt gets one that returns the real one.
	send := func() (*http.Response, error) {
		r := req.Clone(req.Context())
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		r.Body, _ = r.GetBody()
		return t.base.RoundTrip(r)
	}
	resp, err := send()
	if err != nil && req.Context().Err() == nil && (connectionClosed(err) || errors.Is(err, syscall.ECONNREFUSED)) {
		t.base.CloseIdleConnections()
		resp, err = send()
	}
	if err != nil {
		if req.Context().Err() == nil && !timedOut(err) && !errors.As(err, new(*net.DNSError)) {
			err = &finalError{err}
		}
		return nil, err
	}
	t.setStatus(resp.StatusCode)
	return resp, nil
}

// finalError is a connection failure the transport has already dealt with.
// It has no Unwrap, so that an exporter doesn't recognise the cause as one to
// retry: it would go on until the export's deadline and then report that in
// place of the cause. classify reads the cause.
type finalError struct{ cause error }

func (e *finalError) Error() string { return e.cause.Error() }

func timedOut(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}

func (t *transport) setStatus(status int) {
	t.mu.Lock()
	t.status = status
	t.mu.Unlock()
}

// failure is why an export failed, in a form safe to log and show: fixed
// text and at most a status code, never the error's own, which can carry a
// URL or the collector's response.
type failure struct{ code, text string }

var (
	errEndpoint = &failure{"endpoint_refused", "endpoint refused (plain http to another host needs insecure, and it must be an http or https URL with no credentials)"}
	errSecret   = &failure{"header_secret_unresolved", "a header secret did not resolve"}
)

// classify is the failure behind an exporter's error, for the last request
// it sent.
func (t *transport) classify(err error) *failure {
	t.mu.Lock()
	status := t.status
	t.mu.Unlock()
	var (
		final *finalError
		dns   *net.DNSError
	)
	if errors.As(err, &final) {
		err = final.cause
	}
	switch {
	case status >= 300:
		return &failure{"export_status", fmt.Sprintf("the collector answered with status %d", status)}
	case timedOut(err):
		return &failure{"export_timeout", "the export timed out"}
	case errors.Is(err, syscall.ECONNREFUSED):
		return &failure{"connection_refused", "the connection was refused"}
	case errors.As(err, &dns):
		return &failure{"host_not_found", "the collector's host name did not resolve"}
	case tlsFailure(err):
		return &failure{"tls_failed", "the TLS handshake failed"}
	case connectionClosed(err):
		return &failure{"connection_closed", "the connection was closed before the collector answered"}
	}
	return &failure{"export_failed", "the export failed"}
}

// connectionClosed reports whether the other end closed the connection.
func connectionClosed(err error) bool {
	for _, closed := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE, net.ErrClosed} {
		if errors.Is(err, closed) {
			return true
		}
	}
	// net/http doesn't export this one.
	return err != nil && strings.Contains(err.Error(), "server closed idle connection")
}

func tlsFailure(err error) bool {
	var (
		verify *tls.CertificateVerificationError
		record tls.RecordHeaderError
		op     *net.OpError
	)
	return errors.As(err, &verify) || errors.As(err, &record) ||
		// The collector's own alert, such as for a missing client certificate.
		errors.As(err, &op) && op.Op == "remote error"
}

// refusal is the authored error an export to where returns, whose code and
// message the host logs as the cause.
func (f *failure) refusal(where string) error {
	return &extension.OperationError{Code: f.code, Message: where + ": " + f.text}
}

// joinRefusals is the one error for an export to several collectors: only
// one authored error crosses to the host, so it carries every message, under
// the first one's code.
func joinRefusals(errs []error) error {
	var first *extension.OperationError
	var messages []string
	for _, err := range errs {
		var e *extension.OperationError
		if !errors.As(err, &e) {
			continue
		}
		if first == nil {
			first = e
		}
		messages = append(messages, e.Message)
	}
	if first == nil {
		return errors.Join(errs...)
	}
	return &extension.OperationError{Code: first.Code, Message: strings.Join(messages, "; ")}
}

// environment is a standard OTLP variable's values that are set, the
// general one's before the signal's own, which overrides it.
func environment(sig signal, name string) []string {
	var out []string
	for _, prefix := range []string{"OTEL_EXPORTER_OTLP_", strings.TrimSuffix(sig.env, "ENDPOINT")} {
		if v := strings.TrimSpace(os.Getenv(prefix + name)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func environmentTimeout(sig signal) time.Duration {
	timeout := requestTimeout
	for _, v := range environment(sig, "TIMEOUT") {
		if ms, err := strconv.Atoi(v); err == nil {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}
	return timeout
}

// environmentTLS is the collector's CA and the client certificate the
// standard variables name, or nil for neither. As in the OpenTelemetry
// exporters, a file that can't be used is passed over.
func environmentTLS(sig signal) *tls.Config {
	c := &tls.Config{}
	for _, file := range environment(sig, "CERTIFICATE") {
		pool := x509.NewCertPool()
		if pem, err := os.ReadFile(file); err == nil && pool.AppendCertsFromPEM(pem) {
			c.RootCAs = pool
		}
	}
	for _, prefix := range []string{"OTEL_EXPORTER_OTLP_", strings.TrimSuffix(sig.env, "ENDPOINT")} {
		cert, key := strings.TrimSpace(os.Getenv(prefix+"CLIENT_CERTIFICATE")), strings.TrimSpace(os.Getenv(prefix+"CLIENT_KEY"))
		if cert == "" || key == "" {
			continue
		}
		if pair, err := tls.LoadX509KeyPair(cert, key); err == nil {
			c.Certificates = []tls.Certificate{pair}
		}
	}
	if c.RootCAs == nil && c.Certificates == nil {
		return nil
	}
	return c
}
