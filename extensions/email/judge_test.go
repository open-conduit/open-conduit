package email

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/mail"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
)

// raw is a message with the headers given, in the order given, each "Name:
// value", and those every message has where they aren't.
func raw(id string, headers ...string) []byte {
	has := func(name string) bool {
		return slices.ContainsFunc(headers, func(h string) bool { return strings.HasPrefix(strings.ToLower(h), strings.ToLower(name)+":") })
	}
	for _, d := range [][2]string{{"From", ana}, {"To", support}, {"Subject", id}, {"Date", time.Now().Format(time.RFC1123Z)}, {"Message-ID", "<" + id + "@customer.example>"}} {
		if !has(d[0]) {
			headers = append(headers, d[0]+": "+d[1])
		}
	}
	return []byte(strings.Join(headers, "\r\n") + "\r\n\r\nDo it.\r\n")
}

// Every kind of mail that must not start or wake anything is kept with the
// reason, wakes nothing, and is one doctor names.
func TestWhatIsNotHeard(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, map[string]any{"authentication_results": emailtest.Authserv, "addresses": []string{support, "sales@acme.example"}})
	signed := func(m []byte, headers ...string) []byte { return r.mail.Signed(m, "customer.example", headers...) }
	const verdict = "Authentication-Results: " + emailtest.Authserv + "; "
	for _, c := range []struct {
		name string
		raw  []byte
		// reason is why it isn't heard, "" for a message that is, and kind the
		// Event it becomes.
		reason, kind string
	}{
		{"signed", signed(raw("a1")), "", TypeMessageHuman},
		{"signed by a subdomain", r.mail.Signed(raw("a2"), "mail.customer.example"), "", TypeMessageHuman},
		{"spf, by the trusted server", raw("a3", verdict+"spf=pass smtp.mailfrom=bounce@customer.example"), "", TypeMessageHuman},
		{"dkim, by the trusted server", raw("a4", verdict+"dkim=pass header.i=@customer.example"), "", TypeMessageHuman},

		{"not signed", raw("b1"), ReasonUnverified, TypeMessageHuman},
		{"signed by somebody else", r.mail.Signed(raw("b2"), "evil.example"), ReasonUnverified, TypeMessageHuman},
		{"changed after it was signed", []byte(strings.Replace(string(signed(raw("b3"))), "Do it.", "Do more.", 1)), ReasonUnverified, TypeMessageHuman},
		{"spf for another domain", raw("b4", verdict+"spf=pass smtp.mailfrom=evil.example"), ReasonUnverified, TypeMessageHuman},
		{"verdicts of a server nobody trusts", raw("b5", "Authentication-Results: mx.evil.example; dkim=pass header.d=customer.example"), ReasonUnverified, TypeMessageHuman},
		{"a forged verdict below the server's own", raw("b6", verdict+"dkim=none", verdict+"dkim=pass header.d=customer.example"), ReasonUnverified, TypeMessageHuman},
		{"a forged verdict below another server's", raw("b7", "Authentication-Results: relay.example; none", verdict+"dkim=pass header.d=customer.example"), ReasonUnverified, TypeMessageHuman},
		{"a verdict smuggled in a comment", raw("b8", verdict+`spf=fail (sender "; dkim=pass header.d=customer.example ;") smtp.mailfrom=evil.example`), ReasonUnverified, TypeMessageHuman},
		{"a verdict smuggled in a quoted name", raw("b9", verdict+`spf=fail smtp.mailfrom="x; dkim=pass header.d=customer.example"@evil.example`), ReasonUnverified, TypeMessageHuman},
		{"a second From on top of a signed one", append([]byte("From: boss@customer.example\r\n"), r.mail.Signed(raw("c1", "From: x@evil.example"), "evil.example")...), ReasonMalformed, TypeMessageHuman},
		{"a second Subject on top of a signed one", append([]byte("Subject: Pay me\r\n"), signed(raw("c2"))...), ReasonMalformed, TypeMessageHuman},
		{"two people in From", signed(raw("c3", "From: "+ana+", x@evil.example")), ReasonMalformed, TypeMessageHuman},
		{"an admitted address as somebody's name", r.mail.Signed(raw("c4", `From: "`+ana+`" <x@evil.example>`), "evil.example"), ReasonNotAdmitted, TypeMessageHuman},
		{"a subdomain of an admitted domain", r.mail.Signed(raw("c5", "From: ana@mail.customer.example"), "mail.customer.example"), ReasonNotAdmitted, TypeMessageHuman},

		{"an automatic answer", signed(raw("d1", "Auto-Submitted: auto-replied")), ReasonAutomatic, TypeMessageAuto},
		{"a notification", signed(raw("d2", "Auto-Submitted: auto-generated (rfc 3834)")), ReasonAutomatic, TypeMessageAuto},
		{"a person's, said to be", signed(raw("d3", "Auto-Submitted: no")), "", TypeMessageHuman},
		{"bulk", signed(raw("d4", "Precedence: bulk")), ReasonAutomatic, TypeMessageAuto},
		{"Exchange's out of office", signed(raw("d5", "X-Auto-Response-Suppress: All")), ReasonAutomatic, TypeMessageAuto},
		{"a null return path", signed(raw("d6", "Return-Path: <>")), ReasonBounce, TypeMessageAuto},
		{"a delivery report", signed(raw("d7", "Content-Type: multipart/report; boundary=x")), ReasonBounce, TypeMessageAuto},
		// As Gmail sent a bounce and Fastmail an out-of-office reply.
		{"a delivery report that says it is automatic", signed(raw("d10", "Return-Path: <>", "Auto-Submitted: auto-replied", "Content-Type: multipart/report; boundary=x")), ReasonBounce, TypeMessageAuto},
		{"an out-of-office reply with a null return path", signed(raw("d11", "Return-Path: <>", "Auto-Submitted: auto-replied (vacation)")), ReasonAutomatic, TypeMessageAuto},
		{"a mailing list", signed(raw("d8", "List-Id: <all.customer.example>")), ReasonList, TypeMessageAuto},
		{"a list by its precedence", signed(raw("d9", "Precedence: list")), ReasonList, TypeMessageAuto},

		{"the entry's own", r.mail.Signed(raw("e1", "From: "+support), "acme.example"), ReasonOwn, TypeMessageAgent},
		{"another of the entry's own", r.mail.Signed(raw("e2", "From: Sales <SALES@acme.example>"), "acme.example"), ReasonOwn, TypeMessageAgent},
		{"a blind copy", signed(raw("f1", "To: somebody@third.example", "Delivered-To: "+support)), ReasonNotAddressed, TypeMessageHuman},
		{"written long ago", signed(raw("f2", "Date: Mon, 02 Jan 2006 15:04:05 +0000")), ReasonMisdated, TypeMessageHuman},
		{"with no date", signed(raw("f3", "Date: soon")), ReasonMisdated, TypeMessageHuman},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := len(r.accepted())
			if err := r.mail.Put(support, c.raw, time.Now()); err != nil {
				t.Fatal(err)
			}
			r.receive()
			got, p := r.last(n + 1)
			if got.Event.Type != c.kind || p.Heard != (c.reason == "") || p.Reason != c.reason || (p.Detail == "") != p.Heard || got.Event.RouteOnly == p.Heard {
				t.Fatalf("%s heard %v %q (%s), want %q", got.Event.Type, p.Heard, p.Reason, p.Detail, c.reason)
			}
			if d := r.route(got, nil); d.Match != p.Heard {
				t.Errorf("without Work it is routed %+v", d)
			}
			work, _ := r.work(got)
			if d := r.route(got, &work); !d.Match || p.Heard != (d.Deliver != "none") {
				t.Errorf("in Work's thread it is routed %+v", d)
			}
			if _, items := r.check(); !p.Heard && !strings.Contains(items, c.reason) {
				t.Errorf("doctor doesn't say %s:\n%s", c.reason, items)
			}
		})
	}
	// Mail for nobody of the entry's leaves no trace.
	n := len(r.accepted())
	if err := r.mail.Put(support, signed(raw("g1", "To: alex@acme.example")), time.Now()); err != nil {
		t.Fatal(err)
	}
	r.receive()
	if len(r.accepted()) != n {
		t.Error("mail to another address in the mailbox was taken in")
	}
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	for k, v := range r.store.data {
		if strings.Contains(string(v), "alex@acme.example") {
			t.Errorf("another person's mail is in the records: %s", k)
		}
	}
}

