package bootstrap

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/protocol"
)

// TestALateEventIsLoggedWithItsWorkAndWhy: an operator can see from the log
// which Event was late, for which Work, and what it waited for (#1361).
func TestALateEventIsLoggedWithItsWorkAndWhy(t *testing.T) {
	late := runtime.IngressLate{Name: "github/a", Source: extension.Source{ScopeID: "a"}, EventID: "e1", EventType: "github.checks.passed", DeliveryID: "pr/1/checks@v", WorkID: "work/w", After: 9 * time.Second, Held: 4 * time.Second, Read: 2 * time.Second, Stored: 3 * time.Second}
	found := late
	found.Scan, found.Held, found.Read, found.Stored = true, 0, 0, 0
	changed := found
	changed.Known = true
	for _, tc := range []struct {
		late runtime.IngressLate
		want string
	}{
		{late, `level=WARN msg="an event was slow to be accepted" event=e1 type=github.checks.passed work=work/w source=github/a scope=a delivery=pr/1/checks@v after=9s waited_its_turn=4s extension_read_it=2s database_write=3s`},
		{found, `level=INFO msg="a scan found an event that no delivery had brought" event=e1 type=github.checks.passed work=work/w source=github/a scope=a delivery=pr/1/checks@v after=9s item=new`},
		{changed, `level=INFO msg="a scan found an event that no delivery had brought" event=e1 type=github.checks.passed work=work/w source=github/a scope=a delivery=pr/1/checks@v after=9s item=changed`},
	} {
		var out bytes.Buffer
		(&daemon{log: slog.New(slog.NewTextHandler(&out, nil))}).sourceLate(tc.late)
		if got := strings.TrimSpace(out.String()); !strings.HasSuffix(got, tc.want) {
			t.Errorf("logged %s\nwant   %s", got, tc.want)
		}
	}
}

// TestAFailedRouteIsLoggedWithItsWorkAndWhy: an Event a route failed on waits
// to be asked about again, and the warning says which route, for which Work
// and why. It gave only a code (#1361).
func TestAFailedRouteIsLoggedWithItsWorkAndWhy(t *testing.T) {
	refuse := false
	f := runtimetest.RoutingFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if refuse {
			return extension.RouteDecision{}, protocol.Errorf(protocol.CodeOverloaded, "too many requests in flight")
		}
		return runtimetest.Decision(in)
	}), "queue"))
	var out bytes.Buffer
	d := &daemon{now: f.Clock.Now, log: slog.New(slog.NewTextHandler(&out, nil)), reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	c := &components{router: f.Driver.(*runtimetest.RoutingDriver).Router}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "w"}
	runtimetest.RequireAccept(t, f, "first", &key)
	d.routeEvent(t.Context(), c, "first")
	if out.Len() != 0 {
		t.Fatalf("control: a routed event was logged: %s", &out)
	}
	refuse = true
	runtimetest.RequireAccept(t, f, "refused", &key)
	d.routeEvent(t.Context(), c, "refused")
	d.routeEvent(t.Context(), c, "refused") // not due yet, so not logged again
	want := `level=WARN msg="runtime diagnostic" kind=route id=refused code=route_handler_failed cause="route default, for work/w: protocol: overloaded: too many requests in flight"`
	if got := strings.TrimSpace(out.String()); !strings.HasSuffix(got, want) || strings.Count(got, "\n") != 0 {
		t.Errorf("logged %s\nwant   %s", got, want)
	}
}
