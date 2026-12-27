package email

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
	"github.com/open-conduit/open-conduit/protocol"
)

const hook = "/" + Type + "/" + scopeID + "/support"

// onPlatform is a rig whose entry is on a hosted platform, and the daemon's
// webhook listener.
func onPlatform(t *testing.T, set map[string]any) (*rig, *emailtest.Platform, string) {
	t.Helper()
	mail, err := emailtest.Start(emailtest.Options{Security: SecurityTLS}) // for its DNS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mail.Close)
	r := &rig{}
	p := emailtest.StartPlatform("test-signing-secret", func() time.Time { return r.now() })
	t.Cleanup(p.Close)
	conn := protocol.ConnectionEntry{ID: "mail", Type: Type, Config: json.RawMessage(`{"platform":{"url":"` + p.URL + `"}}`), Secrets: []string{SecretSigning}}
	r = startRig(t, mail, conn, set)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if h := r.x.Webhook(strings.TrimPrefix(req.URL.Path, "/"+Type+"/")); h != nil {
			h.ServeHTTP(w, req)
			return
		}
		http.NotFound(w, req)
	}))
	t.Cleanup(daemon.Close)
	return r, p, daemon.URL
}

// The same conversation on a platform: it hands each message over with the
// checks it made, and sends the answers itself.
func TestConversationOnAPlatform(t *testing.T) {
	t.Parallel()
	r, p, daemon := onPlatform(t, nil)
	m := emailtest.Mail{ID: "in-1", RcptTo: support, MailFrom: ana, DKIM: "customer.example", Raw: raw("first")}
	status, out, err := p.HandOver(daemon, hook, m)
	if err != nil || status != http.StatusAccepted || out["heard"] != true || out["message"] == "" {
		t.Fatalf("%d %v %v", status, out, err)
	}
	first, msg := r.last(1)
	if d := r.route(first, nil); !d.Match || d.Kind != WorkKind || !msg.First {
		t.Fatalf("it starts %+v", d)
	}
	// It is handed over again until the daemon says it has it, and is one
	// message.
	if status, again, _ := p.HandOver(daemon, hook, m); status != http.StatusAccepted || fmt.Sprint(again) != fmt.Sprint(out) {
		t.Fatalf("the second time: %d %v, the first %v", status, again, out)
	}
	r.last(1)
	r.task(taskReceive) // and nothing of it is left to deliver
	r.last(1)

	_, a := r.work(first)
	// The platform's own service gives the message another ID, and her answer
	// names that one.
	p.Answer(func(emailtest.Sent) (int, string, bool) {
		return 200, `{"message_id":"<renamed@mail.platform.example>"}`, false
	})
	if out := r.must(a, OpReply, "one", replyInput{Text: "Hello."}); out["state"] != stateSent {
		t.Fatalf("the reply: %v", out)
	}
	sent := p.Sent()
	if len(sent) != 1 || sent[0].From != support || !slices.Equal(sent[0].To, []string{ana}) {
		t.Fatalf("sent %+v", sent)
	}
	got, err := emailtest.Read(sent[0].Message)
	if err != nil || got.Subject != "Re: first" || !slices.Equal(got.InReplyTo, []string{"first@customer.example"}) || got.AutoSubmitted == "" {
		t.Fatalf("%+v %v", got, err)
	}
	if status, out, _ := p.HandOver(daemon, hook, emailtest.Mail{ID: "in-2", RcptTo: support, MailFrom: ana, SPF: "customer.example",
		Raw: raw("second", "Subject: another client's subject", "In-Reply-To: <renamed@mail.platform.example>")}); status != http.StatusAccepted || out["heard"] != true {
		t.Fatalf("her answer: %d %v", status, out)
	}
	if got, _ := r.from(ana); got.Event.CorrelationKey.ExternalID != first.Event.CorrelationKey.ExternalID {
		t.Fatal("her answer is in another thread")
	}
}

