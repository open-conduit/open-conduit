package telemetry

import (
	"context"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/open-conduit/open-conduit/observability"
)

// A record whose causal chain a traced request started links to the
// caller's span, and the span reaches a span exporter package with its
// identity, parent, typed attributes, status and that link; a record with
// a malformed traceparent links to nothing.
func TestSpansCarryTheCallersLink(t *testing.T) {
	spans := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	x, err := NewOTel(OTelOptions{Tracer: tp})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	caller := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	trace := "d5a9c4abca38a17bfdca8596df774e6f5e7ad41e83e3b6a22cf9fe46798c32ef"
	in := uint64(7)
	c := observability.Correlation{WorkID: "work/w", EventID: "event/e", ExecutionID: "work/w/attempt/1", ScopeID: "ops", ExecutorBinding: "agent", TraceID: trace, TraceParent: caller}
	failed := observability.Record{Name: "execution.failed", At: at, Correlation: c, Attributes: map[string]string{"execution.duration_ms": "1000"}, Usage: &observability.Measurement{InputTokens: &in}}
	unlinked := failed
	unlinked.Name = "execution.started"
	unlinked.Correlation.TraceParent = "00-not-a-traceparent"
	if err := x.Export(context.Background(), []observability.Record{failed, unlinked}); err != nil {
		t.Fatal(err)
	}
	got := Spans(spans.GetSpans().Snapshots())
	if len(got) != 2 {
		t.Fatalf("spans = %d, want 2", len(got))
	}
	s := got[0]
	if s.Name != "execution.failed" || s.TraceID != TraceID(trace).String() || s.ParentSpanID != ParentSpanID(c).String() || len(s.SpanID) != 16 {
		t.Fatalf("span identity = %+v", s)
	}
	if !s.Start.Equal(at.Add(-time.Second)) || !s.End.Equal(at) || s.Status != "error" || s.Kind != "" {
		t.Fatalf("span timing or status = %+v", s)
	}
	if len(s.Links) != 1 || s.Links[0].TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || s.Links[0].SpanID != "00f067aa0ba902b7" || !s.Links[0].Sampled {
		t.Fatalf("links = %+v, want the caller's span", s.Links)
	}
	if v := s.Attributes["open_conduit.usage.input_tokens"]; v.Int == nil || *v.Int != 7 {
		t.Fatalf("token attribute = %+v, want int 7", v)
	}
	if v := s.Attributes["open_conduit.work.id"]; v.String == nil || *v.String != "work/w" {
		t.Fatalf("work attribute = %+v", v)
	}
	if len(got[1].Links) != 0 {
		t.Fatalf("a malformed traceparent linked: %+v", got[1].Links)
	}
}
