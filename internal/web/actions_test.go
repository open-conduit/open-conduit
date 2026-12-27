package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

var testNow = time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC)

func boundRun(work string, n uint32, state, binding string) client.Run {
	r := run("work/"+work+"/attempt/"+itoa(int(n)), work, state, "2026-10-28T01:00:00Z")
	r.Attempt, r.ExecutorBinding = n, binding
	return r
}

func viewWork(state string, hold bool, runs ...client.Run) workView {
	w := client.Work{ID: "w1", State: state, Revision: "4", ScopeID: "sc", CreatedAt: "2026-10-28T00:00:00Z"}
	if hold {
		w.Hold = &client.Hold{Reason: "busy", At: "2026-10-28T02:00:00Z"}
	}
	return newWork(w, runs, nil, testNow)
}

func enabled(cs []control) map[string]bool {
	out := map[string]bool{}
	for _, c := range cs {
		out[c.ID] = c.Enabled
		if !c.Enabled && c.Why == "" {
			out[c.ID+"!nowhy"] = true
		}
	}
	return out
}

// TestStartPastStartedWork: new Work that waits for started Work offers a
// release in its menu, but nothing asks for one; other Work offers none.
func TestStartPastStartedWork(t *testing.T) {
	w := viewWork("ready", false)
	if enabled(controls(w, ""))["release"] {
		t.Fatal("control: a release offered on Work that waits for nothing")
	}
	w.Annotations = []client.Annotation{{Source: "runtime", Name: "waiting", Value: "waiting for started Work to catch up: 2 with unread input (finish_first)"}}
	if got := enabled(controls(w, "")); !got["release"] || !got["hold"] {
		t.Fatalf("offered %v, want release and hold", got)
	}
	if c := primaryControl(w, ""); c != nil {
		t.Fatalf("waiting for started Work asks for %+v", c)
	}
}

// Starting new Work without waiting for started Work says how much of it that
// passes, when it passes any.
func TestReleaseSaysWhatItPasses(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "ready", Revision: "7", ScopeID: "scope_a"}
	for ahead, want := range map[int]string{0: " no longer waits for started Work.", 2: " starts ahead of 2 started Work waiting for a slot."} {
		f.aheadOf = ahead
		w := do(h, "POST", "/work/release", url.Values{"csrf": {s.csrf}, "work": {"wrk_1"}}, s)
		said := ""
		for _, c := range w.Result().Cookies() {
			if c.Name == flashCookie {
				said, _ = url.QueryUnescape(c.Value)
			}
		}
		if w.Code != http.StatusSeeOther || !strings.Contains(said, want) {
			t.Fatalf("ahead of %d: %d %q, want %q", ahead, w.Code, said, want)
		}
	}
}

func TestControlsFollowTheRuntimeRules(t *testing.T) {
	failed := boundRun("w1", 1, "failed", "agent")
	failed.Retry = &client.RetryStatus{FailureCount: 3, Blocked: true, Exhausted: true}
	cases := []struct {
		name string
		w    workView
		on   []string
		off  []string
	}{
		// HoldWork refuses running Work; a running turn can be cancelled.
		// A running turn can be interrupted, keeping the Work.
		{"running", viewWork("running", false, boundRun("w1", 1, "running", "agent")), []string{"interrupt", "cancel-turn", "cancel-work", "attach"}, []string{"hold", "retry", "wake"}},
		// RetryWork needs ready Work with retry state and every attempt ended.
		{"failed, retry exhausted", viewWork("ready", false, failed), []string{"retry", "hold", "cancel-work"}, []string{"cancel-turn", "wake"}},
		{"operator-cancelled turn", viewWork("ready", false, boundRun("w1", 1, "cancelled", "agent")), []string{"retry"}, nil},
		{"queued after a completed turn", viewWork("ready", false, boundRun("w1", 1, "completed", "agent")), []string{"hold"}, []string{"retry"}},
		// A parked attempt may be held, not retried, and can be cancelled.
		{"parked", viewWork("waiting", false, boundRun("w1", 1, "parked", "agent")), []string{"hold", "wake", "cancel-turn"}, []string{"retry", "interrupt"}},
		// Wake only while waiting, and not while held.
		{"waiting and held", viewWork("waiting", true, boundRun("w1", 1, "completed", "agent")), []string{"release"}, []string{"wake"}},
		{"closed", viewWork("completed", false, boundRun("w1", 1, "completed", "agent")), nil, []string{"retry", "hold", "wake", "attach", "interrupt", "cancel-turn", "cancel-work"}},
		{"no turn yet", viewWork("ready", false), []string{"hold"}, []string{"attach", "retry"}},
	}
	for _, c := range cases {
		got := enabled(controls(c.w, ""))
		for _, id := range c.on {
			if !got[id] {
				t.Errorf("%s: %s should be offered: %v", c.name, id, got)
			}
		}
		for _, id := range c.off {
			if got[id] {
				t.Errorf("%s: %s should not be offered", c.name, id)
			}
		}
		for k := range got {
			if strings.HasSuffix(k, "!nowhy") {
				t.Errorf("%s: %s is unavailable without saying why", c.name, k)
			}
		}
	}
}

