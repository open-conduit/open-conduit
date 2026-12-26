package bootstrap

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/management"
)

// TestUnexplainedErrorIsLogged: the error behind a bare 503 is in the log
// under the request ID the caller was given, without a secret a run was
// served that it quotes.
func TestUnexplainedErrorIsLogged(t *testing.T) {
	var out strings.Builder
	d := &daemon{log: slog.New(slog.NewTextHandler(&out, nil))}
	d.served.Add("w-1", "x-1", []string{"hunter2"})
	d.unexplained(management.Unexplained{RequestID: "req_1", Route: "POST /v1/toolbelt/call", Operation: "tracker.view", Execution: "x-1", Err: errors.New("GET /items?key=hunter2: connection reset")})
	got := out.String()
	for _, want := range []string{"level=WARN", "request_id=req_1", `route="POST /v1/toolbelt/call"`, "operation=tracker.view", "execution=x-1", "connection reset"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	if strings.Contains(got, "hunter2") || strings.Count(got, "\n") != 1 {
		t.Errorf("logged %s", got)
	}
	out.Reset()
	d.unexplained(management.Unexplained{RequestID: "req_2", Route: "GET /v1/scopes", Err: errors.New("disk I/O error")})
	if got := out.String(); strings.Contains(got, "operation=") || strings.Contains(got, "execution=") || strings.Contains(got, "reason_in=") {
		t.Errorf("an operator's request logged as a run's, or as an extension's failure: %s", got)
	}
	out.Reset()
	d.unexplained(management.Unexplained{RequestID: "req_3", Route: "POST /v1/toolbelt/call", Err: fmt.Errorf("asking: %w", &extproc.KeptError{Extension: "tracker", Log: "/state/logs/extensions/tracker.log", Err: errors.New("internal error")})})
	if got := out.String(); !strings.Contains(got, "reason_in=/state/logs/extensions/tracker.log") {
		t.Errorf("the log that has the reason isn't named: %s", got)
	}
}
