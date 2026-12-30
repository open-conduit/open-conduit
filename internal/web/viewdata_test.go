package web

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// exampleNow is when the example is read.
var exampleNow = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

// example is a daemon with Work in every state the pages draw.
func example(t *testing.T) (*fake, *Server) {
	t.Helper()
	at := func(ago time.Duration) string { return exampleNow.Add(-ago).Format(time.RFC3339) }
	const m, h, d = time.Minute, time.Hour, 24 * time.Hour
	cost, in, out := 1.84, uint64(412_000), uint64(9_300)
	f := newFake()
	f.scopes = []client.Scope{{ID: "shop", Name: "Shop", Enabled: true, Bindings: []client.Binding{{Name: "agent", Executor: "claude-code"}}}}
	f.actions, f.panels, f.content, f.live = map[string][]client.Action{}, map[string][]client.Panel{}, map[string]string{}, map[string]client.LiveRun{}
	f.work, f.runs, f.titles = map[string]client.Work{}, nil, []client.ExtensionTitle{{Name: "github", Title: "GitHub"}, {Name: "slack", Title: "Slack"}}
	work := func(id, state, title, ref string, opened time.Duration) client.Work {
		w := client.Work{ID: id, Kind: "github.issue", ScopeID: "shop", State: state, Revision: "4", CreatedAt: at(opened), UpdatedAt: at(m),
			CorrelationKeys: []client.Key{{Source: "github", ExternalID: "acme/shop" + ref}},
			Display:         &client.Display{Title: title, Ref: ref, Requester: "Priya", Links: []client.DisplayLink{{Label: "Issue " + ref, URL: "https://example.com/issues/" + strings.TrimPrefix(ref, "#")}}}}
		f.work[id] = w
		return w
	}
	turn := func(work string, n uint32, state, trigger string, segs ...client.RunSegment) client.Run {
		r := run(work+"/"+string(rune('0'+n)), work, state, segs[0].StartedAt)
		r.Attempt, r.ScopeID, r.Executor, r.ExecutorBinding, r.ConfigGeneration, r.Inputs = n, "shop", "claude-code", "agent", "12", 1
		r.Trigger, r.Segments, r.StartedAt = &client.Trigger{ID: work + "-e" + string(rune('0'+n)), Type: trigger, Source: "github"}, segs, segs[0].StartedAt
		for _, s := range segs {
			if s.EndedAt != "" {
				r.ActiveMS += parseTime(s.EndedAt).Sub(parseTime(s.StartedAt)).Milliseconds()
			}
		}
		last := segs[len(segs)-1]
		if last.EndedAt != "" && state != "running" {
			r.FinishedAt, r.UpdatedAt = last.EndedAt, last.EndedAt
		}
		r.Usage = &client.Usage{InputTokens: &in, OutputTokens: &out, Cost: &cost, Currency: "USD"}
		return r
	}
	seg := func(from, to time.Duration) client.RunSegment {
		s := client.RunSegment{StartedAt: at(from)}
		if to > 0 {
			s.EndedAt = at(to)
		}
		return s
	}
	done := func(r client.Run, kind, summary string) client.Run {
		r.Outcome = &client.Outcome{Kind: kind, Summary: summary}
		return r
	}

	// Waiting: two turns, the first parked twice.
	work("w-wait", "waiting", "Fix the `date` format in receipts", "#214", 14*h)
	parked := func(s client.RunSegment, wake string) client.RunSegment {
		s.Parked, s.WakeEventID = true, wake
		return s
	}
	s1, s2 := parked(seg(14*h-2*m, 13*h), ""), parked(seg(11*h, 10*h+40*m), "ev-checks")
	s1.Launch = []client.LaunchPhase{{Name: "workspace", StartedAt: s1.StartedAt, EndedAt: at(14*h - 3*m), DurationMS: 41_000, Outcome: "ok"}, {Name: "executor", StartedAt: at(14*h - 3*m), EndedAt: at(14*h - 3*m), DurationMS: 18_000, Outcome: "ok"}}
	s1.Artifacts = []client.Artifact{{ID: "log-1", MediaType: "application/x-ndjson", Size: 1}}
	r1 := done(turn("w-wait", 1, "completed", "github.issue.assigned", s1, s2), "completed", "Opened pull request #221 with the new format and a test for each locale.")
	r1.Artifacts = []client.Artifact{{ID: "log-2", MediaType: "application/x-ndjson", Size: 1}}
	f.content["log-1"], f.content["log-2"] = transcript[strings.Index(transcript, "\n")+1:], `{"type":"assistant","message":{"content":[{"type":"text","text":"The formatter was missing. Pushed a fix."}]}}`
	r2 := turn("w-wait", 2, "parked", "github.review.submitted", parked(seg(3*h, 2*h+49*m), ""))
	f.runs = append(f.runs, r1, r2)
	f.waits = []client.Wait{
		{ID: "wt-1", WorkID: "w-wait", ExecutionID: r1.ID, State: "satisfied", Description: "checks on PR #221", CreatedAt: at(13 * h)},
		{ID: "wt-2", WorkID: "w-wait", ExecutionID: r2.ID, State: "active", Description: "review of PR #221", CreatedAt: at(2*h + 49*m), DueAt: exampleNow.Add(3 * d).Format(time.RFC3339),
			Match: client.Match{Types: []string{"github.review.submitted", "github.checks.failed", "github.pull_request.merged"}}},
	}
	f.events = []client.Event{
		{ID: "w-wait-e1", Type: "github.issue.assigned", Source: "github", Sequence: "1", WorkID: "w-wait", OccurredAt: at(14 * h), ReceivedAt: at(14 * h), Routed: true, Actor: "priya",
			Route: &client.EventRoute{Routed: true, Route: "issues", Binding: "agent", Policy: "wait", Generation: "12", Reason: "assigned to the agent", Refusals: []client.RouteRefusal{{Route: "mentions", Reason: "not a comment"}}}},
		{ID: "ev-checks", Type: "github.checks.failed", Source: "github", Sequence: "4", WorkID: "w-wait", OccurredAt: at(11 * h), ReceivedAt: at(11 * h), Routed: true},
	}
	// What each Event says, as its extension describes it. The first two
	// above have words too; "github.push" has none and started nothing.
	link := func(label, url string) []client.DisplayLink { return []client.DisplayLink{{Label: label, URL: url}} }
	f.events[0].Description = &client.EventDescription{Speaker: "person", Author: "Priya", Summary: "opened issue #214", Text: "Receipts show `10/28/2026` to everyone. Customers in the UK read that as an error.\n\nUse the customer's own locale:\n\n- `28/10/2026` in the UK\n- `2026-10-28` in Sweden\n\nThe <b>email</b> and the PDF both need it.", Links: link("Issue #214", "https://example.com/issues/214")}
	f.events[1].Description = &client.EventDescription{Summary: "Checks failed on PR #221: test"}
	says := func(id, work, typ string, ago time.Duration, d *client.EventDescription) {
		f.events = append(f.events, client.Event{ID: id, Type: typ, Source: sourceFamily(typ), Sequence: "3", WorkID: work, OccurredAt: at(ago), ReceivedAt: at(ago), Routed: true, Description: d})
	}
	pr := link("PR #221", "https://example.com/pull/221")
	opened := &client.EventDescription{Speaker: "work", Summary: "opened PR #221", Text: "Show receipt dates in the customer's locale", Links: pr}
	says("ev-pr", "w-wait", "github.pull_request.open", 13*h+5*m, opened)
	says("ev-pr-pushed", "w-wait", "github.pull_request.open", 10*h+45*m, opened)
	says("ev-push", "w-wait", "github.push", 10*h+44*m, nil)
	says("w-wait-e2", "w-wait", "github.review.submitted", 3*h+m, &client.EventDescription{Speaker: "person", Author: "Tom", Summary: "asked for changes to PR #221", Text: "Sweden is right now. Can the PDF use the same helper as the email?", Links: link("Review", "https://example.com/pull/221#review")})
	says("ev-reply", "w-wait", "github.comment.agent", 2*h+50*m, &client.EventDescription{Speaker: "work", Summary: "commented on PR #221", Text: "Done: the PDF and the email both use `receiptDate()` now, so they can't drift apart. Each locale has a test.", Links: link("Comment", "https://example.com/pull/221#comment")})

	// Running, blocked on a question, failed, held, queued and finished.
	work("w-run", "running", "Add a retry to the payment webhook", "#219", 40*m)
	f.runs = append(f.runs, turn("w-run", 1, "running", "slack.message", seg(8*m, 0)))
	f.live["w-run/1"] = client.LiveRun{RunID: "w-run/1", Outputs: []client.LiveOutput{{Name: "stdout", MediaType: "application/x-ndjson", Content: strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Reading the webhook handler."}]}}`,
		toolUsed("r1", "Read", "file_path", "payments/webhook.go"), toolReturned("r1"),
		toolUsed("r2", "Grep", "pattern", "retry"), toolReturned("r2"),
		toolUsed("r3", "Edit", "file_path", "payments/webhook.go"), toolReturned("r3"),
		toolUsed("r4", "Bash", "command", "go test ./payments/..."),
	}, "\n")}}}

	work("w-ask", "waiting", "Drop support for the old checkout", "#198", 2*d)
	f.runs = append(f.runs, turn("w-ask", 1, "parked", "github.issue.assigned", parked(seg(2*d-m, 47*h), "")))
	f.waits = append(f.waits, client.Wait{ID: "wt-3", WorkID: "w-ask", ExecutionID: "w-ask/1", State: "active", Description: "an answer", CreatedAt: at(47 * h)})
	answer := client.Action{Provider: "acme/human", ID: "answer", Label: "Answer", Prompt: "Which way?", Choices: []string{"Remove it now", "Warn for one release first"}, Awaited: true}
	f.actions["w-ask"] = []client.Action{answer, {Provider: "acme/gate", ID: "approve", Label: "Approve the plan", Awaited: true}}
	f.panels["w-ask"] = []client.Panel{{Provider: "acme/human", ID: "question", Title: "Remove the old checkout now, or warn first?", Sections: []client.PanelSection{
		{Text: "Four customers still use it.\n\nRemoving it breaks their saved carts."},
		{Title: "Use", Table: &client.PanelTable{Columns: []string{"Customer", "Orders"}, Rows: [][]string{{"Northwind", "41"}, {"Contoso", "7"}}}},
		{Actions: []client.Action{answer}}}}}

	work("w-fail", "ready", "Update the tax tables", "#207", 5*h)
	failed := done(turn("w-fail", 1, "failed", "github.issue.assigned", seg(5*h-m, 4*h+50*m)), "failed", "The model provider refused the API key")
	failed.Outcome.Data = &client.Payload{Schema: "acme.result.v1", Data: []byte(`{"detail":"HTTP 401: incorrect API key","remedy":"Set the key again, then retry."}`)}
	failed.Retry = &client.RetryStatus{FailureCount: 3, Blocked: true, Exhausted: true}
	f.runs = append(f.runs, failed)

	held := work("w-held", "ready", "Rename the orders table", "#190", 3*d)
	held.Hold = &client.Hold{EventID: "ev-hold", Reason: "Not before the sale ends", At: at(26 * h)}
	f.work["w-held"] = held
	// Its account is at a usage limit, and another agent could take it.
	limited := work("w-limit", "ready", "Trim the product feed", "#227", 50*m)
	resets := exampleNow.Add(3*h + 11*m)
	limited.Hold = &client.Hold{EventID: "ev-limit", Kind: client.HoldUsageLimit, At: at(20 * m), Until: resets.Add(2 * m).Format(time.RFC3339), ResetsAt: resets.Format(time.RFC3339), Account: "claude-plan", CarryOn: []string{"api", "codex"},
		Reason: "Claude Code is at its usage limit until " + resets.Format("15:04") + ". It carries on by itself then."}
	f.work["w-limit"] = limited
	stopped := done(turn("w-limit", 1, "failed", "github.issue.assigned", seg(50*m-2*time.Second, 20*m)), "failed", "You've hit your session limit")
	stopped.LaunchState = "usage_limit"
	f.runs = append(f.runs, stopped)
	// Its account's service isn't answering.
	unanswered := work("w-outage", "ready", "Round the shipping estimate up", "#228", 14*m)
	next := exampleNow.Add(9 * m)
	unanswered.Hold = &client.Hold{EventID: "ev-outage", Kind: client.HoldOutage, At: at(6 * m), Until: next.Format(time.RFC3339), Account: "claude-plan",
		Reason: "Waiting for Anthropic to answer. Next try at " + next.Format("15:04") + "."}
	f.work["w-outage"] = unanswered
	cut := done(turn("w-outage", 1, "failed", "github.issue.assigned", seg(14*m-2*time.Second, 6*m)), "failed", "API Error: 529 Overloaded")
	cut.LaunchState = "outage"
	f.runs = append(f.runs, cut)
	work("w-launch", "running", "Cache the product images", "#223", 2*m)
	launching := turn("w-launch", 1, "running", "github.issue.assigned", client.RunSegment{StartedAt: at(m), Launch: []client.LaunchPhase{{Name: "executor", StartedAt: at(m)}, {Name: "workspace", StartedAt: at(m)}, {Name: "workspace", Step: "cloning the repository", StartedAt: at(m - 2*time.Second)}}})
	launching.LaunchState = "launching"
	f.runs = append(f.runs, launching)
	// Refused a runner twice, then started, each for the same Event.
	work("w-refused", "running", "Compress the backup before it uploads", "#224", 9*m)
	for i, s := range []client.RunSegment{seg(9*m-2*time.Second, 9*m-4*time.Second), seg(8*m, 8*m-2*time.Second)} {
		refused := turn("w-refused", uint32(i+1), "cancelled", "github.issue.assigned", s)
		refused.LaunchState, refused.Usage, refused.Trigger.ID = "no_capacity", nil, "w-refused-e1"
		f.runs = append(f.runs, refused)
	}
	started := turn("w-refused", 3, "running", "github.issue.assigned", seg(5*m, 0))
	started.Trigger.ID = "w-refused-e1"
	f.runs = append(f.runs, started)
	work("w-queue", "ready", "Sort the search results by price", "#222", 4*m)
	// Its turn ended with an answer and no Wait.
	none := 0
	idle := work("w-idle", "ready", "How do I export last month's orders?", "", 11*d)
	idle.Inputs, idle.UpdatedAt = &none, at(11*d-2*m)
	idle.CorrelationKeys, idle.Display.Links = []client.Key{{Source: "slack/T1", ExternalID: "channel/C1/thread/1.2"}}, nil
	idle.Display.Requester = "Alice"
	f.work["w-idle"] = idle
	lost := done(turn("w-idle", 1, "failed", "slack.message", seg(11*d-m, 11*d-m-20*time.Second)), "failed", "The container was unavailable")
	f.runs = append(f.runs, lost, done(turn("w-idle", 2, "completed", "core.retry.due", seg(11*d-3*m, 11*d-4*m)), "completed", "Answered in the thread with the export steps."))
	thread := link("Slack thread", "https://example.com/thread/1.2")
	says("w-idle-e1", "w-idle", "slack.message.human", 11*d, &client.EventDescription{Speaker: "person", Author: "Alice", Summary: "wrote in Slack", Text: "How do I export last month's orders? I need them as a spreadsheet for the accountant.", Links: thread})
	says("w-idle-e2", "w-idle", "core.retry.due", 11*d-3*m, &client.EventDescription{Summary: "Tried again after the last run failed"})
	says("ev-answer", "w-idle", "slack.message.agent", 11*d-3*m-50*time.Second, &client.EventDescription{Speaker: "work", Summary: "replied in Slack", Text: "Go to **Orders**, choose *Last month*, then **Export**.\n\n1. Pick CSV: it opens in Excel and Google Sheets.\n2. Tick *Include VAT* if your accountant needs it.\n\nThe file arrives by email within a minute.", Links: thread})

	// Its turn asked for a log and ended, and another's left a PR to review.
	declares := func(r client.Run, status, asks string) client.Run {
		r.Outcome.Data = &client.Payload{Schema: "core.turn.v1", Data: json.RawMessage(`{"status":"` + status + `","asks":"` + asks + `"}`)}
		return r
	}
	help := work("w-help", "ready", "The nightly import stopped", "", 3*h)
	help.Inputs, help.UpdatedAt, help.Display.Requester = &none, at(2*h), "Alice"
	help.CorrelationKeys, help.Display.Links = []client.Key{{Source: "slack/T1", ExternalID: "channel/C1/thread/3.4"}}, nil
	f.work["w-help"] = help
	f.runs = append(f.runs, declares(done(turn("w-help", 1, "completed", "slack.message", seg(3*h-m, 2*h)), "completed", "Couldn't read the import's logs; asked for the log."), "help", "an answer"))
	asked := link("Slack thread", "https://example.com/thread/3.4")
	says("w-help-e1", "w-help", "slack.message.human", 3*h, &client.EventDescription{Speaker: "person", Author: "Alice", Summary: "wrote in Slack", Text: "The nightly import stopped. Can you look?", Links: asked})
	says("ev-question", "w-help", "slack.message.agent", 2*h+m, &client.EventDescription{Speaker: "work", Summary: "replied in Slack", Text: "Can you send me last night's `import.log`? I can't read that machine.", Links: asked})
	review := work("w-review", "ready", "Speed up the stock page", "#225", 6*h)
	review.Inputs, review.UpdatedAt = &none, at(5*h)
	f.work["w-review"] = review
	f.runs = append(f.runs, declares(done(turn("w-review", 1, "completed", "github.issue.assigned", seg(6*h-m, 5*h)), "completed", "Opened PR #226; its checks pass."), "review", "a review"))
	says("ev-review-pr", "w-review", "github.pull_request.open", 5*h+m, &client.EventDescription{Speaker: "work", Summary: "opened PR #226", Text: "Load the stock levels in one query", Links: link("PR #226", "https://example.com/pull/226")})

	// Started by hand, and finished with a report.
	hand := work("w-hand", "completed", "List the feature flags nobody uses", "", 2*d)
	hand.UpdatedAt, hand.CorrelationKeys, hand.Display.Links = at(2*d-31*m), []client.Key{{Source: "core.work", ExternalID: "w-hand"}}, nil
	hand.Kind, hand.Display.Requester = "manual.task", "priya"
	f.work["w-hand"] = hand
	reported := done(turn("w-hand", 1, "completed", "core.work.created", seg(2*d-m, 2*d-31*m)), "completed", "Found 4 unused flags of 37.")
	reported.Outcome.Data = &client.Payload{Schema: "acme.result.v1", Data: []byte(`{"report":"4 of the 37 flags are never read:\n\n- ` + "`old_checkout`" + `\n- ` + "`beta_search`" + `\n- ` + "`eu_banner`" + `\n- ` + "`fast_images`" + `\n\nAll four have been fully on since March, so removing them changes nothing."}`)}
	f.runs = append(f.runs, reported)
	says("w-hand-e1", "w-hand", "core.work.created", 2*d, &client.EventDescription{Speaker: "person", Author: "priya", Summary: "asked for this", Text: "Find the feature flags that no code reads any more, and say which are safe to remove."})

	// Asked for by hand too, and finished with an answer as its result.
	triage := work("w-answer", "completed", "Triage the export timeout", "", 2*d)
	triage.UpdatedAt, triage.CorrelationKeys, triage.Display.Links = at(2*d-3*m), []client.Key{{Source: "core.work", ExternalID: "w-answer"}}, nil
	triage.Kind, triage.Display.Requester = "manual.task", "priya"
	f.work["w-answer"] = triage
	answered := done(turn("w-answer", 1, "completed", "core.work.created", seg(2*d-m, 2*d-3*m)), "completed", "Triaged the export timeout as a regression and drafted a reply.")
	answered.Outcome.Data = &client.Payload{Schema: "core.turn.v1", Data: []byte(`{"result":"## Triage\n\n**High priority**: exports over 10,000 rows have timed out since the last release.\n\n- The new <b>totals</b> query reads every order once per row.\n- Smaller exports still finish, but take four times as long.\n- Nothing is lost: the export can be run again.\n\n## Reply to send\n\nHi Priya,\n\nThanks for the report. Exports of more than 10,000 rows stop after 30 seconds because of a change in our last release. We are fixing it now, and nothing in your orders has been lost or changed.\n\nUntil then, export one month at a time:\n\n1. Open **Orders** and choose *Last month*.\n2. Choose **Export**, then CSV.\n3. Do the same for each month you need.\n\nIf you need a longer export before then, reply here and we will run it for you.\n\nI will write again when the fix is out."}`)}
	f.runs = append(f.runs, answered)
	says("w-answer-e1", "w-answer", "core.work.created", 2*d, &client.EventDescription{Speaker: "person", Author: "priya", Summary: "asked for this", Text: "Triage the report that exports time out, and draft a reply."})
	ended := work("w-done", "completed", "Show the VAT number on invoices", "#201", 4*d)
	ended.UpdatedAt = at(3 * d)
	f.work["w-done"] = ended
	f.runs = append(f.runs, done(turn("w-done", 1, "completed", "github.issue.assigned", seg(4*d-m, 4*d-22*m), seg(3*d+5*m, 3*d)), "completed", "Merged in #203."))
	slices.SortFunc(f.runs, func(a, b client.Run) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })

	s, err := New(f, Options{Addr: addr, NewKey: func() string { return "k" }, Now: func() time.Time { return exampleNow }})
	if err != nil {
		t.Fatal(err)
	}
	return f, s
}

