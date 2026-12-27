package slack_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

func scopeWith(t *testing.T, extra string) domain.Scope {
	t.Helper()
	cfg := `{"namespace":"` + ns + `","scope":"` + scope + `","team":"` + team + `","channels":["` + chanA + `"],"bot_user_id":"` + botUser + `"` + extra + `}`
	meta, _ := json.Marshal(map[string]any{"extensions": []map[string]any{{"type": "slack", "config": json.RawMessage(cfg)}}})
	return domain.Scope{ID: scope, Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}
}

func event(t *testing.T, typ string, p slack.MessagePayload, received time.Time) domain.AcceptedEvent {
	t.Helper()
	p.Team, p.Channel = team, chanA
	if p.Thread == "" {
		p.Thread = p.TS
	}
	p.Root = p.Thread == p.TS
	data, _ := json.Marshal(p)
	return domain.AcceptedEvent{Event: domain.Event{ID: "e", Type: typ, Source: ns, DeliveryID: "d", ReceivedAt: received,
		CorrelationKey: &domain.CorrelationKey{Source: ns, ExternalID: slack.ThreadKey(chanA, p.Thread)}, Data: domain.Payload{Schema: slack.SchemaMessage, Data: data}}}
}

// registered is a route whose entry registered its channels long before
// any message the tests write.
func registered() slack.Route {
	b := slack.NewBook()
	for _, ch := range []string{chanA, chanB, slack.DirectStart} {
		b.SetStart(ns, ch, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	}
	return slack.Route{Book: b}
}

func match(t *testing.T, sc domain.Scope, e domain.AcceptedEvent, w *domain.Work) extension.RouteDecision {
	t.Helper()
	d, err := registered().Match(context.Background(), extension.RouteInput{Event: e, Scope: sc, Work: w})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// ownThread are the keys of the conversation a thread's first message started.
func ownThread(channel, thread string) []domain.CorrelationKey {
	return []domain.CorrelationKey{{Source: ns, ExternalID: slack.ThreadKey(channel, thread)}}
}

func TestRouteStartsConversations(t *testing.T) {
	sc := scopeWith(t, "")
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	root := slack.MessagePayload{TS: slack.TS(written), User: alice, Text: "help"}
	if d := match(t, sc, event(t, slack.TypeMessageHuman, root, written.Add(time.Second)), nil); !d.Match || d.Kind != slack.WorkKind {
		t.Fatalf("a fresh human thread must start a conversation: %+v", d)
	}
	if d := match(t, sc, event(t, slack.TypeMessageHuman, root, written.Add(25*time.Hour)), nil); d.Match {
		t.Fatal("history older than start_window started a conversation")
	}
	reply := slack.MessagePayload{TS: slack.TS(written.Add(time.Minute)), Thread: root.TS, User: alice, Text: "more"}
	if d := match(t, sc, event(t, slack.TypeMessageHuman, reply, written.Add(time.Minute)), nil); d.Match {
		t.Fatal("a reply in an unowned thread started a conversation in start=all")
	}
	for _, typ := range []string{slack.TypeMessageBot, slack.TypeMessageAgent, slack.TypeMessageDeleted} {
		if d := match(t, sc, event(t, typ, root, written), nil); d.Match {
			t.Fatalf("%s started a conversation", typ)
		}
	}
	edited := root
	edited.Edited = slack.TS(written.Add(time.Minute))
	if d := match(t, sc, event(t, slack.TypeMessageHuman, edited, written.Add(2*time.Minute)), nil); !d.Match {
		t.Fatal("a root first seen edited (its push missed) must still start")
	}
	// Mention mode: any human message mentioning the bot in an unowned thread.
	mention := scopeWith(t, `,"start":"mention"`)
	if d := match(t, mention, event(t, slack.TypeMessageHuman, root, written), nil); d.Match {
		t.Fatal("start=mention without a mention")
	}
	reply.Mentions = []string{botUser}
	if d := match(t, mention, event(t, slack.TypeMessageHuman, reply, written.Add(time.Minute)), nil); !d.Match {
		t.Fatal("a mention in an unowned thread must start")
	}
	// Another namespace's event never matches.
	foreign := event(t, slack.TypeMessageHuman, root, written)
	foreign.Event.Source = "slack/T0OTHER"
	foreign.Event.CorrelationKey.Source = "slack/T0OTHER"
	if d := match(t, sc, foreign, nil); d.Match {
		t.Fatal("foreign namespace matched")
	}
}

func TestRouteSelectsConversationInput(t *testing.T) {
	sc := scopeWith(t, "")
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	w := &domain.Work{ID: "w1", Kind: slack.WorkKind, ScopeID: scope, CorrelationKeys: ownThread(chanA, slack.TS(at))}
	msg := slack.MessagePayload{TS: slack.TS(at.Add(time.Hour)), Thread: slack.TS(at), User: alice, Text: "any news?"}
	cases := []struct {
		name  string
		typ   string
		edit  func(*slack.MessagePayload)
		input bool
	}{
		{"human reply", slack.TypeMessageHuman, nil, true},
		{"human edit", slack.TypeMessageHuman, func(p *slack.MessagePayload) { p.Edited = slack.TS(at.Add(2 * time.Hour)) }, true},
		{"other bot", slack.TypeMessageBot, func(p *slack.MessagePayload) { p.User, p.BotID = "", "BOTHER" }, false},
		{"own reply", slack.TypeMessageAgent, func(p *slack.MessagePayload) { p.Agent = &slack.Agent{Work: "w1", Intent: "i1"} }, false},
		{"unmarked app message", slack.TypeMessageAgent, func(p *slack.MessagePayload) { p.Agent = &slack.Agent{} }, false},
		{"other Work's reply", slack.TypeMessageAgent, func(p *slack.MessagePayload) { p.Agent = &slack.Agent{Work: "w2", Intent: "i2"} }, true},
		{"tombstone", slack.TypeMessageDeleted, func(p *slack.MessagePayload) { p.Deleted, p.Text = true, "" }, false},
	}
	for _, c := range cases {
		p := msg
		if c.edit != nil {
			c.edit(&p)
		}
		if d := match(t, sc, event(t, c.typ, p, at.Add(time.Hour)), w); (d.Match && d.Deliver != extension.DeliverNone) != c.input || (d.Match && d.Deliver == extension.DeliverNone) != (c.name == "own reply") || d.Kind != "" || d.Renew != (c.typ == slack.TypeMessageHuman) {
			t.Fatalf("%s: %+v", c.name, d)
		}
	}
	removed := domain.AcceptedEvent{Event: domain.Event{Type: slack.TypeMessageRemoved, Source: ns, CorrelationKey: &domain.CorrelationKey{Source: ns, ExternalID: slack.ThreadKey(chanA, msg.Thread)}}}
	if d := match(t, sc, removed, w); d.Match {
		t.Fatal("removal delivered as input")
	}
}

// TestRouteKeepsWhatPredatesAConversationAsHistory: a conversation a reply
// started hears what was written from that reply on, and keeps in its history
// what came before, whenever each is found (issue #1419).
func TestRouteKeepsWhatPredatesAConversationAsHistory(t *testing.T) {
	sc := scopeWith(t, `,"start":"mention"`)
	joined := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	root, day := slack.TS(joined.Add(-20*24*time.Hour)), 24*time.Hour
	mention := slack.MessagePayload{TS: slack.TS(joined), Thread: root, User: alice, Text: "<@" + botUser + "> can you look?", Mentions: []string{botUser}}
	d := match(t, sc, event(t, slack.TypeMessageHuman, mention, joined.Add(time.Hour)), nil)
	key := domain.CorrelationKey{Source: ns, ExternalID: slack.JoinedKey(chanA, root, mention.TS)}
	if !d.Match || len(d.AttachKeys) != 1 || d.AttachKeys[0] != key {
		t.Fatalf("a mention partway through a thread: %+v, want the key %v", d, key)
	}
	if c, th, ts, ok := slack.ParseJoinedKey(key.ExternalID); !ok || c != chanA || th != root || ts != mention.TS {
		t.Fatalf("parsed %s %s %s %v", c, th, ts, ok)
	}
	thread := domain.CorrelationKey{Source: ns, ExternalID: slack.ThreadKey(chanA, root)}
	conversation := domain.Work{ID: "w1", Kind: slack.WorkKind, ScopeID: scope, State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{thread, key}}
	earlier := conversation
	earlier.CorrelationKeys = conversation.CorrelationKeys[:1]
	other := &slack.Agent{Work: "w2", Intent: "i2"}
	for _, c := range []struct {
		name    string
		work    domain.Work
		typ     string
		written time.Time
		edited  time.Time
		agent   *slack.Agent
		input   bool
	}{
		{"weeks before", conversation, slack.TypeMessageHuman, joined.Add(-19 * day), time.Time{}, nil, false},
		{"a second before", conversation, slack.TypeMessageHuman, joined.Add(-time.Second), time.Time{}, nil, false},
		{"another Work's reply before", conversation, slack.TypeMessageAgent, joined.Add(-day), time.Time{}, other, false},
		{"before, and edited before", conversation, slack.TypeMessageHuman, joined.Add(-19 * day), joined.Add(-18 * day), nil, false},
		{"before, but edited since", conversation, slack.TypeMessageHuman, joined.Add(-19 * day), joined.Add(time.Minute), nil, true},
		{"after, and before the mention was taken in", conversation, slack.TypeMessageHuman, joined.Add(time.Minute), time.Time{}, nil, true},
		{"another Work's reply after", conversation, slack.TypeMessageAgent, joined.Add(time.Minute), time.Time{}, other, true},
		{"before, for a conversation from before the key", earlier, slack.TypeMessageHuman, joined.Add(-19 * day), time.Time{}, nil, true},
	} {
		p := slack.MessagePayload{TS: slack.TS(c.written), Thread: root, User: alice, Text: "a detail", Agent: c.agent}
		if !c.edited.IsZero() {
			p.Edited = slack.TS(c.edited)
		}
		want := extension.DeliverNone
		if c.input {
			want = extension.DeliverRoute
		}
		if d := match(t, sc, event(t, c.typ, p, joined.Add(2*time.Hour)), &c.work); !d.Match || d.Deliver != want || d.Renew && !c.input {
			t.Fatalf("%s: %+v, want deliver %q", c.name, d, want)
		}
	}
	// Nothing comes before a thread's first message.
	top := slack.MessagePayload{TS: slack.TS(joined), User: alice, Text: mention.Text, Mentions: mention.Mentions}
	if d := match(t, sc, event(t, slack.TypeMessageHuman, top, joined), nil); !d.Match || len(d.AttachKeys) != 0 {
		t.Fatalf("a mention that starts a thread: %+v", d)
	}
}

func TestWebhookVerificationAndStatuses(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"type":"event_callback","team_id":"T0TEAM","event_id":"Ev123","event":{"type":"message"}}`)
	if _, err := slack.VerifyDelivery(secret, slacktest.Headers("wrong", body, now), body, now); err != slack.ErrSignature {
		t.Fatal("wrong secret verified")
	}
	if _, err := slack.VerifyDelivery("", slacktest.Headers("", body, now), body, now); err != slack.ErrSignature {
		t.Fatal("empty secret verified")
	}
	if _, err := slack.VerifyDelivery(secret, slacktest.Headers(secret, body, now.Add(-6*time.Minute)), body, now); err != slack.ErrSignature {
		t.Fatal("stale timestamp accepted (replay)")
	}
	v, err := slack.VerifyDelivery(secret, slacktest.Headers(secret, body, now), body, now)
	if err != nil || v.Delivery.ID != "Ev123" || v.Delivery.ContentType != slack.DeliveryContentType {
		t.Fatalf("verified delivery: %+v %v", v, err)
	}
	var pushed []extension.Delivery
	fail, failure := false, errors.New("busy")
	h := slack.WebhookHandler(func(context.Context) (string, error) { return secret, nil }, func(_ context.Context, d extension.Delivery) error {
		if fail {
			return failure
		}
		pushed = append(pushed, d)
		return nil
	}, func() time.Time { return now })
	serve := func(b []byte, hdr http.Header) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/slack", strings.NewReader(string(b)))
		req.Header = hdr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := serve(body, slacktest.Headers(secret, body, now)); w.Code != http.StatusOK || len(pushed) != 1 {
		t.Fatalf("accepted delivery: %d", w.Code)
	}
	if w := serve(body, slacktest.Headers("bad", body, now)); w.Code != http.StatusUnauthorized || len(pushed) != 1 {
		t.Fatalf("forged delivery: %d", w.Code)
	}
	challenge := []byte(`{"type":"url_verification","challenge":"abc123","token":"x"}`)
	if w := serve(challenge, slacktest.Headers(secret, challenge, now)); w.Code != http.StatusOK || w.Body.String() != "abc123" {
		t.Fatalf("url verification: %d %q", w.Code, w.Body.String())
	}
	if w := serve(challenge, slacktest.Headers("bad", challenge, now)); w.Code != http.StatusUnauthorized {
		t.Fatal("unsigned url verification answered")
	}
	limited := []byte(`{"type":"app_rate_limited","team_id":"T0TEAM","minute_rate_limited":1}`)
	if w := serve(limited, slacktest.Headers(secret, limited, now)); w.Code != http.StatusOK || len(pushed) != 1 {
		t.Fatalf("app_rate_limited: %d", w.Code)
	}
	fail = true
	if w := serve(body, slacktest.Headers(secret, body, now)); w.Code != http.StatusServiceUnavailable || w.Header().Get("X-Slack-No-Retry") != "" {
		t.Fatalf("unaccepted delivery must not be acknowledged: %d", w.Code)
	}
	failure = extension.ErrInvalid
	if w := serve(body, slacktest.Headers(secret, body, now)); w.Code != http.StatusUnprocessableEntity || w.Header().Get("X-Slack-No-Retry") != "1" {
		t.Fatalf("a delivery that can never be accepted must not be retried: %d %v", w.Code, w.Header())
	}
	bad := []byte(`{"type":"event_callback","event_id":"not-an-id"}`)
	if w := serve(bad, slacktest.Headers(secret, bad, now)); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed delivery: %d", w.Code)
	}
}

// A callback a forwarder held for ten minutes is judged at the receipt the
// host attests, the time the forwarder first received it: it is accepted,
// with that receipt time on its delivery, and the same request with no
// receipt (judged against now) is refused as a replay.
func TestHeldCallbackIsFreshAtItsAttestedReceipt(t *testing.T) {
	const secret = "s3cret"
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	held := now.Add(-10 * time.Minute)
	body := []byte(`{"type":"event_callback","team_id":"T0TEAM","event_id":"Ev123","event":{"type":"message"}}`)
	var pushed []extension.Delivery
	h := slack.WebhookHandler(func(context.Context) (string, error) { return secret, nil }, func(_ context.Context, d extension.Delivery) error {
		pushed = append(pushed, d)
		return nil
	}, func() time.Time { return now })
	serve := func(ctx context.Context) int {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/slack", strings.NewReader(string(body)))
		req.Header = slacktest.Headers(secret, body, held)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if code := serve(context.Background()); code != http.StatusUnauthorized || len(pushed) != 0 {
		t.Fatalf("held, no receipt: %d", code)
	}
	attested := extension.WithWebhookReceipt(context.Background(), extension.WebhookReceipt{ReceivedAt: held.Add(2 * time.Second), ForwardID: "fw-1"})
	if code := serve(attested); code != http.StatusOK || len(pushed) != 1 || !pushed[0].ReceivedAt.Equal(held.Add(2*time.Second)) {
		t.Fatalf("held, attested: %d %+v", code, pushed)
	}
}

func TestConfigValidation(t *testing.T) {
	ok := `{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C2","C1"]}`
	s, err := slack.ParseExtension([]byte(ok), nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Start != slack.StartAll || s.History != 336*time.Hour || s.StartWindow != 24*time.Hour || s.Refresh != time.Hour || s.Channels[0] != "C1" || !s.Watches("C2") || s.Watches("C3") {
		t.Fatalf("defaults: %+v", s)
	}
	for _, bad := range []string{
		`{"namespace":"core.x","scope":"support","team":"T1","channels":["C1"]}`,
		`{"namespace":"slack/T1","scope":"Support","team":"T1","channels":["C1"]}`,
		`{"namespace":"slack/T1","scope":"support","team":"t1","channels":["C1"]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":[]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1","C1"]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"start":"mention"}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"start":"sometimes"}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"history_hours":5000}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"history_hours":12,"start_window_hours":24}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"signing_secret":"unselected"}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"unknown":1}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"post":[{"binding":"nightly","channels":["C9"]}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"post":[{"binding":"nightly","channels":[]}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"post":[{"binding":"nightly","channels":["C1","C1"]}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"post":[{"binding":"Nightly","channels":["C1"]}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"post":[{"binding":"nightly","channels":["C1"]},{"binding":"nightly","channels":["C1"]}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"username":"Steve"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","username":"Steve"},{"binding":"engineer","username":"Sam"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","username":" Steve"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","username":"` + strings.Repeat("s", 81) + `"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","icon_emoji":"wrench"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","icon_url":"http://example.com/s.png"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","icon_emoji":":wrench:","icon_url":"https://example.com/s.png"}]}`,
		`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","username":"Steve","as_user":true}]}`,
	} {
		if _, err := slack.ParseExtension([]byte(bad), nil); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	posting, err := slack.ParseExtension([]byte(`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C2","C1"],"post":[{"binding":"nightly","channels":["C2"]}]}`), nil)
	if err != nil || !posting.MayPost("nightly", "C2") || posting.MayPost("nightly", "C1") || posting.MayPost("other", "C2") || !posting.Posts("C2") || posting.Posts("C1") {
		t.Fatalf("post grants: %+v %v", posting.Post, err)
	}
	named, err := slack.ParseExtension([]byte(`{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"],"identities":[{"binding":"engineer","username":"Steve","icon_emoji":":wrench:"},{"binding":"designer","icon_url":"https://example.com/d.png"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := named.IdentityOf("engineer"); !ok || id.Username != "Steve" || id.IconEmoji != ":wrench:" {
		t.Fatalf("engineer identity: %+v %v", id, ok)
	}
	if _, ok := named.IdentityOf("agent"); ok {
		t.Fatal("a binding without an identity has one")
	}
	if _, ok := named.IdentityOf(""); ok {
		t.Fatal("no binding has an identity")
	}
	if _, err := slack.ParseConnection([]byte(`{"api_url":"https://user:pw@slack.com/api"}`)); err == nil {
		t.Fatal("credentials in api_url accepted")
	}
	if c, err := slack.ParseConnection(nil); err != nil || c.APIURL != "https://slack.com/api" {
		t.Fatalf("connection default: %+v %v", c, err)
	}
}

func TestRenderEvent(t *testing.T) {
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	e := event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: slack.TS(at), User: alice, Text: "export fails", Files: []slack.File{{ID: "F1", Name: "log.txt"}}}, at)
	text, ok := slack.RenderEvent(e.Event)
	if !ok || !strings.Contains(text, "<@UALICE>") || !strings.Contains(text, "export fails") || !strings.Contains(text, "log.txt") ||
		!strings.Contains(text, "call "+slack.OpReply+` {"thread_ts": "`+slack.TS(at)+`", "text": …}`) {
		t.Fatalf("render: %q", text)
	}
	// It says that the name is all there is to see, and the call that reads
	// the file.
	if !strings.Contains(text, "You see only the file's name") || !strings.Contains(text, "call "+slack.OpFile+` {"thread_ts": "`+slack.TS(at)+`", "file_id": "F1", "save_to": …}`) {
		t.Fatalf("a file: %q", text)
	}
	if text, _ := slack.RenderEvent(event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: slack.TS(at), User: alice, Text: "export fails"}, at).Event); strings.Contains(text, slack.OpFile) || strings.Contains(text, "file") {
		t.Fatalf("no file: %q", text)
	}
	if _, ok := slack.RenderEvent(domain.Event{Type: "github.comment.human"}); ok {
		t.Fatal("rendered a foreign event")
	}
}

func TestReceiverConfig(t *testing.T) {
	base := `{"namespace":"slack/T1","scope":"support","team":"T1","channels":["C1"]`
	if s, err := slack.ParseExtension([]byte(base+`}`), nil); err != nil || s.Receiver != slack.ReceiverSocket {
		t.Fatalf("default receiver: %+v %v", s, err)
	}
	// Without its own signing_secret, an http entry takes its connection's
	// Request URL.
	if s, err := slack.ParseExtension([]byte(base+`,"receiver":"http"}`), nil); err != nil || s.Receiver != slack.ReceiverHTTP {
		t.Fatalf("http receiver on the connection's route: %v", err)
	}
	if s, err := slack.ParseExtension([]byte(base+`,"receiver":"http","signing_secret":"sig"}`), []string{"sig"}); err != nil || s.Receiver != slack.ReceiverHTTP {
		t.Fatalf("http receiver: %v", err)
	}
	if _, err := slack.ParseExtension([]byte(base+`,"receiver":"carrier-pigeon"}`), nil); err == nil {
		t.Fatal("unknown receiver")
	}
}

func TestRouteChannelsNarrowTheRoute(t *testing.T) {
	sc := scopeWith(t, "")
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	root := event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: slack.TS(written), User: alice, Text: "help"}, written)
	route := func(cfg string) domain.Route {
		return domain.Route{Name: "r", Handler: "slack", Config: domain.Payload{Data: json.RawMessage(cfg)}}
	}
	for cfg, want := range map[string]bool{
		``:                               true,
		`{}`:                             true,
		`{"channels":["` + chanA + `"]}`: true,
		`{"channels":["` + chanB + `"]}`: false,
		`{"channels":["` + chanB + `","` + chanA + `"]}`: true,
		`{"channels":"` + chanA + `"}`:                   false,
	} {
		for _, w := range []*domain.Work{nil, {ID: "w", Kind: slack.WorkKind, CorrelationKeys: ownThread(chanA, slack.TS(written))}} {
			d, err := registered().Match(context.Background(), extension.RouteInput{Event: root, Scope: sc, Work: w, Route: route(cfg)})
			if err != nil || d.Match != want {
				t.Fatalf("config %q (work %v): match %v, want %v (%v)", cfg, w != nil, d.Match, want, err)
			}
		}
	}
	for cfg, ok := range map[string]bool{
		`{}`:                             true,
		`{"channels":["` + chanA + `"]}`: true,
		`{"channels":["#support"]}`:      false,
		`{"channels":["` + chanA + `","` + chanA + `"]}`: false,
		`{"channel":["` + chanA + `"]}`:                  false,
	} {
		if err := slack.ValidateRoute(json.RawMessage(cfg)); (err == nil) != ok {
			t.Fatalf("ValidateRoute(%s) = %v, want ok %v", cfg, err, ok)
		}
	}
}

// A thread's Work says what it is: the first line of its first message
// without mention tokens, who wrote it and a link to the thread; an edit
// of that message updates it, and a reply does not.
func TestRouteDisplay(t *testing.T) {
	sc := scopeWith(t, "")
	now := time.Now()
	ts := slackTS(now)
	root := event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: ts, User: "U0EXAMPLE", Text: "<@" + botUser + ">  can you   look at the example build?\nIt fails."}, now)
	d := match(t, sc, root, nil)
	if !d.Match || d.Display == nil || d.Display.Title != "can you look at the example build?" || d.Display.Requester != "U0EXAMPLE" {
		t.Fatalf("display %+v", d.Display)
	}
	if len(d.Display.Links) != 1 || d.Display.Links[0].URL != "https://app.slack.com/client/"+team+"/"+chanA+"/thread/"+chanA+"-"+ts {
		t.Fatalf("links %+v", d.Display.Links)
	}
	if err := extension.ValidateDisplay(d.Display); err != nil {
		t.Fatal(err)
	}
	w := &domain.Work{ID: "w", Kind: slack.WorkKind, Display: d.Display, CorrelationKeys: ownThread(chanA, ts)}
	reply := event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: slackTS(now.Add(time.Second)), Thread: ts, User: "U0EXAMPLE", Text: "any news?"}, now)
	if d := match(t, sc, reply, w); !d.Match || d.Display != nil {
		t.Fatalf("a reply changed the display: %+v", d)
	}
	if d := match(t, sc, root, &domain.Work{ID: "w", Kind: slack.WorkKind, CorrelationKeys: ownThread(chanA, ts)}); !d.Match || d.Display == nil || d.Display.Title != "can you look at the example build?" {
		t.Fatalf("the first message for Work without a display: %+v", d.Display)
	}
	if d := match(t, sc, root, w); !d.Match || d.Display != nil {
		t.Fatalf("the first message again changed the display: %+v", d)
	}
	edited := event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: ts, User: "U0EXAMPLE", Text: "look at the example deploy instead", Edited: slackTS(now)}, now)
	if d := match(t, sc, edited, w); !d.Match || d.Display == nil || d.Display.Title != "look at the example deploy instead" {
		t.Fatalf("an edit of the first message: %+v", d.Display)
	}
}

func slackTS(at time.Time) string {
	return strconv.FormatInt(at.Unix(), 10) + "." + fmt.Sprintf("%06d", at.Nanosecond()/1000)
}

func openedEvent(t *testing.T, channel, ts string) domain.AcceptedEvent {
	t.Helper()
	data, _ := json.Marshal(slack.ThreadOpened{Namespace: ns, Team: team, Channel: channel, TS: ts})
	return domain.AcceptedEvent{Event: domain.Event{ID: "opened", Type: slack.TypeThreadOpened, Source: ns, DeliveryID: "d", WorkID: "job",
		Data: domain.Payload{Schema: slack.SchemaThreadOpened, Data: data}}}
}

// A thread a Work posted is attached to it without being its input, only in
// a channel the entry lets a binding post in; replies in it then go to the
// binding that Work runs on, whichever slack route takes them.
func TestRouteAttachesAPostedThread(t *testing.T) {
	sc := scopeWith(t, `,"post":[{"binding":"nightly","channels":["`+chanA+`"]}]`)
	job := &domain.Work{ID: "job", Kind: "schedule.job", State: domain.WorkRunning}
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ts := slack.TS(written)
	d := match(t, sc, openedEvent(t, chanA, ts), job)
	want := domain.CorrelationKey{Source: ns, ExternalID: slack.ThreadKey(chanA, ts)}
	if !d.Match || d.Deliver != extension.DeliverNone || len(d.AttachKeys) != 1 || d.AttachKeys[0] != want {
		t.Fatalf("a posted thread was not attached alone: %+v", d)
	}
	if d := match(t, sc, openedEvent(t, chanA, ts), nil); d.Match {
		t.Fatalf("a posted thread with no Work to attach to matched: %+v", d)
	}
	// The binding that posted it is recorded beside the thread, when its
	// post config lets it post there.
	for binding, keys := range map[string]int{"nightly": 2, "other": 1} {
		e := openedEvent(t, chanA, ts)
		e.Event.Data.Data, _ = json.Marshal(slack.ThreadOpened{Namespace: ns, Team: team, Channel: chanA, TS: ts, Binding: binding})
		if d := match(t, sc, e, job); !d.Match || len(d.AttachKeys) != keys || keys == 2 && d.AttachKeys[1].ExternalID != slack.PostedKey(chanA, ts, binding) {
			t.Fatalf("a thread %s posted: %+v", binding, d)
		}
	}
	forged := openedEvent(t, chanA, ts)
	forged.Event.Source = "execution/x"
	if d := match(t, sc, forged, job); d.Match {
		t.Fatalf("a posted thread from an execution's emit was attached: %+v", d)
	}
	if d := match(t, scopeWith(t, ""), openedEvent(t, chanA, ts), job); d.Match {
		t.Fatalf("a thread in a channel no binding may post in was attached: %+v", d)
	}

	reply := slack.MessagePayload{TS: slack.TS(written.Add(time.Minute)), Thread: ts, User: alice, Text: "why?"}
	owned := *job
	owned.CorrelationKeys = []domain.CorrelationKey{want}
	narrowed := extension.RouteInput{Event: event(t, slack.TypeMessageHuman, reply, written.Add(time.Minute)), Scope: sc, Work: &owned,
		Route: domain.Route{Config: domain.Payload{Data: json.RawMessage(`{"channels":["C0OTHER"]}`)}}}
	d, err := registered().Match(context.Background(), narrowed)
	if err != nil || !d.Match || d.Deliver != extension.DeliverCurrent {
		t.Fatalf("a reply to a job's post did not go to its binding: %+v %v", d, err)
	}
	conversation := &domain.Work{ID: "conv", Kind: slack.WorkKind, State: domain.WorkReady, Display: &domain.WorkDisplay{Title: "x"}, CorrelationKeys: ownThread(chanA, ts)}
	if d := match(t, sc, event(t, slack.TypeMessageHuman, reply, written.Add(time.Minute)), conversation); !d.Match || d.Deliver != extension.DeliverRoute {
		t.Fatalf("a conversation's input left the route's binding: %+v", d)
	}
}

// A person's message in the thread of a finished Work's post opens its
// successor only when the post config of the binding that posted it opts
// in (follow_up), with only the grants it names, run where that Work ran,
// with a generation key naming the thread and binding; the generation
// after it numbers on. Without the opt-in, for a thread whose poster is
// unknown, and for an edit, another Work's reply or a deletion, nothing opens.
// A successor answers only the thread that opened it.
func TestRouteSucceedsAFinishedPoster(t *testing.T) {
	sc := scopeWith(t, `,"post":[{"binding":"nightly","channels":["`+chanA+`"],"follow_up":{"grants":["read"]}},{"binding":"quiet","channels":["`+chanA+`"]}]`)
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ts := slack.TS(written)
	thread := domain.CorrelationKey{Source: ns, ExternalID: slack.ThreadKey(chanA, ts)}
	posted := func(binding string) domain.CorrelationKey {
		return domain.CorrelationKey{Source: ns, ExternalID: slack.PostedKey(chanA, ts, binding)}
	}
	job := &domain.Work{ID: "job", Kind: "schedule.job", State: domain.WorkCompleted, CorrelationKeys: []domain.CorrelationKey{thread, posted("nightly")},
		Context: domain.Payload{Schema: "json", Data: json.RawMessage(`{"model":"m"}`)}, Grants: []string{"write"}}
	reply := slack.MessagePayload{TS: slack.TS(written.Add(time.Minute)), Thread: ts, User: alice, Text: "Which tests failed?"}
	ask := func(w *domain.Work) extension.RouteDecision {
		return match(t, sc, event(t, slack.TypeMessageHuman, reply, written.Add(time.Minute)), w)
	}
	d := ask(job)
	gen := domain.CorrelationKey{Source: ns, ExternalID: slack.GenerationKey(chanA, ts, "nightly", 2)}
	if !d.Match || !d.Successor || d.CreateID != "job/g2" || d.Kind != "schedule.job" || d.Deliver != extension.DeliverCurrent ||
		len(d.AttachKeys) != 1 || d.AttachKeys[0] != gen || string(d.Context.Data) != `{"model":"m"}` || len(d.Grants) != 1 || d.Grants[0] != "read" || d.Display == nil {
		t.Fatalf("a reply to a finished job's post did not open its successor with the follow-up's grants: %+v", d)
	}
	if c, th, b, n, ok := slack.ParsePostedKey(gen.ExternalID); !ok || c != chanA || th != ts || b != "nightly" || n != 2 {
		t.Fatalf("the generation key does not name the thread and binding: %q %q %q %d %v", c, th, b, n, ok)
	}
	second := &domain.Work{ID: "job/g2", Kind: "schedule.job", State: domain.WorkCompleted, CorrelationKeys: []domain.CorrelationKey{gen}}
	if d := ask(second); !d.Successor || d.CreateID != "job/g3" || d.AttachKeys[0].ExternalID != slack.GenerationKey(chanA, ts, "nightly", 3) {
		t.Fatalf("the next generation is not numbered on: %+v", d)
	}
	// The negative controls: a binding that did not opt in, a post whose
	// binding is unknown, and the same post once the opt-in is removed.
	quiet := *job
	quiet.CorrelationKeys = []domain.CorrelationKey{thread, posted("quiet")}
	unknown := *job
	unknown.CorrelationKeys = []domain.CorrelationKey{thread}
	for name, w := range map[string]*domain.Work{"a binding without follow_up": &quiet, "an unknown poster": &unknown} {
		if d := ask(w); d.Successor || d.Match {
			t.Fatalf("%s opened a successor: %+v", name, d)
		}
	}
	if d := match(t, scopeWith(t, `,"post":[{"binding":"nightly","channels":["`+chanA+`"]}]`), event(t, slack.TypeMessageHuman, reply, written.Add(time.Minute)), job); d.Successor {
		t.Fatalf("a follow-up opened once the opt-in was removed: %+v", d)
	}
	running := *job
	running.State = domain.WorkRunning
	if d := ask(&running); d.Successor || d.Deliver != extension.DeliverCurrent || !d.Renew {
		t.Fatalf("a reply to live Work's post opened a successor: %+v", d)
	}
	edited := reply
	edited.Edited = slack.TS(written.Add(2 * time.Minute))
	other := reply
	other.Agent = &slack.Agent{Work: "w2", Intent: "i2"}
	for name, e := range map[string]domain.AcceptedEvent{
		"edit":            event(t, slack.TypeMessageHuman, edited, written.Add(2*time.Minute)),
		"another's reply": event(t, slack.TypeMessageAgent, other, written.Add(time.Minute)),
		"deletion":        event(t, slack.TypeMessageDeleted, reply, written.Add(time.Minute)),
	} {
		if d := match(t, sc, e, job); d.Successor {
			t.Fatalf("%s opened a successor: %+v", name, d)
		}
	}
	// A live successor answers its own thread, not another thread its
	// predecessor posted, whose question the Slack tools would answer in
	// the wrong one. It isn't skipped, or the successor's Wait would take it.
	live := *second
	live.State = domain.WorkReady
	if d := ask(&live); !d.Match || d.Deliver != extension.DeliverCurrent {
		t.Fatalf("a question in the successor's own thread did not reach it: %+v", d)
	}
	elsewhere := slack.MessagePayload{TS: slack.TS(written.Add(2 * time.Hour)), Thread: slack.TS(written.Add(time.Hour)), User: alice, Text: "And this one?"}
	if d := match(t, sc, event(t, slack.TypeMessageHuman, elsewhere, written.Add(2*time.Hour)), &live); !d.Match || d.Deliver != extension.DeliverNone {
		t.Fatalf("a question in another thread of the job's reached its successor: %+v", d)
	}
	for _, k := range []string{slack.PostedKey(chanA, ts, "nightly") + "/generation/1", slack.PostedKey(chanA, ts, "nightly") + "/generation/02", slack.ThreadKey(chanA, ts) + "/g2", slack.ThreadKey(chanA, ts) + "/posted/Bad"} {
		if _, _, ok := slack.ParseOwnedKey(k); ok {
			t.Fatalf("%q parsed as a thread owner's key", k)
		}
	}
}

// A person's new message that mentions the app, in the thread of a conversation
// that has ended, however it ended, opens another there (issue #1847): on the
// route's binding, with a key of its own that names the thread and the message,
// and nothing else of the Work it succeeds. In a direct message any new message
// does. Nothing else opens one, and the trace says why.
func TestRouteReopensAnEndedConversation(t *testing.T) {
	const direct = `,"direct_messages":{"users":["` + alice + `"]}`
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ts, later := slack.TS(written), written.Add(24*time.Hour)
	mention := slack.MessagePayload{TS: slack.TS(later), Thread: ts, User: bob, Text: "<@" + botUser + "> and the refund?", Mentions: []string{botUser}}
	in := func(channel string, keys ...domain.CorrelationKey) domain.Work {
		return domain.Work{ID: "conv", Kind: slack.WorkKind, ScopeID: scope, State: domain.WorkCompleted, CorrelationKeys: append(ownThread(channel, ts), keys...),
			Context: domain.Payload{Schema: "json", Data: json.RawMessage(`{"model":"m"}`)}, Grants: []string{"write"}, Display: &domain.WorkDisplay{Title: "x"}}
	}
	key := func(channel, joined string) domain.CorrelationKey {
		return domain.CorrelationKey{Source: ns, ExternalID: slack.JoinedKey(channel, ts, joined)}
	}
	opens := func(name, channel string, d extension.RouteDecision, title string) {
		t.Helper()
		if !d.Match || !d.Successor || d.Kind != slack.WorkKind || d.Deliver != extension.DeliverRoute || d.CreateID != "" ||
			len(d.AttachKeys) != 1 || d.AttachKeys[0] != key(channel, mention.TS) || len(d.Context.Data) != 0 || len(d.Grants) != 0 ||
			d.Display == nil || d.Display.Title != title {
			t.Errorf("%s: %+v, want a new conversation about %q", name, d, title)
		}
	}
	for _, start := range []string{"all", "mention"} {
		sc := scopeWith(t, `,"start":"`+start+`"`+direct)
		for _, state := range []domain.WorkState{domain.WorkCompleted, domain.WorkFailed, domain.WorkCancelled} {
			w := in(chanA)
			w.State = state
			opens("start "+start+", "+string(state), chanA, match(t, sc, event(t, slack.TypeMessageHuman, mention, later), &w), "and the refund?")
		}
	}
	sc := scopeWith(t, direct)
	partway := in(chanA, key(chanA, slack.TS(written.Add(time.Hour))))
	opens("one a mention started partway", chanA, match(t, sc, event(t, slack.TypeMessageHuman, mention, later), &partway), "and the refund?")
	second := in(chanA)
	second.CorrelationKeys = []domain.CorrelationKey{key(chanA, slack.TS(written.Add(time.Hour)))}
	opens("one that succeeded another", chanA, match(t, sc, event(t, slack.TypeMessageHuman, mention, later), &second), "and the refund?")
	typo := mention
	typo.Edited = slack.TS(later.Add(time.Minute))
	opens("a mention first seen once edited", chanA, match(t, sc, event(t, slack.TypeMessageHuman, typo, later.Add(time.Hour)), &partway), "and the refund?")
	plain := slack.MessagePayload{TS: mention.TS, Thread: ts, User: alice, Text: "And the refund?"}
	dm := in(dmAlice)
	opens("a direct message", dmAlice, match(t, sc, dmEvent(t, dmAlice, plain, later), &dm), "And the refund?")

	// The new conversation hears its thread from the mention on, and keeps
	// what came before as history.
	live := domain.Work{ID: "next", Kind: slack.WorkKind, ScopeID: scope, State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{key(chanA, mention.TS)}}
	for at, want := range map[time.Time]extension.RouteDelivery{later.Add(-time.Hour): extension.DeliverNone, later.Add(time.Hour): extension.DeliverRoute} {
		p := plain
		p.TS = slack.TS(at)
		if d := match(t, sc, event(t, slack.TypeMessageHuman, p, later.Add(2*time.Hour)), &live); !d.Match || d.Successor || d.Deliver != want {
			t.Errorf("a reply written at %v: %+v, want deliver %q", at, d, want)
		}
	}

	// The thread of a post the conversation made elsewhere isn't its own, and
	// its key order is what says so.
	post := in(chanA)
	post.CorrelationKeys = []domain.CorrelationKey{{Source: ns, ExternalID: slack.ThreadKey(chanB, slack.TS(written.Add(-time.Hour)))}, {Source: ns, ExternalID: slack.ThreadKey(chanA, ts)}}
	outside, cheers, other := mention, plain, mention
	outside.External = true
	other.User, other.Agent = "", &slack.Agent{Work: "w2", Intent: "i2"}
	early := mention
	early.TS = slack.TS(written.Add(time.Minute))
	stranger := plain
	stranger.User = bob
	seen := func(e domain.AcceptedEvent) domain.AcceptedEvent { e.Event.Revises = true; return e }
	human := func(p slack.MessagePayload) domain.AcceptedEvent { return event(t, slack.TypeMessageHuman, p, later) }
	own, bobs := in(chanA), in(dmBob)
	for _, c := range []struct {
		name  string
		extra string
		e     domain.AcceptedEvent
		w     *domain.Work
		why   string
	}{
		{"no mention", direct, human(cheers), &own, "does not mention the app"},
		{"no mention, with start mention", `,"start":"mention"`, human(cheers), &own, "does not mention the app"},
		{"somebody not admitted", direct, human(outside), &own, "admit.authors"},
		{"an edit that adds a mention", direct, seen(human(typo)), &own, "seen before"},
		{"a mention seen before", direct, seen(human(mention)), &own, "seen before"},
		{"a mention found late", direct, event(t, slack.TypeMessageHuman, mention, later.Add(25*time.Hour)), &own, "older than the start window"},
		{"a mention from before it joined", `,"start_window_hours":48`, human(early), &partway, "before the conversation joined"},
		{"another agent's reply", direct, event(t, slack.TypeMessageAgent, other, later), &own, ""},
		{"a bot's message", direct, event(t, slack.TypeMessageBot, other, later), &own, ""},
		{"a deleted mention", direct, event(t, slack.TypeMessageDeleted, mention, later), &own, ""},
		{"the thread of a post it made", direct, human(mention), &post, "a thread it posted"},
		{"a direct message by somebody not admitted", direct, dmEvent(t, dmBob, stranger, later), &bobs, "direct_messages"},
		{"a direct message once they are off", "", dmEvent(t, dmAlice, plain, later), &dm, "does not turn direct messages on"},
		{"a direct message found late", direct, dmEvent(t, dmAlice, plain, later.Add(25*time.Hour)), &dm, "older than the start window"},
	} {
		if d := match(t, scopeWith(t, c.extra), c.e, c.w); d.Successor || !strings.Contains(d.Reason, c.why) {
			t.Errorf("%s: %+v, want nothing opened, because %q", c.name, d, c.why)
		}
	}
	// Without bot_user_id nobody can say who was mentioned.
	unknown := scopeWith(t, "")
	unknown.Config.Data = []byte(strings.ReplaceAll(string(unknown.Config.Data), `,"bot_user_id":"`+botUser+`"`, ""))
	if d := match(t, unknown, human(mention), &own); d.Match || !strings.Contains(d.Reason, "bot_user_id") {
		t.Errorf("an entry without bot_user_id: %+v", d)
	}
}

// A message that comes again only because a file of it was deleted is nobody's
// question: it starts nothing, isn't input and renews nothing. One first seen
// without its file is a message like any other, and so is an edited one, since
// the edit may be what is new.
func TestRouteALostFileIsNotNews(t *testing.T) {
	sc := scopeWith(t, `,"post":[{"binding":"nightly","channels":["`+chanA+`"],"follow_up":{}}]`)
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ts := slack.TS(written)
	root := slack.MessagePayload{TS: ts, User: alice, Text: "What does this say?", Files: []slack.File{{ID: "F1", NotFound: true}}}
	reply := root
	reply.TS, reply.Thread = slack.TS(written.Add(time.Minute)), ts
	kept := reply
	kept.Files = []slack.File{{ID: "F1", Name: "a.pdf"}}
	edited := reply
	edited.Edited = slack.TS(written.Add(2 * time.Minute))
	conversation := &domain.Work{ID: "conv", Kind: slack.WorkKind, State: domain.WorkWaiting, Display: &domain.WorkDisplay{Title: "x"}, CorrelationKeys: ownThread(chanA, ts)}
	finished := &domain.Work{ID: "job", Kind: "schedule.job", State: domain.WorkCompleted, CorrelationKeys: []domain.CorrelationKey{
		{Source: ns, ExternalID: slack.ThreadKey(chanA, ts)}, {Source: ns, ExternalID: slack.PostedKey(chanA, ts, "nightly")}}}
	for _, c := range []struct {
		name    string
		p       slack.MessagePayload
		revises bool
		work    *domain.Work
		input   bool
	}{
		{"first seen, in no thread", root, false, nil, true},
		{"seen before, in no thread", root, true, nil, false},
		{"first seen, in a conversation", reply, false, conversation, true},
		{"seen before, in a conversation", reply, true, conversation, false},
		{"seen before, with its file", kept, true, conversation, true},
		{"seen before, and edited", edited, true, conversation, true},
		{"first seen, after the job finished", reply, false, finished, true},
		{"seen before, after the job finished", reply, true, finished, false},
	} {
		e := event(t, slack.TypeMessageHuman, c.p, written.Add(3*time.Minute))
		e.Event.Revises = c.revises
		d := match(t, sc, e, c.work)
		if input := d.Match && d.Deliver != extension.DeliverNone; input != c.input {
			t.Errorf("%s: %+v, want input %v", c.name, d, c.input)
		}
		if !c.input && (d.Successor || d.Renew || d.Match != (c.work != nil)) {
			t.Errorf("%s: %+v, want it only in the Work's history", c.name, d)
		}
	}
}

// A person's message renews a Work's spent retries only when the entry
// would let that person start it: anyone in a watched channel, a sender
// direct_messages admits, and in a post's thread, one whose binding opted in
// to follow-ups. The rest is still input.
func TestRouteRenewsOnlyForWhoMayStartTheWork(t *testing.T) {
	sc := scopeWith(t, `,"direct_messages":{"users":["`+alice+`"]},"post":[{"binding":"nightly","channels":["`+chanA+`"],"follow_up":{}},{"binding":"quiet","channels":["`+chanA+`"]}]`)
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ts := slack.TS(written)
	conversation := func(channel string) domain.Work {
		return domain.Work{ID: "conv", Kind: slack.WorkKind, State: domain.WorkReady, CorrelationKeys: ownThread(channel, ts)}
	}
	posted := func(binding string) domain.Work {
		return domain.Work{ID: "job", Kind: "schedule.job", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{
			{Source: ns, ExternalID: slack.ThreadKey(chanA, ts)}, {Source: ns, ExternalID: slack.PostedKey(chanA, ts, binding)}}}
	}
	for _, c := range []struct {
		name, channel, user string
		work                domain.Work
		renew               bool
	}{
		{"a watched channel", chanA, bob, conversation(chanA), true},
		{"an admitted direct message", dmAlice, alice, conversation(dmAlice), true},
		{"a direct message from someone not admitted", dmBob, bob, conversation(dmBob), false},
		{"a post whose binding takes follow-ups", chanA, bob, posted("nightly"), true},
		{"a post whose binding does not", chanA, bob, posted("quiet"), false},
	} {
		p := slack.MessagePayload{Channel: c.channel, TS: slack.TS(written.Add(time.Minute)), Thread: ts, User: c.user, Text: "try again"}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		e := event(t, slack.TypeMessageHuman, p, written.Add(time.Minute))
		e.Event.CorrelationKey.ExternalID = slack.ThreadKey(c.channel, ts)
		e.Event.Data.Data = data
		if d := match(t, sc, e, &c.work); !d.Match || d.Renew != c.renew {
			t.Fatalf("%s: %+v, want input with renew %v", c.name, d, c.renew)
		}
	}
}
