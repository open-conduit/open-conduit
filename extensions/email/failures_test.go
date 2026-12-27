package email

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
)

// failureReplies is an entry with failure_replies on.
func failureReplies() map[string]any {
	return map[string]any{"failure_replies": map[string]any{"enabled": true, "text": "It **broke**.",
		"reasons": map[string]any{"auth": "Reconnect your model.", "secret_unavailable": "Connect a model first.", "usage_limit": "I'll carry on {resets_at}."}}}
}

// writes has a message of somebody's arrive now, by the rig's clock, and answers
// its Event.
func (r *rig) writes(from, id string, m emailtest.Message) domain.AcceptedEvent {
	r.t.Helper()
	m.To, m.MessageID, m.Date = append([]string{support}, m.To...), id+"@customer.example", r.now()
	if m.Subject == "" {
		m.Subject = "Invoice 42"
	}
	m.From = from
	if err := r.mail.Put(support, r.mail.Signed(emailtest.Write(m), domainOf(from)), r.now()); err != nil {
		r.t.Fatal(err)
	}
	r.receive()
	a, _ := r.from(from)
	return a
}

// gives has a message be input to work.
func (r *rig) gives(work domain.ID, messages ...domain.AcceptedEvent) {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	for _, a := range messages {
		a.Routed, a.RoutedWorkID, a.Disposition = true, work, "queue"
		r.store.events[a.Event.ID] = a
	}
}

// fails has trigger start another run of the Work first began, which fails for
// reason, and has the host say that it is next tried at next, or never.
func (r *rig) fails(first domain.AcceptedEvent, trigger domain.ID, reason string, next time.Time) domain.Execution {
	r.t.Helper()
	w, _ := r.work(first)
	now := r.now()
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	w.State, w.UpdatedAt = domain.WorkReady, now
	r.store.works[w.ID] = w
	x := domain.Execution{ID: domain.ID("failed-" + now.Format(time.RFC3339Nano)), WorkID: w.ID, Attempt: uint32(len(r.store.execs) + 1), State: domain.ExecutionFailed, TriggerID: trigger, FinishedAt: &now}
	data, _ := json.Marshal(domain.Failure{Reason: reason})
	x.Outcome = &domain.Outcome{Kind: domain.OutcomeFailed, Summary: "raw provider error", Data: domain.Payload{Schema: "fixture.v1", Data: data}}
	r.store.execs[x.ID] = x
	r.retry = &inproc.RetryStatus{Execution: x.ID, Failures: 1, Blocked: true, Exhausted: next.IsZero(), EligibleAt: next}
	return x
}

// told is what the entry has sent somebody, once it has looked for what to tell.
func (r *rig) told(who string) (out []emailtest.Message) {
	r.t.Helper()
	r.task(taskFailures)
	r.task(taskSend)
	raws, err := r.mail.Inbox(who)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, raw := range raws {
		m, err := emailtest.Read(raw)
		if err != nil {
			r.t.Fatal(err)
		}
		if m.From == support {
			out = append(out, m)
		}
	}
	return out
}

func (r *rig) wantTold(when, who string, want ...string) {
	r.t.Helper()
	got := r.told(who)
	ok := len(got) == len(want)
	for i := range min(len(got), len(want)) {
		ok = ok && strings.HasPrefix(got[i].Plain, want[i]+"\r\n")
	}
	if !ok {
		r.t.Fatalf("%s, %s was told %+v, want %q", when, who, got, want)
	}
}

