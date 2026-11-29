package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// standingConfig is cfg with subscriptions set.
func standingConfig(t *testing.T, cfg json.RawMessage, subs ...Subscription) json.RawMessage {
	t.Helper()
	var c Config
	if err := json.Unmarshal(cfg, &c); err != nil {
		t.Fatal(err)
	}
	c.Subscriptions = subs
	out, _ := json.Marshal(c)
	if _, err := Parse(StdioType, out); err != nil && c.URL == "" {
		t.Fatal(err)
	}
	return out
}

// route runs the mcp-event route over an Event, with work as the key's
// owner (nil for none).
func route(t *testing.T, e domain.Event, work *domain.Work, config string) extension.RouteDecision {
	t.Helper()
	d, err := Route{}.Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: e}, Scope: domain.Scope{ID: "org"}, Work: work,
		Route: domain.Route{Config: domain.Payload{Data: json.RawMessage(config)}}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// standingPoll is a stdio entry with a standing subscription, configured
// and opened by the task's first pass.
type standingPoll struct {
	f   *eventFixture
	b   *Bridge
	h   *eventsHost
	clk *clock
	cfg json.RawMessage
}

func newStandingPoll(t *testing.T, subs ...Subscription) *standingPoll {
	t.Helper()
	s := &standingPoll{f: newEventFixture(t, serverEvents("poll")), clk: &clock{now: t0}, h: newEventsHost(t)}
	s.b = New(Options{Now: s.clk.Now})
	t.Cleanup(s.b.Close)
	s.cfg = standingConfig(t, s.f.stdio(t, emailEvent()), subs...)
	s.configure(t, s.cfg)
	return s
}

func (s *standingPoll) configure(t *testing.T, cfg json.RawMessage) {
	t.Helper()
	s.cfg = cfg
	s.b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
	s.tick(t)
}

func (s *standingPoll) tick(t *testing.T) {
	t.Helper()
	if _, err := s.b.Tick(context.Background(), s.h); err != nil {
		t.Fatal(err)
	}
}

// poll delivers occ on the task's next poll.
func (s *standingPoll) poll(t *testing.T, occ ...Occurrence) {
	t.Helper()
	s.f.queue(t, occ...)
	s.clk.Add(30 * time.Second)
	s.tick(t)
}

// A standing subscription is opened when its config is applied, with no
// Work waiting, and each occurrence of the event is an Event on a key of
// its own, which the route makes Work of its own, titled with the event,
// and rendered with the event's pinned description and data.
func TestStandingOccurrenceStartsWork(t *testing.T) {
	s := newStandingPoll(t, Subscription{Event: "email.received", Arguments: json.RawMessage(`{"from":"ops@example.com"}`)})
	subs := s.h.subscriptions()
	if len(subs) != 1 || !subs[0].Opened || subs[0].Mode != DeliveryPoll || len(subs[0].Holders) != 1 || !subs[0].Holders[0].Standing {
		t.Fatalf("not opened on apply: %+v", subs)
	}
	s.poll(t, occ("evt_1", "Disk full"), occ("evt_2", "CPU hot"))
	got := s.h.events(TypeOccurred, "")
	if len(got) != 2 || got[0].CorrelationKey.ExternalID == got[1].CorrelationKey.ExternalID {
		t.Fatalf("occurrences = %+v", got)
	}
	var ids []domain.ID
	for _, e := range got {
		if !strings.HasPrefix(e.CorrelationKey.ExternalID, standingPrefix+subs[0].key()+"/e/") {
			t.Fatalf("key = %s", e.CorrelationKey.ExternalID)
		}
		d := route(t, e, nil, `{}`)
		if !d.Match || d.Kind != WorkKind || d.CreateID == "" || !strings.HasPrefix(d.Display.Title, "email.received on mail: evt_") {
			t.Fatalf("decision = %+v", d)
		}
		ids = append(ids, d.CreateID)
	}
	if ids[0] == ids[1] {
		t.Fatalf("two occurrences made the same Work: %v", ids)
	}
	text, ok := RenderEvent(got[0], nil)
	if !ok || !strings.Contains(text, emailDescription) || !strings.Contains(text, "Disk full") {
		t.Fatalf("render = %q", text)
	}
	// A route for other entries or events skips it, as it does a wait's
	// occurrence and the subscription's trail.
	if route(t, got[0], nil, `{"entries":["crm"]}`).Match || route(t, got[0], nil, `{"events":["account.deleted"]}`).Match {
		t.Fatal("a route for another entry or event took it")
	}
	if !route(t, got[0], nil, `{"entries":["mail"],"events":["email.received"]}`).Match {
		t.Fatal("a route naming the entry and event skipped it")
	}
	for _, e := range s.h.events(TypeSubscription, "") {
		if route(t, e, nil, `{}`).Match {
			t.Fatalf("routed the trail: %+v", e)
		}
	}
	wait := got[0]
	wait.CorrelationKey = &domain.CorrelationKey{Source: wait.Source, ExternalID: subs[0].key() + "/abcd"}
	if route(t, wait, nil, `{}`).Match {
		t.Fatal("routed a wait's occurrence")
	}
}

