package extproc

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/storage"
)

// callStore answers the reads the state methods make, and takes the Events
// and records an accepted Event writes.
type callStore struct {
	works  []domain.Work
	xs     []domain.Execution
	waits  []domain.Wait
	events []domain.AcceptedEvent
	kv     map[string][]byte
}

func (s *callStore) accept(e domain.Event, scope, routed domain.ID) domain.AcceptedEvent {
	a := domain.AcceptedEvent{Event: e, Sequence: uint64(len(s.events) + 1), ScopeID: scope, RoutedWorkID: routed, Routed: routed != ""}
	s.events = append(s.events, a)
	return a
}

func (s *callStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	return fn(callTx{s: s})
}

type callTx struct {
	storage.Tx
	s *callStore
}

// where is the records that match, and one is the only one, or not found.
func where[T any](all []T, match func(T) bool) []T {
	return slices.DeleteFunc(slices.Clone(all), func(v T) bool { return !match(v) })
}

func one[T any](all []T, match func(T) bool) (T, error) {
	if i := slices.IndexFunc(all, match); i >= 0 {
		return all[i], nil
	}
	var none T
	return none, storage.ErrNotFound
}

func (t callTx) Work(id domain.ID) (domain.Work, error) {
	return one(t.s.works, func(w domain.Work) bool { return w.ID == id })
}
func (t callTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	page, _ := storage.SelectWorks(t.s.works, q)
	return page, nil
}
func (t callTx) Scope(id domain.ID) (domain.Scope, error) { return domain.Scope{ID: id}, nil }
func (t callTx) Execution(id domain.ID) (domain.Execution, error) {
	return one(t.s.xs, func(x domain.Execution) bool { return x.ID == id })
}
func (t callTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	return where(t.s.xs, func(x domain.Execution) bool { return x.WorkID == work }), nil
}
func (t callTx) ListWaits(work domain.ID) ([]domain.Wait, error) {
	return where(t.s.waits, func(w domain.Wait) bool { return w.WorkID == work }), nil
}
func (t callTx) Event(id domain.ID) (domain.AcceptedEvent, error) {
	return one(t.s.events, func(a domain.AcceptedEvent) bool { return a.Event.ID == id })
}
func (t callTx) EventByDelivery(source, delivery string) (domain.AcceptedEvent, error) {
	return one(t.s.events, func(a domain.AcceptedEvent) bool { return a.Event.Source == source && a.Event.DeliveryID == delivery })
}
func (t callTx) WorkEvents(work domain.ID, after uint64, _ int) ([]domain.AcceptedEvent, error) {
	return where(t.s.events, func(a domain.AcceptedEvent) bool {
		return a.Sequence > after && (a.RoutedWorkID == work || a.Event.WorkID == work)
	}), nil
}
func (t callTx) ScopeEvents(scopes []domain.ID, after uint64, _ int) ([]domain.AcceptedEvent, error) {
	return where(t.s.events, func(a domain.AcceptedEvent) bool { return a.Sequence > after && slices.Contains(scopes, a.ScopeID) }), nil
}
func (t callTx) UnroutedInput(target storage.InputTarget, _, _ uint64) ([]domain.AcceptedEvent, error) {
	return where(t.s.events, func(a domain.AcceptedEvent) bool { return !a.Routed && a.Event.WorkID == target.Work }), nil
}
func (t callTx) AcceptEvent(e domain.Event) (domain.AcceptedEvent, bool, error) {
	if a, err := t.EventByDelivery(e.Source, e.DeliveryID); err == nil {
		return a, false, nil
	}
	return t.s.accept(e, "", ""), true, nil
}
func (t callTx) SetEventScope(id, scope domain.ID) error {
	for i := range t.s.events {
		if t.s.events[i].Event.ID == id {
			t.s.events[i].ScopeID = scope
		}
	}
	return nil
}
func (t callTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.s.kv[ns+"\x00"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}
func (t callTx) Put(ns, key string, v []byte) error { t.s.kv[ns+"\x00"+key] = v; return nil }
func (t callTx) List(ns, prefix string) ([]storage.Entry, error) {
	var out []storage.Entry
	for k, v := range t.s.kv {
		if key, ok := strings.CutPrefix(k, ns+"\x00"); ok && strings.HasPrefix(key, prefix) {
			out = append(out, storage.Entry{Key: key, Value: v})
		}
	}
	return out, nil
}

type armAll struct{}

func (armAll) ArmRecurrence(context.Context, domain.ID, domain.Timer, domain.Revision, string, []byte) error {
	return nil
}
func (armAll) Cancel(context.Context, domain.ID, domain.Revision) error { return nil }

// hostAsk is one request the extension makes of the host.
type hostAsk struct {
	name, method string
	params       any
}

// callFixture is a host for the package "tracker", which offers an operation
// of each kind and both gates, over a store with two Works in the scope
// "alarms": the caller and its sibling. The package's process is an
// in-memory connection that runs during while it serves an operation.
type callFixture struct {
	t      *testing.T
	s      *Service
	r      *Remote
	ext    *jsonrpc.Conn
	during func()
	gated  int
}

func newCallFixture(t *testing.T, scopes ...domain.ID) *callFixture {
	t.Helper()
	now := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	db := &callStore{kv: map[string][]byte{}}
	for _, w := range []domain.ID{"caller", "sibling"} {
		db.works = append(db.works, domain.Work{ID: w, ScopeID: "alarms", Kind: "alarm.work", State: domain.WorkReady})
		db.xs = append(db.xs, domain.Execution{ID: "x-" + w, WorkID: w, Attempt: 1, State: domain.ExecutionPending, ExecutorBinding: "file", TriggerID: "e-" + w})
		db.waits = append(db.waits, domain.Wait{ID: "wait-" + w, WorkID: w, ExecutionID: "x-" + w, State: domain.WaitActive})
		// The Event that started the Work, and one no attempt has read.
		db.accept(domain.Event{ID: "e-" + w, Type: "alarm.fired", Source: "alarm", DeliveryID: "e-" + string(w), OccurredAt: now, ReceivedAt: now}, "alarms", w)
		db.accept(domain.Event{ID: "next-" + w, Type: "alarm.fired", Source: "alarm", DeliveryID: "next-" + string(w), WorkID: w, OccurredAt: now, ReceivedAt: now}, "alarms", "")
	}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "tracker", Version: "1.0.0", Command: []string{"./tracker"},
		Permissions: []string{protocol.PermissionActionSubmit, protocol.PermissionTelemetryCapture, protocol.PermissionOperationGate, protocol.PermissionStartGate},
		Provides: protocol.Provides{Families: []protocol.Family{{Type: "tracker.opened", ReDerivable: true}}, Recurrences: []string{"tracker.daily"}, WorkErased: true, OperationGate: true, StartGate: true,
			Operations: []protocol.OperationDecl{{Name: "tracker.create", Kind: protocol.OperationHandler, Summary: "Open an issue."},
				{Name: "tracker.wait", Kind: protocol.OperationWait, Summary: "Wait for an issue."}, {Name: "tracker.note", Kind: protocol.OperationEmit, Summary: "Note something."}}}}
	f := &callFixture{t: t}
	var err error
	if f.s, err = NewService(m, Deps{Store: db, StartDelay: func(context.Context, domain.Work) (string, bool, error) { return "", false, nil }, Now: func() time.Time { return now }, Limits: runtime.CausalLimits{MaxDepth: 10, PerMinute: 100}, Scopes: func() []domain.ID { return scopes }, Timers: armAll{},
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{"token": "t"}, nil
		},
		Capture: func(context.Context, string, string, time.Time, map[string]any) error { return nil },
		Act: func(context.Context, string, extension.ActRequest) (extension.ActResult, error) {
			return extension.ActResult{}, nil
		},
		Actions:  func(context.Context, string, domain.ID, domain.ID) ([]extension.ActionOffer, error) { return nil, nil },
		Requests: func(context.Context, string, domain.ID, domain.ID) ([]extension.RequestOffer, error) { return nil, nil },
		WaitTarget: func(context.Context, domain.ID, string, string) (domain.CorrelationKey, []string, bool) {
			return domain.CorrelationKey{Source: "jobs", ExternalID: "nightly"}, nil, true
		},
		Authorize: func(string, domain.ID, domain.ID) error { return nil },
	}); err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, f.s.Handle, jsonrpc.Options{})
	f.ext = jsonrpc.NewConn(er, ew, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		switch method {
		case "operation.call", "operation.wait", "operation.emit", "work.erased":
			f.during()
		case "operation.gate", "work.admit":
			f.gated++
		}
		return struct{}{}, nil
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close(); _ = f.ext.Close() })
	f.r = &Remote{m: m, s: f.s, p: &Process{enabled: f.s.enabled, conn: host}}
	return f
}

