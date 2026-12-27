// Package otlp is the OTLP exporter package (#692, #1056). It receives each
// collection of the daemon's meter (telemetry.metrics, a declared
// permission) and each batch of its finished spans (telemetry.traces,
// another), and sends them over OTLP/HTTP to the collector each otlp entry
// names. The metrics are the lifecycle ones (execution duration, start
// latency, tokens, cost) and the host's own (pass and phase durations,
// capacity, the unrouted backlog, reconcile lag, held leases, the telemetry
// pipeline's counts); the spans are one for each lifecycle transition, in
// the run's trace, linked to the trace of the request that started it when
// that request carried a traceparent. It is an ordinary package on the
// public protocol, so any other exporter (a Prometheus scrape endpoint, a
// vendor's API) can be built the same way.
// open-conduit serves it as `open-conduit extension-run otlp`.
package otlp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// Name is the package's registration name and its entry type.
const Name = "otlp"

// Version is this package build's own version.
const Version = "0.1.0"

// OTLP/HTTP's paths for metrics and traces.
const (
	metricsPath = "/v1/metrics"
	tracesPath  = "/v1/traces"
)

// signal is what one kind of export resolves its endpoint by: OTLP/HTTP's
// path for it and the standard variable that names its whole URL.
type signal struct{ path, env string }

var (
	metricsSignal = signal{metricsPath, "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"}
	tracesSignal  = signal{tracesPath, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"}
)

// Settings is an otlp entry's config.
type Settings struct {
	// Endpoint is the collector's OTLP/HTTP base URL, such as
	// https://collector.example.com:4318; /v1/metrics and /v1/traces are
	// added when it has no path. With a path, it is the metrics URL, and
	// spans go to the same URL with /v1/traces in place of a trailing
	// /v1/metrics, else to /v1/traces on its host. Empty takes the standard
	// OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT
	// or OTEL_EXPORTER_OTLP_ENDPOINT from the package's environment
	// (settings.extensions.otlp.pass_env), else http://localhost:4318.
	Endpoint string `json:"endpoint,omitempty"`
	// Traces sends the daemon's spans as well as its metrics. Spans carry
	// every scope's identifiers, so an entry sends them only when the
	// operator asks: with Traces, TracesEndpoint, or
	// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT in the package's environment.
	Traces bool `json:"traces,omitempty"`
	// TracesEndpoint is the whole URL spans go to, when it is not the one
	// Endpoint gives; /v1/traces is added when it has no path.
	TracesEndpoint string `json:"traces_endpoint,omitempty"`
	// Headers are sent with each export, by header name, each the name of
	// one of the entry's secrets (secret_names), such as
	// {"Authorization": "otlp-token"} for a secret holding "Bearer …".
	Headers map[string]string `json:"headers,omitempty"`
	// Insecure allows a plain http:// endpoint other than a loopback one,
	// whether from Endpoint or the environment.
	Insecure bool `json:"insecure,omitempty"`
}

// ParseSettings reads and checks an entry's config; secrets are the
// entry's secret names, or nil when they aren't known. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseSettings(raw json.RawMessage, secrets []string) (Settings, error) {
	var s Settings
	if err := extension.DecodeConfig(raw, &s); err != nil {
		return s, err
	}
	ce := &extension.ConfigError{}
	for _, f := range [][2]string{{"endpoint", s.Endpoint}, {"traces_endpoint", s.TracesEndpoint}} {
		if f[1] != "" {
			if _, err := checkEndpoint(f[1], s.Insecure); err != nil {
				ce.Add("/"+f[0], "invalid_endpoint", err.Error())
			}
		}
	}
	for _, header := range slices.Sorted(maps.Keys(s.Headers)) {
		if header == "" || strings.ContainsAny(header, " :\r\n") {
			ce.Add(extension.ConfigPointer("headers", header), "invalid_header", "headers must be keyed by header names, without spaces or colons")
		} else if secrets != nil && !contains(secrets, s.Headers[header]) {
			ce.Add(extension.ConfigPointer("headers", header), "secret_not_selected", "a header's value is the name of one of the entry's secret_names, whose secret is sent")
		}
	}
	return s, ce.Err()
}

