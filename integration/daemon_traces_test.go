package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// spanCollector is an OTLP/HTTP collector that keeps the Event ID of every
// span it receives.
type spanCollector struct {
	mu     sync.Mutex
	events map[string]bool
}

func (c *spanCollector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/traces" {
		body, _ := io.ReadAll(r.Body)
		var req coltrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					for _, a := range s.Attributes {
						if a.Key == "open_conduit.event.id" {
							c.events[a.Value.GetStringValue()] = true
						}
					}
				}
			}
		}
		c.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func (c *spanCollector) received(event string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.events[event]
}

// TestDaemonStopSendsPendingSpans (#1164): a daemon told to stop straight
// after it accepted an Event still has that Event's spans batched. The span
// exporter package receives them before it is stopped, and no export to a
// stopped package is reported.
func TestDaemonStopSendsPendingSpans(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	collector := &spanCollector{events: map[string]bool{}}
	srv := httptest.NewServer(collector)
	defer srv.Close()

	d := newDrill(t)
	var cfg map[string]any
	if err := json.Unmarshal(drillConfig(d.root, map[string]any{}), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["scopes"].([]any)[0].(map[string]any)["extensions"] = []any{map[string]any{"name": "collector", "type": "otlp", "secret_names": []any{}, "config": map[string]any{"endpoint": srv.URL, "traces": true}}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	event, err := d.submit("drill.event")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.exited:
	case <-time.After(20 * time.Second):
		t.Fatal("daemon ignored SIGTERM")
	}
	if !d.cmd.ProcessState.Success() {
		t.Fatalf("graceful exit: %v", d.cmd.ProcessState)
	}
	if !collector.received(event.ID) {
		t.Errorf("the collector never received the spans of %s, pending at the stop", event.ID)
	}
	out, err := os.ReadFile(d.log.Name())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("export_failed")) {
		t.Error("the stop reported a failed export")
	}
}