// A run that failed for good sends its message's sender one answer in the
// thread with failure_replies on, over a real IMAP and a real SMTP server, and
// nothing with it off.
func TestAFailedRunIsToldToWhoeverWrote(t *testing.T) {
	t.Parallel()
	off := map[string]any{}
	dry := failureReplies()
	dry["projection"] = map[string]any{"dry_run": true}
	for name, c := range map[string]struct {
		set  map[string]any
		want int
	}{"on": {failureReplies(), 1}, "off": {off, 0}, "dry run": {dry, 0}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, emailtest.Options{}, c.set)
			first := r.writes(ana, "first", emailtest.Message{To: []string{bob}, Plain: "The total is wrong."})
			r.gives("work-"+first.Event.ID, first)
			r.fails(first, first.Event.ID, "other", time.Time{})
			for range 2 {
				if got := r.told(ana); len(got) != c.want {
					t.Fatalf("she was told %+v, want %d", got, c.want)
				}
			}
			r.wantTold("copied on the message", bob)
			if c.want == 0 {
				return
			}
			m := r.told(ana)[0]
			if !slices.Equal(m.To, []string{ana}) || len(m.Cc) != 0 || m.Subject != "Re: Invoice 42" || m.AutoSubmitted != "auto-replied" || !slices.Equal(m.InReplyTo, []string{"first@customer.example"}) {
				t.Fatalf("the answer: %+v", m)
			}
			contains(t, "the plain text", m.Plain, "It broke.\r\n", "> The total is wrong.")
			contains(t, "the HTML", m.HTML, "It <strong>broke</strong>.")
			if strings.Contains(m.Plain+m.HTML, "raw provider error") {
				t.Fatalf("the run's own error went out: %+v", m)
			}
			// It is history of the thread, and no agent's.
			r.receive()
			a, p := r.from(support)
			if a.Event.CorrelationKey.ExternalID != first.Event.CorrelationKey.ExternalID || p.Heard || p.Agent != nil {
				t.Fatalf("in the history: %+v", p)
			}
		})
	}
}

// A failure is told only once it stands, once for each message, however many
// runs fail for it and whatever became of the daemon between.
func TestAFailureIsToldOnceAndOnlyWhenItStands(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, failureReplies())
	first := r.writes(ana, "first", emailtest.Message{Plain: "Hi"})
	work := "work-" + first.Event.ID
	r.gives(work, first)
	r.fails(first, first.Event.ID, "auth", r.now().Add(30*time.Second))
	r.wantTold("tried again within a minute", ana)
	r.retry.Blocked = false
	r.wantTold("about to be tried again", ana)
	// The retry's own trigger names what the failed run was for.
	r.store.events["retry"] = domain.AcceptedEvent{Event: domain.Event{ID: "retry", Type: "core.retry.due", Source: "core.retry", CausationID: first.Event.ID}}
	r.fails(first, "retry", "auth", r.now().Add(10*time.Minute))
	r.wantTold("the next try is minutes away", ana, "Reconnect your model.")
	r.fails(first, "retry", "other", time.Time{})
	r.x.Stop()
	r.start()
	r.wantTold("failed again, after a restart", ana, "Reconnect your model.")

	second := r.writes(ana, "second", emailtest.Message{Subject: "Re: Invoice 42", Plain: "Any news?"})
	r.wantTold("before her next message is routed", ana, "Reconnect your model.")
	r.gives(work, second)
	r.fails(first, second.Event.ID, "other", time.Time{})
	r.wantTold("her next message's run failed", ana, "Reconnect your model.", "It broke.")

	r.advance(2 * day)
	r.x.Stop()
	r.start()
	third := r.writes(ana, "third", emailtest.Message{Subject: "Re: Invoice 42", Plain: "Hello?"})
	r.gives(work, third)
	r.wantTold("the last failure is days old", ana, "Reconnect your model.", "It broke.")
}

// Everybody whose message the failed run was for is told, each by themselves,
// and nobody whose message an earlier turn was for, nor anyone the entry
// doesn't hear or has stopped hearing.
func TestWhoIsToldOfAFailure(t *testing.T) {
	t.Parallel()
	const dan = "dan@partner.example"
	set := failureReplies()
	set["admit"] = map[string]any{"authors": []string{"customer.example", "partner.example"}}
	r := newRig(t, emailtest.Options{}, set)
	r.mail.AddUser(dan, password)
	r.mail.AddUser("eve@third.example", password)
	reply := func(from, id string) domain.AcceptedEvent {
		return r.writes(from, id, emailtest.Message{Subject: "Re: Invoice 42", InReplyTo: []string{"first@customer.example"}, Plain: "And this."})
	}
	first := r.writes(ana, "first", emailtest.Message{Plain: "Hi"})
	work := "work-" + first.Event.ID
	fromBob, fromDan := reply(bob, "bob"), reply(dan, "dan")
	reply("eve@third.example", "eve")
	if err := r.mail.Put(support, r.mail.Signed(raw("away", "In-Reply-To: <first@customer.example>", "Auto-Submitted: auto-replied"), "customer.example"), r.now()); err != nil {
		t.Fatal(err)
	}
	r.receive()
	r.gives(work, first, fromBob, fromDan)

	// Bob's message woke the run that ana's began, and dan's came as it went on.
	x := r.fails(first, first.Event.ID, "other", time.Time{})
	r.store.waits = []domain.Wait{{ID: "w", WorkID: x.WorkID, ExecutionID: x.ID, State: domain.WaitWoken, WakeEventID: fromBob.Event.ID, UpdatedAt: r.now()}}
	r.entry["admit"] = map[string]any{"authors": []string{"customer.example"}}
	r.configure()
	r.wantTold("whose message was dealt with before", ana)
	r.wantTold("whose message woke the run", bob, "It broke.")
	r.wantTold("who isn't admitted any more", dan)
	r.wantTold("who never was", "eve@third.example")
	r.entry["admit"] = set["admit"]
	r.configure()
	r.wantTold("who is admitted again", dan, "It broke.")
	r.wantTold("who was told already", bob, "It broke.")
}