// Work at a usage limit goes on by itself: it is no repair, asks nobody for
// anything, and may be moved to an agent on another account.
func TestWorkAtAUsageLimit(t *testing.T) {
	f, s, h := setup(t)
	hold := &client.Hold{EventID: "h", Kind: client.HoldUsageLimit, Reason: "Claude Code is at its usage limit until 05:46. It carries on by itself then.", Until: "2026-12-25T05:48:00Z", ResetsAt: "2026-12-25T05:46:00Z", Account: "claude-plan", CarryOn: []string{"api"}}
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "ready", Revision: "7", ScopeID: "scope_a", Hold: hold}
	stopped := boundRun("wrk_1", 1, "failed", "agent")
	stopped.LaunchState = "usage_limit"
	v := newWork(f.work["wrk_1"], []client.Run{stopped}, nil, time.Now())
	if v.Disp.Kind != "held" || v.Disp.Detail != hold.Reason {
		t.Fatalf("reads as %+v", v.Disp)
	}
	if got := enabled(controls(v, "")); !got["release"] || got["retry"] {
		t.Fatalf("offered %v, want a release and no retry", got)
	}
	if d := attention([]workView{v}, time.Now()); len(d.Held) != 0 {
		t.Fatal("Needs you lists Work that goes on by itself")
	}
	free := f.work["wrk_1"]
	free.Hold = nil
	if v := newWork(free, []client.Run{stopped}, nil, time.Now()); v.Disp.Kind == "repair" {
		t.Fatalf("once released it reads as %+v", v.Disp)
	}

	confirm := func(binding string) string {
		t.Helper()
		w := do(h, "GET", "/work/confirm?part=1&"+url.Values{"action": {"carry-on"}, "id": {"wrk_1"}, "binding": {binding}, "back": {"/"}}.Encode(), nil, s)
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	if b := confirm("api"); !strings.Contains(b, "Carry on with api") || !strings.Contains(b, "doesn't have the conversation so far") || !strings.Contains(b, `name="binding" value="api"`) {
		t.Fatalf("the confirmation: %s", b)
	}
	if b := confirm("other"); strings.Contains(b, "<form") {
		t.Fatalf("a binding the hold doesn't offer can be chosen: %s", b)
	}
	w := do(h, "POST", "/work/rebind", url.Values{"csrf": {s.csrf}, "work": {"wrk_1"}, "binding": {"api"}}, s)
	if w.Code != http.StatusSeeOther || strings.Join(f.controls, ",") != "rebind:api wrk_1@7" {
		t.Fatalf("%d %v", w.Code, f.controls)
	}
	if rs := s.receipts.list(testNonce(s)); len(rs) != 1 || rs[0].Summary != "Carry on with api" {
		t.Fatalf("receipts %+v", rs)
	}
}

