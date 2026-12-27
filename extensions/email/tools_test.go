package email

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
	"github.com/open-conduit/open-conduit/protocol"
)

// withFile is a message with a file attached to it.
func withFile(id, from, name, content string) []byte {
	head, _, _ := strings.Cut(string(raw(id, "From: "+from, "MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b"`)), "\r\n\r\n")
	return []byte(head + "\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nSee attached.\r\n--b\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\n" +
		"Content-Disposition: attachment; filename=\"" + name + "\"\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte(content)) + "\r\n--b--\r\n")
}

func only(a extension.Authority, ops ...string) extension.Authority { a.Operations = ops; return a }

// An agent sees an attachment's name and how to read it, reads it when it is
// granted to, and is told plainly when it can't and why.
func TestAttachments(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	put := func(m []byte) {
		t.Helper()
		if err := r.mail.Put(support, m, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	put(r.mail.Signed(withFile("inv", ana, `../../invoice.pdf`, "%PDF the invoice"), "customer.example"))
	r.receive()
	first, p := r.last(1)
	if !p.Heard || p.Text != "See attached." || len(p.Files) != 1 || p.Files[0].Name != "invoice.pdf" || p.Files[0].Size != int64(len("%PDF the invoice")) {
		t.Fatalf("read %+v", p)
	}
	text, _ := RenderEvent(first.Event)
	contains(t, "the rendering", text, "> Attached: invoice.pdf", "You see only the attachment's name", `call email.file {"message": "`+p.Message+`", "file_id": "1", "save_to": …}`)

	_, a := r.work(first)
	out := r.must(only(a, OpThread, OpFile), OpFile, "", fileInput{Message: p.Message, FileID: "1", SaveTo: "/tmp/x.pdf"})
	content, _ := base64.StdEncoding.DecodeString(fmt.Sprint(out["base64"]))
	if string(content) != "%PDF the invoice" || out["name"] != "invoice.pdf" || out["save_to"] != "/tmp/x.pdf" {
		t.Fatalf("saved %v", out)
	}
	// Without the operation, the thread says so.
	thread := fmt.Sprint(r.must(only(a, OpThread), OpThread, "", threadInput{}))
	contains(t, "the thread", thread, "unreadable:you aren't granted email.file")
	r.refused(a, OpFile, fileInput{Message: p.Message, FileID: "2"}, "no_such_file")
	r.refused(a, OpFile, fileInput{Message: "m-000000000000000000000000", FileID: "1"}, "message_not_found")

	// Of another thread only with email.read.
	put(r.mail.Signed(withFile("other", bob, "theirs.pdf", "secret"), "customer.example"))
	r.receive()
	_, o := r.from(bob)
	r.refused(only(a, OpFile), OpFile, fileInput{Message: o.Message, FileID: "1"}, "message_not_in_thread")
	r.must(only(a, OpFile, OpRead), OpFile, "", fileInput{Message: o.Message, FileID: "1"})

	// One too large is refused before it is fetched, and marked so.
	big := record{MessagePayload: MessagePayload{Message: p.Message, Files: []File{{ID: "1", Name: "film.mp4", Size: protocol.MaxOperationFileBytes + 1}}}}
	contains(t, "a large file", fmt.Sprint(r.x.view(big, a).Files), "MiB, and a file of up to")

	// One whose message was deleted from the mailbox.
	if err := r.mail.Empty(support); err != nil {
		t.Fatal(err)
	}
	contains(t, "the refusal", r.refused(a, OpFile, fileInput{Message: p.Message, FileID: "1"}, "message_gone"), "deleted or moved")
}

// A long message is cut, says so, and is read whole as a file.
func TestALongMessage(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	long := strings.Repeat("All work and no play. ", 3000) + "The end."
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "Long", MessageID: "long@customer.example", Plain: wrap(long)})
	r.receive()
	first, p := r.last(1)
	if len(p.Text) > maxText || p.TextBytes <= maxText {
		t.Fatalf("%d bytes of %d", len(p.Text), p.TextBytes)
	}
	text, _ := RenderEvent(first.Event)
	contains(t, "the rendering", text, fmt.Sprintf("of %d", p.TextBytes), `"file_id": "text"`)
	_, a := r.work(first)
	out := r.must(a, OpFile, "", fileInput{Message: p.Message, FileID: fileText})
	content, _ := base64.StdEncoding.DecodeString(fmt.Sprint(out["base64"]))
	if !strings.HasSuffix(string(content), "The end.") {
		t.Fatalf("the whole text ends %q", content[max(0, len(content)-40):])
	}
}

// wrap breaks text into lines a mail server takes.
func wrap(s string) string {
	var b strings.Builder
	for i, w := range strings.Fields(s) {
		if b.WriteString(w); i%12 == 11 {
			b.WriteByte('\n')
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

// email.list and email.read show whatever arrived for the entry's own
// addresses, marked when it isn't heard, and nothing of anyone else's; and the
// thread's operations act on nobody's thread but the caller's.
func TestReadingMailForTheAddress(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, map[string]any{"addresses": []string{support, "sales@acme.example"}})
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "Hello", MessageID: "m@customer.example", Plain: "Hi"})
	for _, m := range [][]byte{
		raw("code", "From: Service <no-reply@service.example>", "Auto-Submitted: auto-generated"),
		raw("tosales", "From: x@service.example", "To: sales@acme.example"),
		raw("private", "From: doctor@clinic.example", "To: alex@acme.example"),
	} {
		if err := r.mail.Put(support, m, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	r.receive()
	first, _ := r.from(ana)
	_, a := r.work(first)
	list := func(in listInput) (subjects []string, out map[string]any) {
		t.Helper()
		out = r.must(a, OpList, "", in)
		for _, m := range out["messages"].([]any) {
			subjects = append(subjects, fmt.Sprint(m.(map[string]any)["subject"]))
		}
		slices.Sort(subjects)
		return subjects, out
	}
	got, out := list(listInput{})
	if !slices.Equal(got, []string{"Hello", "code", "tosales"}) {
		t.Fatalf("listed %v", got)
	}
	contains(t, "the list", fmt.Sprint(out), "why_not_heard:automatic", "why_not_heard:sender_not_verified")
	if got, _ := list(listInput{Address: "Sales@acme.example"}); !slices.Equal(got, []string{"tosales"}) {
		t.Fatalf("to sales: %v", got)
	}
	if got, _ := list(listInput{Since: r.now().Add(time.Minute).Format(time.RFC3339)}); len(got) != 0 {
		t.Fatalf("since a minute from now: %v", got)
	}
	r.refused(a, OpList, listInput{Address: "alex@acme.example"}, "address_not_yours")
	r.refused(a, OpList, listInput{Since: "yesterday"}, "invalid_input")

	// A page at a time gives each once.
	var paged []string
	for next := ""; ; {
		got, out := list(listInput{Limit: 1, Next: next})
		paged = append(paged, got...)
		if out["next"] == nil {
			break
		}
		next = fmt.Sprint(out["next"])
	}
	slices.Sort(paged)
	if !slices.Equal(paged, []string{"Hello", "code", "tosales"}) {
		t.Fatalf("paged %v", paged)
	}

	_, code := r.from("no-reply@service.example")
	if m := r.must(a, OpRead, "", readInput{Message: code.Message}); m["text"] != "Do it." || m["heard"] != false {
		t.Fatalf("read %v", m)
	}
	r.refused(a, OpRead, readInput{Message: "m-000000000000000000000000"}, "message_not_found")

	// Another scope's Work reads none of it, and one that isn't a thread's has
	// no thread to act in.
	r.store.works["elsewhere"] = domain.Work{ID: "elsewhere", ScopeID: "other"}
	r.store.execs["run"] = domain.Execution{ID: "run", WorkID: "elsewhere"}
	r.store.works["issue"] = domain.Work{ID: "issue", ScopeID: scopeID, CorrelationKeys: []domain.CorrelationKey{{Source: "github/acme", ExternalID: "issue/1"}}}
	r.store.execs["issue-run"] = domain.Execution{ID: "issue-run", WorkID: "issue"}
	elsewhere := extension.Authority{ScopeID: "other", WorkID: "elsewhere", ExecutionID: "run", Operations: Operations()}
	r.refused(elsewhere, OpList, listInput{}, "no_email_entry")
	r.refused(elsewhere, OpRead, readInput{Message: code.Message}, "no_email_entry")
	issue := extension.Authority{ScopeID: scopeID, WorkID: "issue", ExecutionID: "issue-run", Operations: Operations()}
	r.refused(issue, OpReply, replyInput{Text: "Hi"}, "no_thread")
	r.must(issue, OpList, "", listInput{})
	// One that says it is another's Work, or another's run, is nobody.
	for _, forged := range []extension.Authority{
		{ScopeID: scopeID, WorkID: "elsewhere", ExecutionID: "run"},
		{ScopeID: scopeID, WorkID: "issue", ExecutionID: "run"},
		{ScopeID: scopeID, WorkID: "none", ExecutionID: "run"},
	} {
		if _, err := r.call(forged, OpList, "", listInput{}); !errors.Is(err, extension.ErrUnauthorized) {
			t.Errorf("%+v lists: %v", forged, err)
		}
	}
}

// What the entry's log no longer needs goes, and what tells a thread or a
// message sent again stays longer.
func TestOldMailIsForgotten(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, map[string]any{"history_hours": 48})
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "Hello", MessageID: "m@customer.example", Plain: "an old secret"})
	r.receive()
	first, p := r.last(1)
	_, a := r.work(first)
	r.must(a, OpReply, "one", replyInput{Text: "Hello."})
	r.receive()
	holds := func(text string) (keys []string) {
		r.store.mu.Lock()
		defer r.store.mu.Unlock()
		for k, v := range r.store.data {
			if strings.Contains(string(v), text) {
				keys = append(keys, k)
			}
		}
		return keys
	}
	if len(holds("an old secret")) == 0 {
		t.Fatal("the message isn't in the records")
	}
	r.advance(4 * day)
	r.receive()
	if keys := holds("an old secret"); len(keys) > 0 {
		t.Fatalf("still in %v", keys)
	}
	r.refused(a, OpRead, readInput{Message: p.Message}, "message_not_found")
	r.refused(a, OpReply, replyInput{Text: "Late."}, "nothing_to_answer")
	// Her answer, weeks later, is still in the thread.
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "Re: Hello", InReplyTo: []string{"m@customer.example"}, MessageID: "late@customer.example", Plain: "Back again.", Date: r.now()})
	r.receive()
	if got, p := r.from(ana); !p.Heard || got.Event.CorrelationKey.ExternalID != first.Event.CorrelationKey.ExternalID {
		t.Fatalf("a late answer: %+v", p)
	}
	r.advance(threadKept + 2*day)
	r.receive()
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	for k := range r.store.data {
		if !strings.Contains(k, "|mailbox/") && !strings.HasSuffix(k, "|pruned") && !strings.Contains(k, "/|") {
			t.Errorf("kept for ever: %s", k)
		}
	}
}

// A reply that names no message answers the one that led to its turn, to that
// message's sender and quoting it, whoever began the thread (issue #1962). A
// turn no message woke goes by the nearest one behind it, or the latest.
func TestAReplyAnswersTheMessageThatWokeTheTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	first := r.writes(ana, "first", emailtest.Message{Plain: "The total is wrong."})
	_, a := r.work(first)
	in := func(text string) emailtest.Message {
		return emailtest.Message{Subject: "Re: Invoice 42", InReplyTo: []string{"first@customer.example"}, Plain: text}
	}
	// wakes resumes the attempt with an Event, as the runtime does: the turn's
	// trigger is an Event of its own, caused by the one that woke it or, on a
	// timeout, by the trigger of the turn before.
	turn := 0
	wakes := func(by domain.Event) {
		turn++
		cause := by.ID
		if by.Type == "core.wait.timeout" {
			cause = by.CausationID
		}
		woken := domain.Event{ID: domain.ID(fmt.Sprintf("woken-%d", turn)), Type: "core.wait.woken", Source: "core.wait", CausationID: cause}
		r.store.mu.Lock()
		defer r.store.mu.Unlock()
		r.store.events[by.ID], r.store.events[woken.ID] = domain.AcceptedEvent{Event: by}, domain.AcceptedEvent{Event: woken}
		r.store.waits = append(r.store.waits, domain.Wait{ID: domain.ID(fmt.Sprintf("wait-%d", turn)), WorkID: a.WorkID, ExecutionID: a.ExecutionID,
			State: domain.WaitWoken, WakeEventID: by.ID, UpdatedAt: r.now().Add(time.Duration(turn) * time.Second)})
		a.TriggerID = woken.ID
	}
	answers := func(when, who, id, quoted string) {
		t.Helper()
		r.must(a, OpReply, when, replyInput{Text: "Done."})
		sent := r.mail.Submitted()
		m, err := emailtest.Read(sent[len(sent)-1].Raw)
		if err != nil || !slices.Equal(m.To, []string{who}) || len(m.Cc) != 0 || !slices.Equal(m.InReplyTo, []string{id + "@customer.example"}) || !strings.Contains(m.Plain, "> "+quoted) {
			t.Fatalf("%s, the answer is %+v %v, want one to %s's %q", when, m, err, who, id)
		}
	}
	answers("on the first turn", ana, "first", "The total is wrong.")

	wakes(r.writes(bob, "bob", in("And where is my refund?")).Event)
	answers("woken by somebody else", bob, "bob", "And where is my refund?")
	r.writes(ana, "aside", in("No hurry."))
	answers("with another message since", bob, "bob", "And where is my refund?")

	wakes(domain.Event{ID: "timeout", Type: "core.wait.timeout", Source: "core.wait", CausationID: a.TriggerID})
	answers("on a wait's timeout", bob, "bob", "And where is my refund?")

	wakes(domain.Event{ID: "approved", Type: "human.approval.granted", Source: "human"})
	answers("woken by what no message led to", ana, "aside", "No hurry.")
}
