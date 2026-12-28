package slack

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
)

// Which run each message is in, from what the runtime keeps: which Event
// began each turn, what is unread and how the run before was last shown.
func TestRunsOfAConversationsMessages(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 12, 25, 4, 0, s, 0, time.UTC) }
	// Message n is Event "n", at sequence n, written n seconds in.
	id := func(n int) domain.ID { return domain.ID(strconv.Itoa(n)) }
	wrote := func(ns ...int) (out []personMessage) {
		for _, n := range ns {
			out = append(out, personMessage{event: id(n), seq: uint64(n), at: at(n)})
		}
		return out
	}
	live := progressRecord{Run: "1", Seq: 1, At: at(1), Since: at(1), Shown: true}
	over, failed := live, live
	over.Since, failed.Since, failed.Failed = time.Time{}, time.Time{}, true
	queued := func(n int) progressRecord {
		return progressRecord{Run: id(n), Seq: uint64(n), At: at(n), Queued: true, Shown: true}
	}
	taken := progressRecord{Run: "2", Seq: 2, At: at(2), With: "1", Shown: true}
	attempts := func(states ...domain.ExecutionState) (xs []domain.Execution) {
		for i, st := range states {
			xs = append(xs, domain.Execution{Attempt: uint32(i + 1), State: st, TriggerID: id(i + 1), CreatedAt: at(10 * (i + 1))})
		}
		return xs
	}
	woke := func(n int) []domain.Wait {
		return []domain.Wait{{State: domain.WaitWoken, WakeEventID: id(n), UpdatedAt: at(30)}}
	}
	for name, c := range map[string]struct {
		state  domain.WorkState
		recs   []progressRecord
		wrote  []personMessage
		unread []int
		xs     []domain.Execution
		waits  []domain.Wait
		failed bool
		since  uint64
		// want is each message's run in order: "3" began run 3, "3<2" is
		// in the run message 2 began, "3?" is queued; "!" is a run that is
		// over, and "x" one that failed.
		want []string
	}{
		"waiting for the first turn": {state: domain.WorkReady, wrote: wrote(1, 2, 3), unread: []int{1, 2, 3}, want: []string{"1", "2<1", "3<1"}},
		"taken in by one turn":       {state: domain.WorkRunning, wrote: wrote(1, 2, 3), xs: attempts(domain.ExecutionRunning), want: []string{"1", "2<1", "3<1"}},
		"written during a run":       {state: domain.WorkRunning, recs: []progressRecord{live}, wrote: wrote(2, 3), unread: []int{2, 3}, xs: attempts(domain.ExecutionRunning), want: []string{"1", "2?", "3?"}},
		"taken in mid-turn":          {state: domain.WorkWaiting, recs: []progressRecord{live, queued(2)}, xs: attempts(domain.ExecutionCompleted), want: []string{"1", "2<1"}},
		"about to start the next":    {state: domain.WorkReady, recs: []progressRecord{live, queued(2)}, wrote: wrote(3), unread: []int{2, 3}, xs: attempts(domain.ExecutionCompleted), want: []string{"1!", "2", "3<2"}},
		"the next run began":         {state: domain.WorkRunning, recs: []progressRecord{live, queued(2)}, wrote: wrote(3), xs: attempts(domain.ExecutionCompleted, domain.ExecutionRunning), want: []string{"1!", "2", "3<2"}},
		"after one that failed":      {state: domain.WorkRunning, recs: []progressRecord{live, taken}, wrote: wrote(3), xs: []domain.Execution{{Attempt: 1, State: domain.ExecutionFailed, TriggerID: "1"}, {Attempt: 2, State: domain.ExecutionRunning, TriggerID: "3"}}, want: []string{"1!x", "2<1!x", "3"}},
		"failed, the next to start":  {state: domain.WorkReady, recs: []progressRecord{live, queued(2)}, unread: []int{2}, xs: attempts(domain.ExecutionFailed), failed: true, want: []string{"1!x", "2"}},
		"woke a wait":                {state: domain.WorkRunning, recs: []progressRecord{live}, wrote: wrote(2, 3), xs: attempts(domain.ExecutionRunning), waits: woke(2), want: []string{"1!", "2", "3<2"}},
		"after one that handed back": {state: domain.WorkReady, recs: []progressRecord{over}, wrote: wrote(2, 3), unread: []int{2, 3}, want: []string{"1!", "2", "3<2"}},
		"after one shown as failed":  {state: domain.WorkReady, recs: []progressRecord{failed}, wrote: wrote(2), unread: []int{2}, want: []string{"1!x", "2"}},
		"a retry goes on":            {state: domain.WorkRunning, recs: []progressRecord{live, taken}, wrote: wrote(3), unread: []int{3}, xs: []domain.Execution{{Attempt: 1, State: domain.ExecutionFailed, TriggerID: "1"}, {Attempt: 2, State: domain.ExecutionRunning, TriggerID: "retry"}}, want: []string{"1", "2<1", "3?"}},
		"returned for capacity":      {state: domain.WorkReady, recs: []progressRecord{live}, wrote: wrote(2), unread: []int{1, 2}, xs: attempts(domain.ExecutionPending), want: []string{"1", "2<1"}},
		"limited, with more waiting": {state: domain.WorkReady, recs: []progressRecord{live}, wrote: wrote(3), unread: []int{2, 3}, xs: attempts(domain.ExecutionCompleted, domain.ExecutionFailed), failed: true, want: []string{"1", "3?"}},
		"limited, then carrying on":  {state: domain.WorkRunning, recs: []progressRecord{live, queued(3)}, xs: []domain.Execution{{Attempt: 1, State: domain.ExecutionCompleted, TriggerID: "1"}, {Attempt: 2, State: domain.ExecutionFailed, TriggerID: "2"}, {Attempt: 3, State: domain.ExecutionRunning, TriggerID: "2"}}, want: []string{"1", "3<1"}},
		"stopped with one queued":    {state: domain.WorkCancelled, recs: []progressRecord{live, queued(2)}, want: []string{"1", "2<1"}},
		"just turned on":             {state: domain.WorkRunning, wrote: wrote(1, 2, 3, 4), since: 4, xs: attempts(domain.ExecutionCompleted, domain.ExecutionCompleted, domain.ExecutionRunning), want: []string{"3", "4<3"}},
		"on all along":               {state: domain.WorkRunning, wrote: wrote(1, 2, 3, 4), xs: attempts(domain.ExecutionCompleted, domain.ExecutionCompleted, domain.ExecutionRunning), want: []string{"1!", "2!", "3", "4<3"}},
	} {
		t.Run(name, func(t *testing.T) {
			conv := conversation{work: domain.Work{ID: "w", State: c.state}, recs: c.recs, wrote: c.wrote}
			for _, n := range c.unread {
				conv.unread = append(conv.unread, id(n))
			}
			var failure *failedRun
			if c.failed {
				failure = &failedRun{}
			}
			var got []string
			for _, v := range conv.runs(turnStarts(c.xs, c.waits), failure, "agent", at(40), c.since) {
				s := string(v.rec.Run)
				if v.rec.With != "" {
					s += "<" + string(v.rec.With)
				}
				if v.rec.Queued {
					s += "?"
				}
				if v.rec.Ended {
					s += "!"
				}
				if v.rec.Failed {
					s += "x"
				}
				got = append(got, s)
				if follows := v.rec.With != "" || v.rec.Queued; (v.run != nil) != (follows && !v.rec.Ended && !c.state.Terminal()) {
					t.Errorf("%s follows a live run: %v", s, v.run != nil)
				}
				if v.rec.Ended == v.rec.Until.IsZero() {
					t.Errorf("%s until %v", s, v.rec.Until)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("runs %q, want %q", got, c.want)
			}
		})
	}
}