// Work held for an outage goes on by itself too.
func TestWorkHeldForAnOutage(t *testing.T) {
	hold := &client.Hold{EventID: "h", Kind: client.HoldOutage, Reason: "Waiting for Anthropic to answer. Next try at 10:42.", Until: "2026-12-26T10:42:00Z", Account: "claude-plan"}
	work := client.Work{ID: "wrk_1", State: "ready", Revision: "7", ScopeID: "scope_a", Hold: hold}
	stopped := boundRun("wrk_1", 1, "failed", "agent")
	stopped.LaunchState = "outage"
	v := newWork(work, []client.Run{stopped}, nil, time.Now())
	if v.Disp.Kind != "held" || v.Disp.Detail != hold.Reason {
		t.Fatalf("reads as %+v", v.Disp)
	}
	if got := enabled(controls(v, "")); !got["release"] || got["retry"] {
		t.Fatalf("offered %v, want a release and no retry", got)
	}
	if d := attention([]workView{v}, time.Now()); len(d.Held) != 0 {
		t.Fatal("Needs you lists Work that goes on by itself")
	}
	work.Hold = nil
	if v := newWork(work, []client.Run{stopped}, nil, time.Now()); v.Disp.Kind == "repair" {
		t.Fatalf("once released it reads as %+v", v.Disp)
	}
}

// Work held for capacity goes on by itself too, so nobody is asked for it,
// whatever version placed the hold (#1848). What a person, a budget, a start
// gate, admission or a missing secret holds is still listed. Releasing one that
// is only tried again says that it may be held again.
func TestNeedsYouLeavesOutWorkHeldForCapacity(t *testing.T) {
	for _, c := range []struct {
		name   string
		hold   client.Hold
		listed bool
		again  string
	}{
		{"capacity", client.Hold{Kind: client.HoldCapacity, Reason: "Waiting for container capacity. Next try at 10:42.", Until: "2026-12-26T10:42:00Z", Capacity: "container"}, false, "If there is still no room, the Work is held again."},
		{"an earlier version's", client.Hold{Kind: client.HoldCapacity, Reason: "Waiting for container capacity."}, false, "If there is still no room, the Work is held again."},
		{"a person", client.Hold{Reason: "not yet"}, true, ""},
		{"a budget", client.Hold{Kind: "budget"}, true, ""},
		{"a start gate", client.Hold{Kind: "gate"}, true, ""},
		{"admission", client.Hold{Kind: client.HoldAdmission}, true, ""},
		{"a secret", client.Hold{Kind: client.HoldSecret}, true, "If the secret still isn't stored, the Work is held again."},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, s, h := setup(t)
			c.hold.EventID, c.hold.At = "h", "2026-12-26T10:40:00Z"
			f.work = map[string]client.Work{"wrk_1": {ID: "wrk_1", State: "ready", Revision: "7", ScopeID: "scope_a", Hold: &c.hold}}
			if n := len(viewAt(t, h, s, "/attention").Needs.Held); (n == 1) != c.listed {
				t.Errorf("Needs you lists %d held, want it listed: %v", n, c.listed)
			}
			b := do(h, "GET", "/work/confirm?part=1&action=release&id=wrk_1&back=/", nil, s).Body.String()
			if !strings.Contains(b, "Removes the hold") || strings.Contains(b, "is held again.") != (c.again != "") || !strings.Contains(b, c.again) {
				t.Errorf("the confirmation doesn't end with %q: %s", c.again, b)
			}
		})
	}
}

func TestRebindOnlyForReadyWorkWhoseBindingIsGone(t *testing.T) {
	bindings := []client.Binding{{Name: "agent-opus", Executor: "claude-code"}}
	ready := viewWork("ready", false, boundRun("w1", 1, "failed", "agent-sonnet"))
	if got := pinnedBinding(ready, bindings); got != "agent-sonnet" {
		t.Fatalf("pinned: %q", got)
	}
	cs := enabled(controls(ready, "agent-sonnet"))
	if !cs["rebind"] || cs["retry"] {
		t.Fatalf("rebind before retry: %v", cs)
	}
	if got := pinnedBinding(viewWork("ready", false, boundRun("w1", 1, "failed", "agent-opus")), bindings); got != "" {
		t.Fatalf("binding still there: %q", got)
	}
	if got := pinnedBinding(viewWork("waiting", false, boundRun("w1", 1, "parked", "agent-sonnet")), bindings); got != "" {
		t.Fatalf("parked Work cannot be rebound: %q", got)
	}
	if got := pinnedBinding(ready, nil); got != "" {
		t.Fatalf("unknown bindings: %q", got)
	}
}

