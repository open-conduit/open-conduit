package otlp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	colmetric "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

type collector struct {
	mu       sync.Mutex
	path     string
	auth     string
	requests []*colmetric.ExportMetricsServiceRequest
	status   int
}

func (c *collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != 0 {
		http.Error(w, "secret-bearing collector detail", c.status)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req colmetric.ExportMetricsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.path, c.auth = r.URL.Path, r.Header.Get("Authorization")
	c.requests = append(c.requests, &req)
	w.Header().Set("Content-Type", "application/x-protobuf")
	out, _ := proto.Marshal(&colmetric.ExportMetricsServiceResponse{})
	_, _ = w.Write(out)
}

func configured(t *testing.T, url string, secrets map[string]string) *state {
	t.Helper()
	return configuredWith(t, Settings{Endpoint: url}, secrets)
}

// configuredWith is configured for an entry with settings s, whose
// Authorization header is the otlp-token secret.
func configuredWith(t *testing.T, s Settings, secrets map[string]string) *state {
	t.Helper()
	ext := Build(Options{
		Now: func() time.Time { return time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC) },
		Secrets: func(_ context.Context, _ *sdk.Host, _ domain.ID, names ...string) (map[string]string, error) {
			out := map[string]string{}
			for _, n := range names {
				if v, ok := secrets[n]; ok {
					out[n] = v
				}
			}
			return out, nil
		},
	})
	st := ext.Metrics.(*state)
	s.Headers = map[string]string{"Authorization": "otlp-token"}
	cfg, _ := json.Marshal(s)
	if _, err := st.configure(context.Background(), nil, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "s", Type: Name, Config: cfg, Secrets: []string{"otlp-token"}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, d := range st.dests {
			d.close(context.Background())
		}
	})
	return st
}

func sample() []observability.Metric {
	start, at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC), time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	lo, hi := 0.5, 4.0
	return []observability.Metric{
		{Name: "open_conduit.telemetry.export_failures", Kind: observability.MetricSum, Monotonic: true, Points: []observability.MetricPoint{{Start: start, Time: at, Value: 3}}},
		{Name: "open_conduit.capacity.in_use", Unit: "{slot}", Kind: observability.MetricGauge, Points: []observability.MetricPoint{{Attributes: map[string]string{"pool": "agents"}, Start: start, Time: at, Value: 2}}},
		{Name: "open_conduit.host.pass.duration", Unit: "s", Kind: observability.MetricHistogram, Points: []observability.MetricPoint{{Start: start, Time: at, Count: 3, Sum: 6, Bounds: []float64{1, 5}, Buckets: []uint64{1, 2, 0}, Min: &lo, Max: &hi}}},
	}
}

func TestExportSendsEveryKind(t *testing.T) {
	c := &collector{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	st := configured(t, srv.URL, map[string]string{"otlp-token": "Bearer abc"})
	if err := st.ExportMetrics(context.Background(), sample()); err != nil {
		t.Fatal(err)
	}
	if c.path != "/v1/metrics" || c.auth != "Bearer abc" || len(c.requests) != 1 {
		t.Fatalf("path %q auth %q requests %d", c.path, c.auth, len(c.requests))
	}
	rm := c.requests[0].ResourceMetrics[0]
	var service string
	for _, a := range rm.Resource.Attributes {
		if a.Key == "service.name" {
			service = a.Value.GetStringValue()
		}
	}
	if service != "open-conduit" {
		t.Fatalf("service.name = %q", service)
	}
	got := map[string]*metricpb.Metric{}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		got[m.Name] = m
	}
	sum := got["open_conduit.telemetry.export_failures"].GetSum()
	if sum == nil || !sum.IsMonotonic || sum.AggregationTemporality != metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || sum.DataPoints[0].GetAsDouble() != 3 {
		t.Fatalf("sum = %v", sum)
	}
	gauge := got["open_conduit.capacity.in_use"].GetGauge()
	if gauge == nil || gauge.DataPoints[0].GetAsDouble() != 2 || gauge.DataPoints[0].Attributes[0].Value.GetStringValue() != "agents" {
		t.Fatalf("gauge = %v", gauge)
	}
	h := got["open_conduit.host.pass.duration"].GetHistogram()
	if h == nil || h.DataPoints[0].Count != 3 || h.DataPoints[0].GetSum() != 6 || len(h.DataPoints[0].BucketCounts) != 3 || h.DataPoints[0].GetMin() != 0.5 || h.DataPoints[0].GetMax() != 4 {
		t.Fatalf("histogram = %v", h)
	}
	detail, err := st.check(context.Background(), nil, false)
	if err != nil || !strings.Contains(detail, "3 metric(s)") {
		t.Fatalf("check = %q, %v", detail, err)
	}
}