const heldPage = "/work?id=w-held"

// otherHolds are what else may hold Work than a person, a usage limit or an
// outage, by the name of its page's data.
func otherHolds() map[string]client.Hold {
	next := exampleNow.Add(9 * time.Minute)
	at, clock := next.Format(time.RFC3339), next.Format("15:04")
	const minutes = "the plan's 300 runner-minutes for this month are used up"
	return map[string]client.Hold{
		"capacity":         {Kind: client.HoldCapacity, Reason: "Waiting for container capacity: all 4 runners are in use. Next try at " + clock + ".", Until: at, Capacity: "container", Detail: "all 4 runners are in use"},
		"capacityquota":    {Kind: client.HoldCapacity, Reason: "Waiting for container capacity: " + minutes + ". Next try at " + clock + ".", Until: at, Capacity: "container", Detail: minutes, EndsAt: "2026-11-01T00:00:00Z"},
		"capacityexecutor": {Kind: client.HoldCapacity, Reason: "Waiting for executor capacity. Next try at " + clock + ".", Until: at, Capacity: "executor"},
		// One an earlier version placed: only its reason says anything.
		"capacityold": {Kind: client.HoldCapacity, Reason: "Waiting for container capacity: all 4 runners are in use. Trying again at " + at + "; release the hold to try now."},
		"nosecret":    {Kind: client.HoldSecret, Reason: "Waiting for the secret `openrouter` to be stored."},
		"admission":   {Kind: client.HoldAdmission, Reason: "Waiting for a place: scope shop has 5 open Work at its admission limit of 5. The oldest held Work starts as open Work finishes; release the hold to admit it now."},
		"budget":      {Kind: "budget", Reason: "Over budget: 40 of 40 turns used today."},
	}
}