func TestControlsSendRevisionKeyReasonAndChoices(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "waiting", Revision: "7", ScopeID: "scope_a", CorrelationKeys: []client.Key{{Source: "github", ExternalID: "issue/12"}}}
	post := func(path string, form url.Values) *http.Response {
		form.Set("csrf", s.csrf)
		form.Set("work", "wrk_1")
		w := do(h, "POST", path, form, s)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w.Result()
	}
	post("/work/hold", url.Values{"reason": {"Waiting on a product decision"}})
	post("/work/cancel", url.Values{"reason": {"  "}})
	post("/work/retry", url.Values{})
	post("/work/wake", url.Values{"type": {"github.check_suite.completed"}})
	post("/work/rebind", url.Values{"binding": {"agent-opus"}})
	want := "hold wrk_1@7,cancel wrk_1@7,retry wrk_1@7,wake:github.check_suite.completed wrk_1@7 github/issue/12,rebind:agent-opus wrk_1@7"
	if strings.Join(f.controls, ",") != want {
		t.Fatalf("controls: %v", f.controls)
	}
	// The agent reads a retry's reason, so none is made up for it (#1725).
	if strings.Join(f.reasons, "|") != "Waiting on a product decision|Cancelled from the web view|" {
		t.Fatalf("reasons: %q", f.reasons)
	}
	// A wake without a type is refused before it reaches the daemon.
	f.controls = nil
	w := do(h, "POST", "/work/wake", url.Values{"csrf": {s.csrf}, "work": {"wrk_1"}}, s)
	if w.Code != http.StatusSeeOther || len(f.controls) != 0 {
		t.Fatalf("typeless wake: %d %v", w.Code, f.controls)
	}
	// Each change is this session's receipt, newest first, with its call.
	rs := s.receipts.list(testNonce(s))
	if len(rs) != 5 || rs[0].Call != "POST /v1/work/wrk_1/rebind" || rs[0].Event != "evt_rebind:agent-opus" || rs[4].Summary != "Hold · “Waiting on a product decision”" {
		t.Fatalf("receipts: %+v", rs)
	}
}

// TestInterruptConfirmation: interrupting a running turn says the Work and
// its queued input stay, and posts the Work control; with no turn running
// the dialog says why and offers no submit.
func TestInterruptConfirmation(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "running", Revision: "7", ScopeID: "scope_a", Display: &client.Display{Ref: "#88", Title: "Fix the flaky test"}}
	live := run("exe_9", "wrk_1", "running", "2026-10-28T01:00:00Z")
	live.Attempt = 4
	f.runs = []client.Run{live}
	part := do(h, "GET", "/work/confirm?action=interrupt&id=wrk_1&back=%2F&part=1", nil, s).Body.String()
	for _, want := range []string{"Interrupt #88&#39;s running turn", "Stops turn 4 now", "starts the next turn", `action="/work/interrupt"`, "POST /v1/work/wrk_1/interrupt"} {
		if !strings.Contains(part, want) {
			t.Errorf("dialog lacks %q:\n%s", want, part)
		}
	}
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "ready", Revision: "8"}
	f.runs = []client.Run{run("exe_9", "wrk_1", "completed", "2026-10-28T01:00:00Z")}
	part = do(h, "GET", "/work/confirm?action=interrupt&id=wrk_1&back=%2F&part=1", nil, s).Body.String()
	if !strings.Contains(part, "No turn is running") || strings.Contains(part, `action="/work/interrupt"`) {
		t.Fatalf("interrupt with no running turn:\n%s", part)
	}
}

