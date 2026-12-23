package web

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// TestWorkWhoseTurnEndedWithoutAWait: the list, the Work's page, Needs you
// and the menu agree that it is idle, not waiting (#1152).
func TestWorkWhoseTurnEndedWithoutAWait(t *testing.T) {
	_, s := example(t)
	h := s.Handler(addr)
	const why = "Idle Work has no wait to wake; its next event starts a run"
	menu := func(where string, r workRow) {
		t.Helper()
		if r.Group != "idle" || r.Kind != "idle" || r.Label != "Idle" {
			t.Errorf("%s: %s/%s %q", where, r.Group, r.Kind, r.Label)
		}
		i := slices.IndexFunc(r.Menu, func(m menuItem) bool { return strings.HasPrefix(m.Label, "Send a wake event") })
		if i < 0 || r.Menu[i].Href != "" || r.Menu[i].Note != why {
			t.Errorf("%s: menu %+v", where, r.Menu)
		}
	}
	idle := func(r workRow) bool { return r.ID == "w-idle" }

	listed := false
	for _, g := range viewAt(t, h, s, "/").List.Groups {
		if i := slices.IndexFunc(g.Rows, idle); i >= 0 {
			listed = true
			if g.Label != "Idle" {
				t.Errorf("listed under %q", g.Label)
			}
			menu("list", g.Rows[i])
		}
	}
	if !listed {
		t.Error("not listed")
	}
	for _, g := range viewAt(t, h, s, "/?g=waiting").List.Groups {
		if slices.ContainsFunc(g.Rows, idle) {
			t.Error("listed as waiting")
		}
	}

	d := viewAt(t, h, s, "/work?id=w-idle").Work
	menu("page", d.workRow)
	if d.Wait != nil || d.Idle != "It runs again when something new comes in from Slack." || d.Summary == "" {
		t.Errorf("page: wait %+v, idle %q, summary %q", d.Wait, d.Idle, d.Summary)
	}
	part := do(h, "GET", "/work/confirm?action=wake&id=w-idle&part=1", nil, s).Body.String()
	if !strings.Contains(part, why) || strings.Contains(part, `action="/work/wake"`) {
		t.Errorf("wake dialog:\n%s", part)
	}

	// Eleven days on, it still needs nobody.
	n := viewAt(t, h, s, "/attention").Needs
	if slices.ContainsFunc(n.Watch, idle) {
		t.Error("in Waiting a long time")
	}
	for _, x := range n.Decisions {
		if idle(x.workRow) {
			t.Error("in decisions")
		}
	}
	for _, x := range n.Repairs {
		if idle(x.workRow) {
			t.Error("in repairs")
		}
	}
}

// TestIdleWorkThatFailedIsWorthALook: being idle doesn't hide a failure.
func TestIdleWorkThatFailedIsWorthALook(t *testing.T) {
	none := 0
	r := boundRun("w1", 1, "failed", "agent")
	w := newWork(client.Work{ID: "w1", State: "ready", Inputs: &none, UpdatedAt: "2026-10-28T02:00:00Z"}, []client.Run{r}, nil, testNow)
	if d := attention([]workView{w}, testNow); w.Disp.Group != "idle" || len(d.Watch) != 1 {
		t.Fatalf("%+v: watch %d", w.Disp, len(d.Watch))
	}
}

// TestRefreshCarriesTheStatusBar: a page's refresh says what the status bar
// drawn with the page would.
func TestRefreshCarriesTheStatusBar(t *testing.T) {
	_, s, h := setup(t)
	body := do(h, "GET", "/attention", nil, s).Body.String()
	for _, want := range []string{`data-status="slots-agents"`, `agent slots <b>1</b><span>/2</span>`, `data-status="generation">generation 4<`, "daemon ready · v0.9.0"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	got := do(h, "GET", "/attention?format=json", nil, s).Body.String()
	for _, want := range []string{`"ready":true`, `"daemon":"daemon ready · v0.9.0"`, `"generation":"generation 4"`, `{"pool":"agents","in_use":1,"rest":"/2"}`} {
		if !strings.Contains(got, want) {
			t.Errorf("refresh lacks %q: %s", want, got)
		}
	}
}

// TestALongWaitWithATimeToComeNeedsNobody: an answered thread kept open for a
// reply ends by itself, so only a wait nothing is due to end is worth a look.
func TestALongWaitWithATimeToComeNeedsNobody(t *testing.T) {
	at := func(d time.Duration) string { return testNow.Add(d).Format(time.RFC3339) }
	for _, c := range []struct {
		name, due, run string
		watch          int
	}{
		{"no end", "", "waiting", 1},
		{"ends later", at(96 * time.Hour), "waiting", 0},
		{"overdue", at(-time.Hour), "waiting", 1},
		{"ends later but failed", at(96 * time.Hour), "failed", 1},
	} {
		wait := &client.Wait{State: "active", CreatedAt: at(-72 * time.Hour), DueAt: c.due, Match: client.Match{Types: []string{"slack.message.human"}}}
		w := newWork(client.Work{ID: "w1", State: "waiting"}, []client.Run{boundRun("w1", 1, c.run, "agent")}, wait, testNow)
		if d := attention([]workView{w}, testNow); w.Disp.Group != "waiting" || len(d.Watch) != c.watch {
			t.Errorf("%s: %s, watch %d, want %d", c.name, w.Disp.Group, len(d.Watch), c.watch)
		}
	}
}