// checkEndpoint is the one rule every endpoint passes, wherever it came
// from: an http or https URL with a host and no credentials, and plain http
// only to loopback or with insecure.
func checkEndpoint(raw string, insecure bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return nil, errors.New("endpoint is an http or https URL with a host and no credentials, such as https://collector:4318")
	}
	if u.Scheme == "http" && !insecure && !loopback(u.Hostname()) {
		return nil, errors.New("endpoint is plain http to another host: use https, or set insecure")
	}
	return u, nil
}

// sendsTraces reports whether the operator asked the entry for spans:
// Traces, a TracesEndpoint, or the traces variable in the package's
// environment. Neither the metrics variable nor the general one does,
// since a deployment set up for metrics alone may name either.
func (s Settings) sendsTraces() bool {
	return s.Traces || s.TracesEndpoint != "" || strings.TrimSpace(os.Getenv(tracesSignal.env)) != ""
}

// resolveEndpoint is the URL an entry exports a signal to. The package
// resolves the standard variables itself, rather than leaving them to the
// OTLP exporter, so that an endpoint from the environment passes
// checkEndpoint too. As the OpenTelemetry specification has it, a signal's
// own variable is the whole URL and the general one is a base that the
// signal's path is added to. An export resolves it before the header
// secrets, so none is read for an endpoint the rule refuses.
func resolveEndpoint(s Settings, sig signal) (*url.URL, error) {
	if sig == tracesSignal && s.TracesEndpoint != "" {
		u, err := checkEndpoint(s.TracesEndpoint, s.Insecure)
		if err != nil {
			return nil, err
		}
		if u.Path == "" || u.Path == "/" {
			u.Path = tracesPath
		}
		return u, nil
	}
	if s.Endpoint != "" {
		u, err := checkEndpoint(s.Endpoint, s.Insecure)
		if err != nil {
			return nil, err
		}
		switch {
		case u.Path == "" || u.Path == "/":
			u.Path = sig.path
		case sig == tracesSignal && strings.HasSuffix(u.Path, metricsPath):
			u.Path = strings.TrimSuffix(u.Path, metricsPath) + tracesPath
		case sig == tracesSignal:
			u.Path = tracesPath
		}
		return u, nil
	}
	if e := strings.TrimSpace(os.Getenv(sig.env)); e != "" {
		u, err := checkEndpoint(e, s.Insecure)
		if err != nil {
			return nil, err
		}
		if u.Path == "" {
			u.Path = "/"
		}
		return u, nil
	}
	base := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if base == "" {
		base = "http://localhost:4318"
	}
	u, err := checkEndpoint(base, s.Insecure)
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + sig.path
	return u, nil
}

func loopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Options are the package's dependencies (tests replace them).
type Options struct {
	// Secrets resolves an entry's secrets in its scope (Host.Secrets).
	Secrets func(ctx context.Context, h *sdk.Host, scope domain.ID, names ...string) (map[string]string, error)
	// Now is the clock the check reports by.
	Now func() time.Time
}

type state struct {
	o    Options
	mu   sync.Mutex
	host *sdk.Host
	// dests are the configured collectors, by key: one per distinct
	// endpoint and headers, however many entries name it.
	dests map[string]*dest
}

type dest struct {
	key, label string
	scope      domain.ID
	settings   Settings

	mu       sync.Mutex
	headers  string // the resolved headers the exporter was made with
	exporter *otlpmetrichttp.Exporter
	sender   *transport // what exporter sends through
	last     time.Time
	metrics  int
	err      string

	// The trace exporter and its last export, under traceMu so a batch of
	// spans never waits on a metrics export.
	traceMu       sync.Mutex
	traceHeaders  string
	traceExporter *otlptrace.Exporter
	traceSender   *transport
	traceLast     time.Time
	spans         int
	traceErr      string
}