func TestReceiptsAreBounded(t *testing.T) {
	var l receiptLog
	for i := range maxReceipts + 5 {
		l.add("one", receipt{Summary: itoa(i)})
	}
	if got := l.list("one"); len(got) != maxReceipts || got[0].Summary != itoa(maxReceipts+4) {
		t.Fatalf("receipts: %d, newest %q", len(got), got[0].Summary)
	}
	// A session sees only its own, and the oldest session goes first.
	if got := l.list("two"); len(got) != 0 {
		t.Fatalf("another session's receipts: %+v", got)
	}
	for i := range maxReceiptSessions {
		l.add("s"+itoa(i), receipt{Summary: "x"})
	}
	if len(l.list("one")) != 0 || len(l.list("s0")) != 1 || len(l.sessions) != maxReceiptSessions {
		t.Fatalf("sessions kept: %d", len(l.sessions))
	}
}

func TestConfirmationPageAndDialog(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "ready", Revision: "7", ScopeID: "scope_a", Display: &client.Display{Ref: "#88", Title: "Fix the flaky test"}}
	failed := run("exe_9", "wrk_1", "failed", "2026-10-28T01:00:00Z")
	failed.Attempt, failed.Outcome = 3, &client.Outcome{Kind: "failed", Summary: "dial tcp: lookup api.github.com: no such host"}
	failed.Retry = &client.RetryStatus{FailureCount: 3, Blocked: true, Exhausted: true}
	f.runs = []client.Run{failed}

	// Without script: a page with the form, returning where it came from.
	body := do(h, "GET", "/work/confirm?action=retry&id=wrk_1&back=%2Fattention", nil, s).Body.String()
	for _, want := range []string{"Run #88 again", "Last failure · turn 3", "no such host", `action="/work/retry"`, `name="back" value="/attention"`, "POST /v1/work/wrk_1/retry", "expected_revision 7", "The failure count (3) resets"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "Simulated") || strings.Contains(body, "<dialog class=\"dialog\" aria") {
		t.Error("page shows a simulation tag or a dialog")
	}
	// With script: just the dialog.
	part := do(h, "GET", "/work/confirm?action=cancel-work&id=wrk_1&back=%2F&part=1", nil, s).Body.String()
	if !strings.HasPrefix(strings.TrimSpace(part), `<dialog class="dialog tone-danger"`) || !strings.Contains(part, "Cancel #88 for good") || strings.Contains(part, "<html") {
		t.Fatalf("dialog:\n%s", part)
	}
	if strings.Contains(part, "type to confirm") || strings.Contains(part, "Type ") {
		t.Fatal("cancel asks to type to confirm")
	}
	// A control the runtime would refuse says why and offers no submit.
	part = do(h, "GET", "/work/confirm?action=wake&id=wrk_1&back=%2F&part=1", nil, s).Body.String()
	if !strings.Contains(part, "Only waiting Work has a wait to wake") || strings.Contains(part, "/work/wake") {
		t.Fatalf("refused wake:\n%s", part)
	}
	// A back that would leave the view goes home.
	if body := do(h, "GET", "/work/confirm?action=hold&id=wrk_1&back=%2F%2Fevil.example", nil, s).Body.String(); !strings.Contains(body, `name="back" value="/"`) {
		t.Fatal("back not confined to the view")
	}
	if w := do(h, "GET", "/work/confirm?action=delete&id=wrk_1", nil, s); w.Code != http.StatusNotFound {
		t.Fatalf("unknown action: %d", w.Code)
	}
}

func TestWakeOffersTheWaitsTypes(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "waiting", Revision: "7"}
	f.waits = []client.Wait{{ID: "wait/1", WorkID: "wrk_1", State: "active", Match: client.Match{Types: []string{"slack.message.reply", "slack.reaction"}}}}
	part := do(h, "GET", "/work/confirm?action=wake&id=wrk_1&part=1", nil, s).Body.String()
	if !strings.Contains(part, "<option>slack.message.reply</option>") || !strings.Contains(part, "from the active Wait") {
		t.Fatalf("wake:\n%s", part)
	}
}

