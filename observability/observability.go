// Package observability defines required lifecycle telemetry and optional export.
package observability

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

type Correlation struct {
	WorkID, EventID, ExecutionID, ScopeID domain.ID
	ExecutorBinding, TraceID              string
	// TraceParent is the W3C traceparent of the request that caused the
	// record's causal chain, when the host accepted one with an Event
	// (domain.Event.TraceParent): the caller's own trace, which a span of
	// the record links to. TraceID stays the run's own deterministic trace.
	TraceParent string
}

// Record is a transition, not an artifact/log stream. Before an attempt exists,
// ExecutionID/binding may be absent; all execution transitions require them.
type Record struct {
	Name        string
	At          time.Time
	Correlation Correlation
	From, To    string
	Attributes  map[string]string
	Usage       *Measurement
}
type Measurement struct {
	InputTokens, OutputTokens, CachedTokens *uint64
	Cost                                    *float64
	Currency                                string
	// Units are the amounts in named units the executor reported
	// (extension.Usage.Units), such as a shell run's minutes.
	Units map[string]float64 `json:",omitempty"`
}
type Observer interface {
	Observe(context.Context, Record) error
}
type Exporter interface {
	Export(context.Context, []Record) error
	Shutdown(context.Context) error
}

// Metric kinds (Metric.Kind).
const (
	MetricSum       = "sum"
	MetricGauge     = "gauge"
	MetricHistogram = "histogram"
)

// Metric is one instrument's data at one collection of the host's meter:
// the lifecycle metrics and the host's own gauges and histograms. Sums and
// histograms are cumulative from Start. Point attributes are small fixed
// sets (a pool, a state, an outcome, an executor binding); they never carry
// an identifier.
type Metric struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Unit        string `json:"unit,omitempty"`
	// Kind is MetricSum, MetricGauge or MetricHistogram; Monotonic marks a
	// sum that only grows (a counter).
	Kind      string        `json:"kind"`
	Monotonic bool          `json:"monotonic,omitempty"`
	Points    []MetricPoint `json:"points"`
}

// MetricPoint is one series of a Metric: Value for a sum or gauge, and
// Count, Sum, Bounds (explicit bucket upper bounds) and Buckets (one more
// count than Bounds) for a histogram.
type MetricPoint struct {
	Attributes map[string]string `json:"attributes,omitempty"`
	Start      time.Time         `json:"start,omitempty"`
	Time       time.Time         `json:"time"`
	Value      float64           `json:"value,omitempty"`
	Count      uint64            `json:"count,omitempty"`
	Sum        float64           `json:"sum,omitempty"`
	Bounds     []float64         `json:"bounds,omitempty"`
	Buckets    []uint64          `json:"buckets,omitempty"`
	Min        *float64          `json:"min,omitempty"`
	Max        *float64          `json:"max,omitempty"`
}

// MetricExporter receives each collection of the host's meter. The host
// collects on an interval only while an exporter is running, and bounds
// each call; a failed or slow export loses that collection, never the
// next, since sums and histograms are cumulative.
type MetricExporter interface {
	ExportMetrics(context.Context, []Metric) error
}

// Span is one finished span of the host's tracer, which maps each
// lifecycle record onto a span (a terminal attempt record's spans the
// attempt). TraceID, SpanID and ParentSpanID are lower-case hex, 32, 16 and
// 16 characters. Attributes carry the record's correlation and attributes
// as the host's lifecycle log does, so a span can carry an identifier.
type Span struct {
	TraceID      string `json:"trace_id"`
	SpanID       string `json:"span_id"`
	ParentSpanID string `json:"parent_span_id,omitempty"`
	Name         string `json:"name"`
	// Kind is the span kind as OpenTelemetry names it ("internal",
	// "server", "client", "producer", "consumer"); empty is internal.
	Kind       string                    `json:"kind,omitempty"`
	Start      time.Time                 `json:"start"`
	End        time.Time                 `json:"end"`
	Attributes map[string]AttributeValue `json:"attributes,omitempty"`
	// Links are the spans this one relates to outside its own parent: the
	// caller's span (Correlation.TraceParent) for a run a traced request
	// started.
	Links []SpanLink `json:"links,omitempty"`
	// Status is "error" for a failed transition, "ok" or empty otherwise;
	// StatusMessage says why it failed.
	Status        string `json:"status,omitempty"`
	StatusMessage string `json:"status_message,omitempty"`
}

// SpanLink is a span a Span links to, by its trace and span IDs (hex, as
// in Span) and the W3C tracestate that came with it, if any.
type SpanLink struct {
	TraceID    string `json:"trace_id"`
	SpanID     string `json:"span_id"`
	TraceState string `json:"trace_state,omitempty"`
	// Sampled is the caller's sampled flag.
	Sampled bool `json:"sampled,omitempty"`
}

// AttributeValue is one attribute's value, typed: exactly one field is set.
type AttributeValue struct {
	String *string  `json:"string,omitempty"`
	Int    *int64   `json:"int,omitempty"`
	Double *float64 `json:"double,omitempty"`
	Bool   *bool    `json:"bool,omitempty"`
}

