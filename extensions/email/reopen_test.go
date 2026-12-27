package email

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
)

// Somebody admitted who writes in a thread whose conversation has ended,
// however it ended, starts another there (issue #1959). Its agent reads what
// came before, answers in the same thread, hears what follows, and has the
// person told when its run fails. What isn't heard starts nothing.
func TestAnEndedThreadIsAnsweredAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, failureReplies())
	r.mail.AddUser("carla@third.example", password)
	first := r.writes(ana, "first", emailtest.Message{Plain: "The total is wrong."})
	work, a := r.work(first)
	r.must(a, OpReply, "one", replyInput{Text: "It should be 40."})
	in := func(id, text string) emailtest.Message {
		return emailtest.Message{Subject: "Re: Invoice 42", InReplyTo: []string{id + "@customer.example"}, Plain: text}
	}
	again, last := first, first
	for _, state := range []domain.WorkState{domain.WorkCompleted, domain.WorkFailed, domain.WorkCancelled} {
		work.State = state
		away := in("first", "I'm away.")
		away.AutoSubmitted = "auto-replied"
		for what, m := range map[string]domain.AcceptedEvent{
			"an automatic reply":     r.writes(ana, "away-"+string(state), away),
			"somebody not admitted":  r.writes("carla@third.example", "carla-"+string(state), in("first", "And mine?")),
			"the entry's own answer": func() domain.AcceptedEvent { own, _ := r.from(support); return own }(),
		} {
			if d := r.route(m, &work); d.Successor || d.Deliver != extension.DeliverNone || !m.Event.RouteOnly {
				t.Fatalf("%s, %s: %+v", state, what, d)
			}
		}

		id := "again-" + string(state)
		again = r.writes(ana, id, in("first", "One more thing."))
		d := r.route(again, &work)
		if !d.Match || !d.Successor || d.Kind != WorkKind || d.Deliver != extension.DeliverRoute || d.RequestedBy != "email:"+ana || d.Display == nil || len(d.Grants) > 0 || len(d.Context.Data) > 0 {
			t.Fatalf("%s: her message makes %+v", state, d)
		}
		if len(d.AttachKeys) != 1 || slices.Contains(work.CorrelationKeys, d.AttachKeys[0]) || d.AttachKeys[0] == *again.Event.CorrelationKey {
			t.Fatalf("%s: the new conversation holds %v beside %v", state, d.AttachKeys, work.CorrelationKeys)
		}
		work, a = r.succeeds(again, d)

		out := fmt.Sprint(r.must(a, OpThread, "", threadInput{}))
		contains(t, "the thread", out, "The total is wrong.", "It should be 40.", "One more thing.")
		r.must(a, OpReply, "two", replyInput{Text: "Go on."})
		sent := r.mail.Submitted()
		answer, err := emailtest.Read(sent[len(sent)-1].Raw)
		if err != nil || !slices.Equal(answer.InReplyTo, []string{id + "@customer.example"}) || !slices.Equal(answer.To, []string{ana}) {
			t.Fatalf("%s: the answer %+v %v", state, answer, err)
		}
		last = r.writes(ana, "more-"+string(state), in(id, "It was order 1042."))
		if d := r.route(last, &work); !d.Match || d.Successor || !d.Renew || d.Deliver != extension.DeliverRoute || last.Event.CorrelationKey.ExternalID != first.Event.CorrelationKey.ExternalID {
			t.Fatalf("%s: what follows is %+v", state, d)
		}
	}

	r.gives(work.ID, again, last)
	r.fails(again, last.Event.ID, "other", time.Time{})
	told := r.told(ana)
	if m := told[len(told)-1]; !strings.HasPrefix(m.Plain, "It broke.") || !slices.Equal(m.InReplyTo, []string{"more-cancelled@customer.example"}) {
		t.Fatalf("a failed run of the last conversation is told as %+v", m)
	}
}

// succeeds is work for the Work that d, a successor, opens for an Event.
func (r *rig) succeeds(a domain.AcceptedEvent, d extension.RouteDecision) (domain.Work, extension.Authority) {
	id := "work-" + a.Event.ID
	r.store.mu.Lock()
	r.store.works[id] = domain.Work{ID: id, CorrelationKeys: d.AttachKeys}
	r.store.mu.Unlock()
	return r.work(a)
}

// With a route for each address, a thread stays with the one it began on: a
// reply goes to the address the answer came from, which may be another route's.
// Once config has no such route, the address says where a new conversation goes,
// and one that goes on is taken by any.
func TestAThreadStaysWithItsRoute(t *testing.T) {
	t.Parallel()
	const sales = "sales@acme.example"
	r := &rig{t: t, entry: map[string]any{"namespace": "email/support", "scope": scopeID, "addresses": []string{support, sales}, "admit": map[string]any{"authors": []string{"customer.example"}}}}
	scope := r.scope()
	for name, config := range map[string]string{"sales": `{"addresses":["` + sales + `"]}`, "support": `{"addresses":["` + support + `"]}`} {
		scope.Routes = append(scope.Routes, domain.Route{Name: name, Handler: Type, Config: domain.Payload{Data: []byte(config)}})
	}
	slices.SortFunc(scope.Routes, func(a, b domain.Route) int { return strings.Compare(a.Name, b.Name) })
	for _, c := range []struct {
		began string
		state domain.WorkState
		to    string
		want  string
	}{
		{"", "", sales, "sales"},
		{"", "", support, "support"},
		{"support", domain.WorkCompleted, support, "support"},
		{"support", domain.WorkCancelled, sales, "support"},
		{"support", domain.WorkReady, support, "support"},
		{"support", domain.WorkRunning, sales, "support"},
		{"sales", domain.WorkCompleted, support, "sales"},
		{"gone", domain.WorkCompleted, support, "support"},
		{"gone", domain.WorkReady, support, "sales"},
	} {
		e, err := event("email/support", record{Kind: TypeMessageHuman, Arrived: time.Unix(1, 0), MessagePayload: MessagePayload{
			Message: "m-" + digest("m")[:24], Thread: threadOf("t"), Address: c.to, From: Person{Address: ana}, Heard: true}})
		if err != nil {
			t.Fatal(err)
		}
		in := extension.RouteInput{Event: domain.AcceptedEvent{Event: e}, Scope: scope}
		if c.state != "" {
			in.Work = &domain.Work{ID: "work", Kind: WorkKind, State: c.state, Route: c.began, CorrelationKeys: []domain.CorrelationKey{*e.CorrelationKey}}
		}
		got := ""
		for _, in.Route = range scope.Routes { // as the host does: the first match
			d, err := Route{}.Match(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			if d.Match {
				got = in.Route.Name
				break
			}
		}
		if got != c.want {
			t.Errorf("a thread begun on route %q, now %q: a message to %s goes to %q, want %q", c.began, c.state, c.to, got, c.want)
		}
	}
}
