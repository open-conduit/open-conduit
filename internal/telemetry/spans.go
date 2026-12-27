package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/open-conduit/open-conduit/observability"
)

// CallerContext is the span context a W3C traceparent names, which the span
// of a record whose causal chain a traced request started links to. It is
// invalid for an empty or malformed traceparent.
func CallerContext(traceparent string) trace.SpanContext {
	tp, ok := observability.ParseTraceParent(traceparent)
	if !ok {
		return trace.SpanContext{}
	}
	ctx := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": tp})
	return trace.SpanContextFromContext(ctx)
}

// Spans maps finished spans of the host's tracer onto the public span type
// (observability.Span), which telemetry.traces carries to span exporter
// packages.
func Spans(spans []sdktrace.ReadOnlySpan) []observability.Span {
	out := make([]observability.Span, 0, len(spans))
	for _, s := range spans {
		sc := s.SpanContext()
		x := observability.Span{TraceID: sc.TraceID().String(), SpanID: sc.SpanID().String(), Name: s.Name(), Start: s.StartTime(), End: s.EndTime(), Attributes: values(s.Attributes())}
		if p := s.Parent(); p.SpanID().IsValid() {
			x.ParentSpanID = p.SpanID().String()
		}
		if k := s.SpanKind(); k != trace.SpanKindInternal && k != trace.SpanKindUnspecified {
			x.Kind = k.String()
		}
		switch st := s.Status(); st.Code {
		case codes.Error:
			x.Status, x.StatusMessage = "error", st.Description
		case codes.Ok:
			x.Status = "ok"
		}
		for _, l := range s.Links() {
			x.Links = append(x.Links, observability.SpanLink{TraceID: l.SpanContext.TraceID().String(), SpanID: l.SpanContext.SpanID().String(), TraceState: l.SpanContext.TraceState().String(), Sampled: l.SpanContext.IsSampled()})
		}
		out = append(out, x)
	}
	return out
}

func values(kvs []attribute.KeyValue) map[string]observability.AttributeValue {
	if len(kvs) == 0 {
		return nil
	}
	out := make(map[string]observability.AttributeValue, len(kvs))
	for _, kv := range kvs {
		var v observability.AttributeValue
		switch kv.Value.Type() {
		case attribute.BOOL:
			b := kv.Value.AsBool()
			v.Bool = &b
		case attribute.INT64:
			i := kv.Value.AsInt64()
			v.Int = &i
		case attribute.FLOAT64:
			f := kv.Value.AsFloat64()
			v.Double = &f
		default:
			s := kv.Value.String()
			v.String = &s
		}
		out[string(kv.Key)] = v
	}
	return out
}