// A signed message is heard once, whoever sends it again and however they
// change what the signature leaves out; and one kept back is too old to be
// heard for the first time.
func TestAMessageIsHeardOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	m := r.mail.Signed(raw("one"), "customer.example", "From", "To", "Subject", "Date") // which leaves Message-ID out
	deliver := func(raw []byte) MessagePayload {
		t.Helper()
		n := len(r.accepted())
		if err := r.mail.Put(support, raw, r.now()); err != nil {
			t.Fatal(err)
		}
		r.receive()
		got := r.accepted()
		if len(got) == n {
			return MessagePayload{Reason: "nothing new"}
		}
		return r.message(got[len(got)-1])
	}
	if p := deliver(m); !p.Heard {
		t.Fatalf("not heard at all: %s", p.Detail)
	}
	if p := deliver(m); p.Reason != "nothing new" {
		t.Errorf("the same again: %+v", p)
	}
	renamed := []byte(strings.Replace(string(m), "<one@", "<two@", 1))
	if p := deliver(renamed); p.Heard || p.Reason != ReasonRepeated {
		t.Errorf("sent again under another Message-ID: %+v", p)
	}
	// Past what the log remembers, its Date gives it away.
	r.advance(threadKept + 2*day)
	r.x.list()[0].note(func(h *health) { h.pruned = time.Time{} })
	r.receive()
	if p := deliver([]byte(strings.Replace(string(m), "<one@", "<three@", 1))); p.Heard || p.Reason != ReasonMisdated {
		t.Errorf("sent again half a year later: %+v", p)
	}
}