// Build returns the served extension.
func Build(o Options) *sdk.Extension {
	if o.Secrets == nil {
		o.Secrets = func(ctx context.Context, h *sdk.Host, scope domain.ID, names ...string) (map[string]string, error) {
			return h.Secrets(ctx, scope, names...)
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	st := &state{o: o, dests: map[string]*dest{}}
	ext := sdk.New(Name, sdk.Version(Version), sdk.Command(protocol.HostRunCommand(Name)...),
		sdk.Summary("Sends the daemon's metrics (lifecycle, capacity, backlog, reconcile lag, loop timings), and its trace spans (one for each lifecycle transition) when an entry asks, to an OpenTelemetry collector over OTLP/HTTP."))
	ext.Manifest.Title = "OpenTelemetry (OTLP)"
	ext.Manifest.Permissions = []string{protocol.PermissionTelemetryMetrics, protocol.PermissionTelemetryTraces}
	ext.Manifest.Provides.Extensions = []protocol.ExtensionDecl{{Type: Name, Fields: []protocol.FieldDecl{
		{Name: "endpoint", Help: "the collector's OTLP/HTTP base URL, such as https://collector:4318 (/v1/metrics, and /v1/traces when spans are on, are added when it has no path; with a path it is the metrics URL, and spans go to its /v1/traces); empty takes OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT from the package's pass_env, else http://localhost:4318"},
		{Name: "traces", Help: "also send the daemon's trace spans, one for each lifecycle transition, which carry every scope's identifiers; traces_endpoint or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT in pass_env turns them on too", Default: "false"},
		{Name: "traces_endpoint", Help: "the whole URL spans go to, when it isn't the one endpoint gives (/v1/traces is added when it has no path); setting it sends spans"},
		{Name: "headers", Help: `{"Authorization": "otlp-token"}: headers sent with each export, each value the name of one of the entry's secret_names`},
		{Name: "insecure", Help: "allow a plain http:// endpoint other than a loopback one, whether from endpoint or the environment", Default: "false"},
	}}}
	ext.Metrics = st
	ext.Traces = st
	ext.Check(Name, st.check)
	ext.Validate = func(_ context.Context, p protocol.ValidateParams) error {
		if p.Kind != protocol.ValidateExtension {
			return nil
		}
		_, err := ParseSettings(p.Config, p.SecretNames)
		return err
	}
	ext.Configure = st.configure
	ext.OnWorkErased(sdk.NothingToErase)
	return ext
}

// Manifest is the package manifest.
func Manifest() protocol.Manifest { return Build(Options{}).Manifest }

// configure takes the generation's otlp entries; a collector named before
// keeps its exporter.
func (st *state) configure(ctx context.Context, h *sdk.Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	next := map[string]*dest{}
	for _, e := range p.Entries {
		if e.Type != Name {
			continue
		}
		s, err := ParseSettings(e.Config, e.Secrets)
		if err != nil {
			return protocol.ConfigureResult{}, protocol.Errorf(protocol.CodeInvalid, "invalid otlp entry")
		}
		key := s.Endpoint
		if s.Traces || s.TracesEndpoint != "" {
			key += "\x00traces=" + s.TracesEndpoint
		}
		if len(s.Headers) > 0 {
			// Header secrets resolve in the entry's scope.
			b, _ := json.Marshal(s.Headers)
			key += "\x00" + e.ScopeID + "\x00" + string(b)
		}
		if s.Insecure {
			key += "\x00insecure"
		}
		if _, ok := next[key]; ok {
			continue
		}
		label := s.Endpoint
		if label == "" {
			label = "the environment's endpoint"
		}
		next[key] = &dest{key: key, label: label, scope: domain.ID(e.ScopeID), settings: s}
	}
	st.mu.Lock()
	prev := st.dests
	st.host = h
	for key := range next {
		if old, ok := prev[key]; ok {
			next[key] = old
		}
	}
	st.dests = next
	st.mu.Unlock()
	for key, old := range prev {
		if _, kept := next[key]; !kept {
			old.close(ctx)
		}
	}
	return protocol.ConfigureResult{}, nil
}

// ExportMetrics sends one collection to every configured collector at
// once.
func (st *state) ExportMetrics(ctx context.Context, metrics []observability.Metric) error {
	st.mu.Lock()
	dests := make([]*dest, 0, len(st.dests))
	for _, d := range st.dests {
		dests = append(dests, d)
	}
	h := st.host
	st.mu.Unlock()
	if len(dests) == 0 {
		return nil
	}
	rm, err := resourceMetrics(ctx, metrics)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	errs := make([]error, len(dests))
	var wg sync.WaitGroup
	for i, d := range dests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = d.export(ctx, st, h, rm, len(metrics))
		}()
	}
	wg.Wait()
	return joinRefusals(errs)
}

