package web

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// flowing puts the Work of a flow across two projects in the example: an app's
// issue that opened a pull request, one for a person and one in the site's
// project, and carried on after each. over is once it has all finished; else the
// site's pull request is being reviewed.
func flowing(f *fake, over bool) {
	at := func(ago time.Duration) string { return exampleNow.Add(-ago).Format(time.RFC3339) }
	const m, h = time.Minute, time.Hour
	state := "waiting"
	if over {
		state = "completed"
	}
	f.work["w-flow"] = client.Work{ID: "w-flow", Kind: "github.issue", ScopeID: "app", State: state, Revision: "9", CreatedAt: at(6 * h), UpdatedAt: at(m), CorrelationKeys: []client.Key{{Source: "github", ExternalID: "issue/10"}},
		Display: &client.Display{Title: "Add usage reports", Ref: "#10", Requester: "Priya", Links: []client.DisplayLink{{Label: "Issue #10", URL: "https://example.com/app/issues/10"}}}}
	f.scopes = append(f.scopes, client.Scope{ID: "app", Name: "app", Enabled: true}, client.Scope{ID: "site", Name: "site", Enabled: true})
	if !over {
		f.waits = append(f.waits, client.Wait{ID: "wt-flow", WorkID: "w-flow", State: "active", Description: "#20 in site to close", CreatedAt: at(64 * m), Match: client.Match{Types: []string{"github.dependency.met"}}})
	}
	box := func(id, scope, ref, title, state string, from, to time.Duration, works ...string) client.FlowBox {
		b := client.FlowBox{ID: id, Stage: 1, ScopeID: scope, ScopeName: scope, Ref: ref, Title: title, State: state, WorkIDs: works, StartedAt: at(from), Here: len(works) == 1 && works[0] == "w-flow"}
		if state == "finished" {
			b.EndedAt = at(to)
		}
		kind, n, _ := strings.Cut(ref, "#")
		label, path := "Issue #"+n, "/issues/"
		if kind != "" {
			label, path = ref, "/pull/"
		}
		b.Links = []client.DisplayLink{{Label: label, URL: "https://example.com/" + scope + path + n}}
		return b
	}
	happened := func(b client.FlowBox, words ...string) client.FlowBox { b.Words = words; return b }
	forPerson := func(b client.FlowBox) client.FlowBox {
		b.Words, b.ForPerson = []string{"closed"}, true
		return b
	}
	stage := func(b client.FlowBox, n int, after ...client.FlowReason) client.FlowBox {
		b.Stage, b.After = n, after
		return b
	}
	first := box("a", "app", "#10", "Add usage reports", "finished", 6*h, 5*h+48*m, "w-flow")
	first.AskedBy = "Priya"
	v := client.WorkFlow{WorkID: "w-flow", Boxes: []client.FlowBox{first,
		forPerson(box("c", "app", "#11", "Approve the wording", "finished", 5*h+50*m, 70*m)),
		happened(box("b", "app", "PR #12", "Build it, switched off", "finished", 5*h+49*m, 5*h+31*m, "w-review-12"), "approved", "merged"),
		stage(box("d", "app", "#10", "Add usage reports", "finished", 69*m, 64*m, "w-flow"), 2, client.FlowReason{Kind: "item", Text: "#11 was closed"}, client.FlowReason{Kind: "person", Text: "Priya commented on the issue"}),
	}, Links: []client.FlowLink{{From: "a", To: "c", Kind: "opened"}, {From: "a", To: "b", Kind: "opened"}, {From: "c", To: "d", Kind: "woke", For: "#11 to close"}, {From: "d", To: "e", Kind: "opened"}}}
	if over {
		v.Boxes = append(v.Boxes, happened(box("e", "site", "#20", "Publish the wording", "finished", 65*m, 36*m, "w-site"), "closed"),
			happened(box("f", "site", "PR #21", "The new wording", "finished", 52*m, 37*m, "w-review-21"), "approved", "merged"),
			stage(box("g", "app", "#10", "Add usage reports", "finished", 36*m, 6*m, "w-flow"), 3, client.FlowReason{Kind: "item", Text: "site #20 was closed"}),
			happened(box("h", "app", "PR #13", "Switch it on", "finished", 30*m, 8*m, "w-review-13"), "approved", "merged"))
		v.Links = append(v.Links, client.FlowLink{From: "e", To: "f", Kind: "opened"}, client.FlowLink{From: "f", To: "g", Kind: "woke", For: "#20 in site to close"}, client.FlowLink{From: "g", To: "h", Kind: "opened"})
	} else {
		waits := stage(box("g", "app", "#10", "Add usage reports", "waiting", 64*m, 0, "w-flow"), 3)
		waits.Detail = "#20 in site to close"
		v.Boxes = append(v.Boxes, box("e", "site", "#20", "Publish the wording", "open", 65*m, 0, "w-site"), waits, box("f", "site", "PR #21", "The new wording", "running", 12*m, 0, "w-review-21"))
		v.Links = append(v.Links, client.FlowLink{From: "e", To: "g", Kind: "woke", For: "#20 in site to close"}, client.FlowLink{From: "e", To: "f", Kind: "opened"})
	}
	f.flows = map[string]client.WorkFlow{"w-flow": v}
}

// closedTo is the flow to somebody who may not read the site's project, with the
// app's own pull request erased and more than the flow holds.
func closedTo(f *fake) {
	v := f.flows["w-flow"]
	for i, b := range v.Boxes {
		switch b.ID {
		case "e", "f":
			v.Boxes[i] = client.FlowBox{ID: b.ID, Hidden: true, Stage: 1, State: b.State}
		case "b":
			v.Boxes[i] = client.FlowBox{ID: b.ID, Erased: true, Stage: 1, State: b.State, ScopeID: "app", ScopeName: "app", WorkIDs: b.WorkIDs, StartedAt: b.StartedAt, EndedAt: b.EndedAt}
		case "g":
			v.Boxes[i].After = []client.FlowReason{{Kind: "item"}}
		}
	}
	v.LeftOut = 3
	f.flows["w-flow"] = v
}

// A flow of one box says nothing that its Work's page doesn't.
func TestFlowOfOneBoxIsNotShown(t *testing.T) {
	if v := flowOf(client.WorkFlow{Boxes: []client.FlowBox{{ID: "a", State: "running"}}}); v != nil {
		t.Fatalf("drawn: %+v", v)
	}
}
