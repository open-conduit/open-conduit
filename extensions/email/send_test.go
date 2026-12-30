package email

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
)

// job is a turn of Work with no thread, such as a scheduled job's, on a binding.
func (r *rig) job(binding string) extension.Authority {
	w := domain.Work{ID: "job", ScopeID: scopeID, Kind: "schedule.job"}
	x := domain.Execution{ID: "job/attempt/1", WorkID: w.ID, ExecutorBinding: binding}
	r.store.mu.Lock()
	r.store.works[w.ID], r.store.execs[x.ID] = w, x
	r.store.mu.Unlock()
	return extension.Authority{ScopeID: scopeID, WorkID: w.ID, ExecutionID: x.ID, Operations: Operations()}
}

// Work that no email started writes to somebody the entry lets its binding write
// to, once however often the call is made, and to nobody else. The answer starts
// a conversation of its own, in which the agent sees what it answers. Erasing the
// Work that wrote takes its words out of the log.
func TestSendBeginsAThread(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, map[string]any{"send": []any{map[string]any{"binding": "review", "to": []string{"Ana@Customer.example"}}}})
	a := r.job("review")
	report := sendInput{To: []string{ana}, Subject: "What agents cost last week", Text: "It cost **$12**."}
	for range 2 {
		if out := r.must(a, OpSend, "report", report); out["state"] != stateSent {
			t.Fatalf("it is %v", out)
		}
	}
	inbox := func(who string) []emailtest.Message {
		t.Helper()
		threads, err := r.client(who).Conversations()
		if err != nil {
			t.Fatal(err)
		}
		return slices.Concat(threads...)
	}
	got := inbox(ana)
	if len(got) != 1 {
		t.Fatalf("%d emails came of one", len(got))
	}
	m := got[0]
	if m.From != support || !slices.Equal(m.To, []string{ana}) || m.Subject != report.Subject || m.AutoSubmitted != "auto-generated" || len(m.InReplyTo)+len(m.References) != 0 {
		t.Fatalf("the email: %+v", m)
	}
	contains(t, "the plain text", m.Plain, "It cost $12.")
	contains(t, "the HTML", m.HTML, "<strong>$12</strong>")

	if _, err := r.call(a, OpSend, "report", sendInput{To: []string{ana}, Subject: "Another", Text: "x"}); err == nil || !strings.Contains(err.Error(), "intent_conflict") {
		t.Errorf("the same request for another email: %v", err)
	}
	contains(t, "the refusal", r.refused(a, OpSend, sendInput{To: []string{ana, bob}, Subject: "s", Text: "x"}, "recipient_not_allowed"), "binding review", bob, "send config")
	r.refused(r.job("agent"), OpSend, report, "recipient_not_allowed")
	for code, in := range map[string]sendInput{
		"empty_text":         {To: []string{ana}, Subject: "s", Text: " "},
		"invalid_subject":    {To: []string{ana}, Subject: "s\r\nBcc: " + bob, Text: "x"},
		"invalid_recipients": {Subject: "s", Text: "x"},
	} {
		r.refused(a, OpSend, in, code)
	}
	r.refused(a, OpSend, sendInput{To: []string{"Ana <" + ana + ">, " + bob}, Subject: "s", Text: "x"}, "invalid_recipients")
	if n := len(inbox(ana)) + len(inbox(bob)); n != 1 {
		t.Fatalf("a refused email was sent: %d came", n)
	}

	// It is history, which starts nothing.
	r.receive()
	own, _ := r.last(1)
	if d := r.route(own, nil); d.Match {
		t.Fatalf("the email itself starts %+v", d)
	}
	r.send(ana, emailtest.Answer(m, ana, "answer@customer.example", "Why so much?"))
	r.receive()
	answer, p := r.last(2)
	if d := r.route(answer, nil); !p.Heard || !d.Match || d.Kind != WorkKind {
		t.Fatalf("her answer %+v starts %+v", p, d)
	}
	_, talk := r.work(answer)
	thread, _ := json.Marshal(r.must(talk, OpThread, "", threadInput{}))
	contains(t, "the thread", string(thread), "It cost **$12**.", "Why so much?")

	// The host is told that the job began the thread, by the key her answer's
	// Work owns; an answer in it begins none.
	r.opened = slices.CompactFunc(r.opened, func(a, b extension.Opened) bool { return a.ID == b.ID })
	if len(r.opened) != 1 || r.opened[0].WorkID != "job" || len(r.opened[0].Keys) != 1 || r.opened[0].Keys[0] != *answer.Event.CorrelationKey || r.opened[0].Display.Title != report.Subject {
		t.Errorf("what the job opened: %+v", r.opened)
	}

	// The erasure names the thread, so that the host erases the email's Event,
	// and takes the words out once it has.
	r.store.mu.Lock()
	for id, e := range r.store.events {
		if e.Routed = true; id == answer.Event.ID {
			e.RoutedWorkID = "work-" + id
		}
		r.store.events[id] = e
	}
	r.store.mu.Unlock()
	keys, err := r.x.EraseWork(context.Background(), extension.WorkErasure{Work: "job"})
	if err != nil || !slices.Contains(keys, *own.Event.CorrelationKey) {
		t.Fatalf("erased %v (%v), want %v", keys, err, *own.Event.CorrelationKey)
	}
	thread, _ = json.Marshal(r.must(talk, OpThread, "", threadInput{}))
	if strings.Contains(string(thread), "**$12**") || !strings.Contains(string(thread), "Why so much?") {
		t.Errorf("after the erasure the thread is\n%s", thread)
	}
}

// An entry that lists nobody to write to sends nothing but answers.
func TestSendIsOffByDefault(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	r.refused(r.job("review"), OpSend, sendInput{To: []string{ana}, Subject: "s", Text: "x"}, "recipient_not_allowed")
}