func (d *dest) export(ctx context.Context, st *state, h *sdk.Host, rm *metricdata.ResourceMetrics, n int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	failed := d.exportLocked(ctx, st, h, rm)
	d.last, d.metrics, d.err = st.o.Now(), n, ""
	if failed != nil {
		d.err = "export failed: " + failed.text
		return failed.refusal(d.where())
	}
	return nil
}

// where names the collector in an error the host logs: its host alone,
// since a URL's path or query can hold a key.
func (d *dest) where() string {
	if u, err := url.Parse(d.settings.Endpoint); err == nil && u.Host != "" {
		return u.Host
	}
	return "the environment's endpoint"
}

func (d *dest) exportLocked(ctx context.Context, st *state, h *sdk.Host, rm *metricdata.ResourceMetrics) *failure {
	endpoint, err := resolveEndpoint(d.settings, metricsSignal)
	if err != nil {
		return errEndpoint
	}
	headers, err := d.resolveHeaders(ctx, st, h)
	if err != nil {
		return errSecret
	}
	digest, _ := json.Marshal(headers)
	if d.exporter == nil || d.headers != string(digest) {
		if d.exporter != nil {
			_ = d.exporter.Shutdown(ctx)
			d.sender.base.CloseIdleConnections()
			d.exporter = nil
		}
		sender := newTransport(metricsSignal)
		opts := []otlpmetrichttp.Option{otlpmetrichttp.WithHTTPClient(sender.client(metricsSignal)), otlpmetrichttp.WithHeaders(headers), otlpmetrichttp.WithEndpointURL(endpoint.String())}
		if endpoint.Scheme == "http" {
			opts = append(opts, otlpmetrichttp.WithInsecure())
		}
		x, err := otlpmetrichttp.New(ctx, opts...)
		if err != nil {
			return sender.classify(err)
		}
		d.exporter, d.sender, d.headers = x, sender, string(digest)
	}
	if err := d.exporter.Export(ctx, rm); err != nil {
		return d.sender.classify(err)
	}
	return nil
}

// resolveHeaders reads the entry's header secrets, each export, so a
// rotated secret takes effect on the next.
func (d *dest) resolveHeaders(ctx context.Context, st *state, h *sdk.Host) (map[string]string, error) {
	headers := map[string]string{}
	if len(d.settings.Headers) == 0 {
		return headers, nil
	}
	names := make([]string, 0, len(d.settings.Headers))
	for _, secret := range d.settings.Headers {
		names = append(names, secret)
	}
	values, err := st.o.Secrets(ctx, h, d.scope, names...)
	if err != nil {
		return nil, err
	}
	for header, secret := range d.settings.Headers {
		v, ok := values[secret]
		if !ok || v == "" {
			return nil, errors.New("a header secret did not resolve")
		}
		headers[header] = v
	}
	return headers, nil
}

