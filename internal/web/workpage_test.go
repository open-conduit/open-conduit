package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

func TestProseAndFactsAreFoundWhateverTheOperation(t *testing.T) {
	for _, c := range []struct {
		name, in, prose string
	}{
		{"escaped newlines", `{"channel":"C1","text":"Thanks for waiting.\n\nThe refund went through this morning."}`, "Thanks for waiting.\n\nThe refund went through this morning."},
		{"nested", `{"issue":7,"comment":{"body":"I have opened a pull request that fixes the flaky test."}}`, "I have opened a pull request that fixes the flaky test."},
		{"array, longest wins", `{"parts":["a short line that is still over forty chars long","and a much longer line that is the message the call carried"]}`, "and a much longer line that is the message the call carried"},
		{"JSON in a string is not prose", `{"payload":"{\"a\": \"this is not a message, it is JSON in a string value\"}"}`, ""},
		{"no prose", `{"number":131,"draft":false,"title":"short"}`, ""},
	} {
		v, ok := decodeOrdered(c.in)
		if !ok {
			t.Fatalf("%s: not decoded", c.name)
		}
		if got := proseIn(v); got != c.prose {
			t.Errorf("%s: prose %q, want %q", c.name, got, c.prose)
		}
	}
	v, _ := decodeOrdered(`{"schema":"slack.reply/v1","data":{"state":"posted","ts":"1793039083.355829","url":"https://example.slack.com/archives/C1/p1","raw":"{x}"},"ok":true}`)
	if got, want := factsIn(v), []string{"state posted", "ts 1793039083.355829", "ok true"}; !reflect.DeepEqual(got, want) {
		t.Errorf("facts %q, want %q", got, want)
	}
	if l := linkIn(v); l == nil || l.Label != "C1/p1" {
		t.Errorf("link %+v", l)
	}
}

// viewAt is the data the page at target draws, read the two ways the app
// reads it, which must agree.
func viewAt(t *testing.T, h http.Handler, s *Server, target string) view {
	t.Helper()
	body := do(h, "GET", target, nil, s).Body.String()
	_, block, ok := strings.Cut(body, `<script type="application/json" id="view-data">`)
	block, _, end := strings.Cut(block, "</script>")
	if !ok || !end {
		t.Fatalf("%s has no data:\n%s", target, body)
	}
	var page, alone view
	if err := json.Unmarshal([]byte(block), &page); err != nil {
		t.Fatalf("%s: %v\n%s", target, err, block)
	}
	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	w := do(h, "GET", target+sep+"format=json", nil, s)
	if err := json.Unmarshal(w.Body.Bytes(), &alone); err != nil {
		t.Fatalf("%s as JSON: %v\n%s", target, err, w.Body)
	}
	alone.NeedsYou, alone.Status = page.NeedsYou, page.Status
	if !reflect.DeepEqual(page, alone) {
		t.Errorf("%s: the page and its refresh differ:\n%+v\n%+v", target, page, alone)
	}
	return page
}

func activityAt(t *testing.T, h http.Handler, s *Server, target string) activityJSON {
	t.Helper()
	w := do(h, "GET", target, nil, s)
	var a activityJSON
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("%s: %v\n%s", target, err, w.Body)
	}
	return a
}

