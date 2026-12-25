package extproc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
)

// The stand-in of a package that isn't running declares what its manifest
// does and answers nothing for it: a route is no verdict on its Event, a
// dependency's filter is asked again, a timer stays due, and a gate refuses.
// It refuses at once, rather than when the caller's time runs out.
func TestNotRunningDeclaresAndAnswersNothing(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{1}, Name: "acme", Version: "1", Command: []string{"./acme"}, Permissions: []string{protocol.PermissionOperationGate},
		Provides: protocol.Provides{
			Schemas:          []protocol.SchemaDecl{{Name: "acme.item", Versions: []int{1}}},
			Routes:           []protocol.RouteDecl{{Handler: "acme"}},
			Recurrences:      []string{"acme.daily"},
			Operations:       []protocol.OperationDecl{{Name: "acme.ping", Kind: protocol.OperationHandler}, {Name: "acme.wait", Kind: protocol.OperationWait}},
			DependencyFilter: true, OperationGate: true,
		}}
	r, err := NotRunning(Found{Manifest: m}, Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"ops"} }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	if r.Process().Running() {
		t.Error("the stand-in says it is running")
	}
	event := func(schema string) extension.RouteInput {
		return extension.RouteInput{Event: domain.AcceptedEvent{Event: domain.Event{ID: "e", Data: domain.Payload{Schema: schema}}}}
	}
	if _, err := r.RouteHandler("acme").Match(ctx, event("other.v1")); !errors.Is(err, runtime.ErrHandlerNotRunning) || !errors.Is(err, ErrNotRunning) {
		t.Errorf("route: %v", err)
	}
	// What the host answers for a running package, it answers for this one:
	// an Event the package can't read passes on to the next route.
	if d, err := r.RouteHandler("acme").Match(ctx, event("acme.item.v9")); err != nil || d.Match {
		t.Errorf("route of an event the package can't read: %+v %v", d, err)
	}

	reg := r.Registration()
	if ok, err := reg.DependencyFilter(domain.Payload{}, domain.Event{}); ok || err == nil || errors.Is(err, extension.ErrFilterFailed) {
		t.Errorf("filter: %v %v, want no answer", ok, err)
	}
	if plan, err := reg.Gate(ctx, extension.Authority{ScopeID: "ops"}, extension.GateCall{Operation: "other.op"}); plan != nil || err == nil {
		t.Errorf("gate let the call through: %+v %v", plan, err)
	}
	var refused *extension.OperationError
	if _, err := reg.Operations[0].Handler(ctx, extension.Authority{ScopeID: "ops"}, domain.Payload{}); !errors.As(err, &refused) || refused.Code != "extension_not_running" {
		t.Errorf("operation: %v", err)
	}
	if occ, next, err := r.Recurrence("acme.daily")(nil, domain.Timer{}, time.Now()); err == nil || occ != nil || next != nil {
		t.Errorf("recurrence: %+v %+v %v", occ, next, err)
	}
	if ctx.Err() != nil {
		t.Error("a call waited for a process that isn't coming")
	}
	if err := r.Process().Close(); err != nil {
		t.Error(err)
	}
}