// ExportSpans sends one batch of the host's spans to every configured
// collector at once.
func (st *state) ExportSpans(ctx context.Context, spans []observability.Span) error {
	st.mu.Lock()
	dests := make([]*dest, 0, len(st.dests))
	for _, d := range st.dests {
		if d.settings.sendsTraces() {
			dests = append(dests, d)
		}
	}
	h := st.host
	st.mu.Unlock()
	if len(dests) == 0 || len(spans) == 0 {
		return nil
	}
	snapshots, err := readOnlySpans(ctx, spans)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	errs := make([]error, len(dests))
	var wg sync.WaitGroup
	for i, d := range dests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = d.exportSpans(ctx, st, h, snapshots)
		}()
	}
	wg.Wait()
	return joinRefusals(errs)
}

func (d *dest) exportSpans(ctx context.Context, st *state, h *sdk.Host, spans []sdktrace.ReadOnlySpan) error {
	d.traceMu.Lock()
	defer d.traceMu.Unlock()
	failed := d.exportSpansLocked(ctx, st, h, spans)
	d.traceLast, d.spans, d.traceErr = st.o.Now(), len(spans), ""
	if failed != nil {
		d.traceErr = "span export failed: " + failed.text
		return failed.refusal(d.tracesWhere())
	}
	return nil
}

// tracesWhere is where for the collector spans go to.
func (d *dest) tracesWhere() string {
	if u, err := url.Parse(d.settings.TracesEndpoint); err == nil && u.Host != "" {
		return u.Host
	}
	return d.where()
}

func (d *dest) exportSpansLocked(ctx context.Context, st *state, h *sdk.Host, spans []sdktrace.ReadOnlySpan) *failure {
	endpoint, err := resolveEndpoint(d.settings, tracesSignal)
	if err != nil {
		return errEndpoint
	}
	headers, err := d.resolveHeaders(ctx, st, h)
	if err != nil {
		return errSecret
	}
	digest, _ := json.Marshal(headers)
	if d.traceExporter == nil || d.traceHeaders != string(digest) {
		if d.traceExporter != nil {
			_ = d.traceExporter.Shutdown(ctx)
			d.traceSender.base.CloseIdleConnections()
			d.traceExporter = nil
		}
		sender := newTransport(tracesSignal)
		opts := []otlptracehttp.Option{otlptracehttp.WithHTTPClient(sender.client(tracesSignal)), otlptracehttp.WithHeaders(headers), otlptracehttp.WithEndpointURL(endpoint.String())}
		if endpoint.Scheme == "http" {
			opts = append(opts, otlptracehttp.WithInsecure())
		}
		x, err := otlptracehttp.New(ctx, opts...)
		if err != nil {
			return sender.classify(err)
		}
		d.traceExporter, d.traceSender, d.traceHeaders = x, sender, string(digest)
	}
	if err := d.traceExporter.ExportSpans(ctx, spans); err != nil {
		return d.traceSender.classify(err)
	}
	return nil
}

func (d *dest) close(ctx context.Context) {
	d.mu.Lock()
	if d.exporter != nil {
		_ = d.exporter.Shutdown(ctx)
		d.sender.base.CloseIdleConnections()
		d.exporter = nil
	}
	d.mu.Unlock()
	d.traceMu.Lock()
	if d.traceExporter != nil {
		_ = d.traceExporter.Shutdown(ctx)
		d.traceSender.base.CloseIdleConnections()
		d.traceExporter = nil
	}
	d.traceMu.Unlock()
}