// TestHistoryIsOneEntryForEachStretch: every stretch an agent ran is an
// entry that says what woke the Work, how long it ran and what the Work
// waited for next.
func TestHistoryIsOneEntryForEachStretch(t *testing.T) {
	at := func(m int) string { return time.Date(2026, 10, 28, 0, m, 0, 0, time.UTC).Format(time.RFC3339) }
	now := time.Date(2026, 10, 28, 2, 0, 0, 0, time.UTC)
	r1 := run("w/attempt/1", "w", "parked", at(1))
	r1.Attempt, r1.Trigger = 1, &client.Trigger{ID: "e0", Type: "acme.ticket.opened"}
	r1.Segments = []client.RunSegment{
		{StartedAt: at(2), EndedAt: at(5), Parked: true},
		{StartedAt: at(30), EndedAt: at(31), Parked: true, WakeEventID: "e1"},
		{StartedAt: at(31), EndedAt: at(32), Recovered: true},
		{StartedAt: at(40), EndedAt: at(41), Parked: true, WakeEventID: "gone"},
	}
	r1.State, r1.ActiveMS = "failed", 6*60*1000
	r1.Outcome = &client.Outcome{Kind: "failed", Summary: "Tests failed"}
	r2 := run("w/attempt/2", "w", "running", at(50))
	r2.Attempt, r2.Segments = 2, []client.RunSegment{{StartedAt: at(50)}}
	waits := []client.Wait{
		{ExecutionID: "w/attempt/1", Description: "checks on PR #7", Progress: "3 of 3 finished", CreatedAt: at(5)},
		{ExecutionID: "w/attempt/1", Description: "until Mon 09:00", CreatedAt: at(31)},
	}
	w := newWork(client.Work{ID: "w", State: "running", CreatedAt: at(0), UpdatedAt: at(50)}, []client.Run{r2, r1}, nil, now)
	w.Events = []client.Event{{ID: "e0", Type: "acme.ticket.opened"}, {ID: "e1", Type: "acme.checks_failed"}}
	m := rowMaker{sources: testSources, scope: scopeNamer(nil), bindings: func(string) []client.Binding { return nil }, now: now}
	d := m.detail(workData{W: w, Waits: waits}, nil)
	want := []struct{ woke, summary, then, tone string }{
		{"Ticket opened", "", "Waiting for checks on PR #7", "run"},
		{"Checks failed", "", "Waiting until Mon 09:00", "run"},
		{"Carried on after the daemon lost touch with it", "", "", "run"},
		{"Woken by an event", "Tests failed", "", "fail"},
		{"Retry", "", "", "run"},
	}
	if len(d.Runs) != len(want) {
		t.Fatalf("%d entries: %+v", len(d.Runs), d.Runs)
	}
	for i, x := range want {
		if g := d.Runs[i]; g.Woke != x.woke || g.Summary != x.summary || g.Then != x.then || g.Tone != x.tone {
			t.Errorf("entry %d: %+v, want %+v", i, g, x)
		}
	}
	// A turn is a stretch of an agent working, as in the TUI and try: the first
	// run had four, so the second is the Work's fifth.
	if w.TurnCount() != 5 || w.Disp.Detail != "Turn 5" || d.Events[0].Turn != 1 || d.Events[1].Turn != 2 {
		t.Errorf("%d turns, %q, events %+v", w.TurnCount(), w.Disp.Detail, d.Events)
	}
	if d.Runs[4].B != 0 || d.Runs[4].Turn != 2 || d.Runs[3].Segment != 4 {
		t.Errorf("entries: %+v", d.Runs[3:])
	}
	// 3m + 1m + 1m + 1m, and 70m running.
	if got := time.Duration(d.Life.Ran) * time.Millisecond; got != 76*time.Minute {
		t.Errorf("ran %v", got)
	}
}

func TestWokeReadsTheTypesOwnWords(t *testing.T) {
	m := rowMaker{sources: testSources, scope: scopeNamer(nil)}
	for typ, want := range map[string]string{
		"github.checks.failed":       "Checks failed",
		"github.pull_request.merged": "Pull request merged",
		"slack.message":              "Slack message",
		"core.wait.timeout":          "Wait timed out",
		"core.manual.retry":          "Run again by an operator",
		"deploy":                     "Deploy",
		"":                           "Started",
	} {
		if got := m.woke(typ); got != want {
			t.Errorf("%q is %q, want %q", typ, got, want)
		}
	}
}