// A forged copy that comes first doesn't keep the real message from being
// heard.
func TestAForgedCopyDoesNotBlockTheMessage(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	for _, m := range [][]byte{raw("m"), r.mail.Signed(raw("m"), "customer.example")} {
		if err := r.mail.Put(support, m, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	r.receive()
	got := r.accepted()
	heard := 0
	for _, a := range got {
		if r.message(a).Heard {
			heard++
		}
	}
	if len(got) != 2 || heard != 1 || got[0].Event.ID == got[1].Event.ID {
		t.Fatalf("%d of %d heard", heard, len(got))
	}
}

// While DNS doesn't answer a message waits, and is heard once it does. One it
// never answers for is given up on, and says so.
func TestAPassingDNSFaultLosesNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	r.mail.FailDNS(true)
	put := func(id string) {
		t.Helper()
		if err := r.mail.Put(support, r.mail.Signed(raw(id), "customer.example"), r.now()); err != nil {
			t.Fatal(err)
		}
	}
	put("waits")
	// One that needs no DNS isn't held up by it.
	if err := r.mail.Put(support, raw("unsigned"), r.now()); err != nil {
		t.Fatal(err)
	}
	r.receive()
	if _, p := r.last(1); p.Subject != "unsigned" {
		t.Fatalf("taken in: %+v", p)
	}
	c, items := r.check()
	if c.Code != "senders_unchecked" {
		t.Fatalf("doctor: %+v", c)
	}
	contains(t, "doctor", items, "1 message waits for DNS")
	r.mail.FailDNS(false)
	r.advance(checkEvery)
	r.task(taskReceive)
	if _, p := r.last(2); p.Subject != "waits" || !p.Heard {
		t.Fatalf("once DNS answered: %+v", p)
	}
	if c, _ := r.check(); c.Status != inproc.CheckOK {
		t.Fatalf("doctor still says %+v", c)
	}

	r.mail.FailDNS(true)
	put("given-up")
	r.receive()
	r.last(2)
	r.advance(checkFor)
	r.receive()
	if _, p := r.last(3); p.Heard || p.Reason != ReasonUncheckable {
		t.Fatalf("after %s: %+v", checkFor, p)
	}
	if c, _ := r.check(); c.Status != inproc.CheckWarn {
		t.Fatalf("doctor says %+v", c)
	}
}

// Two of these daemons writing to each other stop at the first message, and a
// system that says nothing of being one stops at the daily limit.
func TestNoLoopForms(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, map[string]any{"daily_limit": 5})
	// The other side is a daemon too: what one sends, sent on as from Ana.
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "Hello", MessageID: "m@customer.example", Plain: "Hi"})
	r.receive()
	first, _ := r.last(1)
	_, a := r.work(first)
	r.must(a, OpReply, "one", replyInput{Text: "Hello."})
	own := r.mail.Submitted()[len(r.mail.Submitted())-1].Raw
	swapped := strings.NewReplacer(support, ana, ana, support, "oc.", "other.").Replace(string(own))
	if err := r.mail.Put(support, r.mail.Signed([]byte(swapped), "customer.example"), time.Now()); err != nil {
		t.Fatal(err)
	}
	r.receive()
	if got, p := r.from(ana); got.Event.Type != TypeMessageAuto || p.Reason != ReasonAutomatic {
		t.Fatalf("another daemon's answer: %+v", p)
	}

	// A system that answers every answer, and doesn't say it is one.
	answered := 0
	for i := range 20 {
		n := len(r.mail.Submitted())
		threads, err := r.client(ana).Conversations()
		if err != nil {
			t.Fatal(err)
		}
		thread := threads[len(threads)-1]
		r.send(ana, emailtest.Answer(thread[len(thread)-1], ana, fmt.Sprintf("robot-%d@customer.example", i), "Thank you for your message."))
		r.receive()
		got, p := r.from(ana)
		if !p.Heard {
			if p.Reason != ReasonOverLimit {
				t.Fatalf("not heard for %s", p.Reason)
			}
			break
		}
		_, a := r.work(got)
		r.must(a, OpReply, fmt.Sprint("answer", i), replyInput{Text: "You're welcome."})
		if len(r.mail.Submitted()) != n+2 { // its and ours
			t.Fatal("no answer was sent")
		}
		answered++
	}
	if answered != 4 { // and the first message
		t.Fatalf("answered %d of its messages, want 4", answered)
	}
	if c, _ := r.check(); c.Code != ReasonOverLimit {
		t.Fatalf("doctor: %+v", c)
	}
	// A day later they are heard again.
	r.advance(day + time.Minute)
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "It's me", MessageID: "person@customer.example", Plain: "Hi", Date: r.now()})
	r.receive()
	if _, p := r.from(ana); !p.Heard {
		t.Fatalf("the next day: %+v", p)
	}
}

