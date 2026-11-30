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
	"github.com/open-conduit/open-conduit/protocol"
)

// windowBinary is the packaged TypeScript example window
// (protocol/examples/window), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_WINDOW names (`make ts-hooks-check`). It needs Node, so
// the tests skip without it.
func windowBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_WINDOW")
	if dir == "" {
		t.Skip("run with make ts-hooks-check")
	}
	return filepath.Join(dir, "window-extension")
}

// windowArmer records the timers the package arms through timer.arm, as
// the host's timers would take them.
type windowArmer struct {
	mu    sync.Mutex
	armed []windowArmed
}

type windowArmed struct {
	scope domain.ID
	timer domain.Timer
	kind  string
	spec  json.RawMessage
}

func (a *windowArmer) ArmRecurrence(_ context.Context, scope domain.ID, t domain.Timer, _ domain.Revision, kind string, spec []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.armed = append(a.armed, windowArmed{scope, t, kind, append(json.RawMessage(nil), spec...)})
	return nil
}

func (a *windowArmer) Cancel(context.Context, domain.ID, domain.Revision) error { return nil }

type windowSettled struct {
	owner string
	work  domain.ID
	admit bool
	key   string
}

// windowEnv is the package under a real host: the windows it is
// configured with, which a test may change before reconfiguring it, and
// what it armed and settled.
type windowEnv struct {
	r       *extproc.Remote
	armer   *windowArmer
	mu      sync.Mutex
	windows map[string]string
	settled []windowSettled
}

// windowRemote starts the package in mode under a real host, configured
// in extensionScope with an always window (open every hour of every day,
// guarding deploy.run and binding staging) and a never window (a change
// freeze, guarding github.pr.merge and binding prod), so nothing it
// answers depends on the time it runs at.
func windowRemote(t *testing.T, mode ...string) *windowEnv {
	t.Helper()
	bin := windowBinary(t)
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	w := &windowEnv{armer: &windowArmer{}, windows: map[string]string{
		"always": `{"days":[0,1,2,3,4,5,6],"start":0,"hours":24,"guard":["deploy.run"],"bindings":["staging"]}`,
		"never":  `{"days":[],"start":0,"hours":1,"guard":["github.pr.merge"],"bindings":["prod"]}`,
	}}
	e := newExtEnv(t)
	deps := e.deps()
	deps.Timers = w.armer
	deps.SettleHold = func(_ context.Context, owner string, work domain.ID, admit bool, _, key string) (domain.ID, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.settled = append(w.settled, windowSettled{owner, work, admit, key})
		return domain.ID("settled/" + string(work)), nil
	}
	o := e.options(m.Name)
	o.Configure = func() protocol.ConfigureParams {
		w.mu.Lock()
		defer w.mu.Unlock()
		p := protocol.ConfigureParams{Generation: "generation-1"}
		for _, name := range []string{"always", "never"} {
			if c, ok := w.windows[name]; ok {
				p.Entries = append(p.Entries, protocol.ConfigEntry{ScopeID: string(extensionScope), Type: "window", Name: name, Config: json.RawMessage(c)})
			}
		}
		return p
	}
	w.r = e.load(e.install(m, bin), deps, o)
	return w
}

// windowCall calls one of the package's handler operations as execution
// in extensionScope, as the toolbelt does.
func windowCall(t *testing.T, r *extproc.Remote, execution, name string, input any) (json.RawMessage, error) {
	t.Helper()
	for _, op := range r.Registration().Operations {
		if op.Name != name {
			continue
		}
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		a := extension.Authority{ScopeID: extensionScope, WorkID: "window-w1", ExecutionID: domain.ID(execution), ExpiresAt: time.Now().Add(time.Hour)}
		if op.Wait != nil {
			plan, err := op.Wait(context.Background(), a, domain.Payload{Schema: name + ".request.v1", Data: raw})
			if err != nil {
				return nil, err
			}
			out, _ := json.Marshal(plan)
			return out, nil
		}
		out, err := op.Handler(context.Background(), a, domain.Payload{Schema: name + ".request.v1", Data: raw})
		return out.Data, err
	}
	t.Fatalf("window declares no operation %s", name)
	return nil, nil
}

