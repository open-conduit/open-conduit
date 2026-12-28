package email

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
	"github.com/open-conduit/open-conduit/protocol"
)

const alerts = "alerts@customer.example"

// hearsAutomatic is an entry with admit.automatic on, and everything on that
// writes to people by itself.
func hearsAutomatic() map[string]any {
	set := failureReplies()
	set["admit"] = map[string]any{"authors": []string{"customer.example"}, "automatic": true}
	set["acknowledge"] = map[string]any{"enabled": true}
	set["send"] = []any{map[string]any{"binding": "agent", "to": []string{alerts, bob}}}
	return set
}

// arrives has a raw message arrive, signed for domain unless that is "".
func (r *rig) arrives(domain string, m []byte) (domain.AcceptedEvent, MessagePayload) {
	r.t.Helper()
	if domain != "" {
		m = r.mail.Signed(m, domain)
	}
	n := len(r.accepted())
	if err := r.mail.Put(support, m, r.now()); err != nil {
		r.t.Fatal(err)
	}
	r.receive()
	return r.last(n + 1)
}

// on has the attempts of Work run on a binding.
func (r *rig) on(binding string, a extension.Authority) {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	x := r.store.execs[a.ExecutionID]
	x.ExecutorBinding = binding
	r.store.execs[a.ExecutionID] = x
}

// With admit.automatic on, automatic mail from somebody admitted starts Work,
// and wakes it. Bounces, automatic answers and mail that fails any other rule
// still do neither, and nobody is sent anything about them.
func TestAutomaticMailIsHeardWhenAsked(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, hearsAutomatic())
	// A conversation with a person, which the entry has written in.
	question := r.writes(ana, "question", emailtest.Message{Subject: "Order 7", Plain: "Where is it?"})
	_, a := r.work(question)
	r.must(a, OpReply, "one", replyInput{Text: "On its way."})
	sent := len(r.mail.Submitted())
	r.receive()
	_, own := r.from(support)

	const auto, customer = "Auto-Submitted: auto-generated", "customer.example"
	from := "From: " + alerts
	for _, c := range []struct {
		name, signer string
		raw          []byte
		reason, kind string
	}{
		{"an alert", customer, raw("a1", from, auto), "", TypeMessageAuto},
		{"bulk", customer, raw("a2", from, "Precedence: bulk"), "", TypeMessageAuto},
		{"one that asks for no answer", customer, raw("a3", from, "X-Auto-Response-Suppress: All"), "", TypeMessageAuto},
		{"one that names somebody else's message", customer, raw("a4", from, auto, "In-Reply-To: <a1@customer.example>"), "", TypeMessageAuto},
		{"a person's", customer, raw("a5"), "", TypeMessageHuman},

		{"an out-of-office reply", customer, raw("b1", "Auto-Submitted: auto-replied"), ReasonAutomatic, TypeMessageAuto},
		{"an older automatic reply", customer, raw("b2", "Precedence: auto_reply"), ReasonAutomatic, TypeMessageAuto},
		{"another", customer, raw("b3", auto, "X-Autoreply: yes"), ReasonAutomatic, TypeMessageAuto},
		{"one nobody may answer", customer, raw("b4", auto, "Return-Path: <>"), ReasonAutomatic, TypeMessageAuto},
		{"Exchange's out-of-office reply", customer, raw("b5", auto, "In-Reply-To: <"+own.MessageID+">"), ReasonAutomatic, TypeMessageAuto},
		{"one that names the entry's mail among others", customer, raw("b6", auto, "References: <question@customer.example> <"+own.MessageID+">"), ReasonAutomatic, TypeMessageAuto},
		{"one that names nothing, by its subject", customer, raw("b7", auto, "Subject: Re: Order 7"), ReasonAutomatic, TypeMessageAuto},
		{"a delivery report", customer, raw("b8", auto, "Content-Type: multipart/report; boundary=x"), ReasonBounce, TypeMessageAuto},
		{"a bounce", customer, raw("b9", "Return-Path: <>"), ReasonBounce, TypeMessageAuto},

		{"a forged alert", "", raw("c1", from, auto), ReasonUnverified, TypeMessageAuto},
		{"a stranger's alert", "third.example", raw("c2", "From: alerts@third.example", auto), ReasonNotAdmitted, TypeMessageAuto},
		{"an alert through a list", customer, raw("c3", from, auto, "List-Id: <all.customer.example>"), ReasonList, TypeMessageAuto},
		{"the entry's own", "acme.example", raw("c4", "From: "+support, auto), ReasonOwn, TypeMessageAgent},
	} {
		got, p := r.arrives(c.signer, c.raw)
		if got.Event.Type != c.kind || p.Heard != (c.reason == "") || p.Reason != c.reason || got.Event.RouteOnly == p.Heard {
			t.Fatalf("%s: %s heard %v %q (%s), want %q", c.name, got.Event.Type, p.Heard, p.Reason, p.Detail, c.reason)
		}
		if d := r.route(got, nil); d.Match != p.Heard {
			t.Errorf("%s: without Work it is routed %+v", c.name, d)
		}
		work, _ := r.work(got)
		if d := r.route(got, &work); !d.Match || d.Renew != p.Heard {
			t.Errorf("%s: in Work's thread it is routed %+v", c.name, d)
		}
		work.State = domain.WorkCompleted
		if d := r.route(got, &work); d.Successor != p.Heard {
			t.Errorf("%s: in an ended thread it is routed %+v", c.name, d)
		}
	}
	r.task(taskFailures)
	r.task(taskSend)
	if n := len(r.mail.Submitted()); n != sent {
		t.Errorf("%d emails were sent about them", n-sent)
	}

	// Turned off again, what was heard starts nothing more.
	alert, _ := r.arrives("customer.example", raw("d1", from, auto))
	r.entry["admit"] = map[string]any{"authors": []string{"customer.example"}}
	r.configure()
	if d := r.route(alert, nil); d.Match {
		t.Errorf("once the entry stopped hearing it: %+v", d)
	}
	if _, p := r.arrives("customer.example", raw("d2", from, auto)); p.Heard || p.Reason != ReasonAutomatic {
		t.Errorf("the next one: %+v", p)
	}
}