func TestFailedExportKeepsCollectorTextOut(t *testing.T) {
	c := &collector{status: http.StatusBadRequest}
	srv := httptest.NewServer(c)
	defer srv.Close()
	st := configured(t, srv.URL, map[string]string{"otlp-token": "Bearer abc"})
	err := st.ExportMetrics(context.Background(), sample())
	if err == nil {
		t.Fatal("a refused export succeeded")
	}
	_, checkErr := st.check(context.Background(), nil, false)
	for _, e := range []error{err, checkErr} {
		if e == nil || strings.Contains(e.Error(), "secret-bearing") || strings.Contains(e.Error(), "Bearer") {
			t.Fatalf("error carries collector text: %v", e)
		}
	}
}

func TestUnresolvedHeaderSecretSendsNothing(t *testing.T) {
	c := &collector{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	st := configured(t, srv.URL, nil)
	if err := st.ExportMetrics(context.Background(), sample()); err == nil {
		t.Fatal("an export without its header secret succeeded")
	}
	if len(c.requests) != 0 {
		t.Fatalf("sent %d request(s) without the credential", len(c.requests))
	}
}

func TestParseSettings(t *testing.T) {
	for name, tc := range map[string]struct {
		raw string
		ok  bool
	}{
		"empty":             {`{}`, true},
		"https":             {`{"endpoint":"https://collector:4318"}`, true},
		"loopback http":     {`{"endpoint":"http://127.0.0.1:4318"}`, true},
		"remote http":       {`{"endpoint":"http://collector:4318"}`, false},
		"remote insecure":   {`{"endpoint":"http://collector:4318","insecure":true}`, true},
		"url credentials":   {`{"endpoint":"https://u:p@collector:4318"}`, false},
		"unknown field":     {`{"url":"https://collector"}`, false},
		"bad header":        {`{"headers":{"Bad Header":"otlp-token"}}`, false},
		"undeclared secret": {`{"headers":{"Authorization":"other"}}`, false},
		"declared secret":   {`{"headers":{"Authorization":"otlp-token"}}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSettings(json.RawMessage(tc.raw), []string{"otlp-token"})
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestManifestAsksForMetricsPermission(t *testing.T) {
	m := Manifest()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if !m.Allows(protocol.PermissionTelemetryMetrics) {
		t.Fatal("the package does not declare telemetry.metrics")
	}
	if !m.Allows(protocol.PermissionTelemetryTraces) {
		t.Fatal("the package does not declare telemetry.traces")
	}
}

func TestEnvironmentEndpointPassesThePlainHTTPRule(t *testing.T) {
	for _, name := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "http://collector.example.invalid:4318")
			st := configured(t, "", map[string]string{"otlp-token": "Bearer abc"})
			inner, resolved := st.o.Secrets, 0
			st.o.Secrets = func(ctx context.Context, h *sdk.Host, scope domain.ID, names ...string) (map[string]string, error) {
				resolved++
				return inner(ctx, h, scope, names...)
			}
			err := st.ExportMetrics(context.Background(), sample())
			if err == nil || !strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "collector.example") {
				t.Fatalf("err = %v", err)
			}
			if resolved != 0 {
				t.Fatal("read the header secret for a refused endpoint")
			}
			for _, d := range st.dests {
				if d.exporter != nil {
					t.Fatal("made an exporter for a refused endpoint")
				}
			}
			if _, err := st.check(context.Background(), nil, false); err == nil || !strings.Contains(err.Error(), "endpoint refused") {
				t.Fatalf("check = %v", err)
			}
		})
	}
}

func TestResolveEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		base, metrics string
		settings      Settings
		want          string
	}{
		"default":              {want: "http://localhost:4318/v1/metrics"},
		"configured":           {settings: Settings{Endpoint: "https://c:4318"}, base: "http://other:1", want: "https://c:4318/v1/metrics"},
		"configured path":      {settings: Settings{Endpoint: "https://c/custom"}, want: "https://c/custom"},
		"base":                 {base: "https://c:4318", want: "https://c:4318/v1/metrics"},
		"base with path":       {base: "https://c/otlp/", want: "https://c/otlp/v1/metrics"},
		"metrics as given":     {base: "https://other", metrics: "https://c/custom", want: "https://c/custom"},
		"metrics no path":      {metrics: "https://c:4318", want: "https://c:4318/"},
		"loopback":             {base: "http://127.0.0.1:4318", want: "http://127.0.0.1:4318/v1/metrics"},
		"remote with insecure": {base: "http://c:4318", settings: Settings{Insecure: true}, want: "http://c:4318/v1/metrics"},
		"remote http":          {base: "http://c:4318"},
		"metrics remote http":  {base: "https://c", metrics: "http://c:4318"},
		"credentials":          {base: "https://u:p@c:4318"},
		"not a URL":            {base: "collector:4318"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.base)
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", tc.metrics)
			u, err := resolveEndpoint(tc.settings, metricsSignal)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted %s", u)
				}
				return
			}
			if err != nil || u.String() != tc.want {
				t.Fatalf("got %v, %v; want %s", u, err, tc.want)
			}
		})
	}
}

func TestEnvironmentEndpointExports(t *testing.T) {
	c := &collector{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL+"/base")
	st := configured(t, "", map[string]string{"otlp-token": "Bearer abc"})
	if err := st.ExportMetrics(context.Background(), sample()); err != nil {
		t.Fatal(err)
	}
	if c.path != "/base/v1/metrics" || c.auth != "Bearer abc" {
		t.Fatalf("path %q auth %q", c.path, c.auth)
	}
}

func TestResolveTracesEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		base, traces string
		settings     Settings
		want         string
	}{
		"default":            {want: "http://localhost:4318/v1/traces"},
		"configured":         {settings: Settings{Endpoint: "https://c:4318"}, want: "https://c:4318/v1/traces"},
		"configured metrics": {settings: Settings{Endpoint: "https://c/otlp/v1/metrics"}, want: "https://c/otlp/v1/traces"},
		"configured custom":  {settings: Settings{Endpoint: "https://c/custom"}, want: "https://c/v1/traces"},
		"traces endpoint":    {settings: Settings{Endpoint: "https://c/custom", TracesEndpoint: "https://t/spans"}, want: "https://t/spans"},
		"traces no path":     {settings: Settings{TracesEndpoint: "https://t:4318"}, want: "https://t:4318/v1/traces"},
		"traces remote http": {settings: Settings{TracesEndpoint: "http://t:4318"}},
		"base":               {base: "https://c/otlp/", want: "https://c/otlp/v1/traces"},
		"traces as given":    {base: "https://other", traces: "https://c/custom", want: "https://c/custom"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.base)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", tc.traces)
			u, err := resolveEndpoint(tc.settings, tracesSignal)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted %s", u)
				}
				return
			}
			if err != nil || u.String() != tc.want {
				t.Fatalf("got %v, %v; want %s", u, err, tc.want)
			}
		})
	}
}

type traceCollector struct {
	mu       sync.Mutex
	path     string
	auth     string
	requests []*coltrace.ExportTraceServiceRequest
}

func (c *traceCollector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	var req coltrace.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.path, c.auth = r.URL.Path, r.Header.Get("Authorization")
	c.requests = append(c.requests, &req)
	w.Header().Set("Content-Type", "application/x-protobuf")
	out, _ := proto.Marshal(&coltrace.ExportTraceServiceResponse{})
	_, _ = w.Write(out)
}

// A batch of spans reaches the collector's /v1/traces under the daemon's
// resource (with the environment's attributes), each with its identity,
// parent, typed attributes, status and the caller's link.
func TestExportSpans(t *testing.T) {
	c := &traceCollector{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "tenant=t1,cell=c1")
	st := configuredWith(t, Settings{Endpoint: srv.URL, Traces: true}, map[string]string{"otlp-token": "Bearer abc"})
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	work, tokens := "work/w", int64(7)
	spans := []observability.Span{{
		TraceID: "d5a9c4abca38a17bfdca8596df774e6f", SpanID: "0102030405060708", ParentSpanID: "1112131415161718",
		Name: "execution.failed", Start: at.Add(-time.Second), End: at, Status: "error", StatusMessage: "execution.failed",
		Attributes: map[string]observability.AttributeValue{"open_conduit.work.id": {String: &work}, "open_conduit.usage.input_tokens": {Int: &tokens}},
		Links:      []observability.SpanLink{{TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "00f067aa0ba902b7", Sampled: true}},
	}, {TraceID: "not hex", SpanID: "0102030405060708", Name: "dropped"}}
	if err := st.ExportSpans(context.Background(), spans); err != nil {
		t.Fatal(err)
	}
	if c.path != "/v1/traces" || c.auth != "Bearer abc" || len(c.requests) != 1 {
		t.Fatalf("path %q auth %q requests %d", c.path, c.auth, len(c.requests))
	}
	rs := c.requests[0].ResourceSpans[0]
	res := map[string]string{}
	for _, a := range rs.Resource.Attributes {
		res[a.Key] = a.Value.GetStringValue()
	}
	if res["service.name"] != "open-conduit" || res["tenant"] != "t1" || res["cell"] != "c1" {
		t.Fatalf("resource = %v", res)
	}
	got := rs.ScopeSpans[0].Spans
	if len(got) != 1 {
		t.Fatalf("spans = %d, want 1 (the malformed one left out)", len(got))
	}
	s := got[0]
	if s.Name != "execution.failed" || len(s.ParentSpanId) != 8 || s.Status.GetMessage() != "execution.failed" || s.Status.GetCode().String() != "STATUS_CODE_ERROR" {
		t.Fatalf("span = %v", s)
	}
	if len(s.Links) != 1 || len(s.Links[0].TraceId) != 16 || s.Links[0].TraceId[0] != 0x4b {
		t.Fatalf("links = %v", s.Links)
	}
	attrs := map[string]string{}
	for _, a := range s.Attributes {
		attrs[a.Key] = a.Value.String()
	}
	if s.Attributes[0].Key != "open_conduit.usage.input_tokens" || s.Attributes[0].Value.GetIntValue() != 7 || s.Attributes[1].Value.GetStringValue() != "work/w" {
		t.Fatalf("attributes = %v", attrs)
	}
	if out, err := st.check(context.Background(), nil, false); err != nil || !strings.Contains(out, "1 span(s)") {
		t.Fatalf("check = %q, %v", out, err)
	}
}

// An entry sends spans only when the operator asked for them. One set up
// for metrics alone, here through the metrics variable as the docs had it,
// sends none after an upgrade and its check stays healthy; traces,
// traces_endpoint or the traces variable each turn them on.
func TestSpansAreOptIn(t *testing.T) {
	span := []observability.Span{{TraceID: "d5a9c4abca38a17bfdca8596df774e6f", SpanID: "0102030405060708", Name: "execution.started", Start: time.Unix(1, 0), End: time.Unix(2, 0)}}
	c := &traceCollector{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	t.Run("metrics only", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://127.0.0.1:1/v1/metrics")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		st := configured(t, "", map[string]string{"otlp-token": "Bearer abc"})
		if err := st.ExportSpans(context.Background(), span); err != nil {
			t.Fatal(err)
		}
		for _, d := range st.dests {
			if d.traceExporter != nil || !d.traceLast.IsZero() {
				t.Fatal("a metrics-only entry exported spans")
			}
		}
		if out, err := st.check(context.Background(), nil, false); err != nil || strings.Contains(out, "span") {
			t.Fatalf("check = %q, %v", out, err)
		}
	})
	for name, tc := range map[string]struct {
		settings Settings
		env      string
	}{
		"traces":          {settings: Settings{Endpoint: srv.URL, Traces: true}},
		"traces_endpoint": {settings: Settings{TracesEndpoint: srv.URL}},
		"traces variable": {env: srv.URL + "/v1/traces"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", tc.env)
			c.mu.Lock()
			c.requests = nil
			c.mu.Unlock()
			st := configuredWith(t, tc.settings, map[string]string{"otlp-token": "Bearer abc"})
			if err := st.ExportSpans(context.Background(), span); err != nil {
				t.Fatal(err)
			}
			if len(c.requests) != 1 || c.path != "/v1/traces" {
				t.Fatalf("requests %d to %q", len(c.requests), c.path)
			}
		})
	}
}
