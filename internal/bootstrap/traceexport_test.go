package bootstrap

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/open-conduit/open-conduit/observability"
)

type fakeSpanExporter struct {
	err error
	got [][]observability.Span
}

func (f *fakeSpanExporter) ExportSpans(_ context.Context, s []observability.Span) error {
	f.got = append(f.got, s)
	return f.err
}

func TestExportSpansIsolatesAFailingPackage(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	d := &daemon{log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: func() time.Time { return now }, reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	recorded := tracetest.NewSpanRecorder()
	_, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorded)).Tracer("test").Start(ctx, "execution.started")
	span.End()
	spans := recorded.Ended()

	good, bad := &fakeSpanExporter{}, &fakeSpanExporter{err: errors.New("collector detail")}
	targets := map[string]observability.SpanExporter{"good": good, "bad": bad}
	d.exportSpansTo(ctx, spans, targets)
	if len(good.got) != 1 || len(good.got[0]) != 1 || good.got[0][0].Name != "execution.started" {
		t.Fatalf("the healthy package got %+v", good.got)
	}
	if got := d.reportedCode("traces", "bad"); got != "export_failed" {
		t.Fatalf("reported %q", got)
	}
	if got := d.reportedCode("traces", "good"); got != "" {
		t.Fatalf("the healthy package reported %q", got)
	}

	// A later batch reaches the package that failed, and clears it.
	bad.err = nil
	d.exportSpansTo(ctx, spans, targets)
	if len(bad.got) != 2 || d.reportedCode("traces", "bad") != "" {
		t.Fatalf("recovery: got %d, reported %q", len(bad.got), d.reportedCode("traces", "bad"))
	}
}