// Work can't answer automatic mail, by a reply or by a new email to its sender,
// nor can Work it hands on. It can write to somebody else, and answer a person
// in the same thread.
func TestAutomaticMailIsNeverAnswered(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, hearsAutomatic())
	r.mail.AddUser(alerts, password)
	alert, p := r.arrives("customer.example", raw("alert", "From: "+alerts, "Auto-Submitted: auto-generated"))
	work, a := r.work(alert)
	r.on("agent", a)

	text, _ := RenderEvent(alert.Event)
	contains(t, "the rendering", text, "### Automatic mail starting the thread, from "+alerts, "it can't be answered")
	out := fmt.Sprint(r.must(a, OpContext, "", contextInput{}), r.must(a, OpThread, "", threadInput{}))
	contains(t, "the context", out, TypeMessageHuman+" "+TypeMessageAuto)
	for _, m := range []string{"", p.Message} {
		contains(t, "the refusal", r.refused(a, OpReply, replyInput{Message: m, Text: "Thanks."}, "automatic_mail"), p.Message, "never answered")
	}
	toSender := sendInput{To: []string{bob, alerts}, Subject: "Thanks", Text: "Thanks."}
	contains(t, "the refusal", r.refused(a, OpSend, toSender, "automatic_mail"), alerts)
	child := domain.Work{ID: "child", ScopeID: scopeID, ParentID: work.ID, Kind: "task"}
	r.store.mu.Lock()
	r.store.works[child.ID], r.store.execs["child-run"] = child, domain.Execution{ID: "child-run", WorkID: child.ID, ExecutorBinding: "agent"}
	r.store.mu.Unlock()
	handed := extension.Authority{ScopeID: scopeID, WorkID: child.ID, ExecutionID: "child-run", Operations: Operations()}
	r.refused(handed, OpSend, toSender, "automatic_mail")
	if n := len(r.mail.Submitted()); n != 0 {
		t.Fatalf("%d emails were sent", n)
	}

	r.gives(work.ID, alert)
	r.fails(alert, alert.Event.ID, "other", time.Time{})
	r.wantTold("whose alert's run failed", alerts)

	r.on("agent", a)
	if out := r.must(a, OpSend, "elsewhere", sendInput{To: []string{bob}, Subject: "An alert", Text: "Look."}); out["state"] != stateSent {
		t.Fatalf("to somebody else: %v", out)
	}
	asks := r.writes(ana, "asks", emailtest.Message{Subject: "Re: alert", InReplyTo: []string{"alert@customer.example"}, Plain: "Is it bad?"})
	r.must(a, OpReply, "person", replyInput{Message: r.message(asks).Message, Text: "No."})
	sent := r.mail.Submitted()
	if m, err := emailtest.Read(sent[len(sent)-1].Raw); err != nil || !slices.Equal(m.To, []string{ana}) || !slices.Equal(m.InReplyTo, []string{"asks@customer.example"}) {
		t.Fatalf("the answer to a person: %+v %v", m, err)
	}
}

