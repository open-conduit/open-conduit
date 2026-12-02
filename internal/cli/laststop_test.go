package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// A waker tells the outcomes of `quiescence release` and `last-stop` apart
// by exit code and document alone: release exits 0 whenever the next start
// will run (released, or nothing to release) and non-zero only on a
// failure; last-stop prints a document whenever it read the store, and
// nothing on a failure.
func TestLastStopAndReleaseOutcomes(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	stop := &client.QuiescenceStopRecord{StoppedAt: now.Add(-time.Hour), Instance: "open-conduit/a"}
	unreachable := errors.New("connection refused")
	cases := []struct {
		name        string
		answer      LastStop
		err         error
		lastStop    int
		release     int
		wantNoState bool
	}{
		{name: "no state", answer: LastStop{NoState: true}, lastStop: 1, release: 0, wantNoState: true},
		{name: "no stop", answer: LastStop{}, lastStop: 1, release: 0},
		{name: "stopped", answer: LastStop{Stop: stop}, lastStop: 0, release: 0},
		{name: "started since", answer: LastStop{Stop: stop, StartedAfter: &now}, lastStop: 1, release: 0},
		{name: "unreachable", err: unreachable, lastStop: 1, release: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			answer := func(context.Context, StoreLocation) (LastStop, error) {
				r := c.answer
				r.Schema = "open-conduit.last-stop.v1"
				return r, c.err
			}
			fromDir := func(context.Context, string) (LastStop, error) { return answer(context.Background(), StoreLocation{}) }
			for _, action := range []string{"last-stop", "release"} {
				var out, errOut bytes.Buffer
				e := Env{Getenv: func(string) string { return "" }, Cwd: t.TempDir(),
					State: &StateOps{LastStop: fromDir, LastStopIn: answer, ReleaseStop: fromDir, ReleaseStopIn: answer}}
				code := RunOperator("test", "abc", []string{"quiescence", action, "--database-location", "/srv/conduit.db"}, e, &out, &errOut)
				want := c.lastStop
				if action == "release" {
					want = c.release
				}
				if code != want {
					t.Fatalf("%s exited %d, want %d: %s%s", action, code, want, out.String(), errOut.String())
				}
				if c.err != nil {
					if out.Len() != 0 || errOut.Len() == 0 {
						t.Fatalf("%s failure: stdout %q stderr %q", action, out.String(), errOut.String())
					}
					continue
				}
				var doc map[string]any
				if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
					t.Fatalf("%s printed no document: %q", action, out.String())
				}
				if _, ok := doc["stop"]; !ok {
					t.Fatalf("%s document has no stop: %v", action, doc)
				}
				if got := doc["no_state"] == true; got != c.wantNoState {
					t.Fatalf("%s no_state %v: %v", action, got, doc)
				}
			}
		})
	}
}
