package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
)

// tallyBinary is the packaged TypeScript example tally
// (protocol/examples/tally), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_TALLY names (`make ts-telemetry-check`). It needs Node,
// so the tests skip without it.
func tallyBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_TALLY")
	if dir == "" {
		t.Skip("run with make ts-telemetry-check")
	}
	return filepath.Join(dir, "tally-extension")
}

type tallyCapture struct {
	scope, name string
	props       map[string]any
}

// tallyRemote starts the package in mode under a real host, configured
// with a tally entry labelled ci in extensionScope, and returns it as the
// host reaches it and what it captures through telemetry.capture.
func tallyRemote(t *testing.T, mode ...string) (*extproc.Remote, func() []tallyCapture) {
	t.Helper()
	bin := tallyBinary(t)
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t)
	var mu sync.Mutex
	var captured []tallyCapture
	deps := e.deps()
	deps.Capture = func(_ context.Context, scope, name string, at time.Time, props map[string]any) error {
		if at.IsZero() {
			return errors.New("an event without its time")
		}
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, tallyCapture{scope, name, props})
		return nil
	}
	o := e.options(m.Name)
	o.Configure = func() protocol.ConfigureParams {
		return protocol.ConfigureParams{Generation: "generation-1", Entries: []protocol.ConfigEntry{{
			ScopeID: string(extensionScope), Type: "tally", Name: "tally", Config: json.RawMessage(`{"label":"ci"}`),
		}}}
	}
	r := e.load(e.install(m, bin), deps, o)
	return r, func() []tallyCapture {
		mu.Lock()
		defer mu.Unlock()
		return append([]tallyCapture(nil), captured...)
	}
}

// tallyCall calls one of the package's operations in extensionScope, as
// the toolbelt does.
func tallyCall(t *testing.T, r *extproc.Remote, name string, input any) (json.RawMessage, error) {
	t.Helper()
	for _, op := range r.Registration().Operations {
		if op.Name != name {
			continue
		}
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		a := extension.Authority{ScopeID: extensionScope, WorkID: "tally-w1", ExecutionID: "tally-e1", ExpiresAt: time.Now().Add(time.Hour)}
		out, err := op.Handler(context.Background(), a, domain.Payload{Schema: name + ".request.v1", Data: raw})
		return out.Data, err
	}
	t.Fatalf("tally declares no operation %s", name)
	return nil, nil
}