// SpanExporter receives the host's finished spans, in batches. The host
// bounds each call; a failed or slow export loses that batch only.
type SpanExporter interface {
	ExportSpans(context.Context, []Span) error
}

// ParseTraceParent checks a W3C traceparent header value
// (https://www.w3.org/TR/trace-context/#traceparent-header) and returns it
// in the form the host keeps: lower case, without anything a later version
// adds after the flags. It reports false for anything else, including an
// all-zero trace or parent ID and version ff.
func ParseTraceParent(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 55 || len(s) > 55 && (s[:2] == "00" || s[55] != '-') || len(s) > 512 {
		return "", false
	}
	s = s[:55]
	if s[2] != '-' || s[35] != '-' || s[52] != '-' {
		return "", false
	}
	version, traceID, parentID, flags := s[:2], s[3:35], s[36:52], s[53:55]
	for _, part := range []string{version, traceID, parentID, flags} {
		for _, c := range part {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return "", false
			}
		}
	}
	if version == "ff" || strings.Trim(traceID, "0") == "" || strings.Trim(parentID, "0") == "" {
		return "", false
	}
	return s, true
}

// Validate requires name, trusted time, scope, causal Event and trace. An
// ingress scan record ("ingress." prefix) precedes any accepted Event: it is
// anchored instead by its source namespace attribute (ingress.source) and a
// trace derived from the scan, and must not carry a fabricated Event ID. A
// provider health record ("provider." prefix) is host-observed in the same
// way, anchored by the action provider's name (provider.name). An operator
// record ("operator." prefix) is a daemon-wide administrative call (a secret
// stored, say): no Event or scope precedes it, so it is anchored by the
// operator who made it (operator.actor) and needs no scope. A credential
// record ("auth." prefix) is the host checking a bearer credential with a
// trusted issuer: it precedes any operator, so it is anchored by the
// issuer (auth.issuer) and needs no scope either. A secret record
// ("secret." prefix) is the host resolving a provider-backed secret
// reference, by reference and outcome, never value: it may precede any
// Event (an attempt's start, doctor), so it is anchored by the reference's
// scheme (secret.scheme) and needs no scope. An audit record ("audit."
// prefix) is an entry of the durable audit ledger, which may describe a
// refused request that authenticated no one: it is anchored by its ledger
// sequence (audit.sequence) and needs no scope.
func Validate(r Record) error {
	c := r.Correlation
	operator := strings.HasPrefix(r.Name, "operator.") && r.Attributes["operator.actor"] != "" ||
		strings.HasPrefix(r.Name, "auth.") && r.Attributes["auth.issuer"] != "" ||
		strings.HasPrefix(r.Name, "secret.") && r.Attributes["secret.scheme"] != "" ||
		strings.HasPrefix(r.Name, "audit.") && r.Attributes["audit.sequence"] != ""
	anchored := c.EventID != "" || strings.HasPrefix(r.Name, "ingress.") && r.Attributes["ingress.source"] != "" ||
		strings.HasPrefix(r.Name, "provider.") && r.Attributes["provider.name"] != "" || operator
	if r.Name == "" || r.At.IsZero() || c.ScopeID == "" && !operator || !anchored || c.TraceID == "" {
		return fmt.Errorf("missing lifecycle correlation")
	}
	if strings.HasPrefix(r.Name, "execution.") && (c.WorkID == "" || c.ExecutionID == "" || c.ExecutorBinding == "") {
		return fmt.Errorf("missing execution correlation")
	}
	if r.Usage != nil && r.Usage.Cost != nil && (math.IsNaN(*r.Usage.Cost) || math.IsInf(*r.Usage.Cost, 0) || *r.Usage.Cost < 0 || r.Usage.Currency == "") {
		return fmt.Errorf("invalid cost")
	}
	return nil
}

// Redact copies attributes and removes known secret values even inside strings.
// Producers must also omit bodies, credentials and opaque executor state; this
// is a final boundary defense, not permission to log arbitrary request data.
func Redact(r Record, secrets []string) Record {
	clean := func(s string) string {
		for _, secret := range secrets {
			if secret != "" {
				s = strings.ReplaceAll(s, secret, "[REDACTED]")
			}
		}
		return s
	}
	r.Name, r.From, r.To = clean(r.Name), clean(r.From), clean(r.To)
	attrs := make(map[string]string, len(r.Attributes))
	for k, v := range r.Attributes {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.Contains(lower, "authorization") || strings.Contains(lower, "password") {
			v = "[REDACTED]"
		}
		attrs[clean(k)] = clean(v)
	}
	r.Attributes = attrs
	if r.Usage != nil {
		usage := *r.Usage
		if usage.InputTokens != nil {
			v := *usage.InputTokens
			usage.InputTokens = &v
		}
		if usage.OutputTokens != nil {
			v := *usage.OutputTokens
			usage.OutputTokens = &v
		}
		if usage.CachedTokens != nil {
			v := *usage.CachedTokens
			usage.CachedTokens = &v
		}
		if usage.Cost != nil {
			v := *usage.Cost
			usage.Cost = &v
		}
		r.Usage = &usage
	}
	return r
}
