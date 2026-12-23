package web

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// TestWorkLeftWithAPerson: the list, Needs you, its count and the Work's page
// agree on whether a turn's status leaves the Work with a person (#1231), for
// Work that ended its turn with and without a Wait, and a reply ends it.
func TestWorkLeftWithAPerson(t *testing.T) {
	zero, one := 0, 1
	at := func(ago time.Duration) string { return testNow.Add(-ago).Format(time.RFC3339) }
	for _, c := range []struct {
		name, status, group, kind string
		waits                     bool
		inputs                    *int
	}{
		{"help", "help", "attention", "asked", false, &zero},
		{"review", "review", "attention", "review", false, &zero},
		{"done", "done", "idle", "idle", false, &zero},
		{"no status", "", "idle", "idle", false, &zero},
		{"help, then a reply", "help", "queued", "queued", false, &one},
		{"review, then a reply", "review", "queued", "queued", false, &one},
		{"help with a wait", "help", "attention", "asked", true, &zero},
		{"review with a wait", "review", "attention", "review", true, &zero},
		{"done with a wait", "done", "waiting", "waiting", true, &zero},
		{"no status with a wait", "", "waiting", "waiting", true, &zero},
		{"help with a wait, then a reply", "help", "waiting", "waiting", true, &one},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, s, h := setup(t)
			r := boundRun("w", 1, "completed", "agent")
			r.StartedAt, r.FinishedAt = at(2*time.Hour), at(time.Hour)
			r.Outcome = &client.Outcome{Kind: "completed", Summary: "Asked for the log"}
			if c.status != "" {
				r.Outcome.Data = &client.Payload{Schema: "core.turn.v1", Data: json.RawMessage(`{"status":"` + c.status + `"}`)}
			}
			w := client.Work{ID: "w", ScopeID: "sc", State: "ready", Revision: "3", Inputs: c.inputs, UpdatedAt: at(time.Hour)}
			f.waits = nil
			if c.waits {
				w.State, r.State, r.FinishedAt = "waiting", "parked", ""
				f.waits = []client.Wait{{ID: "wait/w", WorkID: "w", State: "active", CreatedAt: at(time.Hour), Description: "a reply"}}
			}
			f.work, f.runs = map[string]client.Work{"w": w}, []client.Run{r}
			f.events = []client.Event{{ID: "ev", WorkID: "w", Type: "slack.message.agent", OccurredAt: at(61 * time.Minute), Routed: true,
				Description: &client.EventDescription{Speaker: "work", Summary: "replied", Text: "Can you send the log?", Links: []client.DisplayLink{{Label: "Thread", URL: "https://example.com/t"}}}}}
			person := c.group == "attention"

			list := viewAt(t, h, s, "/")
			g := list.List.Groups
			if len(g) != 1 || len(g[0].Rows) != 1 || g[0].Rows[0].Group != c.group || g[0].Rows[0].Kind != c.kind {
				t.Fatalf("list: %+v", g)
			}
			if n := s.needsYou(t.Context()); (n == 1) != person || n > 1 {
				t.Errorf("count %d", n)
			}
			title := strings.Contains(do(h, "GET", "/", nil, s).Body.String(), "<title>(1) ")
			if title != person {
				t.Errorf("title badge %v", title)
			}

			asks := viewAt(t, h, s, "/attention").Needs.Asks
			if (len(asks) == 1) != person {
				t.Fatalf("Needs you: %+v", asks)
			}

			d := viewAt(t, h, s, "/work?id=w").Work
			if d.Group != c.group || (d.Ask != nil) != person || (d.Wait != nil) != (c.waits) || (d.Idle != "") != (!c.waits && c.group != "queued") {
				t.Fatalf("page: %s ask %+v wait %+v idle %q", d.Group, d.Ask, d.Wait, d.Idle)
			}
			if !person {
				return
			}
			if len(d.Ask.Links) != 1 || d.Ask.Links[0].URL != "https://example.com/t" {
				t.Errorf("links %+v", d.Ask.Links)
			}
			question := strings.Contains(d.Ask.Body, "Can you send the log?")
			if question != (c.status == "help") || question == strings.Contains(d.Came.Body, "Can you send the log?") {
				t.Errorf("the question is told %q, and as what came of it %q", d.Ask.Body, d.Came.Body)
			}
			// It can be cleared without answering.
			if u, err := url.Parse(asks[0].Dismiss.Href); err != nil || u.Query().Get("action") != "cancel-work" || u.Query().Get("id") != "w" {
				t.Errorf("dismiss %+v", asks[0].Dismiss)
			}
			if part := do(h, "GET", d.Ask.Dismiss.Href+"&part=1", nil, s).Body.String(); !strings.Contains(part, `action="/work/cancel"`) {
				t.Errorf("dismiss dialog:\n%s", part)
			}
			w.State = "cancelled"
			f.work["w"] = w
			if n := viewAt(t, h, s, "/attention").Needs; len(n.Asks) != 0 {
				t.Errorf("finished Work still asks: %+v", n.Asks)
			}
		})
	}
}

// TestAnAwaitedActionIsAskedOnce: Work that asks through an extension's
// action is one decision, whatever its turn's status.
func TestAnAwaitedActionIsAskedOnce(t *testing.T) {
	r := boundRun("w", 1, "parked", "agent")
	r.Outcome = &client.Outcome{Data: &client.Payload{Schema: "core.turn.v1", Data: json.RawMessage(`{"status":"help"}`)}}
	for _, state := range []string{"waiting", "ready"} {
		w := newWork(client.Work{ID: "w", State: state, Actions: []client.Action{{ID: "answer", Label: "Answer", Awaited: true}}}, []client.Run{r}, nil, testNow)
		if d := attention([]workView{w}, testNow); len(d.Decisions) != 1 || len(d.Asks) != 0 {
			t.Errorf("%s: %d decisions, %d asks", state, len(d.Decisions), len(d.Asks))
		}
	}
}

// TestOnlyTheLastTurnsStatusCounts: a later turn, a failure or another
// schema's status never reads as a question.
func TestOnlyTheLastTurnsStatusCounts(t *testing.T) {
	zero := 0
	turn := func(n uint32, state, schema, status string) client.Run {
		r := boundRun("w", n, state, "agent")
		r.Outcome = &client.Outcome{Data: &client.Payload{Schema: schema, Data: json.RawMessage(`{"status":"` + status + `"}`)}}
		return r
	}
	for name, runs := range map[string][]client.Run{
		"a later turn":   {turn(1, "completed", "core.turn.v1", "help"), turn(2, "completed", "core.turn.v1", "done")},
		"a failure":      {turn(1, "failed", "core.turn.v1", "help")},
		"another schema": {turn(1, "completed", "acme.result.v1", "help")},
	} {
		w := newWork(client.Work{ID: "w", State: "ready", Inputs: &zero}, slices.Clone(runs), nil, testNow)
		if w.Disp.Kind != "idle" {
			t.Errorf("%s: %+v", name, w.Disp)
		}
	}
}