// The platform's checks are the only ones, and the same rules hold.
func TestTheRulesHoldOnAPlatform(t *testing.T) {
	t.Parallel()
	r, p, daemon := onPlatform(t, map[string]any{"addresses": []string{support, "help@old-brand.example"}})
	signed := r.mail.Signed(raw("self-signed"), "customer.example")
	for i, c := range []struct {
		name   string
		m      emailtest.Mail
		reason string
	}{
		{"no check passed", emailtest.Mail{Raw: raw("p1")}, ReasonUnverified},
		{"a good signature the platform doesn't vouch for", emailtest.Mail{Raw: signed}, ReasonUnverified},
		{"checks of another domain", emailtest.Mail{SPF: "evil.example", DKIM: "evil.example", Raw: raw("p2")}, ReasonUnverified},
		{"a forged Authentication-Results", emailtest.Mail{Raw: raw("p3", "Authentication-Results: mx.platform.example; dkim=pass header.d=customer.example")}, ReasonUnverified},
		{"an automatic answer", emailtest.Mail{DKIM: "customer.example", Raw: raw("p4", "Auto-Submitted: auto-replied")}, ReasonAutomatic},
		{"a bounce, by its envelope", emailtest.Mail{MailFrom: "-", DKIM: "customer.example", Raw: raw("p5")}, ReasonBounce},
		{"an out-of-office reply, whose envelope is a bounce's", emailtest.Mail{MailFrom: "-", DKIM: "customer.example", Raw: raw("p9", "Auto-Submitted: auto-replied (vacation)")}, ReasonAutomatic},
		{"the entry's own", emailtest.Mail{DKIM: "acme.example", Raw: raw("p6", "From: "+support)}, ReasonOwn},
		{"a blind copy", emailtest.Mail{DKIM: "customer.example", Raw: raw("p7", "To: somebody@third.example")}, ReasonNotAddressed},
		{"to an address forwarded to it", emailtest.Mail{DKIM: "customer.example", Raw: raw("p8", "To: help@old-brand.example")}, ""},
	} {
		c.m.ID, c.m.RcptTo = fmt.Sprint("m", i), support
		switch c.m.MailFrom {
		case "":
			c.m.MailFrom = "x@customer.example"
		case "-":
			c.m.MailFrom = ""
		}
		status, out, err := p.HandOver(daemon, hook, c.m)
		if err != nil || status != http.StatusAccepted || (out["heard"] == true) != (c.reason == "") || c.reason != "" && out["reason"] != c.reason {
			t.Errorf("%s: %d %v %v, want %q", c.name, status, out, err, c.reason)
		}
	}
	// An answer to a forwarded address comes from the one the platform took
	// the message at, which it can send as.
	got, _ := r.from(ana)
	_, a := r.work(got)
	r.must(a, OpReply, "one", replyInput{Text: "Hello."})
	if s := p.Sent(); len(s) != 1 || s[0].From != support {
		t.Fatalf("sent %+v", s)
	}
}

// Only a request the platform signed lately is taken in, and nothing is kept
// of one that isn't, or that isn't for the entry.
func TestWhatADaemonRefusesOfAPlatform(t *testing.T) {
	t.Parallel()
	r, p, daemon := onPlatform(t, nil)
	body := func(change func(map[string]any)) []byte {
		m := map[string]any{"id": "x", "rcpt_to": support, "mail_from": ana, "message": raw("m"), "dkim": []any{map[string]any{"result": "pass", "domain": "customer.example"}}}
		change(m)
		b, _ := json.Marshal(m)
		return b
	}
	same := func(map[string]any) {}
	for name, c := range map[string]struct {
		body   []byte
		path   string
		status int
	}{
		"not for the entry":           {body(func(m map[string]any) { m["rcpt_to"] = "alex@acme.example" }), hook, http.StatusMisdirectedRequest},
		"no message":                  {body(func(m map[string]any) { delete(m, "message") }), hook, http.StatusBadRequest},
		"an ID with a path in it":     {body(func(m map[string]any) { m["id"] = "../x" }), hook, http.StatusBadRequest},
		"a field nobody knows":        {body(func(m map[string]any) { m["verified"] = true }), hook, http.StatusBadRequest},
		"not JSON":                    {[]byte("hello"), hook, http.StatusBadRequest},
		"over the limit":              {make([]byte, MaxHandover+1), hook, http.StatusRequestEntityTooLarge},
		"an entry that doesn't exist": {body(same), "/email/desk/nobody", http.StatusNotFound},
	} {
		if status, _, err := p.Post(daemon, c.path, c.body); err != nil || status != c.status {
			t.Errorf("%s: %d %v, want %d", name, status, err, c.status)
		}
	}
	good := body(same)
	stranger := emailtest.StartPlatform("another-secret", r.now)
	defer stranger.Close()
	late := emailtest.StartPlatform("test-signing-secret", func() time.Time { return r.now().Add(-6 * time.Minute) })
	defer late.Close()
	for name, from := range map[string]*emailtest.Platform{"signed with another secret": stranger, "signed too long ago": late} {
		if status, _, err := from.Post(daemon, hook, good); err != nil || status != http.StatusUnauthorized {
			t.Errorf("%s: %d %v", name, status, err)
		}
	}
	if res, err := http.Post(daemon+hook, "application/json", strings.NewReader(string(good))); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("not signed: %v %v", res, err)
	}
	if got := r.accepted(); len(got) != 0 {
		t.Fatalf("taken in: %+v", got)
	}
	// While the host can't keep it, the platform is told to come back.
	r.refuse = errors.New("no disk")
	if status, _, _ := p.Post(daemon, hook, good); status != http.StatusServiceUnavailable {
		t.Errorf("while the host is down: %d", status)
	}
	r.refuse = nil
	if status, out, _ := p.Post(daemon, hook, good); status != http.StatusAccepted || out["heard"] != true {
		t.Errorf("once it is back: %d %v", status, out)
	}
}