// TestWaitSaysWhatEndsIt: waiting Work says what its Wait is for and which
// Events end it, and Work whose last run recorded no Wait says neither.
func TestWaitSaysWhatEndsIt(t *testing.T) {
	m := rowMaker{sources: testSources, scope: scopeNamer(nil)}
	got := m.wait(&client.Wait{Description: "checks on PR #7", Progress: "1 of 3 finished", DueAt: "2026-10-28T09:00:00Z", Match: client.Match{Types: []string{"github.checks.passed", "github.checks.failed", "gitlab.checks.failed"}}})
	if got.Said != "Waiting for checks on PR #7 (1 of 3 finished)" || !reflect.DeepEqual(got.Types, []string{"Checks passed", "Checks failed"}) || got.Due == 0 {
		t.Errorf("wait %+v", got)
	}
	if got := m.wait(nil); got.Said != "" || got.Types != nil {
		t.Errorf("no wait %+v", got)
	}
	// A wait for a time alone names only its own timeout, which is no news.
	timed := client.Wait{Description: "until 28 Oct 2026 09:00 UTC", DueAt: "2026-10-28T09:00:00Z", TimeoutTimerID: "t", Match: client.Match{Types: []string{"core.wait.timeout"}}}
	if got := m.wait(&timed); got.Said != "Waiting until 28 Oct 2026 09:00 UTC" || got.Types != nil || got.Due == 0 {
		t.Errorf("a wait for a time %+v", got)
	}
	if on := waitingOn(timed); on != "time" {
		t.Errorf("a wait for a time waits on %q", on)
	}
}

func TestRelatedWork(t *testing.T) {
	mk := func(id, parent string, urls ...string) workView {
		w := workView{Work: client.Work{ID: id, ParentID: parent, Display: &client.Display{}}}
		for _, u := range urls {
			w.Display.Links = append(w.Display.Links, client.DisplayLink{URL: u})
		}
		return w
	}
	pr := "https://example.com/pull/7"
	open := []workView{mk("a", "", pr), mk("b", "", pr), mk("c", "", "https://example.com/pull/8"), mk("d", "a"), mk("e", "d")}
	var got []string
	for _, w := range related(open[0], open) {
		got = append(got, w.ID)
	}
	if strings.Join(got, ",") != "b,d" {
		t.Errorf("related to a: %v", got)
	}
}

func TestWorkPageShowsPanelsWithActionsFirst(t *testing.T) {
	f, s, h := setup(t)
	f.panels = map[string][]client.Panel{"wrk_1": {
		{Provider: "crm", ID: "customer", Title: "Customer record", Sections: []client.PanelSection{{Fields: []client.PanelField{{Name: "plan", Value: "pro"}}}}},
		{Provider: "approvals", ID: "ask", Title: "Approve the refund", Sections: []client.PanelSection{{Text: "Refund £40?", Actions: []client.Action{{Provider: "approvals", ID: "answer", Label: "Answer"}}}}},
	}}
	d := viewAt(t, h, s, "/work?id=wrk_1").Work
	if len(d.Acting) != 1 || d.Acting[0].Title != "Approve the refund" || len(d.Panels) != 1 || d.Panels[0].Title != "Customer record" {
		t.Fatalf("acting %+v, others %+v", d.Acting, d.Panels)
	}
	if len(d.Turns) != 2 || len(d.Runs) != 2 {
		t.Fatalf("turns %+v runs %+v", d.Turns, d.Runs)
	}
}

