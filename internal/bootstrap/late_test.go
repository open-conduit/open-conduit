package bootstrap

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// TestALateEventIsLoggedWithItsWorkAndWhy: an operator can see from the log
// which Event was late, for which Work, and what it waited for (#1361).
func TestALateEventIsLoggedWithItsWorkAndWhy(t *testing.T) {
	late := runtime.IngressLate{Name: "github/a", Source: extension.Source{ScopeID: "a"}, EventID: "e1", EventType: "github.checks.passed", DeliveryID: "pr/1/checks@v", WorkID: "work/w", After: 9 * time.Second, Held: 4 * time.Second, Read: 2 * time.Second, Stored: 3 * time.Second}
	found := late
	found.Scan, found.Held, found.Read, found.Stored = true, 0, 0, 0
	for _, tc := range []struct {
		late runtime.IngressLate
		want string
	}{
		{late, `level=WARN msg="an event was slow to be accepted" event=e1 type=github.checks.passed work=work/w source=github/a scope=a delivery=pr/1/checks@v after=9s waited_its_turn=4s extension_read_it=2s database_write=3s`},
		{found, `level=INFO msg="a scan found an event that no delivery had brought" event=e1 type=github.checks.passed work=work/w source=github/a scope=a delivery=pr/1/checks@v after=9s`},
	} {
		var out bytes.Buffer
		(&daemon{log: slog.New(slog.NewTextHandler(&out, nil))}).sourceLate(tc.late)
		if got := strings.TrimSpace(out.String()); !strings.HasSuffix(got, tc.want) {
			t.Errorf("logged %s\nwant   %s", got, tc.want)
		}
	}
}