// check lists each collector and how its last export went.
func (st *state) check(context.Context, *sdk.Host, bool) (string, error) {
	st.mu.Lock()
	dests := make([]*dest, 0, len(st.dests))
	for _, d := range st.dests {
		dests = append(dests, d)
	}
	st.mu.Unlock()
	if len(dests) == 0 {
		return "no otlp entries are configured", nil
	}
	sort.Slice(dests, func(i, j int) bool { return dests[i].key < dests[j].key })
	var items []string
	var failed bool
	for _, d := range dests {
		d.mu.Lock()
		item := ""
		switch {
		case d.last.IsZero():
			item = d.label + ": no export yet"
		case d.err != "":
			failed = true
			item = fmt.Sprintf("%s: %s at %s", d.label, d.err, d.last.UTC().Format(time.RFC3339))
		default:
			item = fmt.Sprintf("%s: %d metric(s) at %s", d.label, d.metrics, d.last.UTC().Format(time.RFC3339))
		}
		d.mu.Unlock()
		d.traceMu.Lock()
		switch {
		case d.traceLast.IsZero():
		case d.traceErr != "":
			failed = true
			item += fmt.Sprintf(", %s at %s", d.traceErr, d.traceLast.UTC().Format(time.RFC3339))
		default:
			item += fmt.Sprintf(", %d span(s) at %s", d.spans, d.traceLast.UTC().Format(time.RFC3339))
		}
		d.traceMu.Unlock()
		items = append(items, item)
	}
	if failed {
		return "", errors.New(strings.Join(items, "; "))
	}
	return strings.Join(items, "; "), nil
}

// daemonResource names the daemon: service.name open-conduit, which
// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES from the package's
// environment override and add to. Metrics and spans share it.
func daemonResource(ctx context.Context) (*resource.Resource, error) {
	res, err := resource.New(ctx, resource.WithAttributes(attribute.String("service.name", "open-conduit")), resource.WithFromEnv())
	if err != nil && res == nil {
		return nil, err
	}
	return res, nil
}

// scope is the instrumentation scope the daemon's metrics and spans come
// from.
var scope = instrumentation.Scope{Name: "github.com/open-conduit/open-conduit"}

// readOnlySpans maps a batch of spans back onto the OpenTelemetry data
// model, under the daemon's resource. A span or link with an ID that isn't
// hex of the right length is left out.
func readOnlySpans(ctx context.Context, spans []observability.Span) ([]sdktrace.ReadOnlySpan, error) {
	res, err := daemonResource(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, s := range spans {
		traceID, err := trace.TraceIDFromHex(s.TraceID)
		if err != nil {
			continue
		}
		spanID, err := trace.SpanIDFromHex(s.SpanID)
		if err != nil {
			continue
		}
		stub := tracetest.SpanStub{
			Name:                 s.Name,
			SpanContext:          trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled}),
			SpanKind:             spanKind(s.Kind),
			StartTime:            s.Start,
			EndTime:              s.End,
			Attributes:           attributes(s.Attributes),
			Resource:             res,
			InstrumentationScope: scope,
		}
		if parent, err := trace.SpanIDFromHex(s.ParentSpanID); err == nil {
			stub.Parent = trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: parent, TraceFlags: trace.FlagsSampled, Remote: true})
		}
		switch s.Status {
		case "error":
			stub.Status = sdktrace.Status{Code: codes.Error, Description: s.StatusMessage}
		case "ok":
			stub.Status = sdktrace.Status{Code: codes.Ok}
		}
		for _, l := range s.Links {
			lt, err := trace.TraceIDFromHex(l.TraceID)
			if err != nil {
				continue
			}
			ls, err := trace.SpanIDFromHex(l.SpanID)
			if err != nil {
				continue
			}
			cfg := trace.SpanContextConfig{TraceID: lt, SpanID: ls, Remote: true}
			if l.Sampled {
				cfg.TraceFlags = trace.FlagsSampled
			}
			if ts, err := trace.ParseTraceState(l.TraceState); err == nil {
				cfg.TraceState = ts
			}
			stub.Links = append(stub.Links, sdktrace.Link{SpanContext: trace.NewSpanContext(cfg)})
		}
		out = append(out, stub.Snapshot())
	}
	return out, nil
}

