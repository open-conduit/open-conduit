package bootstrap

import (
	"context"
	"sync"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/telemetry"
	"github.com/open-conduit/open-conduit/observability"
)

// spanCallTimeout bounds one package's telemetry.traces call.
const spanCallTimeout = 10 * time.Second

// spanExporters are the running packages that declare traces, by name.
func (d *daemon) spanExporters() map[string]observability.SpanExporter {
	out := map[string]observability.SpanExporter{}
	for _, x := range d.extensionPackages() {
		if x.r == nil {
			continue
		}
		if e, ok := x.r.SpanExporter(); ok {
			out[x.Name()] = e
		}
	}
	return out
}

// spanFanout is the host tracer's exporter: it hands each batch of
// finished spans (one for each lifecycle record, telemetry.OTel) to every
// running package with the telemetry.traces permission at once, each call
// bounded. The batch processor in front of it drops spans rather than
// block the telemetry pipeline, and a package that fails or is slow loses
// that batch only.
type spanFanout struct{ d *daemon }

func (f spanFanout) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	f.d.exportSpansTo(ctx, spans, f.d.spanExporters())
	return nil
}

func (spanFanout) Shutdown(context.Context) error { return nil }

func (d *daemon) exportSpansTo(ctx context.Context, spans []sdktrace.ReadOnlySpan, targets map[string]observability.SpanExporter) {
	if len(targets) == 0 || len(spans) == 0 {
		return
	}
	batch := telemetry.Spans(spans)
	var wg sync.WaitGroup
	for name, e := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			call, cancel := context.WithTimeout(ctx, spanCallTimeout)
			defer cancel()
			code, cause := "", ""
			if err := e.ExportSpans(call, batch); err != nil {
				code, cause = "export_failed", runtime.ExecutorCause(err)
				if call.Err() != nil {
					code = "export_timeout"
				}
			}
			switch {
			case code == "":
				d.clear("traces", domain.ID(name))
			case ctx.Err() == nil:
				d.report("traces", domain.ID(name), code, cause)
			}
		}()
	}
	wg.Wait()
}