func TestWorkPageEventsAndMissingWork(t *testing.T) {
	f, s, h := setup(t)
	f.events = []client.Event{
		{ID: "evt_1", Type: "github.issue.open", Source: "github/example", WorkID: "wrk_1", Sequence: "4", OccurredAt: "2026-10-28T00:00:00Z", Routed: true,
			Route: &client.EventRoute{Route: "issues", Binding: "agent", Policy: "inject", Disposition: "started_work", Reason: "matched"}},
		// An Event no route took lists each route's refusal (issue #431).
		{ID: "evt_2", Type: "github.pull_request.open", Source: "github/example", WorkID: "wrk_1", Sequence: "5", OccurredAt: "2026-10-28T00:00:00Z", Routed: true, Disposition: "unmatched",
			Route: &client.EventRoute{Disposition: "unmatched", Policy: "unmatched", Reason: "no_match", Refusals: []client.RouteRefusal{{Route: "pulls", Reason: "author is CONTRIBUTOR"}, {Route: "quiet"}}}},
	}
	es := viewAt(t, h, s, "/work?id=wrk_1&tab=events").Work.Events
	if len(es) != 2 || es[0].Effect != "started work" || es[0].Route.Reason != "matched" || es[0].Woke != "Issue open" || len(es[1].Route.Refusals) != 2 {
		t.Fatalf("events %+v", es)
	}
	w := do(h, "GET", "/work?id=nope", nil, s)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"missing":{"id":"nope","not_found":true}`) {
		t.Fatalf("missing: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/work?id=nope&format=json", nil, s); w.Code != http.StatusNotFound {
		t.Fatalf("missing as JSON: %d", w.Code)
	}
}

// TestDataCannotEndItsBlock: what a source or an agent wrote is data in the
// page, whatever it holds.
func TestDataCannotEndItsBlock(t *testing.T) {
	f, s, h := setup(t)
	bad := `</script><script>alert(1)</script>`
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "ready", Revision: "7", Display: &client.Display{Title: bad}}
	if got := viewAt(t, h, s, "/work?id=wrk_1").Work.Title; got != bad {
		t.Errorf("title %q", got)
	}
	if body := do(h, "GET", "/work?id=wrk_1", nil, s).Body.String(); strings.Contains(body, "<script>alert") {
		t.Error("a title ends the data block")
	}
}

// TestWorkPageEventControls: an Event routing is stuck on offers skip and
// route now, one it gave up on shows why and offers route again, and one
// routed as usual offers neither (issue #342).
func TestWorkPageEventControls(t *testing.T) {
	f, s, h := setup(t)
	f.events = []client.Event{
		{ID: "evt_ok", Type: "github.issue.open", Source: "github/example", WorkID: "wrk_1", Sequence: "1", OccurredAt: "2026-10-28T00:00:00Z", Routed: true, Disposition: "queue", Route: &client.EventRoute{Route: "issues", Policy: "queue"}},
		{ID: "evt_stuck", Type: "github.issue.comment", Source: "github/example", WorkID: "wrk_1", Sequence: "2", OccurredAt: "2026-10-28T00:01:00Z", Route: &client.EventRoute{Route: "issues", Reason: "handler_timeout", Error: "no decision within 5s", Attempts: 2}},
		{ID: "evt_failed", Type: "github.issue.comment", Source: "github/example", WorkID: "wrk_1", Sequence: "3", OccurredAt: "2026-10-28T00:02:00Z", Routed: true, Disposition: "failed", Route: &client.EventRoute{Route: "issues", Policy: "failed", Reason: "handler_panic", Error: "panic: nil map", Attempts: 1}},
	}
	es := viewAt(t, h, s, "/work?id=wrk_1&tab=events").Work.Events
	if es[0].Skip || es[0].Reroute || !es[1].Skip || !es[1].Reroute || es[2].Skip || !es[2].Reroute {
		t.Errorf("controls %+v", es)
	}
	if es[1].Route.Error != "no decision within 5s" || es[2].Route.Error != "panic: nil map" {
		t.Errorf("errors %+v", es)
	}
	for _, c := range []string{"skip", "reroute"} {
		if w := do(h, "POST", "/events/"+c, url.Values{"csrf": {s.csrf}, "work": {"wrk_1"}, "event": {"evt_stuck"}}, s); w.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d", c, w.Code)
		}
	}
	if got := strings.Join(f.controls, ","); got != "skip-event evt_stuck@,reroute-event evt_stuck@" {
		t.Fatalf("controls: %s", got)
	}
	if w := do(h, "POST", "/events/delete", url.Values{"csrf": {s.csrf}, "event": {"evt_stuck"}}, s); w.Code != http.StatusNotFound {
		t.Fatalf("unknown control: %d", w.Code)
	}
}

func TestRunRedirectsToItsWorkAndTurn(t *testing.T) {
	_, s, h := setup(t)
	w := do(h, "GET", "/run?id=exe_2", nil, s)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/work?id=wrk_1&turn=2" {
		t.Fatalf("%d %s", w.Code, w.Header().Get("Location"))
	}
}

// TestRunShowsItsReport: a run whose outcome carries a report shows it; one
// without shows none.
func TestRunShowsItsReport(t *testing.T) {
	f, s, h := setup(t)
	f.runs[0].Outcome = &client.Outcome{Kind: "completed", Summary: "Triaged 4 reports into 2 causes",
		Data: &client.Payload{Schema: "fixture.v1", Data: []byte(`{"status":"done","report":"## Skills still call reply.sh\n\nThree sessions hit it. <b>raw</b>"}`)}}
	r := viewAt(t, h, s, "/work?id=wrk_1").Work.Runs[0]
	if r.Summary != "Triaged 4 reports into 2 causes" || !strings.Contains(r.Report, "Three sessions hit it.") || strings.Contains(r.Report, "<b>raw") {
		t.Fatalf("report: %+v", r)
	}
	f.runs[0].Outcome.Data = &client.Payload{Schema: "fixture.v1", Data: []byte(`{"status":"done"}`)}
	if r := viewAt(t, h, s, "/work?id=wrk_1").Work.Runs[0]; r.Report != "" {
		t.Fatal("a run without a report shows one")
	}
}

// TestWorkShowsItsResult (#1496): what came of Work whose outcome has a result
// is that result, below the run's summary, whatever JSON value it is.
func TestWorkShowsItsResult(t *testing.T) {
	const summary = "Triaged the report."
	for name, c := range map[string]struct {
		schema, data string
		// lead is the line above body, both of what came of it, and run what
		// the run itself shows; each is part of the HTML, "" for none.
		lead, body, run string
	}{
		"words":                    {"core.turn.v1", `{"result":"## Reply\n\n**Sorry** about <b>that</b>."}`, summary, "<strong>Sorry</strong> about &lt;b&gt;that&lt;/b&gt;.", "<strong>Sorry</strong>"},
		"words and a report":       {"core.turn.v1", `{"result":"The answer.","report":"The report."}`, summary, "The answer.", "The answer."},
		"words the summary starts": {"core.turn.v1", `{"result":"Triaged the report. It is a bug."}`, "", "Triaged the report. It is a bug.", "It is a bug."},
		"an object":                {"core.turn.v1", `{"result":{"z":"a \u003c b","n":[1,2],"p":"\\u003c"}}`, summary, "<pre><code>{\n  &#34;z&#34;: &#34;a &lt; b&#34;,\n  &#34;n&#34;: [\n    1,\n    2\n  ],\n  &#34;p&#34;: &#34;\\\\u003c&#34;\n}</code></pre>", "<pre><code>"},
		"a number":                 {"core.turn.v1", `{"result":42}`, summary, "<pre><code>42</code></pre>", "42"},
		"false":                    {"core.turn.v1", `{"result":false}`, summary, "<pre><code>false</code></pre>", "false"},
		"an object and a report":   {"core.turn.v1", `{"result":{"ok":true},"report":"The report."}`, "", "The report.", "true"},
		"null":                     {"core.turn.v1", `{"result":null}`, "", summary, ""},
		"blank":                    {"core.turn.v1", `{"result":" \n"}`, "", summary, ""},
		"none":                     {"core.turn.v1", `{"status":"done"}`, "", summary, ""},
		"another schema's":         {"acme.result.v1", `{"result":"Not a turn's."}`, "", summary, ""},
	} {
		f, s, h := setup(t)
		f.runs[0].Outcome = &client.Outcome{Kind: "completed", Summary: summary, Data: &client.Payload{Schema: c.schema, Data: []byte(c.data)}}
		f.runs[0].FinishedAt = "2026-10-28T00:10:00Z"
		f.runs, f.events = f.runs[:1], nil
		w := viewAt(t, h, s, "/work?id="+f.runs[0].WorkID).Work
		if w.Came.Summary != c.lead || !strings.Contains(w.Came.Body, c.body) || w.Came.Since != "" {
			t.Errorf("%s: came %+v", name, w.Came)
		}
		if r := w.Runs[0]; r.Summary != summary || !strings.Contains(r.Result, c.run) || (r.Result == "") != (c.run == "") {
			t.Errorf("%s: run %+v", name, r)
		}
	}
}

// TestRunShowsItsLaunchPhases (#456): a run shows where its launch's time
// went, phase by phase, with each phase's time and any failure, and a
// relaunch after a lost lease under its own label.
func TestRunShowsItsLaunchPhases(t *testing.T) {
	f, s, h := setup(t)
	f.runs[0].Segments = []client.RunSegment{
		{StartedAt: "2026-10-28T00:02:49Z", EndedAt: "2026-10-28T00:04:34Z", Launch: []client.LaunchPhase{
			{Name: "workspace", StartedAt: "2026-10-28T00:02:50Z", EndedAt: "2026-10-28T00:03:31Z", DurationMS: 41000, Outcome: "ok"},
			{Name: "container pin", StartedAt: "2026-10-28T00:04:08Z", EndedAt: "2026-10-28T00:04:08Z", Outcome: "failed"},
		}},
		{StartedAt: "2026-10-28T00:04:34Z", EndedAt: "2026-10-28T00:06:00Z", Recovered: true, Relaunched: true, Launch: []client.LaunchPhase{
			{Name: "executor", StartedAt: "2026-10-28T00:04:34Z", EndedAt: "2026-10-28T00:04:52Z", DurationMS: 18000, Outcome: "ok"},
		}},
	}
	l := viewAt(t, h, s, "/work?id=wrk_1").Work.Turns[0].Launches
	if len(l) != 2 || l[0].Phases[0].Took != 41000 || l[0].Phases[0].Outcome != "" || l[0].Phases[1].Outcome != "failed" || l[1].Label != "Relaunch after a lost lease" || l[1].Phases[0].Name != "executor" {
		t.Fatalf("launches %+v", l)
	}
	f.runs[0].Segments = nil
	if l := viewAt(t, h, s, "/work?id=wrk_1").Work.Turns[0].Launches; len(l) != 0 {
		t.Fatal("a run without launch phases shows a launch")
	}
}

// TestRunSaysWhatItsLaunchIsDoing (#1293): a run whose agent has yet to
// start, or to start again after a wait, says so and what is being done
// meanwhile. The controls: a run at work, and one being recovered, whose
// agent may be, are not starting.
func TestRunSaysWhatItsLaunchIsDoing(t *testing.T) {
	const at = "2026-10-28T00:02:49Z"
	workspace := client.LaunchPhase{Name: "workspace", StartedAt: at}
	done := client.LaunchPhase{Name: "workspace", Step: "cloning the repository", StartedAt: at, EndedAt: at, Outcome: "ok"}
	setup := client.LaunchPhase{Name: "workspace", Step: "running setup", StartedAt: at}
	for name, tc := range map[string]struct {
		state, launch string
		phases        []client.LaunchPhase
		starting      bool
		doing         string
	}{
		"not claimed":      {"pending", "", nil, true, ""},
		"no step":          {"running", "launching", []client.LaunchPhase{workspace}, true, ""},
		"in a step":        {"running", "launching", []client.LaunchPhase{workspace, done, setup}, true, "running setup"},
		"between steps":    {"running", "launching", []client.LaunchPhase{workspace, done}, true, ""},
		"after a wait":     {"running", "resuming", []client.LaunchPhase{workspace, setup}, true, "running setup"},
		"at work":          {"running", "running", []client.LaunchPhase{done}, false, ""},
		"being recovered":  {"running", "recovering", []client.LaunchPhase{workspace, setup}, false, ""},
		"cancelled launch": {"cancelled", "launching", []client.LaunchPhase{setup}, false, ""},
	} {
		r := client.Run{Execution: client.Execution{State: tc.state}, LaunchState: tc.launch, Segments: []client.RunSegment{{StartedAt: at, Launch: []client.LaunchPhase{{Name: "workspace", Step: "an earlier one", StartedAt: at}}}, {StartedAt: at, Launch: tc.phases}}}
		if is, doing := starting(r); is != tc.starting || doing != tc.doing {
			t.Errorf("%s: starting %v, doing %q", name, is, doing)
		}
	}
	rows := launchesOf(client.Run{Segments: []client.RunSegment{{Launch: []client.LaunchPhase{workspace, setup}}}}, t0)[0].Phases
	if len(rows) != 2 || rows[0].Name != "workspace" || rows[1].Name != "running setup" || !rows[1].Inside || !rows[1].Running {
		t.Fatalf("phases %+v", rows)
	}
}

// TestFailedRunSaysWhyAndWhatToDo (#1085): a failed run shows the
// executor's summary with the detail and remedy its outcome carries, in the
// history and in the repair, without the web view knowing its codes.
func TestFailedRunSaysWhyAndWhatToDo(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", ScopeID: "scope_a", State: "ready", Revision: "7"}
	failed := run("exe_2", "wrk_1", "failed", "2026-10-28T01:00:00Z")
	failed.Attempt, failed.FinishedAt = 2, "2026-10-28T01:01:00Z"
	failed.Outcome = &client.Outcome{Kind: "failed", Summary: "The model provider refused the API key",
		Data: &client.Payload{Schema: "acme.result.v1", Data: []byte(`{"reason":"auth","detail":"auth (HTTP 401): Incorrect API key provided: [redacted]","remedy":"Set the key again, then run the turn again."}`)}}
	failed.Retry = &client.RetryStatus{FailureCount: 1, Blocked: true, Exhausted: true}
	f.runs = []client.Run{f.runs[0], failed}
	d := viewAt(t, h, s, "/work?id=wrk_1").Work
	want := failureNote{Summary: "The model provider refused the API key", Detail: "auth (HTTP 401): Incorrect API key provided: [redacted]", Remedy: "Set the key again, then run the turn again."}
	if d.Repair == nil || d.Repair.Failure == nil || *d.Repair.Failure != want || d.Repair.Policy != "Retries used up after 1 failure." {
		t.Fatalf("repair %+v", d.Repair)
	}
	if r := d.Runs[1]; r.Failure == nil || *r.Failure != want || r.Tone != "fail" {
		t.Fatalf("run %+v", r)
	}
	// An outcome with no detail or remedy shows just its summary.
	failed.Outcome.Data = &client.Payload{Schema: "acme.result.v1", Data: []byte(`{"detail":7}`)}
	f.runs[1] = failed
	if r := viewAt(t, h, s, "/work?id=wrk_1").Work.Runs[1]; r.Failure.Detail != "" || r.Failure.Remedy != "" {
		t.Fatalf("a failure without a detail or remedy shows one: %+v", r.Failure)
	}
}

// TestActivityOfAnExecutorWithNoLiveOutput: a running turn whose executor
// shows nothing until it ends, such as shell, says so instead of waiting for
// output that won't come (#1948). One that has yet to write is waited for.
func TestActivityOfAnExecutorWithNoLiveOutput(t *testing.T) {
	f, s, h := setup(t)
	const waiting, atEnd = "Waiting for the first output", "Its output comes when the run ends."
	delete(f.live, "exe_3")
	if a := activityAt(t, h, s, "/run/activity?run=exe_3"); !a.Live || !strings.Contains(a.HTML, waiting) {
		t.Errorf("before its first output: live %v, %s", a.Live, a.HTML)
	}
	f.unsupported = true
	// A resumed run has what its last stretch left, which isn't this one's.
	f.runs[2].Artifacts = []client.Artifact{{ID: "art_log", MediaType: "text/plain", Size: 5}}
	if a := activityAt(t, h, s, "/run/activity?run=exe_3"); !a.Live || !strings.Contains(a.HTML, atEnd) || strings.Contains(a.HTML, waiting) {
		t.Errorf("while it runs: live %v, %s", a.Live, a.HTML)
	}
	if body := do(h, "GET", "/output?run=exe_3", nil, s).Body.String(); !strings.Contains(body, "it comes when the run ends") {
		t.Errorf("its log page doesn't say when there is one:\n%s", body)
	}
	f.runs[2].State = "completed"
	if a := activityAt(t, h, s, "/run/activity?run=exe_3"); a.Live || strings.Contains(a.HTML, atEnd) || !strings.Contains(a.HTML, "pick=log") {
		t.Errorf("once it ended: live %v, %s", a.Live, a.HTML)
	}
}
