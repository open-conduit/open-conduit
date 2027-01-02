package introspection

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/observability"
)

// Telemetry events (05-03): named product-telemetry events
// (agent_problem, host_metrics, host_alert) captured on sinks. They are an
// optional adapter on the public observability contract, not a runtime
// feature: Exporter is an observability.Exporter the host adds to its
// lifecycle pipeline, which turns the committed acceptance records of the
// extension's own Event families into named events, each exactly once (the
// pipeline reports every committed record once), and the host watch
// captures its readings on the same sink. Nothing of a scope is captured unless
// its entry sets `telemetry`, and no reading unless some entry does.

// Telemetry event names.
const (
	EventReport      = "introspection_report"
	EventFix         = "introspection_fix"
	EventRunDue      = "introspection_run_due"
	EventHostMetrics = "host_metrics"
	EventHostAlert   = "host_alert"
)

// Sink receives telemetry events. scope is the event's scope, "" for one
// about the machine (a host reading).
type Sink interface {
	Capture(ctx context.Context, scope, name string, at time.Time, props map[string]any) error
}

// JSONSink writes one JSON line per event.
type JSONSink struct {
	mu sync.Mutex
	w  io.Writer
}

// NewJSONSink writes to w.
func NewJSONSink(w io.Writer) *JSONSink { return &JSONSink{w: w} }

// Capture writes the event, with its scope (when it has one) among the
// properties.
func (s *JSONSink) Capture(_ context.Context, scope, name string, at time.Time, props map[string]any) error {
	if scope != "" {
		all := map[string]any{"scope": scope}
		for k, v := range props {
			all[k] = v
		}
		props = all
	}
	line, err := json.Marshal(map[string]any{"event": name, "at": at.UTC(), "properties": props})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.w.Write(append(line, '\n'))
	return err
}

// Exporter maps lifecycle records to telemetry events.
type Exporter struct {
	// Enabled reports whether events of the scope ("" for none) are
	// captured; it is read per record, so a config apply takes effect
	// without a restart.
	Enabled func(scope domain.ID) bool
	Sink    Sink
}

var _ observability.Exporter = (*Exporter)(nil)

// Export captures the extension's Event acceptances.
func (x *Exporter) Export(ctx context.Context, records []observability.Record) error {
	if x.Sink == nil || x.Enabled == nil {
		return nil
	}
	for _, r := range records {
		name, ok := telemetryName(r)
		if !ok || !x.Enabled(r.Correlation.ScopeID) {
			continue
		}
		props := map[string]any{"event_id": string(r.Correlation.EventID), "event_type": r.Attributes["event.type"], "source": r.Attributes["event.source"]}
		if c := r.Attributes["event.causation_id"]; c != "" {
			props["causation_id"] = c
		}
		if w := r.Correlation.WorkID; w != "" {
			props["work_id"] = string(w)
		}
		if err := x.Sink.Capture(ctx, string(r.Correlation.ScopeID), name, r.At, props); err != nil {
			return err
		}
	}
	return nil
}

func telemetryName(r observability.Record) (string, bool) {
	if r.Name != "event.accepted" {
		return "", false
	}
	switch t := r.Attributes["event.type"]; {
	case t == TypeReported:
		return EventReport, true
	case t == TypeFixRequested:
		return EventFix, true
	case t == TypeSweepDue || t == TypeTriageDue:
		return EventRunDue, true
	}
	return "", false
}

// Shutdown has nothing to release; the host owns the sink's file.
func (x *Exporter) Shutdown(context.Context) error { return nil }
