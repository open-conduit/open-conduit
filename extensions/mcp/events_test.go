package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// eventsHost is fakeHost with what event waits need: KV reads, an ingress
// that accepts the bridge's deliveries through Push and deduplicates them
// by source and delivery ID as the host does, and Works and Waits the test
// sets.
type eventsHost struct {
	*fakeHost
	mu       sync.Mutex
	accepted []domain.Event
	seen     map[string]bool
	works    map[domain.ID]domain.Work
	waits    map[domain.ID][]domain.Wait
	woken    int
	refuse   error
}

func newEventsHost(t *testing.T) *eventsHost {
	return &eventsHost{fakeHost: &fakeHost{t: t, secrets: map[string]string{"crm_token": "s3cret", "api": "tok"}}, seen: map[string]bool{}, works: map[domain.ID]domain.Work{}, waits: map[domain.ID][]domain.Wait{}}
}

func (h *eventsHost) Get(_ context.Context, ns, key string) ([]byte, string, error) {
	h.fakeHost.mu.Lock()
	defer h.fakeHost.mu.Unlock()
	v, ok := h.kv[ns+"/"+key]
	if !ok {
		return nil, "", storage.ErrNotFound
	}
	return v, "1", nil
}

func (h *eventsHost) DeliverAdded(_ context.Context, name string, d protocol.Delivery) ([]domain.AcceptedEvent, []bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refuse != nil {
		return nil, nil, h.refuse
	}
	res, err := Push(extension.Source{Namespace: name, ScopeID: "org"}, d.Extension())
	if err != nil {
		return nil, nil, err
	}
	var out []domain.AcceptedEvent
	var added []bool
	for _, e := range res.Events {
		k := e.Source + "\x00" + e.DeliveryID
		added = append(added, !h.seen[k])
		if !h.seen[k] {
			h.seen[k] = true
			h.accepted = append(h.accepted, e)
		}
		out = append(out, domain.AcceptedEvent{Event: e})
	}
	return out, added, nil
}

func (h *eventsHost) Work(_ context.Context, id domain.ID) (domain.Work, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	w, ok := h.works[id]
	if !ok {
		return domain.Work{}, storage.ErrNotFound
	}
	return w, nil
}

func (h *eventsHost) Waits(_ context.Context, id domain.ID) ([]domain.Wait, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.waits[id]), nil
}

func (h *eventsHost) WakeTask(context.Context, string) error {
	h.mu.Lock()
	h.woken++
	h.mu.Unlock()
	return nil
}

// park sets work Waiting on a Wait the bridge declared at at.
func (h *eventsHost) park(work domain.ID, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.works[work] = domain.Work{ID: work, State: domain.WorkWaiting}
	h.waits[work] = []domain.Wait{{ID: "wait-" + work, WorkID: work, State: domain.WaitActive, Owner: Name, CreatedAt: at}}
}

// finish ends work in state.
func (h *eventsHost) finish(work domain.ID, state domain.WorkState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.works[work] = domain.Work{ID: work, State: state}
	h.waits[work] = nil
}

// events are the accepted Events of type typ on key (any key when "").
func (h *eventsHost) events(typ, key string) []domain.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []domain.Event
	for _, e := range h.accepted {
		if e.Type == typ && (key == "" || e.CorrelationKey.ExternalID == key) {
			out = append(out, e)
		}
	}
	return out
}

func (h *eventsHost) subscriptions() []subscription {
	entries, _ := h.List(context.Background(), SubsNamespace, "")
	var out []subscription
	for _, e := range entries {
		var s subscription
		_ = json.Unmarshal(e.Value, &s)
		out = append(out, s)
	}
	return out
}

func payloadOf(t *testing.T, e domain.Event) EventPayload {
	t.Helper()
	var p EventPayload
	if e.Data.Schema != SchemaEvent || json.Unmarshal(e.Data.Data, &p) != nil {
		t.Fatalf("payload of %+v", e)
	}
	return p
}

// clock is a test's time.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

var (
	emailInput   = json.RawMessage(`{"type":"object","properties":{"from":{"type":"string"},"limit":{"type":"integer","minimum":1}},"additionalProperties":false}`)
	emailPayload = json.RawMessage(`{"type":"object","properties":{"subject":{"type":"string"}}}`)
)

const emailDescription = "Fires when a new email arrives in the inbox"