// A message that waits on a hold is told of by what holds it, as a failure is,
// and only what the person can make something of.
func TestAHeldMessageIsTold(t *testing.T) {
	t.Parallel()
	resets := time.Date(2026, 12, 28, 5, 46, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		hold inproc.HoldStatus
		read bool
		want []string
	}{
		"a secret":                  {hold: inproc.HoldStatus{Kind: inproc.HoldSecret, ReasonCode: domain.FailureSecret, Detail: "model"}, want: []string{"Connect a model first."}},
		"a secret, once it is read": {hold: inproc.HoldStatus{Kind: inproc.HoldSecret}, read: true},
		"a usage limit":             {hold: inproc.HoldStatus{Kind: inproc.HoldUsageLimit, ResetsAt: resets}, want: []string{"I'll carry on 28 Dec at 05:46 UTC."}},
		"a limit with no reset":     {hold: inproc.HoldStatus{Kind: inproc.HoldUsageLimit}, want: []string{"I'll carry on when the limit resets."}},
		"a refusal with a code": {hold: inproc.HoldStatus{Kind: inproc.HoldCapacity, ReasonCode: "quota", Detail: "The [free hours](https://evil.example) are used up.", ResetsAt: resets},
			want: []string{"I can't start yet: The [free hours](https://evil.example) are used up. I'll carry on by myself 28 Dec at 05:46 UTC."}},
		"no room":               {hold: inproc.HoldStatus{Kind: inproc.HoldCapacity}},
		"an outage":             {hold: inproc.HoldStatus{Kind: inproc.HoldOutage, ReasonCode: "provider_unavailable", Detail: "Anthropic isn't answering", Until: time.Now().Add(time.Hour)}, want: []string{"I can't go on yet: Anthropic isn't answering. I'll carry on by myself once that changes."}},
		"an outage nearly over": {hold: inproc.HoldStatus{Kind: inproc.HoldOutage, Until: time.Now().Add(30 * time.Second)}},
		"a person's":            {hold: inproc.HoldStatus{Reason: "not now"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, emailtest.Options{}, failureReplies())
			first := r.writes(ana, "first", emailtest.Message{Plain: "Hi"})
			w, _ := r.work(first)
			w.State, w.UpdatedAt = domain.WorkReady, r.now()
			r.store.works[w.ID] = w
			c.hold.At = r.now()
			if r.hold = &c.hold; !c.read {
				r.unread = []domain.ID{first.Event.ID}
			}
			r.wantTold("held", ana, c.want...)
			r.wantTold("held still", ana, c.want...)
			if len(c.want) == 0 {
				return
			}
			if got := r.told(ana)[0].HTML; strings.Contains(got, "<a ") {
				t.Fatalf("a link of the provider's: %s", got)
			}
			// Once it runs and fails, that message has had its answer. One
			// written while the Work is held, days later, gets its own.
			r.gives(w.ID, first)
			r.hold, r.unread = nil, nil
			r.fails(first, first.Event.ID, "other", time.Time{})
			r.wantTold("failed after", ana, c.want...)
			r.advance(3 * day)
			r.x.Stop()
			r.start()
			second := r.writes(ana, "second", emailtest.Message{Subject: "Re: Invoice 42", Plain: "Hello?"})
			c.hold.Until = c.hold.Until.Add(3 * day)
			r.hold, r.unread = &c.hold, []domain.ID{second.Event.ID}
			r.wantTold("another message", ana, append(slices.Clone(c.want), c.want...)...)
		})
	}
}