// A child is of the run going on when it was made, though a message for the
// next was already queued.
func TestRunChildrenEndWithTheRun(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 12, 25, 4, 0, s, 0, time.UTC) }
	conv := conversation{work: domain.Work{State: domain.WorkRunning},
		recs: []progressRecord{{Run: "1", Seq: 1, At: at(1), Since: at(1)}, {Run: "2", Seq: 2, At: at(2), Queued: true}}}
	xs := []domain.Execution{{Attempt: 1, State: domain.ExecutionCompleted, TriggerID: "1", CreatedAt: at(1)}, {Attempt: 2, State: domain.ExecutionRunning, TriggerID: "2", CreatedAt: at(20)}}
	kids := []domain.Work{{ID: "first", CreatedAt: at(10)}, {ID: "second", CreatedAt: at(21)}}
	var got []domain.ID
	for _, v := range conv.runs(turnStarts(xs, nil), nil, "agent", at(25), 0) {
		for _, k := range runChildren(kids, v.rec) {
			got = append(got, v.rec.Run, k.ID)
		}
	}
	if want := []domain.ID{"1", "first", "2", "second"}; !slices.Equal(got, want) {
		t.Fatalf("children %v, want %v", got, want)
	}
}

// Every state shows its built-in title, or the entry's words for it and for no
// other, and is one the docs' table names.
func TestProgressTitleOfEachState(t *testing.T) {
	in := func(state domain.WorkState, v runView) runView {
		v.work = domain.Work{ID: "w", State: state}
		return v
	}
	held := func(kind, code, detail string) runView {
		return in(domain.WorkReady, runView{held: &inproc.HoldStatus{Kind: kind, ReasonCode: code, Detail: detail}})
	}
	child := []domain.Work{{ID: "c", State: domain.WorkReady}}
	timer := []domain.Wait{{ID: "t", State: domain.WaitActive}}
	page, err := os.ReadFile("../../site/src/content/docs/architecture/slack-extension.md")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		view  runView
		waits []domain.Wait
		title string
		docs  string // the title in the docs, when it varies
	}{
		"starting":              {view: in(domain.WorkReady, runView{}), title: "Starting"},
		"working":               {view: in(domain.WorkRunning, runView{}), title: "Working"},
		"waiting":               {view: in(domain.WorkWaiting, runView{}), waits: timer, title: "Waiting"},
		"waiting_for_hand_offs": {view: in(domain.WorkWaiting, runView{children: child}), title: "Waiting for hand-offs"},
		"hand_off_failed":       {view: in(domain.WorkWaiting, runView{children: child, down: map[domain.ID]bool{"c": true}}), title: "Hand-off failed"},
		"usage_limit":           {view: held(inproc.HoldUsageLimit, "", ""), title: "Waiting for a usage limit to lift"},
		"provider_unavailable":  {view: held(inproc.HoldOutage, extension.ReasonOutage, "Anthropic isn't answering"), title: "Waiting: Anthropic isn't answering", docs: "Waiting: … isn't answering"},
		"secret_unavailable":    {view: held(inproc.HoldSecret, domain.FailureSecret, ""), title: "Waiting for a secret to be stored"},
		"person_budget":         {view: held(inproc.HoldBudget, extension.ReasonPersonBudget, ""), title: "On hold: a limit is used up"},
		"waiting_for_runner":    {view: held(inproc.HoldCapacity, "", ""), title: "Waiting for a runner"},
		"waiting_for_reply":     {view: in(domain.WorkWaiting, runView{asked: true}), title: "Waiting for your reply"},
		"done":                  {view: in(domain.WorkWaiting, runView{}), title: "Done"},
		"failed":                {view: in(domain.WorkFailed, runView{}), title: "Failed"},
		"stopped":               {view: in(domain.WorkCancelled, runView{}), title: "Stopped"},
	}
	for state := range progressTitles {
		if _, ok := cases[state]; !ok {
			t.Errorf("no case shows %s", state)
		}
	}
	for state, c := range cases {
		others := map[string]string{}
		for other := range progressTitles {
			if other != state {
				others[other] = "not " + state
			}
		}
		if got := c.view.plan(c.waits, others).title; got != c.title {
			t.Errorf("%s: %q, want %q", state, got, c.title)
		}
		if got := c.view.plan(c.waits, map[string]string{state: "own words"}).title; got != "own words" {
			t.Errorf("%s in the entry's words: %q", state, got)
		}
		docs := c.docs
		if docs == "" {
			docs = c.title
		}
		if !strings.Contains(string(page), "\n| "+docs+" | `"+state+"` | ") {
			t.Errorf("the title table in slack-extension.md has no row for %s", state)
		}
	}
}