// Files are read from the platform again, and doctor tells whether it takes the
// daemon's requests.
func TestReadingAFileFromAPlatform(t *testing.T) {
	t.Parallel()
	r, p, daemon := onPlatform(t, nil)
	if status, out, err := p.HandOver(daemon, hook, emailtest.Mail{ID: "f", RcptTo: support, MailFrom: ana, DKIM: "customer.example", Raw: withFile("f", ana, "a.pdf", "content")}); err != nil || status != http.StatusAccepted {
		t.Fatal(status, out, err)
	}
	first, m := r.last(1)
	_, a := r.work(first)
	out := r.must(a, OpFile, "", fileInput{Message: m.Message, FileID: "1"})
	if got, _ := base64.StdEncoding.DecodeString(fmt.Sprint(out["base64"])); string(got) != "content" {
		t.Fatalf("read %v", out)
	}
	auth := func() inproc.CheckResult { return r.x.Checks()[1].Run(t.Context(), protocol.CheckConfig{}) }
	if c := auth(); c.Status != inproc.CheckOK {
		t.Fatalf("doctor: %+v", c)
	}
	r.secret[SecretSigning] = "a-new-one"
	if c := auth(); c.Status != inproc.CheckFail || c.Code != codePlatform {
		t.Fatalf("doctor with the wrong secret: %+v", c)
	}
	p.Close()
	r.refused(a, OpFile, fileInput{Message: m.Message, FileID: "1"}, "email_unavailable")
}

// The source keeps to the ingress contract: a delivery is one Event, the same
// each time.
func TestIngressContract(t *testing.T) {
	t.Parallel()
	r, _, _ := onPlatform(t, nil)
	body, _ := json.Marshal(Handover{ID: "x", RcptTo: support, MailFrom: ana, ReceivedAt: r.now(), Message: raw("m"), Verdicts: Verdicts{DKIM: []Verdict{{Result: "pass", Domain: "customer.example"}}}})
	s := r.x.Sources()[0]
	conformance.RunIngress(t, func() conformance.IngressFixture {
		return conformance.IngressFixture{Ingress: s.Ingress, Source: s.Source, OneShotType: TypeMessageHuman,
			Delivery: extension.Delivery{ID: "platform:x", ReceivedAt: r.now(), ContentType: contentMessage, Body: body}}
	})
}

// A platform knows a message by its ID, so an answer that was lost is asked for
// again and sent once.
func TestALostAnswerFromAPlatform(t *testing.T) {
	t.Parallel()
	r, p, daemon := onPlatform(t, nil)
	if _, _, err := p.HandOver(daemon, hook, emailtest.Mail{ID: "f", RcptTo: support, MailFrom: ana, DKIM: "customer.example", Raw: raw("f")}); err != nil {
		t.Fatal(err)
	}
	first, _ := r.last(1)
	_, a := r.work(first)
	lost := true
	p.Answer(func(emailtest.Sent) (int, string, bool) { return 200, "{}", lost })
	if out := r.must(a, OpReply, "one", replyInput{Text: "Hello."}); out["state"] == stateSent || len(p.Sent()) != 1 {
		t.Fatalf("the reply: %v, sent %d", out, len(p.Sent()))
	}
	lost = false
	r.advance(2 * time.Minute)
	r.task(taskSend)
	if out := r.must(a, OpReply, "one", replyInput{Text: "Hello."}); out["state"] != stateSent || len(p.Sent()) != 1 || p.Asked() < 2 {
		t.Fatalf("later: %v, sent %d of %d asked", out, len(p.Sent()), p.Asked())
	}
}