// The TypeScript exporter, metrics, sink and run environment, served by
// the SDK in their own process, as the host's adapters reach them: what
// the host's telemetry reaches the package as, read back through an
// operation that answers only the caller's scope; an event the package
// captures reaching the host; and the run layer the host would write.
func TestTSTally(t *testing.T) {
	r, captured := tallyRemote(t)
	ctx := context.Background()
	now := time.Now().UTC()

	exp, ok := r.Exporter()
	if !ok {
		t.Fatal("tally declares an exporter")
	}
	corr := observability.Correlation{ScopeID: extensionScope, WorkID: "tally-w1", EventID: "tally-ev1", ExecutionID: "tally-e1", ExecutorBinding: "shell", TraceID: "tally-t1"}
	other := corr
	other.ScopeID = "other-scope"
	cost := 0.25
	if err := exp.Export(ctx, []observability.Record{
		{Name: "execution.started", At: now, Correlation: corr},
		{Name: "execution.finished", At: now, Correlation: corr, Usage: &observability.Measurement{Cost: &cost, Currency: "USD"}},
		{Name: "execution.started", At: now, Correlation: other},
	}); err != nil {
		t.Fatalf("export: %v", err)
	}
	metrics, ok := r.MetricExporter()
	if !ok {
		t.Fatal("tally has the telemetry.metrics permission")
	}
	if err := metrics.ExportMetrics(ctx, []observability.Metric{{Name: "open_conduit.work.started", Kind: observability.MetricSum, Monotonic: true,
		Points: []observability.MetricPoint{{Time: now, Value: 2}, {Time: now, Value: 3, Attributes: map[string]string{"pool": "b"}}}}}); err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if !r.Sinks() {
		t.Fatal("tally has the telemetry.sink permission")
	}
	if err := r.Capture(ctx, string(extensionScope), "agent_turn", now, map[string]any{"outcome": "completed"}); err != nil {
		t.Fatalf("sink: %v", err)
	}
	if err := r.Capture(ctx, "", "daemon_started", now, nil); err != nil {
		t.Fatalf("sink of a machine event: %v", err)
	}
	out, err := tallyCall(t, r, "tally.counts", map[string]any{})
	if err != nil || string(out) != `{"records":{"execution.started":1,"execution.finished":1},"events":{"agent_turn":1}}` {
		t.Fatalf("tally.counts: %s %v", out, err)
	}
	check, err := r.Check(ctx, "tally", false, protocol.CheckConfig{})
	if err != nil || !check.OK || check.Detail != "1 scope(s) configured, 1 instrument(s) seen" {
		t.Fatalf("check: %+v %v", check, err)
	}

	if _, err := tallyCall(t, r, "tally.mark", map[string]any{"name": "release_cut"}); err != nil {
		t.Fatalf("tally.mark: %v", err)
	}
	want := []tallyCapture{{string(extensionScope), "release_cut", map[string]any{"work": "tally-w1"}}}
	if got := captured(); !reflect.DeepEqual(got, want) {
		t.Fatalf("captured %+v, want %+v", got, want)
	}

	files := t.TempDir()
	owner := extension.ResourceOwner{ScopeID: extensionScope, WorkID: "tally-w1", ExecutionID: "tally-e1"}
	layer, err := r.RunLayer(ctx, extension.RunEnvironmentRequest{Owner: owner, Binding: "shell", Connection: "prod", FilesDir: files})
	if err != nil {
		t.Fatalf("run layer: %v", err)
	}
	wantEnv := map[string]string{"TALLY_SCOPE": string(extensionScope), "TALLY_WORK": "tally-w1", "TALLY_EXECUTION": "tally-e1", "TALLY_BINDING": "shell",
		"TALLY_CONNECTION": "prod", "TALLY_LABEL": "ci", "TALLY_FILE": filepath.Join(files, "tally.json")}
	if !reflect.DeepEqual(layer.Env, wantEnv) {
		t.Fatalf("env %v, want %v", layer.Env, wantEnv)
	}
	if got := layer.Files["tally.json"]; len(layer.Files) != 1 || !strings.Contains(got, `"execution":"tally-e1"`) || !strings.Contains(got, `"label":"ci"`) {
		t.Fatalf("files %v", layer.Files)
	}
	// A run with no files directory gets the variables alone, and a scope
	// with no tally entry nothing.
	layer, err = r.RunLayer(ctx, extension.RunEnvironmentRequest{Owner: owner})
	if err != nil || layer.Files != nil || layer.Env["TALLY_FILE"] != "" || layer.Env["TALLY_WORK"] != "tally-w1" {
		t.Fatalf("run layer without a files directory: %+v %v", layer, err)
	}
	owner.ScopeID = "other-scope"
	if layer, err = r.RunLayer(ctx, extension.RunEnvironmentRequest{Owner: owner, FilesDir: files}); err != nil || layer.Env != nil || layer.Files != nil {
		t.Fatalf("run layer for a scope without an entry: %+v %v", layer, err)
	}
}

// The negative control: the sloppy mode's run file under a path fails
// the run, and its capture with the scope among the properties is
// refused, each by the host's own check.
func TestTSTallySloppyRefused(t *testing.T) {
	r, captured := tallyRemote(t, "sloppy")
	owner := extension.ResourceOwner{ScopeID: extensionScope, WorkID: "tally-w1", ExecutionID: "tally-e1"}
	if _, err := r.RunLayer(context.Background(), extension.RunEnvironmentRequest{Owner: owner, FilesDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "not a plain file name") {
		t.Fatalf("the sloppy run layer: %v, want it refused", err)
	}
	if _, err := tallyCall(t, r, "tally.mark", map[string]any{"name": "release_cut"}); !errors.Is(err, extension.ErrInvalid) {
		t.Fatalf("the sloppy capture: %v, want it refused as invalid", err)
	}
	if got := captured(); len(got) != 0 {
		t.Fatalf("captured %+v", got)
	}
}
