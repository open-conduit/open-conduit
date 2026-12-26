package codex_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// Whoever asked for the Work gets the turn's result: the status's, or an
// unstructured turn's last message. A route's Work has nobody to hand an
// unstructured turn's to.
func TestResultGoesToWhoeverAsked(t *testing.T) {
	const answers = `echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"state\":\"finished\",\"summary\":\"answered\",\"handoff\":\"\",\"report\":\"\",\"result\":\" The answer. \"}"}}'
printf '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}\n'
exit 0
`
	for _, c := range []struct {
		name          string
		parent        domain.ID
		route         string
		structured    bool
		want, summary string
	}{
		{"by hand", "", "", true, `"The answer."`, "answered"},
		{"by an agent", "work/parent", "", true, `"The answer."`, "answered"},
		{"by hand, unstructured", "", "", false, `"done"`, "done"},
		{"by an agent, unstructured", "work/parent", "", false, `"done"`, "done"},
		{"by a route, unstructured", "", "issues", false, "", "done"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if c.structured {
				if err := os.WriteFile(filepath.Join(f.fake, "tidy"), []byte(answers), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r := request("work-asked", "exec-asked", f.config(map[string]any{"structured": c.structured}, nil))
			r.Work.ParentID, r.Work.Route = c.parent, c.route
			res := run(t, f.executor(), r)
			// What the core and the views read is domain.TurnOf's.
			turn, _ := domain.TurnOf(&res.Outcome)
			if res.Outcome.Kind != domain.OutcomeCompleted || res.Outcome.Summary != c.summary || string(turn.Result) != c.want {
				t.Errorf("%+v, result %s, want %s", res.Outcome, turn.Result, c.want)
			}
		})
	}
}