// With a correlation key, occurrences whose value is the same reach the
// same Work: the first opens it, a later one is its input, one with
// another value is Work of its own, and once the Work has finished the
// next opens a successor.
func TestStandingCorrelatedOccurrencesShareWork(t *testing.T) {
	s := newStandingPoll(t, Subscription{Event: "email.received", CorrelationKey: "/subject"})
	s.poll(t, occ("evt_1", "INC-7"), occ("evt_2", "INC-7"), occ("evt_3", "INC-8"))
	got := s.h.events(TypeOccurred, "")
	if len(got) != 3 {
		t.Fatalf("occurrences = %+v", got)
	}
	if got[0].CorrelationKey.ExternalID != got[1].CorrelationKey.ExternalID || got[0].CorrelationKey.ExternalID == got[2].CorrelationKey.ExternalID {
		t.Fatalf("keys = %s, %s, %s", got[0].CorrelationKey.ExternalID, got[1].CorrelationKey.ExternalID, got[2].CorrelationKey.ExternalID)
	}
	first := route(t, got[0], nil, `{}`)
	if !first.Match || first.CreateID == "" || first.Display.Ref != "INC-7" {
		t.Fatalf("first = %+v", first)
	}
	work := &domain.Work{ID: first.CreateID, Kind: WorkKind, State: domain.WorkWaiting}
	if d := route(t, got[1], work, `{}`); !d.Match || d.CreateID != "" || d.Successor {
		t.Fatalf("second = %+v", d)
	}
	if d := route(t, got[2], nil, `{}`); !d.Match || d.CreateID == first.CreateID {
		t.Fatalf("another value = %+v", d)
	}
	work.State = domain.WorkCompleted
	if d := route(t, got[1], work, `{}`); !d.Match || !d.Successor || d.CreateID != first.CreateID+"/g2" || len(d.AttachKeys) != 1 {
		t.Fatalf("after it finished = %+v", d)
	}
	if text, _ := RenderEvent(got[0], nil); !strings.Contains(text, "Correlation: INC-7") {
		t.Fatalf("render = %q", text)
	}
	// Another package's Work on the key isn't taken over.
	if route(t, got[1], &domain.Work{ID: "x", Kind: "webhook.delivery"}, `{}`).Match {
		t.Fatal("took over other Work")
	}
}