// Both transports keep to the contract for writes: what is refused is said and
// not tried again by itself, and nothing is sent twice.
func TestWriteContract(t *testing.T) {
	t.Parallel()
	const reason = "the message is too large"
	fixture := func(r *rig, answer func(conformance.WriteAnswer), made func() int) conformance.WriteFixture {
		first, _ := r.last(1)
		_, a := r.work(first)
		return conformance.WriteFixture{Reason: reason, Answer: answer, Made: made,
			Call: func() error {
				_, err := r.call(a, OpReply, "one", replyInput{Text: "Hello."})
				return err
			},
			Settle: func() error { r.advance(time.Hour); r.task(taskSend); return nil }}
	}
	t.Run("platform", func(t *testing.T) {
		conformance.RunWrites(t, func() conformance.WriteFixture {
			r, p, daemon := onPlatform(t, nil)
			if _, _, err := p.HandOver(daemon, hook, emailtest.Mail{ID: "f", RcptTo: support, MailFrom: ana, DKIM: "customer.example", Raw: raw("f")}); err != nil {
				t.Fatal(err)
			}
			return fixture(r, func(a conformance.WriteAnswer) {
				once := false
				p.Answer(func(emailtest.Sent) (int, string, bool) {
					switch {
					case once:
						return 200, "{}", false
					case a.Lost:
						once = true
						return 200, "{}", true
					}
					once = true
					return a.Status, `{"error":"` + reason + `"}`, false
				})
			}, func() int { return len(p.Sent()) })
		})
	})
	t.Run("smtp", func(t *testing.T) {
		conformance.RunWrites(t, func() conformance.WriteFixture {
			r := newRig(t, emailtest.Options{}, nil)
			r.send(ana, emailtest.Message{To: []string{support}, Subject: "Hello", MessageID: "m@customer.example", Plain: "Hi"})
			r.receive()
			before := len(r.mail.Submitted())
			return fixture(r, func(a conformance.WriteAnswer) { r.mail.AnswerNext(a.Status, reason, a.Lost) },
				func() int { return len(r.mail.Submitted()) - before })
		})
	})
}

// A daemon that stops between handing a message over and hearing the answer
// doesn't send it again: it may have gone.
func TestADaemonThatStopsWhileSending(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "Hello", MessageID: "m@customer.example", Plain: "Hi"})
	r.receive()
	first, _ := r.last(1)
	work, a := r.work(first)
	before := len(r.mail.Submitted())
	r.mail.AnswerNext(0, "", true)
	out := r.must(a, OpReply, "one", replyInput{Text: "Hello."})
	if out["state"] != stateUncertain || !strings.Contains(fmt.Sprint(out["note"]), "may or may not have been sent") {
		t.Fatalf("a lost answer: %v", out)
	}
	r.x.Stop()
	r.start()
	r.advance(time.Hour)
	r.task(taskSend)
	r.must(a, OpReply, "one", replyInput{Text: "Hello."})
	if n := len(r.mail.Submitted()) - before; n != 1 {
		t.Fatalf("sent %d times", n)
	}
	r.receive()
	got, _ := r.from(support)
	if d, ok := DescribeEvent(domain.Work{ID: work.ID}, got.Event); !ok || d.Speaker != extension.SpeakerWork || !strings.Contains(d.Summary, "may not have been sent") {
		t.Fatalf("the history says %+v", d)
	}
}

// A server that hangs holds back no other entry, and a pass ends in the time
// the host gives it.
func TestAHungServerHoldsBackNoOtherEntry(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, nil)
	hung, err := net.Listen("tcp", "127.0.0.1:0") // takes a connection and says nothing
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hung.Close() })
	host, port, _ := net.SplitHostPort(hung.Addr().String())
	good, _ := json.Marshal(r.entry)
	slow := protocol.ConnectionEntry{ID: "slow", Type: Type, Secrets: []string{SecretPassword},
		Config: json.RawMessage(`{"username":"a","imap":{"host":"` + host + `","port":` + port + `,"security":"none"},"smtp":{"host":"` + host + `","port":` + port + `,"security":"none"}}`)}
	r.x.Configure(t.Context(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{
		{ScopeID: scopeID, Type: Type, Name: "a-hung-one", Connection: &slow, Config: json.RawMessage(strings.Replace(string(good), "email/support", "email/hung", 1))},
		{ScopeID: scopeID, Type: Type, Name: "support", Connection: &r.conn, Config: good}}})
	r.send(ana, emailtest.Message{To: []string{support}, Subject: "Hello", MessageID: "m@customer.example", Plain: "Hi"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = r.x.receive(ctx) }()
	until(t, "the other entry's message is taken in", func() bool { return len(r.accepted()) == 1 })
	cancel()
	<-done
}