// answered reports whether the host answered a request with something: not
// a refusal, and not an empty list.
func (f *callFixture) answered(a hostAsk) bool {
	f.t.Helper()
	var out json.RawMessage
	err := f.ext.Call(context.Background(), a.method, a.params, &out)
	switch protocol.ErrorCode(err) {
	case protocol.CodeUnauthorized, protocol.CodeNotFound:
		return false
	}
	if err != nil {
		f.t.Errorf("%s: %v", a.name, err)
	}
	return err == nil && string(out) != "[]"
}

func (f *callFixture) want(when string, answered bool, asks []hostAsk) {
	f.t.Helper()
	for _, a := range asks {
		if got := f.answered(a); got != answered {
			f.t.Errorf("%s, %s: answered %v, want %v", when, a.name, got, answered)
		}
	}
}

// workAsks are the lookups of one Work.
func workAsks(w string) []hostAsk {
	var out []hostAsk
	for _, method := range []string{"state.work", "state.executions", "state.waits", "state.pending", "state.retry", "state.hold", "state.start_delay", "state.work_events"} {
		out = append(out, hostAsk{method + " of " + w, method, protocol.StateParams{ID: w}})
	}
	return append(out, hostAsk{"its attempt, of " + w, "state.execution", protocol.StateParams{ID: "x-" + w}},
		hostAsk{"its trigger, of " + w, "state.event", protocol.StateParams{ID: "e-" + w}},
		hostAsk{"its unread Event, of " + w, "state.event", protocol.StateParams{ID: "next-" + w}},
		hostAsk{"its trigger by delivery, of " + w, "state.delivery", protocol.StateParams{Source: "alarm", DeliveryID: "e-" + w}})
}