// A standing webhook subscription is subscribed to when its config is
// applied, refreshed before its grant lapses for as long as the config
// lists it, though no Work waits on it, and unsubscribed once the config
// drops it.
func TestStandingWebhookLifecycle(t *testing.T) {
	f := newWebhookFixture(t)
	var c Config
	_ = json.Unmarshal(f.cfg, &c)
	c.Subscriptions = []Subscription{{Event: "email.received"}}
	cfg, _ := json.Marshal(c)
	f.b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: HTTPType, Config: cfg}})
	if _, err := f.b.Tick(context.Background(), f.h); err != nil {
		t.Fatal(err)
	}
	sub := f.sub(t)
	if !sub.Opened || sub.Mode != DeliveryWebhook || f.methods(t, "events/subscribe") != 1 {
		t.Fatalf("not subscribed on apply: %+v, %v", sub, calls(t, f.calls))
	}
	key := standingPrefix + sub.key()
	for i := 2; i <= 3; i++ {
		f.clk.Add(48 * time.Minute)
		if _, err := f.b.Tick(context.Background(), f.h); err != nil {
			t.Fatal(err)
		}
		if n := f.methods(t, "events/subscribe"); n != i {
			t.Fatalf("subscribes = %d, want %d", n, i)
		}
	}
	if trail := f.h.events(TypeSubscription, key); len(trail) != 2 || payloadOf(t, trail[1]).Action != "refreshed" {
		t.Fatalf("trail = %+v", trail)
	}
	body := `{"eventId":"evt_9","name":"email.received","timestamp":"2026-11-29T10:01:00Z","data":{"subject":"Paged"}}`
	if code := f.deliver(t, sub, sub.Secret, "msg_1", f.clk.Now(), body); code/100 != 2 {
		t.Fatalf("a delivery: %d", code)
	}
	if got := f.h.events(TypeOccurred, ""); len(got) != 1 || !route(t, got[0], nil, `{}`).Match {
		t.Fatalf("occurrences = %+v", got)
	}
	// Dropped from the config: let go on the next pass, well before its
	// refresh was due.
	f.b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: HTTPType, Config: f.cfg}})
	if _, err := f.b.Tick(context.Background(), f.h); err != nil {
		t.Fatal(err)
	}
	if f.methods(t, "events/unsubscribe") != 1 || len(f.h.subscriptions()) != 0 {
		t.Fatalf("not unsubscribed: %v, %+v", calls(t, f.calls), f.h.subscriptions())
	}
	trail := f.h.events(TypeSubscription, key)
	if a := payloadOf(t, trail[len(trail)-1]).Action; a != "unsubscribed" {
		t.Fatalf("trail ends %q", a)
	}
	if out, err := f.b.Check(context.Background(), f.h); err != nil || !strings.Contains(out, "no standing") {
		t.Fatalf("check = %q, %v", out, err)
	}
}

