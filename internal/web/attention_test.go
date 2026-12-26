package web

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

func TestNeedsYouShowsWhatIsBlockedOnAPerson(t *testing.T) {
	f, s, h := setup(t)
	failed := run("work/rep/attempt/2", "rep", "failed", "2026-10-28T01:00:00Z")
	failed.Attempt, failed.FinishedAt = 2, "2026-10-28T01:30:00Z"
	failed.Outcome = &client.Outcome{Kind: "failed", Summary: "go test failed"}
	failed.Retry = &client.RetryStatus{FailureCount: 3, Blocked: true, Exhausted: true}
	f.runs = []client.Run{failed}
	f.work = map[string]client.Work{
		// An extension nobody here has heard of offers a decision.
		"ask": {ID: "ask", Kind: "acme.ticket", ScopeID: "sc", State: "waiting", Revision: "2", UpdatedAt: "2026-10-28T02:00:00Z", Display: &client.Display{Ref: "T-9", Title: "Refund for order 4411", Requester: "dana"}},
		"rep": {ID: "rep", ScopeID: "sc", State: "ready", Revision: "5", Display: &client.Display{Ref: "#117", Title: "Flaky DNS"}},
		"hld": {ID: "hld", ScopeID: "sc", State: "ready", Revision: "1", Hold: &client.Hold{Reason: "Waiting on a product decision", At: "2026-10-28T00:00:00Z"}, Display: &client.Display{Title: "Rename the CLI"}},
		"old": {ID: "old", ScopeID: "sc", State: "waiting", Revision: "1", UpdatedAt: "2026-10-25T00:00:00Z", Display: &client.Display{Title: "Nightly report"}},
		"ok":  {ID: "ok", ScopeID: "sc", State: "completed", Revision: "1"},
	}
	f.waits = []client.Wait{{ID: "wait/o", WorkID: "old", State: "active", CreatedAt: "2026-10-25T00:00:00Z", Description: "until Mon 09:00"}}
	approve := client.Action{Provider: "acme/approvals", ID: "approve", Label: "Approve or decline", Prompt: "decision", Choices: []string{"Approve", "Decline"}, Awaited: true}
	note := client.Action{Provider: "acme/approvals", ID: "note", Label: "Add a note", Prompt: "note"}
	// "old" sleeps on a timer; the standing message it offers is something
	// a person may do any time, not something it waits for (#518).
	message := client.Action{Provider: "acme/assist", ID: "message", Label: "Send a message", Prompt: "your message"}
	f.actions = map[string][]client.Action{"ask": {approve, note}, "old": {message}}
	f.panels = map[string][]client.Panel{"ask": {{Provider: "acme/approvals", ID: "refund", Title: "Refund needs approval", Sections: []client.PanelSection{{Text: "Customer asks for €40 back.\n\nOrder shipped late."}, {Actions: []client.Action{approve}}}}}}
	s.receipts.add(testNonce(s), receipt{Summary: "Hold · “busy”", Call: "POST /v1/work/hld/hold", Event: "evt_9", WorkID: "hld"})

	d := viewAt(t, h, s, "/attention").Needs
	if len(d.Decisions) != 1 || len(d.Repairs) != 1 || len(d.Held) != 1 || len(d.Watch) != 1 || len(d.Receipts) != 1 {
		t.Fatalf("needs you: %+v", d)
	}
	ask := d.Decisions[0]
	if ask.ID != "ask" || ask.Requester != "dana" || len(ask.Panels) != 1 || ask.Panels[0].Title != "Refund needs approval" {
		t.Errorf("decision %+v", ask)
	}
	// The action no panel shows is offered on its own.
	if len(ask.Extra) != 1 || ask.Extra[0].ID != "note" {
		t.Errorf("extra actions %+v", ask.Extra)
	}
	if r := d.Repairs[0]; r.ID != "rep" || r.Failure == nil || r.Failure.Summary != "go test failed" || r.History != "/work?id=rep&turn=2" || r.Primary == nil || r.Primary.Label != "Run again" {
		t.Errorf("repair %+v", r)
	}
	if x := d.Held[0]; x.Reason != "Waiting on a product decision" || !strings.Contains(x.Release, "action=release") {
		t.Errorf("held %+v", x)
	}
	// Work offering only a standing action waits on its own.
	if x := d.Watch[0]; x.ID != "old" || x.Line != "Waiting until Mon 09:00" {
		t.Errorf("watch %+v", x)
	}
	if x := d.Receipts[0]; x.Summary != "Hold · “busy”" || x.Call != "POST /v1/work/hld/hold" || x.Event != "evt_9" || x.Work != "Rename the CLI" {
		t.Errorf("receipt %+v", x)
	}
	if body := do(h, "GET", "/attention", nil, s).Body.String(); !strings.Contains(body, `<span class="nav-count" aria-label="2 items">2</span>`) {
		t.Error("nav count missing")
	}
	// The nav count is the attention group, as the Work list counts it.
	n := 0
	for _, w := range s.cachedWorld(t.Context(), false).Works {
		if w.Disp.Group == "attention" {
			n++
		}
	}
	if n != 2 || s.needsYou(t.Context()) != n {
		t.Fatalf("attention %d, nav %d", n, s.needsYou(t.Context()))
	}
}

func TestNeedsYouAllClear(t *testing.T) {
	f, s, h := setup(t)
	f.work = map[string]client.Work{"ok": {ID: "ok", State: "completed", Revision: "1"}}
	if d := viewAt(t, h, s, "/attention").Needs; len(d.Decisions)+len(d.Repairs)+len(d.Held)+len(d.Watch)+len(d.Receipts) != 0 {
		t.Fatalf("all clear: %+v", d)
	}
	if strings.Contains(do(h, "GET", "/attention", nil, s).Body.String(), "nav-count") {
		t.Fatal("a count of nothing")
	}
}

// Open Work that couldn't be read may need somebody, so the page says it
// couldn't be read, on its own and as a tab of the Work list (#1746).
func TestNeedsYouUnread(t *testing.T) {
	for _, script := range []string{"", barScript} {
		f, s := example(t)
		s, err := New(f, Options{Addr: addr, Now: s.opts.Now, BarScript: script})
		if err != nil {
			t.Fatal(err)
		}
		h := s.Handler(addr)
		for _, unread := range []bool{true, false} {
			f.refuse = map[string]bool{"works+runs " + openStates: unread}
			v := viewAt(t, h, s, "/attention")
			if v.Needs.Unread != unread || (v.Error != "") != unread || (len(v.Needs.Decisions) == 0) != unread {
				t.Errorf("bar %q, refused %v: unread %v, error %q, %d decisions", script, unread, v.Needs.Unread, v.Error, len(v.Needs.Decisions))
			}
			if tabs := v.Needs.Tabs; (len(tabs) > 0) != (script != "") {
				t.Errorf("bar %q: tabs %+v", script, tabs)
			}
		}
	}
}