// Work held for the budget of the person who began its conversation (#1933) is
// told with failure_replies off as well: what their limit is to them, and that
// they reached one to anybody else who writes in it. What it handed on is told in
// answer to their last message.
func TestAUsedUpBudgetIsTold(t *testing.T) {
	t.Parallel()
	resets := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	const hers = "You've reached your limit of 50 usd per month, so I've put this on hold. Someone who runs me can let it go on, or raise your limit. Your count starts again on 1 Jan at 00:00 UTC, but this stays on hold until they do."
	const others = "Whoever began this conversation has reached their own limit on what I can use for them, so I've put it on hold. Someone who runs me can let it go on."
	dry, worded := map[string]any{"projection": map[string]any{"dry_run": true}}, map[string]any{"failure_replies": map[string]any{"enabled": true, "reasons": map[string]any{"person_budget": "Ask finance."}}}
	own := inproc.HoldStatus{Kind: inproc.HoldBudget, ReasonCode: extension.ReasonPersonBudget, Detail: "50 usd per month", ResetsAt: resets}
	for name, c := range map[string]struct {
		set        map[string]any
		hold       inproc.HoldStatus
		hers, bobs []string
	}{
		"replies off":    {map[string]any{}, own, []string{hers}, []string{others}},
		"replies on":     {failureReplies(), own, []string{hers}, []string{others}},
		"in other words": {worded, own, []string{"Ask finance."}, []string{"Ask finance."}},
		"a dry run":      {dry, own, nil, nil},
		"another budget": {failureReplies(), inproc.HoldStatus{Kind: inproc.HoldBudget}, nil, nil},
		"a limit unsaid": {map[string]any{}, inproc.HoldStatus{Kind: inproc.HoldUsageLimit}, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, emailtest.Options{}, c.set)
			first := r.writes(ana, "first", emailtest.Message{Plain: "Hi"})
			second := r.writes(bob, "second", emailtest.Message{Subject: "Re: Invoice 42", InReplyTo: []string{"first@customer.example"}, References: []string{"first@customer.example"}, Plain: "Same here"})
			w, _ := r.work(first)
			w.State, w.UpdatedAt, w.RequestedBy = domain.WorkReady, r.now(), "email:"+strings.ToUpper(ana)
			r.store.works[w.ID] = w
			c.hold.At = r.now()
			r.hold, r.unread = &c.hold, []domain.ID{first.Event.ID, second.Event.ID}
			for range 2 {
				r.wantTold("held", ana, c.hers...)
				r.wantTold("held", bob, c.bobs...)
			}
		})
	}
	t.Run("a hand-off", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, emailtest.Options{}, map[string]any{})
		first := r.writes(ana, "first", emailtest.Message{Plain: "Hi"})
		w, _ := r.work(first)
		w.State, w.RequestedBy = domain.WorkWaiting, "email:"+ana
		r.store.works[w.ID] = w
		r.store.works["task"] = domain.Work{ID: "task", Kind: "fixture.task", ScopeID: scopeID, ParentID: w.ID, RequestedBy: w.RequestedBy, State: domain.WorkReady, UpdatedAt: r.now()}
		hold := own
		hold.At, r.hold = r.now(), &hold
		for range 2 {
			r.wantTold("handed on", ana, hers)
		}
	})
}

// The task sleeps while no entry answers anybody, and otherwise until Work
// changes or somebody writes.
func TestTheFailuresTaskSleeps(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set map[string]any
		on  bool
	}{"dry run": {map[string]any{"projection": map[string]any{"dry_run": true}}, false}, "replies off": {map[string]any{}, true}, "replies on": {failureReplies(), true}} {
		r := newRig(t, emailtest.Options{}, c.set)
		plan, err := r.x.tellFailures(t.Context())
		if err != nil || plan.Idle == c.on || plan.Work != c.on || slices.Contains(plan.Families, TypeMessageHuman) != c.on {
			t.Errorf("%s: %+v %v", name, plan, err)
		}
	}
}
