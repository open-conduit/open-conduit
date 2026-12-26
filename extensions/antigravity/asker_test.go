package antigravity_test

import (
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// TestResultGoesToWhoeverAsked: whoever asked for the Work gets the turn's
// result, the status's or an unstructured turn's last message, from a resumed
// turn as from the first. A route's Work isn't asked for one.
func TestResultGoesToWhoeverAsked(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		parent     domain.ID
		route      string
		structured bool
		want       string
	}{
		{"by hand", "", "", true, `"The answer."`},
		{"by an agent", "work/parent", "", true, `"The answer."`},
		{"by a route", "", "issues", true, ""},
		{"by hand, unstructured", "", "", false, `"done"`},
		{"by an agent, unstructured", "work/parent", "", false, `"done"`},
		{"by a route, unstructured", "", "issues", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			e := f.executor()
			for i, execution := range []string{"exec-1", "exec-2"} {
				r := request("work-asked", execution, f.config(map[string]any{"structured": c.structured}, map[string]string{"FAKE_RESULT": " The answer. "}))
				r.Work.ParentID, r.Work.Route = c.parent, c.route
				res := run(t, e, r)
				if resumed := resumes(f.read([]string{"call-1", "call-2"}[i])) != ""; resumed != (i == 1) {
					t.Fatalf("%s resumed a conversation: %v", execution, resumed)
				}
				// What the core and the views read is domain.TurnOf's.
				turn, _ := domain.TurnOf(&res.Outcome)
				if res.Outcome.Kind == domain.OutcomeFailed || string(turn.Result) != c.want {
					t.Errorf("%s: %+v, result %s, want %s", execution, res.Outcome, turn.Result, c.want)
				}
			}
		})
	}
}
