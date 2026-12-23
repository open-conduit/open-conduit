package extproc

import (
	"context"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// An installed package's gate needs the operation.gate permission, and is
// asked only about calls in scopes the package is configured for.
func TestInstalledGateNeedsPermissionAndScope(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{1}, Name: "approvals", Version: "1", Command: []string{"./approvals"}, Provides: protocol.Provides{OperationGate: true}}
	s, err := NewService(m, Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"mine"} }})
	if err != nil {
		t.Fatal(err)
	}
	if g := (&Remote{m: m, s: s}).Registration().Gate; g != nil {
		t.Fatal("a package without the operation.gate permission got a gate")
	}
	if s.enabled["operation.gate"] {
		t.Fatal("operation.gate is enabled without its permission")
	}
	m.Permissions = []string{protocol.PermissionOperationGate}
	if s, err = NewService(m, Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"mine"} }}); err != nil {
		t.Fatal(err)
	}
	g := (&Remote{m: m, s: s}).Registration().Gate
	if g == nil || !s.enabled["operation.gate"] {
		t.Fatal("a package with the permission got no gate")
	}
	// A call in another scope never reaches the process (there is none
	// here: reaching it would panic).
	plan, err := g(context.Background(), extension.Authority{ScopeID: "theirs", WorkID: "w"}, extension.GateCall{Operation: "github.pr.create", Owner: "github"})
	if plan != nil || err != nil {
		t.Fatalf("a call outside the package's scopes was gated: %+v %v", plan, err)
	}
}

// An installed package's start gate needs the work.start_gate permission,
// which also enables settling its holds, and is asked only about Work in
// scopes the package is configured for.
func TestInstalledStartGateNeedsPermissionAndScope(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{1}, Name: "approvals", Version: "1", Command: []string{"./approvals"}, Provides: protocol.Provides{StartGate: true}}
	deps := Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"mine"} }}
	s, err := NewService(m, deps)
	if err != nil {
		t.Fatal(err)
	}
	if g := (&Remote{m: m, s: s}).Registration().StartGate; g != nil {
		t.Fatal("a package without the work.start_gate permission got a start gate")
	}
	if s.enabled["work.admit"] || s.enabled["work.settle_hold"] {
		t.Fatal("the start gate's methods are enabled without its permission")
	}
	m.Permissions = []string{protocol.PermissionStartGate}
	if s, err = NewService(m, deps); err != nil {
		t.Fatal(err)
	}
	g := (&Remote{m: m, s: s}).Registration().StartGate
	if g == nil || !s.enabled["work.admit"] || !s.enabled["work.settle_hold"] {
		t.Fatal("a package with the permission got no start gate")
	}
	hold, err := g(context.Background(), extension.StartCall{Work: domain.Work{ID: "w", ScopeID: "theirs"}})
	if hold != nil || err != nil {
		t.Fatalf("Work outside the package's scopes was gated: %+v %v", hold, err)
	}
}

// An installed package resolves wait targets only in scopes it is
// configured for: a target elsewhere never reaches the process.
func TestInstalledTargetsStayInScope(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{1}, Name: "jobs", Version: "1", Command: []string{"./jobs"}, Provides: protocol.Provides{Targets: []string{"job"}}}
	s, err := NewService(m, Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"mine"} }})
	if err != nil {
		t.Fatal(err)
	}
	// There is no process here: reaching it would panic.
	key, types, ok := (&Remote{m: m, s: s}).Target("job")(context.Background(), "theirs", "nightly")
	if ok || types != nil || key != (domain.CorrelationKey{}) {
		t.Fatalf("a target outside the package's scopes resolved: %+v %v %v", key, types, ok)
	}
}

// An installed package describes Events only of Work in scopes it is
// configured for: other Work never reaches the process.
func TestInstalledDescriptionsStayInScope(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{1}, Name: "jobs", Version: "1", Command: []string{"./jobs"}, Provides: protocol.Provides{DescribeEvents: true}}
	s, err := NewService(m, Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"mine"} }})
	if err != nil {
		t.Fatal(err)
	}
	// There is no process here: reaching it would panic.
	got, err := (&Remote{m: m, s: s}).DescribeEvents(context.Background(), domain.Work{ID: "w", ScopeID: "theirs"}, []domain.Event{{ID: "e", Type: "jobs.done"}})
	if len(got) != 0 || err != nil {
		t.Fatalf("Work outside the package's scopes was described: %+v %v", got, err)
	}
}
