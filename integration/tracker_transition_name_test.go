package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/jira"
	"github.com/open-conduit/open-conduit/extensions/jira/jiratest"
	"github.com/open-conduit/open-conduit/protocol"
)

// A Jira entry's transitions can name a transition, and an issue can be in the
// status that leads to before Open Conduit has moved it. Jira then offers no
// such transition, or offers it again when it starts from any status. Either
// way the issue is where the entry wants it.
func TestTrackerIssueAlreadyWhereANamedTransitionLeads(t *testing.T) {
	for _, global := range []bool{false, true} {
		var site *jiratest.Fake
		e := newTrackerEnv(t, func(t *testing.T, clock *ghClock) *trackerFake {
			var f *trackerFake
			f, site = jiraSite(t, clock, `{"namespace":"jira/acme/proj","scope":"proj","projects":["PROJ"],"webhook_secret":"hook",`+
				`"transitions":{"claimed":"Move to In Progress","review":"Move to In Review","finished":"Move to In Review"}}`)
			return f
		}, false)
		site.Global = global
		site.AddIssue("PROJ-9", "Nobody's", "To Do", "backlog")
		key := e.f.key1
		e.f.addIssue(key, "Header wobbles", e.f.open)
		e.f.move(key, "In Progress")
		e.sync()
		w, ok := e.workFor("issue/" + key)
		if !ok {
			t.Fatal("no Work")
		}
		e.turn(w, key, domain.WorkReady, "review", "In Progress", "In Review")
		if n := site.Calls["transition"]; n != 1 {
			t.Fatalf("global %v: %d moves, want only the one to In Review", global, n)
		}

		// Someone puts it back and then on again, so where it is isn't the
		// projector's doing when the Work completes.
		e.f.move(key, "To Do")
		e.f.move(key, "In Review")
		e.f.comment(key, "Ada", "looks good")
		e.sync()
		x := e.startAttempt(w.ID)
		e.finishAttempt(x, domain.WorkCompleted, &domain.TurnDeclaration{Status: "finished"})
		for range 3 {
			if res := e.converge(); len(res.Codes) > 0 {
				t.Fatalf("global %v: completed: %v", global, res.Codes)
			}
			e.clock.Add(e.f.settings.VerifyInterval + time.Second)
		}
		labels, status, _ := e.f.snapshot(key)
		if status != "In Review" || slices.Contains(labels, e.f.settings.Labels.Claimed) {
			t.Fatalf("global %v: completed in %s with %v, want it let go of in In Review", global, status, labels)
		}
	}
}

// A name that is neither a status nor a transition of the issue's workflow is
// said, with the issue and the setting to correct.
func TestTrackerSaysWhichTransitionLeadsNowhere(t *testing.T) {
	const entry = `{"namespace":"jira/acme/proj","scope":"proj","projects":["PROJ"],"webhook_secret":"hook","transitions":{"claimed":"In Progres"}}`
	var site *jiratest.Fake
	e := newTrackerEnv(t, func(t *testing.T, clock *ghClock) *trackerFake {
		var f *trackerFake
		f, site = jiraSite(t, clock, entry)
		return f
	}, false)
	e.claimed(e.f.key1)
	res := e.converge()
	if !slices.Equal(res.Codes, []string{"labels:no_status"}) || !strings.HasPrefix(res.NoStatus, `PROJ-1 can't be moved to "In Progres", which transitions gives for claimed: `) {
		t.Fatalf("%v %q", res.Codes, res.NoStatus)
	}

	// Doctor passes it on.
	x := jira.New()
	if err := x.Start(context.Background(), inproc.Host{Store: e.store, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{jira.SecretToken: "tok", "hook": "hook"}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "proj", Type: jira.Type, Name: "proj", Secrets: []string{"hook"},
		Connection: &protocol.ConnectionEntry{ID: "acme", Type: jira.Type, Config: json.RawMessage(`{"base_url":"` + site.Server.URL + `","email":"me@example.com"}`)},
		Config:     json.RawMessage(entry)}}})
	if err := x.Tasks()[0].Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	check := x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
	if items := strings.Join(check.Items, "\n"); check.Code != "projection_failing" || !strings.Contains(items, "projection labels:no_status ("+res.NoStatus+")") {
		t.Fatalf("doctor: %s %s", check.Code, items)
	}
}