func spanKind(k string) trace.SpanKind {
	switch k {
	case "server":
		return trace.SpanKindServer
	case "client":
		return trace.SpanKindClient
	case "producer":
		return trace.SpanKindProducer
	case "consumer":
		return trace.SpanKindConsumer
	}
	return trace.SpanKindInternal
}

func attributes(values map[string]observability.AttributeValue) []attribute.KeyValue {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]attribute.KeyValue, 0, len(keys))
	for _, k := range keys {
		switch v := values[k]; {
		case v.String != nil:
			out = append(out, attribute.String(k, *v.String))
		case v.Int != nil:
			out = append(out, attribute.Int64(k, *v.Int))
		case v.Double != nil:
			out = append(out, attribute.Float64(k, *v.Double))
		case v.Bool != nil:
			out = append(out, attribute.Bool(k, *v.Bool))
		}
	}
	return out
}

// resourceMetrics maps a collection back onto the OpenTelemetry data
// model, under the daemon's resource.
func resourceMetrics(ctx context.Context, metrics []observability.Metric) (*metricdata.ResourceMetrics, error) {
	res, err := daemonResource(ctx)
	if err != nil {
		return nil, err
	}
	sm := metricdata.ScopeMetrics{Scope: scope}
	for _, m := range metrics {
		x := metricdata.Metrics{Name: m.Name, Description: m.Description, Unit: m.Unit}
		switch m.Kind {
		case observability.MetricSum:
			d := metricdata.Sum[float64]{Temporality: metricdata.CumulativeTemporality, IsMonotonic: m.Monotonic}
			for _, p := range m.Points {
				d.DataPoints = append(d.DataPoints, metricdata.DataPoint[float64]{Attributes: set(p.Attributes), StartTime: p.Start, Time: p.Time, Value: p.Value})
			}
			x.Data = d
		case observability.MetricGauge:
			d := metricdata.Gauge[float64]{}
			for _, p := range m.Points {
				d.DataPoints = append(d.DataPoints, metricdata.DataPoint[float64]{Attributes: set(p.Attributes), StartTime: p.Start, Time: p.Time, Value: p.Value})
			}
			x.Data = d
		case observability.MetricHistogram:
			d := metricdata.Histogram[float64]{Temporality: metricdata.CumulativeTemporality}
			for _, p := range m.Points {
				hp := metricdata.HistogramDataPoint[float64]{Attributes: set(p.Attributes), StartTime: p.Start, Time: p.Time, Count: p.Count, Sum: p.Sum, Bounds: p.Bounds, BucketCounts: p.Buckets}
				if p.Min != nil {
					hp.Min = metricdata.NewExtrema(*p.Min)
				}
				if p.Max != nil {
					hp.Max = metricdata.NewExtrema(*p.Max)
				}
				d.DataPoints = append(d.DataPoints, hp)
			}
			x.Data = d
		default:
			continue
		}
		sm.Metrics = append(sm.Metrics, x)
	}
	return &metricdata.ResourceMetrics{Resource: res, ScopeMetrics: []metricdata.ScopeMetrics{sm}}, nil
}

func set(attrs map[string]string) attribute.Set {
	kv := make([]attribute.KeyValue, 0, len(attrs))
	for k, v := range attrs {
		kv = append(kv, attribute.String(k, v))
	}
	return attribute.NewSet(kv...)
}

// Main serves the package over protocol version 1 on stdin and stdout, as
// `open-conduit extension-run otlp` does. Its subcommands package-manifest
// and package-certification print the package files.
func Main(args []string) int {
	if sdk.PackageCommand(args, Manifest(), protocol.CertificationFile{}, os.Stdout) {
		return 0
	}
	_ = sdk.Serve(Build(Options{}))
	return 0
}