// erase makes a Work what the daemon sends of one that was erased.
func erase(f *fake, id string) {
	by := &client.Erased{By: "operator:alice", At: exampleNow.Format(time.RFC3339Nano)}
	w := f.work[id]
	w.Display, w.Context, w.Erased, w.Erasure = nil, nil, by, &client.Erasure{State: client.ErasureDone, By: by.By, At: by.At, DoneAt: by.At}
	f.work[id] = w
	for i := range f.runs {
		if r := &f.runs[i]; r.WorkID == id {
			r.Erased = by
			if r.Outcome != nil {
				r.Outcome = &client.Outcome{Kind: r.Outcome.Kind}
			}
		}
	}
	for i := range f.events {
		if e := &f.events[i]; e.WorkID == id {
			e.Actor, e.Description, e.Erased = "", nil, by
		}
	}
	said := exampleNow.Add(-4 * 24 * time.Hour).Format(time.RFC3339)
	f.events = append(f.events, client.Event{ID: id + "-e1", Sequence: "900", Type: "github.issue.assigned", Source: "github", OccurredAt: said, ReceivedAt: said,
		ScopeID: "shop", WorkID: id, RoutedWorkID: id, Routed: true, Disposition: "created", Erased: by})
}

// TestViewData keeps the data the React pages are tested against
// (app/test/data) what this server sends: run with OPEN_CONDUIT_UPDATE_VIEW_DATA=1
// to write it again.
func TestViewData(t *testing.T) {
	for name, target := range map[string]string{
		"list": "/?", "needs": "/attention", "waiting": "/work?id=w-wait", "running": "/work?id=w-run", "asking": "/work?id=w-ask",
		"failed": "/work?id=w-fail", "launching": "/work?id=w-launch", "refused": "/work?id=w-refused", "held": "/work?id=w-held", "limited": "/work?id=w-limit", "outage": "/work?id=w-outage", "idle": "/work?id=w-idle", "help": "/work?id=w-help", "review": "/work?id=w-review", "finished": "/work?id=w-done", "byhand": "/work?id=w-hand", "answered": "/work?id=w-answer", "missing": "/work?id=w-none", "nomatch": "/?q=nothing", "allfinished": "/", "finishedunread": "/?g=closed", "needsunread": "/attention",
		"capacity": heldPage, "capacityquota": heldPage, "capacityexecutor": heldPage, "capacityold": heldPage, "nosecret": heldPage, "admission": heldPage, "budget": heldPage,
		"erased": "/work?id=w-done", "flow": "/work?id=w-flow", "flowpart": "/work?id=w-flow", "flowhidden": "/work?id=w-flow",
	} {
		f, s := example(t)
		if h, ok := otherHolds()[name]; ok {
			w := f.work["w-held"]
			h.EventID, h.At = w.Hold.EventID, w.Hold.At
			w.Hold = &h
			f.work["w-held"] = w
		}
		if strings.HasPrefix(name, "flow") {
			flowing(f, name != "flowpart")
		}
		if name == "flowhidden" {
			closedTo(f)
		}
		if name == "erased" {
			erase(f, "w-done")
		}
		if name == "finishedunread" {
			f.refuse = map[string]bool{"facets " + closedStates: true, "works+runs " + closedStates: true}
		}
		if name == "needsunread" {
			f.refuse = map[string]bool{"works+runs " + openStates: true}
		}
		if name == "allfinished" || name == "finishedunread" {
			maps.DeleteFunc(f.work, func(_ string, w client.Work) bool { return w.State != "completed" })
		}
		v := viewAt(t, s.Handler(addr), s, target)
		v.CSRF = "csrf"
		got, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		file := filepath.Join("app", "test", "data", name+".json")
		if os.Getenv("OPEN_CONDUIT_UPDATE_VIEW_DATA") != "" {
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is not what the server sends for %s: run this test with OPEN_CONDUIT_UPDATE_VIEW_DATA=1", file, target)
		}
	}
}