// Without email.reply, nothing tells an agent to call it.
func TestAThreadWithoutReply(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	_, a := r.work(r.writes(ana, "first", emailtest.Message{Plain: "Hi"}))
	a.Operations = []string{OpContext, OpThread}
	for _, op := range a.Operations {
		if _, has := r.must(a, op, "", struct{}{})["reply"]; has {
			t.Errorf("%s offers a reply", op)
		}
	}
	for _, m := range r.must(a, OpThread, "", threadInput{})["messages"].([]any) {
		if m := m.(map[string]any); m["reply"] != nil {
			t.Errorf("a message offers %v", m["reply"])
		}
	}
}

// Two entries that hear automatic mail, each admitted by the other and each
// with an agent that answers whatever it is given in every way it can, stop at
// the first message.
func TestTwoEntriesThatHearAutomaticMailStop(t *testing.T) {
	t.Parallel()
	mail, err := emailtest.Start(emailtest.Options{Security: SecurityTLS})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mail.Close)
	mail.AddUser(support, password)
	mail.AddUser(ana, password)
	side := func(own, other string) *rig {
		set := failureReplies()
		set["namespace"], set["addresses"] = "email/"+own, []string{own}
		set["admit"] = map[string]any{"authors": []string{other}, "automatic": true}
		set["acknowledge"] = map[string]any{"enabled": true}
		set["send"] = []any{map[string]any{"binding": "agent", "to": []string{other}}}
		return startRig(t, mail, protocol.ConnectionEntry{ID: "mail", Type: Type, Config: mail.Connection(own), Secrets: []string{SecretPassword}}, set)
	}
	sides := map[string]*rig{ana: side(support, ana), support: side(ana, support)} // by whom each writes to
	for other, r := range sides {
		r.must(r.job("agent"), OpSend, "opens", sendInput{To: []string{other}, Subject: "Report", Text: "All is well."})
	}
	heard := map[domain.ID]bool{}
	for range 5 {
		for other, r := range sides {
			r.receive()
			for _, e := range r.accepted() {
				if heard[e.Event.ID] || !r.route(e, nil).Match {
					continue
				}
				heard[e.Event.ID] = true
				work, a := r.work(e)
				r.on("agent", a)
				_, _ = r.call(a, OpReply, "reply", replyInput{Text: "Thanks."})
				_, _ = r.call(a, OpSend, "send", sendInput{To: []string{other}, Subject: "Re: Report", Text: "Thanks."})
				r.gives(work.ID, e)
				r.fails(e, e.Event.ID, "other", time.Time{})
				r.task(taskFailures)
				r.task(taskSend)
			}
		}
	}
	if len(heard) != 2 || len(mail.Submitted()) != 2 {
		t.Fatalf("%d messages were heard and %d sent, want the first of each side", len(heard), len(mail.Submitted()))
	}
}