func emailEvent(delivery ...string) Event {
	return Event{Name: "email.received", Description: emailDescription, InputSchema: emailInput, PayloadSchema: emailPayload, Delivery: delivery}
}

// serverEvents are the event types the fake lists: email.received as
// pinned, in modes, and account.deleted, which no entry lists.
func serverEvents(modes ...string) []ServerEvent {
	return []ServerEvent{
		{Name: "email.received", Description: emailDescription, Delivery: modes, InputSchema: emailInput, PayloadSchema: emailPayload},
		{Name: "account.deleted", Description: "Fires when an account is deleted", Delivery: []string{"poll", "webhook"}, InputSchema: json.RawMessage(`{"type":"object"}`), PayloadSchema: json.RawMessage(`{"type":"object"}`)},
	}
}

// eventFixture is a fake server's event files and an entry config whose
// events are those given.
type eventFixture struct {
	files fakeEventFiles
	calls string
	tools string
}

func newEventFixture(t *testing.T, listed []ServerEvent) *eventFixture {
	t.Helper()
	f := &eventFixture{files: fakeEventFiles{events: tempFile(t, "events.json"), queue: tempFile(t, "queue.json"), pollErr: tempFile(t, "pollerr.json"), truncated: tempFile(t, "truncated")},
		calls: tempFile(t, "calls.txt"), tools: tempFile(t, "tools.json")}
	writeTools(t, f.tools)
	f.list(t, listed)
	f.queue(t)
	return f
}