// scopeAsks are the requests about the scope that an operation's call never
// needs.
func scopeAsks() []hostAsk {
	opened := func(delivery string) protocol.Event {
		return protocol.Event{Type: "tracker.opened", Source: "tracker", DeliveryID: delivery, WorkID: "caller"}
	}
	return []hostAsk{
		{"the scope's Works", "state.works", protocol.StateParams{ScopeID: "alarms"}},
		{"every Work", "state.works", protocol.StateParams{}},
		{"every Event", "state.events", protocol.StateParams{}},
		{"the scope's record", "state.scopes", protocol.StateParams{ID: "alarms"}},
		{"an Event derived from the call's trigger", "event.accept", protocol.EventAcceptParams{ScopeID: "alarms", Parent: "e-caller", Event: opened("derived")}},
		{"a root Event", "kv.commit", protocol.KVCommitParams{Emissions: []protocol.Emission{{ScopeID: "alarms", Event: opened("root")}}}},
		{"a timer", "timer.arm", protocol.TimerArmParams{ScopeID: "alarms", Kind: "tracker.daily", Spec: json.RawMessage(`{}`), Timer: protocol.Timer{ID: "t", Event: opened("timer")}}},
		{"an action on the calling Work", "action.submit", protocol.ActionSubmitParams{ScopeID: "alarms", WorkID: "caller", Action: "approve", Caller: "u", Key: "k"}},
		{"the calling Work's actions", "action.list", protocol.ActionListParams{ScopeID: "alarms", WorkID: "caller"}},
		{"the calling Work's requests", "request.list", protocol.RequestListParams{ScopeID: "alarms", WorkID: "caller"}},
		{"a wait target", "wait.target", protocol.WaitTargetParams{ScopeID: "alarms", Kind: "job", Name: "nightly"}},
		{"a secret", "secret.resolve", protocol.SecretResolveParams{ScopeID: "alarms", Names: []string{"token"}}},
		{"telemetry", "telemetry.capture", protocol.TelemetryEvent{ScopeID: "alarms", Name: "tracker.used"}},
	}
}

var authorizeAsk = []hostAsk{{"what the scope is authorized for", "scope.authorize", protocol.ScopeAuthorizeParams{Kind: "file", From: "alarms", To: "web"}}}