// TestViewWithoutData: lists nothing fills are sent empty, not null, which
// the app would fail to draw, and an answer with nothing to draw says so, so
// the page keeps what it shows.
func TestViewWithoutData(t *testing.T) {
	f, s, h := setup(t)
	f.work, f.runs, f.scopes, f.waits = map[string]client.Work{}, nil, nil, nil
	for _, target := range []string{"/?g=all", "/?scope=x", "/attention"} {
		body := do(h, "GET", target, nil, s).Body.String()
		i := strings.Index(body, `id="view-data">`)
		if data := body[i : strings.Index(body[i:], "</script>")+i]; strings.Contains(data, ":null") {
			t.Errorf("%s: %s", target, data)
		}
	}
	f.work["w"] = client.Work{ID: "w", State: "ready", Revision: "1"}
	if v := viewAt(t, h, s, "/work?id=w"); v.Unread || v.Work == nil {
		t.Errorf("Work read: %+v", v)
	}
	if v := viewAt(t, h, s, "/work?id=gone"); v.Unread || !v.Missing.NotFound {
		t.Errorf("Work that is gone: %+v", v)
	}
	broken := &unreadable{fake: f}
	s2, err := New(broken, Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/", "/attention", "/work?id=w"} {
		w := do(s2.Handler(addr), "GET", strings.Replace(target+"&format=json", "/&", "/?", 1), nil, s2)
		if target == "/attention" {
			w = do(s2.Handler(addr), "GET", "/attention?format=json", nil, s2)
		}
		var v view
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || !v.Unread || v.Error == "" {
			t.Errorf("%s with the daemon failing: %v %s", target, err, w.Body)
		}
	}
}