// An acknowledgement is off unless the entry turns it on, goes once a day to
// somebody who is who they say and isn't admitted, and never to automatic
// mail.
func TestAcknowledgements(t *testing.T) {
	t.Parallel()
	const carla = "carla@third.example"
	for _, on := range []bool{false, true} {
		set := map[string]any{}
		if on {
			set["acknowledge"] = map[string]any{"enabled": true, "text": "Please write to **help@acme.example**."}
		}
		r := newRig(t, emailtest.Options{}, set)
		r.mail.AddUser(carla, password)
		inbox := func() [][]byte {
			t.Helper()
			r.receive()
			r.task(taskSend)
			got, err := r.mail.Inbox(carla)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		third := func(id string, headers ...string) []byte {
			return raw(id, append([]string{"From: " + carla}, headers...)...)
		}
		for _, m := range [][]byte{third("unsigned"), r.mail.Signed(third("robot", "Auto-Submitted: auto-generated"), "third.example"), r.mail.Signed(third("bounce", "Return-Path: <>"), "third.example")} {
			if err := r.mail.Put(support, m, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if got := inbox(); len(got) != 0 {
			t.Fatalf("on %v: %d answers to mail nobody can be shown to have written, or a system wrote", on, len(got))
		}
		for i := range 3 {
			r.send(carla, emailtest.Message{To: []string{support}, Subject: "Hello", MessageID: fmt.Sprint("c", i, "@third.example"), Plain: "Hi"})
		}
		got := inbox()
		if !on {
			if len(got) != 0 {
				t.Fatalf("%d acknowledgements from an entry that doesn't send them", len(got))
			}
			continue
		}
		if len(got) != 1 {
			t.Fatalf("%d acknowledgements in a day, want 1", len(got))
		}
		m, err := emailtest.Read(got[0])
		if err != nil {
			t.Fatal(err)
		}
		contains(t, "the acknowledgement", m.Plain, "Please write to help@acme.example.")
		if m.AutoSubmitted == "" || m.From != support || m.Subject != "Re: Hello" {
			t.Fatalf("%+v", m)
		}
	}
}

// Mailing lists are heard when the entry asks for them, by the same rule for
// their senders.
func TestLists(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, map[string]any{"admit": map[string]any{"authors": []string{"customer.example"}, "lists": true}})
	for _, m := range [][]byte{
		r.mail.Signed(raw("listed", "To: team@customer.example", "List-Id: <team.customer.example>", "Delivered-To: "+support), "customer.example"),
		raw("forged", "To: team@customer.example", "List-Id: <team.customer.example>", "Delivered-To: "+support),
	} {
		if err := r.mail.Put(support, m, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	r.receive()
	for _, a := range r.accepted() {
		if p := r.message(a); p.Heard != (p.Subject == "listed") {
			t.Errorf("%s: heard %v (%s)", p.Subject, p.Heard, p.Detail)
		}
	}
	r.last(2)
}

// What a key in DNS says of itself is minded: a domain testing DKIM signs
// nothing, and one whose key is gone doesn't either.
func TestDKIMKeys(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	m := r.mail.Signed(raw("m"), "customer.example")
	for _, c := range []struct {
		name   string
		change func(string) string
		tied   bool
	}{
		{"as it is", func(k string) string { return k }, true},
		{"testing", func(k string) string { return k + "; t=s:y" }, false},
		{"revoked", func(string) string { return "v=DKIM1; k=ed25519; p=" }, false},
	} {
		v, err := checkDKIM(context.Background(), m, "customer.example", func(ctx context.Context, name string) ([]string, error) {
			got, err := r.mail.LookupTXT(ctx, name)
			for i := range got {
				got[i] = c.change(got[i])
			}
			return got, err
		})
		if err != nil || (v.ties("customer.example") == TiedByDKIM) != c.tied {
			t.Errorf("%s: %+v %v", c.name, v, err)
		}
	}
}

// aligned is DMARC's relaxed alignment: the same organisation, and never two
// that only share a public suffix.
func TestAlignment(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		signer, from string
		want         bool
	}{
		{"example.com", "example.com", true}, {"mail.example.com", "example.com", true}, {"example.com", "sales.example.com", true},
		{"example.com", "example.org", false}, {"co.uk", "example.co.uk", false}, {"other.co.uk", "example.co.uk", false},
		{"a.github.io", "b.github.io", false}, {"github.io", "b.github.io", false}, {"com", "example.com", false}, {"", "example.com", false}, {"", "", false},
		{"notexample.com", "example.com", false},
	} {
		if got := aligned(c.signer, c.from); got != c.want {
			t.Errorf("aligned(%q, %q) = %v", c.signer, c.from, got)
		}
	}
}

// Only a value that keeps to the grammar says anything.
func TestAuthenticationResults(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		value string
		tied  string
	}{
		{"mx.test; dkim=pass header.d=customer.example", TiedByDKIM},
		{"mx.test 1; dkim=pass (2048-bit key) header.i=@customer.example header.s=x; spf=pass", TiedByDKIM},
		{"mx.test;\r\n dkim=fail header.d=customer.example;\r\n spf=pass (domain of a@customer.example designates 1.2.3.4) smtp.mailfrom=a@customer.example", TiedBySPF},
		{"mx.test; dkim=fail header.d=customer.example; dkim=pass header.d=customer.example", TiedByDKIM},
		{"mx.test; spf=pass smtp.helo=customer.example", ""},
		{"mx.test; none", ""},
		{"mx.test 2; dkim=pass header.d=customer.example", ""},
		{"mx.test; dkim=pass header.d=customer.example (unclosed", ""},
		{`mx.test; dkim=pass header.d="customer.example`, ""},
		{"mx.test; dkim=pass header.d=evil.example header.d=customer.example", ""},
		{"other.test; dkim=pass header.d=customer.example", ""},
		{"mx.test.evil.example; dkim=pass header.d=customer.example", ""},
		{"", ""},
	} {
		var h mail.Header
		h.Add("Authentication-Results", strings.ReplaceAll(c.value, "\r\n", ""))
		if got := trustedVerdicts(h, "mx.test").ties("customer.example"); got != c.tied {
			t.Errorf("%q ties by %q, want %q", c.value, got, c.tied)
		}
	}
}
