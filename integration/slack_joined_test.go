package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// newJoinEnv is an entry that starts on a mention and shows progress, over
// the daemon's host loop.
func newJoinEnv(t *testing.T) (*slEnv, *mdExecutor, *mdHost) {
	t.Helper()
	e := newSlackEnv(t, `,"start":"mention","history_hours":240,"progress":{"enabled":true}`, sl.IngressOptions{})
	x := &mdExecutor{caps: domain.Capabilities{Resume: true, Toolbelt: extension.ToolbeltCLI}}
	e.binding = runtime.RouteBinding{Executor: x, Capabilities: x.Capabilities()}
	e.reopen()
	return e, x, newMDHost(t, e, x)
}

// talk is a thread of six messages that never mention the app.
func (e *slEnv) talk() (root string, all []string) {
	root = e.fake.Post(slChannel, slAlice, "The nightly export is slow")
	all = []string{root}
	for i := range 5 {
		all = append(all, e.fake.Reply(slChannel, root, []string{slBob, slAlice}[i%2], "detail "+strconv.Itoa(i)))
	}
	e.sync()
	return root, all
}

// history is the disposition of each of a Work's messages, by ts.
func (e *slEnv) history(work domain.ID) map[string]string {
	out := map[string]string{}
	for _, a := range e.events(sl.TypeMessageHuman) {
		if a.RoutedWorkID == work {
			var p sl.MessagePayload
			_ = json.Unmarshal(a.Event.Data.Data, &p)
			out[p.TS] = a.Disposition
		}
	}
	return out
}

// A person mentions the app in a thread that has been going for days, and the
// mention is pushed before any scan has read the thread (issue #1419). The
// agent reads the thread and answers in one turn. The next scan finds the
// older messages: they join the Work's history, wake nobody and get no
// reaction. One written after the mention, which the push missed while the
// daemon was down, still wakes the agent.
func TestSlackMentionInAnOldThreadTakesOneTurn(t *testing.T) {
	for _, age := range []struct {
		name string
		days int
	}{{"a thread inside history_hours", 8}, {"a thread from before history_hours", 20}} {
		for _, waits := range []bool{true, false} {
			t.Run(age.name+map[bool]string{true: ", the turn waits", false: ", the turn hands back"}[waits], func(t *testing.T) {
				e, x, h := newJoinEnv(t)
				root, old := e.talk()
				quiet := map[string]string{}
				for _, ts := range old {
					quiet[ts] = ""
				}
				mdAdvance(e, time.Duration(age.days)*24*time.Hour)
				mention := e.fake.Reply(slChannel, root, slBob, "<@UBOT> can you look?")
				e.sync()
				if code := e.deliver(e.fake.MessageEvent(slChannel, mention)); code != http.StatusOK {
					t.Fatalf("mention delivery: %d", code)
				}
				h.pass()
				w, ok := e.workFor(root)
				if !ok || x.count() != 1 || !slices.Equal(x.last().Inputs, []string{sl.TypeMessageHuman + ":" + mention}) {
					t.Fatalf("the mention started no turn of its own: %v %+v", ok, x.turns)
				}
				e.converge()
				e.wantEach("while the turn runs", map[string]string{mention: "eyes"})
				end := func() {
					t.Helper()
					if waits {
						h.park(w.ID)
					} else if err := h.sched.Complete(context.Background(), h.leases[w.ID], extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "replied"}}); err != nil {
						t.Fatal(err)
					}
				}
				end()

				mdAdvance(e, 15*time.Minute)
				if res := e.reconcile(); len(res.Accepted) < len(old) {
					t.Fatalf("the scan found %d messages, want the thread's %d older ones", len(res.Accepted), len(old))
				}
				h.pass()
				if x.count() != 1 {
					t.Fatalf("the scan woke the agent with %v", x.last().Inputs)
				}
				e.converge()
				e.wantEach("after the scan", quiet)
				e.wantEach("after the scan", map[string]string{mention: "white_check_mark"})
				kept := e.history(w.ID)
				for _, ts := range old {
					if kept[ts] != extension.DispositionAttach {
						t.Fatalf("older message %s is %q in the Work's history: %v", ts, kept[ts], kept)
					}
				}

				missed := e.fake.Reply(slChannel, root, slAlice, "It is worse today")
				mdAdvance(e, time.Hour)
				e.reopen()
				h = newMDHost(t, e, x)
				e.reconcile()
				h.pass()
				if in := x.last().Inputs; x.count() != 2 || in[len(in)-1] != sl.TypeMessageHuman+":"+missed || slices.ContainsFunc(old, func(ts string) bool { return slices.Contains(in, sl.TypeMessageHuman+":"+ts) }) {
					t.Fatalf("the message the push missed took turn %d with %v", x.count(), in)
				}
				e.converge()
				e.wantEach("in the second turn", quiet)
				e.wantEach("in the second turn", map[string]string{mention: "white_check_mark", missed: "eyes"})
			})
		}
	}
}

// The daemon was down for the mention and for what was written after it, so
// one scan finds the whole thread and the conversation starts long after
// both. What came after the mention is input all the same.
func TestSlackScanFindsAMentionAndWhatFollowedIt(t *testing.T) {
	e, x, h := newJoinEnv(t)
	root, old := e.talk()
	mdAdvance(e, 8*24*time.Hour)
	mention := e.fake.Reply(slChannel, root, slBob, "<@UBOT> can you look?")
	after := e.fake.Reply(slChannel, root, slBob, "It started on Monday")
	mdAdvance(e, time.Hour)
	e.reconcile()
	h.pass()
	want := []string{sl.TypeMessageHuman + ":" + mention, sl.TypeMessageHuman + ":" + after}
	if x.count() != 1 || !slices.Equal(x.last().Inputs, want) {
		t.Fatalf("turns %+v, want one with %v", x.turns, want)
	}
	e.converge()
	e.wantEach("while the turn runs", map[string]string{mention: "eyes", after: "eyes", old[0]: "", old[5]: ""})
}