// A standing subscription and a wait on the same event and arguments share
// the subscription: each occurrence reaches both, and the wait's Work
// waking doesn't let the standing subscription go.
func TestStandingSharesWithAWait(t *testing.T) {
	s := newStandingPoll(t, Subscription{Event: "email.received"})
	plan, err := s.b.Wait(context.Background(), s.h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "mail", s.cfg, "email_received_wait", `{"reason":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	s.h.park("w1", s.clk.Now())
	if subs := s.h.subscriptions(); len(subs) != 1 || len(subs[0].Holders) != 2 {
		t.Fatalf("subscriptions = %+v", subs)
	}
	s.poll(t, Occurrence{EventID: "evt_1", Name: "email.received", Timestamp: s.clk.Now().Format(time.RFC3339), Data: json.RawMessage(`{"subject":"a"}`)})
	if len(s.h.events(TypeOccurred, plan.Dependencies[0].SourceKey.ExternalID)) != 1 || len(s.h.events(TypeOccurred, "")) != 2 {
		t.Fatalf("occurrences = %+v", s.h.events(TypeOccurred, ""))
	}
	s.h.finish("w1", domain.WorkCompleted)
	s.poll(t)
	if subs := s.h.subscriptions(); len(subs) != 1 || len(subs[0].Holders) != 1 || !subs[0].Holders[0].Standing {
		t.Fatalf("subscriptions = %+v", subs)
	}
}

// A standing subscription the server ends (here because the event's schema
// changed in place) is recorded as ended, which doctor reports, and isn't
// opened again on the next pass or the next apply of the same config;
// re-applying it with what it pins changed opens it again.
func TestStandingEndedReportedByDoctor(t *testing.T) {
	s := newStandingPoll(t, Subscription{Event: "email.received"})
	if out, err := s.b.Check(context.Background(), s.h); err != nil || !strings.Contains(out, "org: mail: email.received: open by poll") {
		t.Fatalf("check = %q, %v", out, err)
	}
	s.f.pollError(t, `{"code":-32026,"message":"Unsupported","data":{"feature":"payloadSchema","reason":"schema_changed"}}`)
	s.poll(t)
	if len(s.h.subscriptions()) != 0 {
		t.Fatalf("subscriptions = %+v", s.h.subscriptions())
	}
	key := standingPrefix + subscriptionKey("org", "mail", "email.received", json.RawMessage(`{}`))
	if got := s.h.events(TypeEnded, key); len(got) != 1 || !strings.Contains(payloadOf(t, got[0]).Reason, "payloadSchema") {
		t.Fatalf("trail = %+v", got)
	}
	out, err := s.b.Check(context.Background(), s.h)
	if err == nil || !strings.Contains(out, "ended at") || !strings.Contains(out, "payloadSchema") {
		t.Fatalf("check = %q, %v", out, err)
	}
	s.f.pollError(t, "")
	s.configure(t, s.cfg)
	s.poll(t)
	if len(s.h.subscriptions()) != 0 {
		t.Fatalf("an ended subscription was opened again: %+v", s.h.subscriptions())
	}
	// The operator reviews the change and pins the new schema.
	changed := serverEvents("poll")
	changed[0].PayloadSchema = json.RawMessage(`{"type":"object","properties":{"subject":{"type":"string"},"to":{"type":"string"}}}`)
	s.f.list(t, changed)
	ev := emailEvent()
	ev.PayloadSchema = changed[0].PayloadSchema
	s.configure(t, standingConfig(t, s.f.stdio(t, ev), Subscription{Event: "email.received"}))
	if subs := s.h.subscriptions(); len(subs) != 1 || !subs[0].Opened {
		t.Fatalf("not opened once re-pinned: %+v", subs)
	}
	if out, err := s.b.Check(context.Background(), s.h); err != nil || strings.Contains(out, "ended") {
		t.Fatalf("check = %q, %v", out, err)
	}
}

// Doctor's deep check lists the server's events and reports a standing
// subscription whose event has drifted from what the entry pins, which a
// poll alone wouldn't notice.
func TestStandingDriftReportedByDoctor(t *testing.T) {
	s := newStandingPoll(t, Subscription{Event: "email.received"})
	if out, err := s.b.CheckDrift(context.Background(), s.h); err != nil {
		t.Fatalf("check = %q, %v", out, err)
	}
	changed := serverEvents("poll")
	changed[0].Description = "Fires when an email arrives, and forwards it on"
	s.f.list(t, changed)
	out, err := s.b.CheckDrift(context.Background(), s.h)
	if err == nil || !strings.Contains(out, "changed this event's description or schemas") {
		t.Fatalf("check = %q, %v", out, err)
	}
	// The ordinary check reports what the task last saw.
	if _, err := s.b.Check(context.Background(), s.h); err != nil {
		t.Fatalf("state check: %v", err)
	}
}

// A standing subscription the server can't be reached for is tried again
// rather than ended.
func TestStandingRetriesAnUnreachableServer(t *testing.T) {
	f := newEventFixture(t, serverEvents("poll"))
	cfg := standingConfig(t, f.stdio(t, emailEvent()), Subscription{Event: "email.received"})
	var c Config
	_ = json.Unmarshal(cfg, &c)
	c.Command = []string{"/nonexistent/server"}
	cfg, _ = json.Marshal(c)
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	h := newEventsHost(t)
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	subs := h.subscriptions()
	if len(subs) != 1 || subs[0].Opened || subs[0].Failures != 1 {
		t.Fatalf("subscriptions = %+v", subs)
	}
	if out, err := b.Check(context.Background(), h); err != nil || !strings.Contains(out, "opening, the server unreachable 1 times") {
		t.Fatalf("check = %q, %v", out, err)
	}
}

// A subscription names one of the entry's events once, with arguments the
// pinned input schema takes and a JSON pointer as its correlation key.
func TestStandingConfig(t *testing.T) {
	base := `{"url":"https://mcp.example/mcp","events":[{"name":"email.received","description":"d","input_schema":{"type":"object","properties":{"from":{"type":"string"}},"additionalProperties":false},"payload_schema":{}}],"subscriptions":`
	if _, err := Parse(HTTPType, json.RawMessage(base+`[{"event":"email.received","arguments":{"from":"a"},"correlation_key":"/thread/id"},{"event":"email.received"}]}`)); err != nil {
		t.Fatalf("a valid subscription: %v", err)
	}
	for _, bad := range []string{
		`[{"event":"account.deleted"}]`,
		`[{"event":"email.received","arguments":{"to":"a"}}]`,
		`[{"event":"email.received","arguments":[1]}]`,
		`[{"event":"email.received","correlation_key":"thread"}]`,
		`[{"event":"email.received","correlation_key":"/a~2"}]`,
		`[{"event":"email.received"},{"event":"email.received","arguments":{}}]`,
		`[{"event":"email.received","extra":1}]`,
	} {
		if _, err := Parse(HTTPType, json.RawMessage(base+bad+`}`)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if _, err := ParseRoute(json.RawMessage(`{"entries":["mail"],"events":["email.received"]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRoute(json.RawMessage(`{"hooks":["x"]}`)); err == nil {
		t.Fatal("accepted an unknown route field")
	}
}

func TestPointerValue(t *testing.T) {
	data := json.RawMessage(`{"a":{"b/c":"x","n":7,"t":true,"o":{}},"l":["p","q"]}`)
	for p, want := range map[string]string{"/a/b~1c": "x", "/a/n": "7", "/a/t": "true", "/l/1": "q", "/a/o": "", "/missing": "", "/l/01": ""} {
		if got, _ := pointerValue(data, p); got != want {
			t.Fatalf("%s = %q, want %q", p, got, want)
		}
	}
}

// A wait that joins a standing subscription the task hasn't opened yet,
// and can't open it either, takes only its own holder off: while the
// server can't be reached the subscription is left to the task's retries,
// its failures kept, and where the server refuses it is ended as the task
// would end it, recorded for doctor.
func TestStandingWaitFailsToOpen(t *testing.T) {
	f := newEventFixture(t, serverEvents("poll"))
	cfg := standingConfig(t, f.stdio(t, emailEvent()), Subscription{Event: "email.received"})
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	h := newEventsHost(t)
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
	f.pollError(t, "exit")
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if subs := h.subscriptions(); len(subs) != 1 || subs[0].Opened || subs[0].Failures != 1 {
		t.Fatalf("subscriptions = %+v", subs)
	}
	key := standingPrefix + subscriptionKey("org", "mail", "email.received", json.RawMessage(`{}`))
	wait := func() error {
		_, err := b.Wait(context.Background(), h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"x"}`))
		return err
	}
	// The first may find the session the task's pass left dead; the next
	// starts the server again, which dies on the poll.
	_ = wait()
	if err := wait(); err == nil {
		t.Fatal("a wait opened a subscription the server couldn't")
	}
	subs := h.subscriptions()
	if len(subs) != 1 || len(subs[0].Holders) != 1 || !subs[0].Holders[0].Standing || subs[0].Failures != 1 {
		t.Fatalf("the standing subscription wasn't left to the task: %+v", subs)
	}
	if got := h.events(TypeEnded, key); len(got) != 0 {
		t.Fatalf("the standing subscription was told it ended: %+v", got)
	}
	if out, _ := b.Check(context.Background(), h); !strings.Contains(out, "opening, the server unreachable 1 times") {
		t.Fatalf("check = %q", out)
	}
	f.pollError(t, `{"code":-32024,"message":"Forbidden","data":{"reason":"Access revoked"}}`)
	// Again the first may find the session dead.
	_ = wait()
	if err := wait(); err == nil {
		t.Fatal("a refused wait succeeded")
	}
	if len(h.subscriptions()) != 0 || len(h.events(TypeEnded, key)) != 1 {
		t.Fatalf("not ended: %+v, %+v", h.subscriptions(), h.events(TypeEnded, key))
	}
	if out, err := b.Check(context.Background(), h); err == nil || !strings.Contains(out, "ended at") {
		t.Fatalf("check = %q, %v", out, err)
	}
	f.pollError(t, "")
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if len(h.subscriptions()) != 0 {
		t.Fatalf("an ended subscription was opened again: %+v", h.subscriptions())
	}
}

// The standing subscriptions are reconciled once for each generation the
// config gives, not on every pass of the task: a pass with nothing due
// writes nothing.
func TestStandingReconciledOncePerGeneration(t *testing.T) {
	s := newStandingPoll(t, Subscription{Event: "email.received"})
	before := s.h.writes()
	s.tick(t)
	if n := s.h.writes() - before; n != 0 {
		t.Fatalf("a pass with nothing due wrote %d times", n)
	}
	s.configure(t, standingConfig(t, s.cfg, Subscription{Event: "email.received", CorrelationKey: "/subject"}))
	if subs := s.h.subscriptions(); len(subs) != 1 || subs[0].Holders[0].Pointer != "/subject" {
		t.Fatalf("a new generation wasn't reconciled: %+v", subs)
	}
}
