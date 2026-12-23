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

// TestStandingWorkThatFailedNeedsYou: a scheduled job's failure arms no
// retry, so it needs a person until a later run succeeds (#1233).
func TestStandingWorkThatFailedNeedsYou(t *testing.T) {
	f, s, h := setup(t)
	none := 0
	failed := boundRun("job", 1, "failed", "agent")
	failed.Outcome = &client.Outcome{Kind: "failed", Summary: "The report's query timed out"}
	// What the daemon reports of standing Work's failure without a hint.
	failed.Retry = &client.RetryStatus{FailureCount: 1}
	f.runs = []client.Run{failed}
	f.work = map[string]client.Work{"job": {ID: "job", Kind: "schedule.job", ScopeID: "sc", State: "ready", Revision: "1", Inputs: &none, UpdatedAt: "2026-10-28T01:00:00Z", Display: &client.Display{Title: "Weekly report"}, CorrelationKeys: []client.Key{{Source: "schedule", ExternalID: "job/weekly"}}}}
	count := func() int {
		s.cachedWorld(t.Context(), true)
		return s.needsYou(t.Context())
	}
	group := func() string {
		t.Helper()
		gs := viewAt(t, h, s, "/").List.Groups
		if len(gs) != 1 || len(gs[0].Rows) != 1 {
			t.Fatalf("list %+v", gs)
		}
		return gs[0].Rows[0].Group
	}

	d := viewAt(t, h, s, "/attention").Needs
	if len(d.Repairs) != 1 || len(d.Watch) != 0 {
		t.Fatalf("repairs %+v, watch %+v", d.Repairs, d.Watch)
	}
	if r := d.Repairs[0]; r.ID != "job" || r.Label != "Failed" || r.Failure == nil || r.Failure.Summary != "The report's query timed out" || r.Primary == nil || r.Primary.Label != "Run again" {
		t.Errorf("repair %+v", r)
	}
	if n, g := count(), group(); n != 1 || g != "attention" {
		t.Errorf("count %d, listed under %q", n, g)
	}
	if body := do(h, "GET", "/", nil, s).Body.String(); !strings.Contains(body, "<title>(1) ") {
		t.Error("no count in the title")
	}
	w := viewAt(t, h, s, "/work?id=job").Work
	if w.Repair == nil || !strings.HasPrefix(w.Repair.Policy, "No retry is due. It runs again when something new comes in from ") || w.Idle != "" {
		t.Errorf("page: repair %+v, idle %q", w.Repair, w.Idle)
	}

	ok := boundRun("job", 2, "completed", "agent")
	ok.Outcome = &client.Outcome{Kind: "completed", Summary: "Sent the report"}
	f.runs = append(f.runs, ok)
	d = viewAt(t, h, s, "/attention").Needs
	if n, g := count(), group(); len(d.Repairs)+len(d.Watch) != 0 || n != 0 || g != "idle" {
		t.Errorf("after a run that succeeds: repairs %+v, watch %+v, count %d, listed under %q", d.Repairs, d.Watch, n, g)
	}
}

// TestWorkWaitingForItsRetryNeedsNobody: a failure with a retry armed is
// tried again by itself, so it is queued until its retries run out (#1236).
func TestWorkWaitingForItsRetryNeedsNobody(t *testing.T) {
	f, s, h := setup(t)
	none := 0
	f.work = map[string]client.Work{"w": {ID: "w", Kind: "github.issue", ScopeID: "sc", State: "ready", Revision: "1", Inputs: &none, UpdatedAt: "2026-10-28T01:00:00Z"}}
	for _, c := range []struct {
		name    string
		retry   client.RetryStatus
		group   string
		repairs int
	}{
		{"retry armed", client.RetryStatus{FailureCount: 1, Blocked: true, EligibleAt: "2026-10-28T01:01:00Z"}, "queued", 0},
		{"retries used up", client.RetryStatus{FailureCount: 3, Blocked: true, Exhausted: true}, "attention", 1},
		{"blocked with no retry due", client.RetryStatus{FailureCount: 1, Blocked: true}, "attention", 1},
	} {
		failed := boundRun("w", 1, "failed", "agent")
		failed.Outcome = &client.Outcome{Kind: "failed", Summary: "timed out"}
		failed.Retry = &c.retry
		f.runs = []client.Run{failed}
		s.cachedWorld(t.Context(), true)
		if n := s.needsYou(t.Context()); n != c.repairs {
			t.Errorf("%s: count %d, want %d", c.name, n, c.repairs)
		}
		if d := viewAt(t, h, s, "/attention").Needs; len(d.Repairs) != c.repairs || len(d.Watch) != 0 {
			t.Errorf("%s: repairs %+v, watch %+v", c.name, d.Repairs, d.Watch)
		}
		gs := viewAt(t, h, s, "/").List.Groups
		if len(gs) != 1 || len(gs[0].Rows) != 1 || gs[0].Rows[0].Group != c.group {
			t.Errorf("%s: list %+v, want under %q", c.name, gs, c.group)
		}
		if w := viewAt(t, h, s, "/work?id=w").Work; (w.Repair != nil) != (c.repairs == 1) {
			t.Errorf("%s: page repair %+v", c.name, w.Repair)
		}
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