// unreadable is a daemon whose Work reads fail.
type unreadable struct{ *fake }

var errUnreadable = &client.Error{Status: http.StatusBadGateway, Code: "unavailable", Message: "no answer"}

func (unreadable) Work(context.Context, string) (client.Work, error) {
	return client.Work{}, errUnreadable
}
func (unreadable) Works(context.Context, url.Values) (client.Page[client.Work], error) {
	return client.Page[client.Work]{}, errUnreadable
}
func (unreadable) WorksWithActions(context.Context, url.Values) (client.Page[client.Work], error) {
	return client.Page[client.Work]{}, errUnreadable
}
func (unreadable) WorksWithRuns(context.Context, url.Values, bool) (client.Page[client.Work], error) {
	return client.Page[client.Work]{}, errUnreadable
}

// fillShell gives the example what its Admin pages and an extension's page
// show, with names as long as real ones, so a narrow screen shows what
// doesn't fit.
func fillShell(f *fake) {
	at := func(ago time.Duration) string { return exampleNow.Add(-ago).Format(time.RFC3339) }
	f.config = &client.Config{Generation: "12", Hash: "sha256:abc", Connections: []client.ConfigConnection{{ID: "github", Type: "github"}}, Scopes: []client.ConfigScope{ghScope()}}
	f.secrets = []client.Secret{
		{Name: "openrouter", Store: "keyring", Reference: "keyring:openrouter", Resolves: true, ReferencedBy: []string{"/scopes/2/secret_refs/openrouter"}, Removable: true},
		{Name: "github_app_private_key", Store: "file", Reference: "file:github_app_private_key", ReferencedBy: []string{"/connections/github/secret_refs/private_key"}, Failure: "permission denied", Removable: true},
		{Name: "slack-bot-token", Store: "file", Reference: "file:slack-bot-token", Resolves: true, Removable: true},
	}
	f.operators = []client.Operator{
		{TokenID: "tok-1", Name: "priya@acme.example", Role: "admin", CreatedAt: at(24 * time.Hour)},
		{TokenID: "tok-2", Name: "local", Role: "admin", CreatedAt: at(50 * time.Hour), ExpiresAt: at(-24 * time.Hour), RevokedAt: at(time.Hour)},
	}
	f.doctor = &client.Doctor{State: "degraded", Checks: []client.Check{
		{Name: "storage.transaction_hold", Status: "ok", Code: "transaction_hold_ok", Detail: "The longest write transaction took 12ms"},
		{Name: "connection.github.credentials", Status: "warning", Code: "secret_unresolved", Detail: "A secret this connection uses doesn't resolve", Items: []string{"/connections/github/secret_refs/private_key"}},
	}}
	f.pages = []client.ExtensionPage{{Extension: "setup", ID: "setup", Title: "Setup", Summary: "Change what Open Conduit does with an agent's help.", Entry: "setup", WorkKind: "setup.session", Start: "start", Compose: []string{"message"}, Route: "setup"}}
	f.config.Scopes[0].Extensions = append(f.config.Scopes[0].Extensions, client.ConfigExtension{Name: "setup", Type: "setup"})
	const id = "setup/shop/abc"
	f.work[id] = client.Work{ID: id, Kind: "setup.session", ScopeID: f.config.Scopes[0].ID, State: "waiting", Revision: "3", CreatedAt: at(time.Hour), UpdatedAt: at(time.Minute)}
	act := func(id, label string) client.Action {
		return client.Action{Provider: f.config.Scopes[0].ID + "/setup", ID: id, Label: label, Prompt: label}
	}
	f.actions[id] = []client.Action{act("message", "Send the agent a message"), act("approve_c1", "Approve c1"), act("reject_c1", "Reject c1")}
	f.panels[id] = []client.Panel{{Provider: f.config.Scopes[0].ID + "/setup", ID: "access", Title: "Model and access", Sections: []client.PanelSection{
		{Table: &client.PanelTable{Columns: []string{"Repository", "Permission", "Granted by"}, Rows: [][]string{{"acme/storefront-checkout-service", "contents:write, pull_requests:write", "priya@acme.example"}}}}}}}
	f.candidate = &client.ConfigCandidate{BaseGeneration: "12", Changes: []client.CandidateChange{
		{ID: "c1", Op: "add", Pointer: "/scopes/shop/bindings/agent/environment/OPENROUTER_BASE_URL", State: "proposed", Why: "Send the agent's model calls through the gateway", After: json.RawMessage(`"https://gateway.acme.example/openrouter/v1/chat/completions"`), Approve: "approve_c1", Reject: "reject_c1"},
	}}
}

// TestServeExample serves the example to a browser, signed in, for looking
// at the pages: OPEN_CONDUIT_WEB_EXAMPLE=127.0.0.1:7499 go test -run
// ServeExample -timeout 0 ./internal/web
func TestServeExample(t *testing.T) {
	listen := os.Getenv("OPEN_CONDUIT_WEB_EXAMPLE")
	if listen == "" {
		t.Skip("set OPEN_CONDUIT_WEB_EXAMPLE to an address to serve on")
	}
	if err := checkLoopback(listen); err != nil {
		t.Fatal(err)
	}
	f, s := example(t)
	if id := os.Getenv("OPEN_CONDUIT_WEB_ERASED"); id != "" {
		erase(f, id)
	}
	f.operable = f.scopes
	fillShell(f)
	s.opts.Name, s.opts.PortalURL, s.opts.PortalLabel = "Acme agents", "/", "Portal"
	l, err := net.Listen("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(listen)
	t.Fatal(http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Cookie")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(s)})
		h.ServeHTTP(w, r)
	})))
}