func TestWakeCarriesAKeyTheWaitMatches(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "waiting", Revision: "7", CorrelationKeys: []client.Key{{Source: "slack", ExternalID: "T1/C1/1"}}}
	f.waits = []client.Wait{{ID: "wait/1", WorkID: "wrk_1", State: "active", Match: client.Match{Keys: []client.Key{{Source: "slack", ExternalID: "T1/C1/1"}, {Source: "github", ExternalID: "pr/9"}}, Types: []string{"slack.reaction"}}}}
	part := do(h, "GET", "/work/confirm?action=wake&id=wrk_1&part=1", nil, s).Body.String()
	if !strings.Contains(part, `<option value="1">github · pr/9</option>`) {
		t.Fatalf("wake keys:\n%s", part)
	}
	send := func(key string) int {
		form := url.Values{"csrf": {s.csrf}, "work": {"wrk_1"}, "type": {"slack.reaction"}}
		if key != "" {
			form.Set("key", key)
		}
		return do(h, "POST", "/work/wake", form, s).Code
	}
	if c := send(""); c != http.StatusSeeOther {
		t.Fatalf("default key: %d", c)
	}
	if c := send("1"); c != http.StatusSeeOther {
		t.Fatalf("chosen key: %d", c)
	}
	send("5") // not one the Wait matches: refused before the daemon
	want := "wake:slack.reaction wrk_1@7 slack/T1/C1/1,wake:slack.reaction wrk_1@7 github/pr/9"
	if got := strings.Join(f.controls, ","); got != want {
		t.Fatalf("controls: %s", got)
	}
}

func TestAnExtensionActionFromTheMenu(t *testing.T) {
	f, s, h := setup(t)
	f.work["wrk_1"] = client.Work{ID: "wrk_1", State: "waiting", Revision: "7"}
	f.actions["wrk_1"] = []client.Action{{Provider: "acme/approvals", ID: "approve", Label: "Approve the refund", Prompt: "decision", Choices: []string{"Approve", "Decline"}}}
	part := do(h, "GET", "/work/confirm?action=ext&id=wrk_1&provider=acme%2Fapprovals&ext=approve&back=%2Fwork&part=1", nil, s).Body.String()
	for _, want := range []string{"Approve the refund", "Offered by approvals", `value="Decline"`, `name="back" value="/work"`, "POST /v1/work/wrk_1/actions/acme%2Fapprovals/approve"} {
		if !strings.Contains(part, want) {
			t.Errorf("ext dialog lacks %q:\n%s", want, part)
		}
	}
}

// TestMenuOffersActionsThenControls: the menu lists what extensions offer,
// then the operator controls with why one is off, the destructive ones last;
// Work that stopped has the repair as its primary action, and Work waiting
// for a person links to the question.
func TestMenuOffersActionsThenControls(t *testing.T) {
	m := rowMaker{sources: testSources, scope: scopeNamer(nil), bindings: func(string) []client.Binding { return nil }, back: "/", now: testNow}
	failed := boundRun("w1", 2, "failed", "agent")
	failed.Retry = &client.RetryStatus{Blocked: true, Exhausted: true}
	w := viewWork("ready", false, failed)
	w.Actions = []client.Action{{Provider: "x/y", ID: "go", Label: "Do the thing"}}
	r := m.row(w)
	if a := r.Menu[0]; a.Label != "Do the thing" || a.Note != "from y" || !a.Extension {
		t.Errorf("first item %+v", a)
	}
	if last := r.Menu[len(r.Menu)-1]; last.Label != "Cancel Work" || !last.Destructive || last.Href == "" {
		t.Errorf("last item %+v", last)
	}
	for _, it := range r.Menu {
		if it.Href == "" && it.Note == "" {
			t.Errorf("%q is off without saying why", it.Label)
		}
	}
	if r.Primary == nil || r.Primary.Label != "Run again" || !strings.Contains(r.Primary.Href, "action=retry") {
		t.Errorf("primary %+v", r.Primary)
	}
	w.State, w.Disp = "waiting", disposition{Kind: "decision", Group: "attention"}
	if r := m.row(w); r.Primary == nil || r.Primary.Label != "Answer" || r.Primary.Href != "/work?id=w1" {
		t.Errorf("a decision's primary %+v", r.Primary)
	}
}