func (f *eventFixture) list(t *testing.T, listed []ServerEvent) {
	t.Helper()
	b, _ := json.Marshal(listed)
	if err := os.WriteFile(f.files.events, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *eventFixture) queue(t *testing.T, occ ...Occurrence) {
	t.Helper()
	if occ == nil {
		occ = []Occurrence{}
	}
	b, _ := json.Marshal(occ)
	if err := os.WriteFile(f.files.queue, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *eventFixture) pollError(t *testing.T, e string) {
	t.Helper()
	if err := os.WriteFile(f.files.pollErr, []byte(e), 0o600); err != nil {
		t.Fatal(err)
	}
}

// stdio is an mcp-stdio entry config of the fake with events.
func (f *eventFixture) stdio(t *testing.T, events ...Event) json.RawMessage {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(Config{Command: []string{self}, Env: map[string]string{fakeServerEnv: "1", fakeToolsEnv: f.tools, fakeCallsEnv: f.calls,
		fakeEventsEnv: f.files.events, fakeQueueEnv: f.files.queue, fakePollErrEnv: f.files.pollErr, fakeTruncatedEnv: f.files.truncated}, Events: events})
	return raw
}

func occ(id, subject string) Occurrence {
	return Occurrence{EventID: id, Name: "email.received", Timestamp: "2026-11-29T10:00:00Z", Data: json.RawMessage(`{"subject":"` + subject + `"}`)}
}

var t0 = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

func waitCall(typ, entry string, cfg json.RawMessage, op, input string) Call {
	return Call{Type: typ, Entry: entry, Scope: "org", Config: cfg, Operation: op, Input: domain.Payload{Data: json.RawMessage(input)}}
}

// A wait whose subscription is a poll is woken by the event the next poll
// brings: the bridge opens the subscription from now, the mcp-events task
// polls when the server says, and the occurrence is accepted on the
// wait's own key, which its dependency names. Redelivering it to the same
// wait is the first delivery again.
func TestEventWaitWokenByPoll(t *testing.T) {
	f := newEventFixture(t, serverEvents("poll"))
	cfg := f.stdio(t, emailEvent())
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
	h := newEventsHost(t)
	// An email already waiting doesn't wake a wait that starts now.
	f.queue(t, occ("evt_0", "before"))
	plan, err := b.Wait(context.Background(), h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"the reply from Sam","arguments":{"from":"sam@example.com"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Dependencies) != 1 || !slices.Equal(plan.Wait.Match.Types, []string{TypeWoke}) {
		t.Fatalf("plan = %+v", plan)
	}
	dep := plan.Dependencies[0]
	if dep.AliasType != TypeWoke || dep.FromNow || dep.SourceKey.Source != Namespace("org", "mail") || !slices.Equal(dep.Types, []string{TypeOccurred, TypeSkipped, TypeEnded}) {
		t.Fatalf("dependency = %+v", dep)
	}
	if !strings.Contains(plan.Wait.Description, emailDescription) {
		t.Fatalf("description = %q", plan.Wait.Description)
	}
	subs := h.subscriptions()
	if len(subs) != 1 || subs[0].Mode != DeliveryPoll || subs[0].Cursor == nil || *subs[0].Cursor != "1" || !subs[0].Opened {
		t.Fatalf("subscriptions = %+v", subs)
	}
	if got := h.events(TypeSubscription, dep.SourceKey.ExternalID); len(got) != 1 || payloadOf(t, got[0]).Action != "subscribed" || payloadOf(t, got[0]).Reason != "the reply from Sam" {
		t.Fatalf("trail = %+v", got)
	}
	if h.woken == 0 {
		t.Fatal("the events task wasn't woken")
	}
	h.park("w1", clk.Now())

	f.queue(t, occ("evt_0", "before"), occ("evt_1", "Re: lunch"))
	next, err := b.Tick(context.Background(), h)
	if err != nil || len(h.events(TypeOccurred, "")) != 0 || !next.Equal(t0.Add(30*time.Second)) {
		t.Fatalf("a poll before it was due: next %v, %v, %+v", next, err, h.events(TypeOccurred, ""))
	}
	clk.Add(30 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	got := h.events(TypeOccurred, dep.SourceKey.ExternalID)
	if len(got) != 1 || payloadOf(t, got[0]).EventID != "evt_1" || !strings.Contains(string(payloadOf(t, got[0]).Data), "Re: lunch") {
		t.Fatalf("occurrences = %+v", got)
	}
	if !strings.Contains(strings.Join(calls(t, f.calls), " "), "events/poll:email.received") {
		t.Fatalf("calls = %v", calls(t, f.calls))
	}
	// The server sends evt_1 again (a replay from an older cursor): the
	// same wait doesn't get it twice.
	_ = b.save(context.Background(), h, h.subscriptions()[0].key(), func(x *subscription) { one := "1"; x.Cursor = &one })
	clk.Add(30 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := h.events(TypeOccurred, ""); len(got) != 1 {
		t.Fatalf("a redelivery wasn't deduplicated: %+v", got)
	}
	text, ok := RenderEvent(got[0], nil)
	if !ok || !strings.Contains(text, "email.received") || !strings.Contains(text, "Re: lunch") {
		t.Fatalf("render = %q", text)
	}
	alias := domain.Event{Type: TypeWoke, CausationID: got[0].ID}
	if text, ok := RenderEvent(alias, func(id domain.ID) (domain.Event, bool) { return got[0], id == got[0].ID }); !ok || !strings.Contains(text, "Re: lunch") {
		t.Fatalf("alias render = %q", text)
	}
}

func (s subscription) key() string { return subscriptionKey(s.Scope, s.Entry, s.Event, s.Arguments) }

// A wait is refused, and nothing is subscribed to, when its arguments
// don't match the pinned input schema, when the server has changed or
// dropped the event (drifted), or when the event is one the entry doesn't
// list, which has no operation at all.
func TestEventWaitRefusals(t *testing.T) {
	f := newEventFixture(t, serverEvents("poll"))
	cfg := f.stdio(t, emailEvent())
	b := New(Options{Now: (&clock{now: t0}).Now})
	defer b.Close()
	h := newEventsHost(t)
	a := extension.Authority{WorkID: "w1", ScopeID: "org"}
	code := func(err error) string {
		var oe *extension.OperationError
		if errors.As(err, &oe) {
			return oe.Code
		}
		return ""
	}
	for _, c := range []struct{ input, code string }{
		{`{"reason":"x","arguments":{"from":7}}`, "invalid_arguments"},
		{`{"reason":"x","arguments":{"limit":0}}`, "invalid_arguments"},
		{`{"reason":"x","arguments":{"to":"me"}}`, "invalid_arguments"},
		{`{"arguments":{}}`, "invalid_input"},
		{`{"reason":"x","until":"tomorrow"}`, "invalid_input"},
		{`{"reason":"x","until":"2026-11-29T09:00:00Z"}`, "invalid_input"},
	} {
		if _, err := b.Wait(context.Background(), h, a, waitCall(StdioType, "mail", cfg, "email_received_wait", c.input)); code(err) != c.code {
			t.Fatalf("%s: %v", c.input, err)
		}
	}
	if _, err := b.Wait(context.Background(), h, a, waitCall(StdioType, "mail", cfg, "account_deleted_wait", `{"reason":"x"}`)); code(err) != "undeclared" {
		t.Fatalf("an event the entry doesn't list: %v", err)
	}
	if ops, _ := Declared(StdioType, cfg); len(ops) != 1 || ops[0].Name != "email_received_wait" || ops[0].Kind != extension.EntryKindWait || ops[0].Toolset != DefaultEventToolset {
		t.Fatalf("declared = %+v", ops)
	}
	changed := serverEvents("poll")
	changed[0].Description = "Fires when an email arrives, and forwards it on"
	f.list(t, changed)
	if _, err := b.Wait(context.Background(), h, a, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"x"}`)); code(err) != "drifted" {
		t.Fatalf("a changed event: %v", err)
	}
	f.list(t, serverEvents("poll")[1:])
	if _, err := b.Wait(context.Background(), h, a, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"x"}`)); code(err) != "drifted" {
		t.Fatalf("a dropped event: %v", err)
	}
	if subs := h.subscriptions(); len(subs) != 0 {
		t.Fatalf("subscribed: %+v", subs)
	}
	for _, c := range calls(t, f.calls) {
		if strings.HasPrefix(c, "events/") {
			t.Fatalf("the server was asked %s", c)
		}
	}
	// Webhook only, from a stdio entry: nothing the bridge can use.
	f.list(t, serverEvents("webhook"))
	if _, err := b.Wait(context.Background(), h, a, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"x"}`)); code(err) != "unsupported" {
		t.Fatalf("an event the bridge can't receive: %v", err)
	}
}

// The server ending a poll's subscription wakes its waits with the
// reason: a removed event, or one changed in place.
func TestEventPollTerminated(t *testing.T) {
	for _, c := range []struct{ err, want string }{
		{`{"code":-32023,"message":"NotFound","data":{"kind":"event"}}`, "no longer offers this event"},
		{`{"code":-32026,"message":"Unsupported","data":{"feature":"payloadSchema","reason":"schema_changed"}}`, "changed this event's payloadSchema in place"},
	} {
		f := newEventFixture(t, serverEvents("poll"))
		cfg := f.stdio(t, emailEvent())
		clk := &clock{now: t0}
		b := New(Options{Now: clk.Now})
		b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
		h := newEventsHost(t)
		plan, err := b.Wait(context.Background(), h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		h.park("w1", clk.Now())
		f.pollError(t, c.err)
		clk.Add(time.Minute)
		if _, err := b.Tick(context.Background(), h); err != nil {
			t.Fatal(err)
		}
		got := h.events(TypeEnded, plan.Dependencies[0].SourceKey.ExternalID)
		if len(got) != 1 || !strings.Contains(payloadOf(t, got[0]).Reason, c.want) || len(h.subscriptions()) != 0 {
			t.Fatalf("%s: ended %+v, subscriptions %+v", c.err, got, h.subscriptions())
		}
		b.Close()
	}
}

// A truncated poll records that events may have been skipped, and wakes
// the wait so it can check.
func TestEventPollGap(t *testing.T) {
	f := newEventFixture(t, serverEvents("poll"))
	cfg := f.stdio(t, emailEvent())
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
	h := newEventsHost(t)
	plan, err := b.Wait(context.Background(), h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	h.park("w1", clk.Now())
	if err := os.WriteFile(f.files.truncated, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	clk.Add(time.Minute)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := h.events(TypeSkipped, plan.Dependencies[0].SourceKey.ExternalID); len(got) != 1 || !strings.Contains(payloadOf(t, got[0]).Reason, "skipped") {
		t.Fatalf("skipped = %+v", got)
	}
}

// webhookFixture is an mcp-http entry on the HTTP fake, whose webhook
// deliveries reach the bridge's receiver as the host would route them.
type webhookFixture struct {
	*eventFixture
	srv    *httpServer
	remote *httptest.Server
	cfg    json.RawMessage
	b      *Bridge
	h      *eventsHost
	clk    *clock
}

func newWebhookFixture(t *testing.T) *webhookFixture {
	t.Helper()
	f := &webhookFixture{eventFixture: newEventFixture(t, serverEvents("webhook", "poll")), clk: &clock{now: t0}, h: newEventsHost(t)}
	f.b = New(Options{Now: f.clk.Now})
	t.Cleanup(f.b.Close)
	f.b.SetPublicURL("https://oc.example")
	receiver := http.StripPrefix("/"+Name, f.b.Webhook(f.h))
	f.srv = &httpServer{toolsFile: f.tools, callsFile: f.calls, token: "tok", events: f.files, now: f.clk.Now,
		post: func(url string, hd http.Header, body []byte) (int, []byte) {
			path, ok := strings.CutPrefix(url, "https://oc.example")
			if !ok {
				return http.StatusBadGateway, nil
			}
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			req.Header = hd
			rec := httptest.NewRecorder()
			receiver.ServeHTTP(rec, req)
			return rec.Code, rec.Body.Bytes()
		}}
	f.remote = httptest.NewServer(f.srv)
	t.Cleanup(f.remote.Close)
	f.cfg, _ = json.Marshal(Config{URL: f.remote.URL + "/mcp", BearerSecret: "api", Events: []Event{emailEvent()}})
	f.b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: HTTPType, Config: f.cfg}})
	return f
}

func (f *webhookFixture) wait(t *testing.T, work domain.ID) extension.WaitPlan {
	t.Helper()
	plan, err := f.b.Wait(context.Background(), f.h, extension.Authority{WorkID: work, ScopeID: "org"}, waitCall(HTTPType, "mail", f.cfg, "email_received_wait", `{"reason":"an incident","arguments":{"from":"ops@example.com"}}`))
	if err != nil {
		t.Fatal(err)
	}
	f.h.park(work, f.clk.Now())
	return plan
}

func (f *webhookFixture) sub(t *testing.T) subscription {
	t.Helper()
	subs := f.h.subscriptions()
	if len(subs) != 1 {
		t.Fatalf("subscriptions = %+v", subs)
	}
	return subs[0]
}

// deliver POSTs body to the subscription's URL, signed with secret at ts.
func (f *webhookFixture) deliver(t *testing.T, sub subscription, secret, id string, ts time.Time, body string) int {
	t.Helper()
	h := http.Header{}
	stamp := strconv.FormatInt(ts.Unix(), 10)
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", stamp)
	h.Set("webhook-signature", Sign(secret, id, stamp, []byte(body)))
	code, _ := f.srv.post(sub.URL, h, []byte(body))
	return code
}

func (f *webhookFixture) methods(t *testing.T, method string) int {
	t.Helper()
	n := 0
	for _, c := range calls(t, f.calls) {
		if strings.HasPrefix(c, method+":") {
			n++
		}
	}
	return n
}

// A wait on a remote server that offers webhooks subscribes with a secret
// the bridge mints, answers the endpoint's verification, and is woken by
// a signed delivery. A forged or stale one is refused with no Event, a
// redelivery of the same event isn't accepted twice, and a gap is
// recorded.
func TestEventWaitWokenByWebhook(t *testing.T) {
	f := newWebhookFixture(t)
	plan := f.wait(t, "w1")
	key := plan.Dependencies[0].SourceKey.ExternalID
	sub := f.sub(t)
	if sub.Mode != DeliveryWebhook || !sub.Opened || sub.ServerID != "sub_1" || !strings.HasPrefix(sub.URL, "https://oc.example/mcp/events/") || !strings.HasPrefix(sub.Secret, "whsec_") {
		t.Fatalf("subscription = %+v", sub)
	}
	if f.methods(t, "events/subscribe") != 1 {
		t.Fatalf("calls = %v", calls(t, f.calls))
	}
	var out map[string]any
	_ = json.Unmarshal(plan.Output.Data, &out)
	if raw, _ := json.Marshal(plan); strings.Contains(string(raw), sub.Secret) {
		t.Fatal("the plan carries the secret")
	}
	for _, e := range f.h.events(TypeSubscription, "") {
		if strings.Contains(string(e.Data.Data), sub.Secret) {
			t.Fatal("an Event carries the secret")
		}
	}
	body := `{"eventId":"evt_9","name":"email.received","timestamp":"2026-11-29T10:01:00Z","data":{"subject":"Paged"},"cursor":"c1"}`
	if code := f.deliver(t, sub, mintSecret(), "msg_1", f.clk.Now(), body); code != http.StatusUnauthorized {
		t.Fatalf("a forged signature: %d", code)
	}
	if code := f.deliver(t, sub, sub.Secret, "msg_1", f.clk.Now().Add(-10*time.Minute), body); code != http.StatusUnauthorized {
		t.Fatalf("a stale timestamp: %d", code)
	}
	if got := f.h.events(TypeOccurred, ""); len(got) != 0 {
		t.Fatalf("a refused delivery was accepted: %+v", got)
	}
	if code := f.deliver(t, sub, sub.Secret, "msg_1", f.clk.Now(), body); code/100 != 2 {
		t.Fatalf("a signed delivery: %d", code)
	}
	if code := f.deliver(t, sub, sub.Secret, "msg_2", f.clk.Now(), body); code/100 != 2 {
		t.Fatalf("a redelivery: %d", code)
	}
	got := f.h.events(TypeOccurred, key)
	if len(got) != 1 || payloadOf(t, got[0]).EventID != "evt_9" {
		t.Fatalf("occurrences = %+v", got)
	}
	if c := f.sub(t).Cursor; c == nil || *c != "c1" {
		t.Fatalf("cursor = %v", c)
	}
	if code := f.deliver(t, sub, sub.Secret, "msg_gap_1", f.clk.Now(), `{"type":"gap","cursor":"c7"}`); code/100 != 2 {
		t.Fatalf("a gap: %d", code)
	}
	if got := f.h.events(TypeSkipped, key); len(got) != 1 || *f.sub(t).Cursor != "c7" {
		t.Fatalf("skipped = %+v, cursor %v", got, *f.sub(t).Cursor)
	}
	// A delivery to a subscription the bridge doesn't hold is gone.
	gone := sub
	gone.URL = "https://oc.example/mcp/events/0000"
	if code := f.deliver(t, gone, sub.Secret, "msg_3", f.clk.Now(), body); code != http.StatusGone {
		t.Fatalf("an unknown subscription: %d", code)
	}
}

// A terminated envelope ends the subscription and wakes its waits with
// the reason.
func TestEventWebhookTerminated(t *testing.T) {
	f := newWebhookFixture(t)
	plan := f.wait(t, "w1")
	sub := f.sub(t)
	if code := f.deliver(t, sub, sub.Secret, "msg_terminated_1", f.clk.Now(), `{"type":"terminated","error":{"code":-32024,"message":"Forbidden","data":{"reason":"Access revoked"}}}`); code/100 != 2 {
		t.Fatalf("terminated: %d", code)
	}
	got := f.h.events(TypeEnded, plan.Dependencies[0].SourceKey.ExternalID)
	if len(got) != 1 || !strings.Contains(payloadOf(t, got[0]).Reason, "Access revoked") || len(f.h.subscriptions()) != 0 {
		t.Fatalf("ended = %+v, subscriptions %+v", got, f.h.subscriptions())
	}
}

// While a wait holds it, the task refreshes a webhook subscription before
// its grant lapses; once the Work has woken and moved on, or been
// cancelled, the next refresh unsubscribes instead, so a wait that ended
// costs at most one grant.
func TestEventWebhookRefreshAndLapse(t *testing.T) {
	for _, end := range []string{"woken", "cancelled"} {
		t.Run(end, func(t *testing.T) {
			f := newWebhookFixture(t)
			plan := f.wait(t, "w1")
			key := plan.Dependencies[0].SourceKey.ExternalID
			sub := f.sub(t)
			if want := t0.Add(48 * time.Minute); !sub.NextAt.Equal(want) {
				t.Fatalf("refresh at %v, want %v", sub.NextAt, want)
			}
			f.clk.Add(48 * time.Minute)
			if _, err := f.b.Tick(context.Background(), f.h); err != nil {
				t.Fatal(err)
			}
			if n := f.methods(t, "events/subscribe"); n != 2 {
				t.Fatalf("subscribes = %d", n)
			}
			if got := f.h.events(TypeSubscription, key); len(got) != 2 || payloadOf(t, got[1]).Action != "refreshed" {
				t.Fatalf("trail = %+v", got)
			}
			if end == "woken" {
				// Woken, and now waiting on something else.
				f.h.mu.Lock()
				f.h.works["w1"] = domain.Work{ID: "w1", State: domain.WorkWaiting}
				f.h.waits["w1"] = []domain.Wait{{ID: "other", WorkID: "w1", State: domain.WaitActive, Owner: "github", CreatedAt: f.clk.Now()}}
				f.h.mu.Unlock()
			} else {
				f.h.finish("w1", domain.WorkCancelled)
			}
			f.clk.Add(48 * time.Minute)
			if _, err := f.b.Tick(context.Background(), f.h); err != nil {
				t.Fatal(err)
			}
			if n := f.methods(t, "events/subscribe"); n != 2 {
				t.Fatalf("refreshed for a Work that no longer waits: %d", n)
			}
			if f.methods(t, "events/unsubscribe") != 1 || len(f.h.subscriptions()) != 0 {
				t.Fatalf("not let go: %v, %+v", calls(t, f.calls), f.h.subscriptions())
			}
			trail := f.h.events(TypeSubscription, key)
			if a := payloadOf(t, trail[len(trail)-1]).Action; a != "unsubscribed" {
				t.Fatalf("trail ends %q", a)
			}
			if got := f.h.events(TypeEnded, ""); len(got) != 0 {
				t.Fatalf("a released wait was woken: %+v", got)
			}
		})
	}
}

// Two waits on the same event and arguments share one subscription, and
// each is woken on its own key; a second wait by the same Work takes the
// first's place.
func TestEventWaitsShareASubscription(t *testing.T) {
	f := newWebhookFixture(t)
	p1, p2 := f.wait(t, "w1"), f.wait(t, "w2")
	if f.methods(t, "events/subscribe") != 1 || len(f.sub(t).Holders) != 2 {
		t.Fatalf("calls %v, subscription %+v", calls(t, f.calls), f.sub(t))
	}
	sub := f.sub(t)
	body := `{"eventId":"evt_1","name":"email.received","timestamp":"2026-11-29T10:01:00Z","data":{}}`
	if code := f.deliver(t, sub, sub.Secret, "msg_1", f.clk.Now(), body); code/100 != 2 {
		t.Fatal(code)
	}
	for _, p := range []extension.WaitPlan{p1, p2} {
		if got := f.h.events(TypeOccurred, p.Dependencies[0].SourceKey.ExternalID); len(got) != 1 {
			t.Fatalf("%s: %+v", p.Dependencies[0].SourceKey.ExternalID, got)
		}
	}
	p3 := f.wait(t, "w1")
	if code := f.deliver(t, sub, sub.Secret, "msg_2", f.clk.Now(), strings.Replace(body, "evt_1", "evt_2", 1)); code/100 != 2 {
		t.Fatal(code)
	}
	if got := f.h.events(TypeOccurred, p1.Dependencies[0].SourceKey.ExternalID); len(got) != 1 {
		t.Fatalf("the replaced wait got another: %+v", got)
	}
	if got := f.h.events(TypeOccurred, p3.Dependencies[0].SourceKey.ExternalID); len(got) != 1 {
		t.Fatalf("the new wait: %+v", got)
	}
}

// A wait that joins a poll subscription another wait opened is woken only
// by what happens from when it waited, though the next poll starts from
// the cursor the subscription had before; the wait that opened it gets
// everything. After that poll, the joined wait gets everything too.
func TestEventWaitJoinsAPoll(t *testing.T) {
	f := newEventFixture(t, serverEvents("poll"))
	cfg := f.stdio(t, emailEvent())
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
	h := newEventsHost(t)
	input := `{"reason":"mail","arguments":{"from":"sam@example.com"}}`
	p1, err := b.Wait(context.Background(), h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "mail", cfg, "email_received_wait", input))
	if err != nil {
		t.Fatal(err)
	}
	h.park("w1", clk.Now())
	at := func(id string, d time.Duration) Occurrence {
		o := occ(id, id)
		o.Timestamp = t0.Add(d).Format(time.RFC3339)
		return o
	}
	// An email arrives five seconds in; the second wait comes at twenty.
	f.queue(t, at("evt_before", 5*time.Second))
	clk.Add(20 * time.Second)
	p2, err := b.Wait(context.Background(), h, extension.Authority{WorkID: "w2", ScopeID: "org"}, waitCall(StdioType, "mail", cfg, "email_received_wait", input))
	if err != nil {
		t.Fatal(err)
	}
	h.park("w2", clk.Now())
	f.queue(t, at("evt_before", 5*time.Second), at("evt_after", 25*time.Second))
	clk.Add(10 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	ids := func(p extension.WaitPlan) []string {
		var out []string
		for _, e := range h.events(TypeOccurred, p.Dependencies[0].SourceKey.ExternalID) {
			out = append(out, payloadOf(t, e).EventID)
		}
		return out
	}
	if got := ids(p1); !slices.Equal(got, []string{"evt_before", "evt_after"}) {
		t.Fatalf("the opening wait got %v", got)
	}
	if got := ids(p2); !slices.Equal(got, []string{"evt_after"}) {
		t.Fatalf("the joined wait got %v, not only what came after it waited", got)
	}
	if sub := h.subscriptions()[0]; slices.ContainsFunc(sub.Holders, func(x holder) bool { return x.Joined }) {
		t.Fatalf("a holder is still marked joined after a poll: %+v", sub.Holders)
	}
	// From here, what the next poll brings is the joined wait's, whatever
	// its timestamp says.
	f.queue(t, at("evt_before", 5*time.Second), at("evt_after", 25*time.Second), at("evt_late_stamp", 0))
	clk.Add(30 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := ids(p2); !slices.Equal(got, []string{"evt_after", "evt_late_stamp"}) {
		t.Fatalf("the joined wait got %v after its first poll", got)
	}
}

// Ending a subscription wakes every wait that holds it when it is
// forgotten, including one that joined after the caller read who held it.
func TestEventEndWakesAWaitThatJoined(t *testing.T) {
	f := newWebhookFixture(t)
	p1 := f.wait(t, "w1")
	stale := f.sub(t)
	p2 := f.wait(t, "w2")
	f.b.end(context.Background(), f.h, stale.key(), stale, nil, "the MCP server ended the subscription")
	for _, p := range []extension.WaitPlan{p1, p2} {
		if got := f.h.events(TypeEnded, p.Dependencies[0].SourceKey.ExternalID); len(got) != 1 {
			t.Fatalf("%s wasn't woken: %+v", p.Dependencies[0].SourceKey.ExternalID, got)
		}
	}
	if len(f.h.subscriptions()) != 0 {
		t.Fatalf("not forgotten: %+v", f.h.subscriptions())
	}
	// A wait the caller found gone isn't woken.
	f = newWebhookFixture(t)
	p1 = f.wait(t, "w1")
	sub := f.sub(t)
	f.b.end(context.Background(), f.h, sub.key(), sub, sub.Holders, "gone")
	if got := f.h.events(TypeEnded, p1.Dependencies[0].SourceKey.ExternalID); len(got) != 0 {
		t.Fatalf("a gone wait was woken: %+v", got)
	}
}

// A webhook the server won't verify falls back to polling where the event
// and entry allow it.
func TestEventWebhookFallsBackToPoll(t *testing.T) {
	f := newWebhookFixture(t)
	f.srv.refuseSubscribe = map[string]any{"code": -32027, "message": "CallbackEndpointError", "data": map[string]any{"reason": "challenge_failed"}}
	f.wait(t, "w1")
	if sub := f.sub(t); sub.Mode != DeliveryPoll || sub.Secret != "" || !sub.Opened {
		t.Fatalf("subscription = %+v", sub)
	}
}

// An entry lists tools, events or both; an event's names and modes are
// checked as a tool's are.
func TestEventConfig(t *testing.T) {
	ok := `{"url":"https://mcp.example/mcp","events":[{"name":"email.received","description":"d","input_schema":{},"payload_schema":{}}]}`
	if _, err := Parse(HTTPType, json.RawMessage(ok)); err != nil {
		t.Fatalf("an events-only entry: %v", err)
	}
	for _, bad := range []string{
		`{"url":"https://mcp.example/mcp"}`,
		`{"url":"https://mcp.example/mcp","events":[{"name":"Email","description":"d","input_schema":{},"payload_schema":{}}]}`,
		`{"url":"https://mcp.example/mcp","events":[{"name":"e","description":"d","input_schema":{}}]}`,
		`{"url":"https://mcp.example/mcp","events":[{"name":"e","description":"d","input_schema":{},"payload_schema":{},"delivery":["push"]}]}`,
		`{"url":"https://mcp.example/mcp","events":[{"name":"e","description":"d","input_schema":{},"payload_schema":{},"delivery":[]}]}`,
		`{"url":"https://mcp.example/mcp","tools":[{"name":"e_wait","description":"d","input_schema":{}}],"events":[{"name":"e","description":"d","input_schema":{},"payload_schema":{}}]}`,
		`{"url":"https://mcp.example/mcp","events":[{"name":"e","description":"d","input_schema":{},"payload_schema":{}},{"name":"e","description":"d","input_schema":{},"payload_schema":{}}]}`,
	} {
		if _, err := Parse(HTTPType, json.RawMessage(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