// A scope can grant one of a package's operations and have nothing else of
// the package's. The operation looks up the Work that calls it and asks what
// that Work's scope is authorized for, while it serves the call; the grant
// reaches nothing else in the scope, and ends with the call.
func TestCallReachesOnlyTheCallingWork(t *testing.T) {
	f := newCallFixture(t, "web")
	ctx := context.Background()
	authority := extension.Authority{ScopeID: "alarms", WorkID: "caller", ExecutionID: "x-caller", TriggerID: "e-caller"}
	granted := append(workAsks("caller"), authorizeAsk...)
	refused := append(workAsks("sibling"), scopeAsks()...)
	gates := func(when string) {
		t.Helper()
		reg := f.r.Registration()
		if _, err := reg.Gate(ctx, authority, extension.GateCall{Operation: "other.send", Owner: "other"}); err != nil {
			t.Error(err)
		}
		if _, err := reg.StartGate(ctx, extension.StartCall{Work: domain.Work{ID: "caller", ScopeID: "alarms"}}); err != nil {
			t.Error(err)
		}
		if f.gated != 0 {
			t.Errorf("%s, the package's gates were asked about the scope", when)
		}
	}
	served := 0
	f.during = func() {
		served++
		f.want("during the call", true, granted)
		f.want("during the call", false, refused)
		gates("during the call")
	}
	none := func(when string) {
		t.Helper()
		f.want(when, false, granted)
		f.want(when, false, refused)
		gates(when)
	}
	none("before a call")
	for _, op := range f.r.Registration().Operations {
		var err error
		switch {
		case op.Handler != nil:
			_, err = op.Handler(ctx, authority, domain.Payload{})
		case op.Wait != nil:
			_, err = op.Wait(ctx, authority, domain.Payload{})
		case op.Emit != nil:
			_, err = op.Emit(ctx, authority, domain.Payload{})
		}
		if err != nil {
			t.Fatalf("%s: %v", op.Name, err)
		}
		none("after " + op.Name)
	}
	if served != 3 {
		t.Fatalf("%d operations served, want 3", served)
	}

	// Two calls of one Work at once: the first to end leaves the other's.
	first, second := f.s.grantCall(authority), f.s.grantCall(authority)
	first()
	f.want("with one of two calls ended", true, granted)
	second()
	none("with both calls ended")
}

// A package told that a Work was erased looks up that Work wherever it is, and
// the package's own Events on the Work's keys, whichever Work has them: what it
// keeps may be from before its entry moved to another scope. It looks up
// nothing else there, and nothing once it has answered.
func TestAnErasureReachesTheWorkAndThePackagesEventsOnItsKeys(t *testing.T) {
	key, other := domain.CorrelationKey{Source: "tracker", ExternalID: "item/1"}, domain.CorrelationKey{Source: "tracker", ExternalID: "item/2"}
	for _, scopes := range [][]domain.ID{{"web"}, {"web", "alarms"}} {
		f := newCallFixture(t, scopes...)
		db := f.s.deps.Store.(*callStore)
		event := func(id, family string, k domain.CorrelationKey, work domain.ID) hostAsk {
			db.accept(domain.Event{ID: domain.ID(id), Type: family, Source: "tracker", DeliveryID: id, CorrelationKey: &k}, "alarms", work)
			return hostAsk{id, "state.delivery", protocol.StateParams{Source: "tracker", DeliveryID: id}}
		}
		granted := append(workAsks("caller"), event("nobody's, on its key", "tracker.opened", key, ""), event("its sibling's, on its key", "tracker.opened", key, "sibling"))
		refused := append(workAsks("sibling"), event("another package's, on its key", "alarm.fired", key, "sibling"), event("on another key", "tracker.opened", other, "sibling"))
		configured := len(scopes) > 1 // where the package may look up all of it at any time
		told := false
		f.during = func() {
			told = true
			f.want("while told", true, granted)
			f.want("while told", configured, refused)
		}
		f.want("before", configured, granted)
		if _, err := f.r.EraseWork(context.Background(), extension.WorkErasure{Work: "caller", Scope: "alarms", Keys: []domain.CorrelationKey{key}}); err != nil || !told {
			t.Fatal(told, err)
		}
		f.want("after", configured, granted)
	}
}

// The control for TestCallReachesOnlyTheCallingWork: in a scope that uses
// the package the host answers every one of those requests, so each refusal
// there is the scope's and not the fixture's.
func TestConfiguredScopeAnswersWhatACallMayNotAsk(t *testing.T) {
	f := newCallFixture(t, "web", "alarms")
	for _, asks := range [][]hostAsk{workAsks("caller"), workAsks("sibling"), scopeAsks(), authorizeAsk} {
		f.want("configured", true, asks)
	}
	if _, err := f.r.Registration().Gate(context.Background(), extension.Authority{ScopeID: "alarms", WorkID: "caller"}, extension.GateCall{Operation: "other.send", Owner: "other"}); err != nil || f.gated != 1 {
		t.Errorf("the gate was asked %d times: %v", f.gated, err)
	}
}
