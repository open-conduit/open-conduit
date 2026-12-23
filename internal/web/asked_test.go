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
// agree on whether a turn left the Work with a person (#1231), for Work that
// ended its turn with and without a Wait, and a reply ends it. What the turn
// asks decides, and its status, which is the executor's word, never does.
func TestWorkLeftWithAPerson(t *testing.T) {
	zero, one := 0, 1
	at := func(ago time.Duration) string { return testNow.Add(-ago).Format(time.RFC3339) }
	for _, c := range []struct {
		name, status, asks, group string
		waits                     bool
		inputs                    *int
	}{
		{"help", "help", "an answer", "attention", false, &zero},
		{"review", "review", "a review", "attention", false, &zero},
		{"a status of a team's own", "blocked", "a decision", "attention", false, &zero},
		{"asks with no status", "", "a sign-off", "attention", false, &zero},
		{"done", "done", "", "idle", false, &zero},
		{"no status", "", "", "idle", false, &zero},
		{"a status that asks nothing", "review", "", "idle", false, &zero},
		{"help, then a reply", "help", "an answer", "queued", false, &one},
		{"review, then a reply", "review", "a review", "queued", false, &one},
		{"help with a wait", "help", "an answer", "attention", true, &zero},
		{"review with a wait", "review", "a review", "attention", true, &zero},
		{"done with a wait", "done", "", "waiting", true, &zero},
		{"no status with a wait", "", "", "waiting", true, &zero},
		{"help with a wait, then a reply", "help", "an answer", "waiting", true, &one},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, s, h := setup(t)
			r := boundRun("w", 1, "completed", "agent")
			r.StartedAt, r.FinishedAt = at(2*time.Hour), at(time.Hour)
			r.Outcome = &client.Outcome{Kind: "completed", Summary: "Asked for the log"}
			if c.status != "" || c.asks != "" {
				r.Outcome.Data = &client.Payload{Schema: "core.turn.v1", Data: json.RawMessage(`{"status":"` + c.status + `","asks":"` + c.asks + `"}`)}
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
			person, kind := c.group == "attention", c.group
			if person {
				kind = "asked"
			}

			list := viewAt(t, h, s, "/")
			g := list.List.Groups
			if len(g) != 1 || len(g[0].Rows) != 1 || g[0].Rows[0].Group != c.group || g[0].Rows[0].Kind != kind {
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
			// The agent's words are told once, as what happens next.
			const words = "Can you send the log?"
			if d.Ask.For != c.asks || d.Label != "Needs "+c.asks || !strings.Contains(d.Ask.Body, words) || strings.Contains(d.Came.Body, words) {
				t.Errorf("label %q, ask %+v, came %q", d.Label, d.Ask, d.Came.Body)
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
// action is one decision, whatever its turn asks.
func TestAnAwaitedActionIsAskedOnce(t *testing.T) {
	r := boundRun("w", 1, "parked", "agent")
	r.Outcome = &client.Outcome{Data: &client.Payload{Schema: "core.turn.v1", Data: json.RawMessage(`{"status":"help","asks":"an answer"}`)}}
	for _, state := range []string{"waiting", "ready"} {
		w := newWork(client.Work{ID: "w", State: state, Actions: []client.Action{{ID: "answer", Label: "Answer", Awaited: true}}}, []client.Run{r}, nil, testNow)
		if d := attention([]workView{w}, testNow); len(d.Decisions) != 1 || len(d.Asks) != 0 {
			t.Errorf("%s: %d decisions, %d asks", state, len(d.Decisions), len(d.Asks))
		}
	}
}

// TestOnlyWhatTheLastTurnAsksCounts: a later turn, a failure or another
// schema's data never reads as asking.
func TestOnlyWhatTheLastTurnAsksCounts(t *testing.T) {
	zero := 0
	turn := func(n uint32, state, schema, asks string) client.Run {
		r := boundRun("w", n, state, "agent")
		r.Outcome = &client.Outcome{Data: &client.Payload{Schema: schema, Data: json.RawMessage(`{"asks":"` + asks + `"}`)}}
		return r
	}
	for name, c := range map[string]struct {
		kind string
		runs []client.Run
	}{
		"a later turn":   {"idle", []client.Run{turn(1, "completed", "core.turn.v1", "an answer"), turn(2, "completed", "core.turn.v1", "")}},
		"a failure":      {"repair", []client.Run{turn(1, "failed", "core.turn.v1", "an answer")}},
		"another schema": {"idle", []client.Run{turn(1, "completed", "acme.result.v1", "an answer")}},
	} {
		w := newWork(client.Work{ID: "w", State: "ready", Inputs: &zero}, slices.Clone(c.runs), nil, testNow)
		if w.Disp.Kind != c.kind {
			t.Errorf("%s: %+v", name, w.Disp)
		}
	}
}