// The TypeScript recurrence, dependency filter, operation and start gates,
// target resolver, segment end and rendering, served by the SDK in their
// own process, as the host's adapters reach them.
func TestTSWindow(t *testing.T) {
	w := windowRemote(t)
	r := w.r
	ctx := context.Background()

	// window-arm arms the always window's timer through the host's
	// timer.arm (the never window has no slot to arm).
	if _, err := r.RunTask(ctx, "window-arm"); err != nil {
		t.Fatalf("window-arm: %v", err)
	}
	w.armer.mu.Lock()
	armed := append([]windowArmed(nil), w.armer.armed...)
	w.armer.mu.Unlock()
	if len(armed) != 1 || armed[0].scope != extensionScope || armed[0].kind != "window.weekly" || armed[0].timer.ID != domain.ID("window/"+string(extensionScope)+"/always") {
		t.Fatalf("armed %+v", armed)
	}
	// Its recurrence, inside the firing transaction: the occurrence of the
	// slot that fired, and the next slot a day on.
	fired := armed[0].timer
	occ, next, err := r.Recurrence("window.weekly")(armed[0].spec, fired, fired.FireAt)
	if err != nil || occ == nil || next == nil {
		t.Fatalf("recurrence: %+v %+v %v", occ, next, err)
	}
	if occ.Type != "window.opened" || occ.Source != "window" || occ.CorrelationKey == nil || occ.CorrelationKey.ExternalID != string(extensionScope)+"/always" {
		t.Fatalf("occurrence %+v", occ)
	}
	if next.ID != fired.ID || !next.FireAt.Equal(fired.FireAt.Add(24*time.Hour)) || next.Event.ID == fired.Event.ID {
		t.Fatalf("next %+v after %+v", next, fired)
	}

	// window.wait on the never window, on Mondays only: its dependency's
	// filter is the package's to decide.
	out, err := windowCall(t, r, "window-e1", "window.wait", map[string]any{"window": "never", "days": []int{1}})
	if err != nil {
		t.Fatalf("window.wait: %v", err)
	}
	var plan extension.WaitPlan
	if err := json.Unmarshal(out, &plan); err != nil || len(plan.Dependencies) != 1 {
		t.Fatalf("wait plan %s %v", out, err)
	}
	dep := plan.Dependencies[0]
	filter := r.Registration().DependencyFilter
	if filter == nil {
		t.Fatal("window declares a dependency filter")
	}
	opened := func(at string) domain.Event {
		return domain.Event{Type: "window.opened", Source: "window", Data: domain.Payload{Schema: "window.opened.v1", Data: json.RawMessage(`{"window":"never","at":"` + at + `","hours":1}`)}}
	}
	if ok, err := filter(dep.Filter, opened("2026-10-26T09:00:00.000Z")); err != nil || !ok {
		t.Fatalf("a Monday opening: %v %v", ok, err)
	}
	if ok, err := filter(dep.Filter, opened("2026-10-27T09:00:00.000Z")); err != nil || ok {
		t.Fatalf("a Tuesday opening: %v %v", ok, err)
	}

	// The operation gate parks a call the never window guards, and lets
	// one the always window guards through.
	gate := r.Registration().Gate
	if gate == nil {
		t.Fatal("window has the operation.gate permission")
	}
	a := extension.Authority{ScopeID: extensionScope, WorkID: "window-w1", ExecutionID: "window-e1", ExpiresAt: time.Now().Add(time.Hour)}
	parked, err := gate(ctx, a, extension.GateCall{Operation: "github.pr.merge", Owner: "github"})
	if err != nil || parked == nil || parked.Output.Schema != "window.gated.v1" || len(parked.Dependencies) != 1 {
		t.Fatalf("gate on a shut window: %+v %v", parked, err)
	}
	if through, err := gate(ctx, a, extension.GateCall{Operation: "deploy.run", Owner: "deploy"}); err != nil || through != nil {
		t.Fatalf("gate on an open window: %+v %v", through, err)
	}

	// The start gate holds Work bound to prod while the never window is
	// shut; window-release settles nothing until the window is removed,
	// then admits it through the host's work.settle_hold.
	start := r.Registration().StartGate
	if start == nil {
		t.Fatal("window has the work.start_gate permission")
	}
	work := domain.Work{ID: "window-w2", Kind: "deploy.job", ScopeID: extensionScope, State: domain.WorkReady, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if hold, err := start(ctx, extension.StartCall{Work: work, Binding: "staging", Event: opened("2026-10-26T09:00:00.000Z")}); err != nil || hold != nil {
		t.Fatalf("start on staging: %+v %v", hold, err)
	}
	hold, err := start(ctx, extension.StartCall{Work: work, Binding: "prod", Event: opened("2026-10-26T09:00:00.000Z")})
	if err != nil || hold == nil || hold.Reason != "waiting for the never change window to open" {
		t.Fatalf("start on prod: %+v %v", hold, err)
	}
	if _, err := r.RunTask(ctx, "window-release"); err != nil {
		t.Fatalf("window-release: %v", err)
	}
	if len(w.settled) != 0 {
		t.Fatalf("settled %+v while the window is shut", w.settled)
	}
	w.mu.Lock()
	delete(w.windows, "never")
	w.mu.Unlock()
	if err := r.Process().Reconfigure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunTask(ctx, "window-release"); err != nil {
		t.Fatalf("window-release: %v", err)
	}
	if want := []windowSettled{{"window", "window-w2", true, "release/window-w2"}}; !reflect.DeepEqual(w.settled, want) {
		t.Fatalf("settled %+v, want %+v", w.settled, want)
	}

	// The always window resolves as a wait target in the package's scope,
	// and not in another.
	key, types, ok := r.Target("window")(ctx, extensionScope, "always")
	if !ok || key.Source != "window" || key.ExternalID != string(extensionScope)+"/always" || !reflect.DeepEqual(types, []string{"window.opened"}) {
		t.Fatalf("target: %+v %v %v", key, types, ok)
	}
	if _, _, ok := r.Target("window")(ctx, "other-scope", "always"); ok {
		t.Fatal("a target resolved in a scope the package isn't configured for")
	}

	// A pass issued while the always window is open is revoked when the
	// execution's segment ends.
	if out, err := windowCall(t, r, "window-e1", "window.pass", map[string]any{"window": "always"}); err != nil || string(out) != `{"pass":"window-e1/always"}` {
		t.Fatalf("window.pass: %s %v", out, err)
	}
	passes := func() string {
		out, err := windowCall(t, r, "window-e1", "window.status", map[string]any{})
		if err != nil {
			t.Fatalf("window.status: %v", err)
		}
		var s struct {
			Passes []string `json:"passes"`
		}
		if err := json.Unmarshal(out, &s); err != nil {
			t.Fatal(err)
		}
		return strings.Join(s.Passes, ",")
	}
	if got := passes(); got != "always" {
		t.Fatalf("passes %q", got)
	}
	// As the host's SegmentEnded sends it, awaited here rather than on its own goroutine.
	if err := r.Process().Call(ctx, "segment.ended", protocol.SegmentEndedParams{ExecutionID: "window-e1"}, nil); err != nil {
		t.Fatalf("segment.ended: %v", err)
	}
	if got := passes(); got != "" {
		t.Fatalf("passes %q after the segment ended", got)
	}

	text, ok := r.Render(ctx, opened("2026-10-26T09:00:00.000Z"))
	if !ok || text != "The never change window opened at 2026-10-26T09:00:00.000Z, for 1 hour(s)." {
		t.Fatalf("render: %q %v", text, ok)
	}
}

// The negative control: the sloppy mode's occurrence from another source
// is refused, failing the firing, and its target of another extension's
// Event type is never claimed, each by the host's own check.
func TestTSWindowSloppyRefused(t *testing.T) {
	w := windowRemote(t, "sloppy")
	ctx := context.Background()
	if _, err := w.r.RunTask(ctx, "window-arm"); err != nil {
		t.Fatalf("window-arm: %v", err)
	}
	if len(w.armer.armed) != 1 {
		t.Fatalf("armed %+v", w.armer.armed)
	}
	armed := w.armer.armed[0]
	if _, _, err := w.r.Recurrence("window.weekly")(armed.spec, armed.timer, armed.timer.FireAt); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("the sloppy occurrence: %v, want it refused as unauthorized", err)
	}
	if _, _, ok := w.r.Target("window")(ctx, extensionScope, "always"); ok {
		t.Fatal("the sloppy target of another extension's type was claimed")
	}
}
