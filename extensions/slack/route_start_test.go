package slack_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/slack"
)

// routed asks the scope's slack routes, in order, as the host does, and says
// which took the message.
func routed(t *testing.T, sc domain.Scope, e domain.AcceptedEvent, w *domain.Work) (string, extension.RouteDecision, string) {
	t.Helper()
	var why []string
	for _, r := range sc.Routes {
		if r.Handler != slack.Type {
			continue
		}
		d, err := registered().Match(context.Background(), extension.RouteInput{Event: e, Scope: sc, Work: w, Route: r})
		if err != nil {
			t.Fatal(err)
		}
		if d.Match {
			return r.Name, d, d.Reason
		}
		why = append(why, r.Name+": "+d.Reason)
	}
	return "", extension.RouteDecision{}, strings.Join(why, "\n")
}

func withRoutes(t *testing.T, entry string, nameConfig ...string) domain.Scope {
	t.Helper()
	sc := scopeWith(t, entry)
	sc.Routes = []domain.Route{{Name: "job", Handler: "schedule"}}
	for i := 0; i < len(nameConfig); i += 2 {
		sc.Routes = append(sc.Routes, domain.Route{Name: nameConfig[i], Handler: slack.Type, Binding: nameConfig[i], Config: domain.Payload{Data: json.RawMessage(nameConfig[i+1])}})
	}
	return sc
}

// A route's start holds for the channels it takes, whichever route is asked:
// what it refuses starts nothing on the catch-all after it.
func TestRouteSetsTheStartOfItsChannels(t *testing.T) {
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	plain := slack.MessagePayload{TS: slack.TS(written), User: alice, Text: "help"}
	mention := plain
	mention.Mentions = []string{botUser}
	a, b := `"channels":["`+chanA+`"]`, `"channels":["`+chanB+`"]`
	both := `,"start":"all"`
	for _, c := range []struct {
		name, entry    string
		routes         []string
		plain, mention string // the route that takes each
	}{
		{"mention-only before a catch-all", both, []string{"quiet", `{` + a + `,"start":"mention"}`, "rest", `{}`}, "", "quiet"},
		{"all, in an entry of mentions", `,"start":"mention"`, []string{"busy", `{` + a + `,"start":"all"}`, "rest", `{}`}, "busy", "busy"},
		{"the first route that takes the channel decides, by the entry's start", `,"start":"mention"`, []string{"first", `{` + a + `}`, "second", `{` + a + `,"start":"all"}`}, "", "first"},
		{"another channel's start", both, []string{"other", `{` + b + `,"start":"mention"}`, "rest", `{}`}, "rest", "rest"},
		{"a route after it", both, []string{"rest", `{}`, "late", `{` + a + `,"start":"mention"}`}, "rest", "rest"},
		{"no start", both, []string{"rest", `{}`}, "rest", "rest"},
		{"somebody else's start", both, []string{"bob", `{` + a + `,"start":"mention","users":["` + bob + `"]}`, "rest", `{}`}, "rest", "rest"},
	} {
		sc := withRoutes(t, c.entry, c.routes...)
		for p, want := range map[*slack.MessagePayload]string{&plain: c.plain, &mention: c.mention} {
			got, _, why := routed(t, sc, event(t, slack.TypeMessageHuman, *p, written), nil)
			if got != want {
				t.Errorf("%s: mention %v went to %q, want %q (%s)", c.name, p == &mention, got, want, why)
			}
			if c.name == "mention-only before a catch-all" && p == &plain && strings.Count(why, "which route quiet sets") != 2 {
				t.Errorf("the trace doesn't say which route's start refused it: %s", why)
			}
		}
	}
	// A reply in a conversation is input with or without a mention.
	sc := withRoutes(t, both, "quiet", `{`+a+`,"start":"mention"}`, "rest", `{}`)
	w := &domain.Work{ID: "w1", Kind: slack.WorkKind, ScopeID: scope, Route: "quiet", CorrelationKeys: ownThread(chanA, plain.TS)}
	reply := slack.MessagePayload{TS: slack.TS(written.Add(time.Minute)), Thread: plain.TS, User: bob, Text: "more"}
	if got, d, why := routed(t, sc, event(t, slack.TypeMessageHuman, reply, written.Add(time.Minute)), w); got != "quiet" || d.Deliver != extension.DeliverRoute || !d.Renew {
		t.Errorf("a reply went to %q: %+v (%s)", got, d, why)
	}
}

// A route's users start conversations on it, everyone else's message is the
// next route's, and a conversation stays where it began whoever writes in it.
func TestRouteUsersLimitWhoStarts(t *testing.T) {
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ts := slack.TS(written)
	sc := withRoutes(t, "", "team", `{"channels":["`+chanA+`"],"users":["`+alice+`"]}`, "rest", `{}`)
	root := func(user string) domain.AcceptedEvent {
		return event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: ts, User: user, Text: "help"}, written)
	}
	for user, want := range map[string]string{alice: "team", bob: "rest"} {
		if got, _, why := routed(t, sc, root(user), nil); got != want {
			t.Errorf("%s's message went to %q, want %q (%s)", user, got, want, why)
		}
	}
	alone := withRoutes(t, "", "team", `{"users":["`+alice+`"]}`)
	if got, _, why := routed(t, alone, root(bob), nil); got != "" || !strings.Contains(why, bob) || !strings.Contains(why, "users") {
		t.Errorf("with no other route it went to %q: %s", got, why)
	}
	// It adds nobody to those the entry admits.
	outside := slack.MessagePayload{TS: ts, User: carol, Text: "help", External: true}
	if got, _, why := routed(t, withRoutes(t, "", "team", `{"users":["`+carol+`"]}`), event(t, slack.TypeMessageHuman, outside, written), nil); got != "" || !strings.Contains(why, "admit.authors") {
		t.Errorf("a route let in somebody the entry doesn't admit: %q (%s)", got, why)
	}

	reply := func(user string) domain.AcceptedEvent {
		return event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: slack.TS(written.Add(time.Minute)), Thread: ts, User: user, Text: "<@" + botUser + "> more", Mentions: []string{botUser}}, written.Add(time.Minute))
	}
	work := func(route string, state domain.WorkState) *domain.Work {
		return &domain.Work{ID: "w1", Kind: slack.WorkKind, ScopeID: scope, Route: route, State: state, CorrelationKeys: ownThread(chanA, ts)}
	}
	for _, c := range []struct {
		name, began, user, want string
		state                   domain.WorkState
		renew, successor        bool
	}{
		{"a listed person's own", "team", alice, "team", domain.WorkReady, true, false},
		{"somebody else in it, who renews no retries", "team", bob, "team", domain.WorkReady, false, false},
		{"one that fell through", "rest", bob, "rest", domain.WorkReady, true, false},
		{"a listed person in one that fell through", "rest", alice, "rest", domain.WorkReady, true, false},
		{"one whose route is gone", "old", bob, "team", domain.WorkReady, false, false},
		{"asked again by a listed person", "rest", alice, "team", domain.WorkCompleted, false, true},
		{"asked again by somebody else", "team", bob, "rest", domain.WorkCompleted, false, true},
	} {
		got, d, why := routed(t, sc, reply(c.user), work(c.began, c.state))
		if got != c.want || d.Renew != c.renew || d.Successor != c.successor || d.Deliver != extension.DeliverRoute {
			t.Errorf("%s: went to %q, want %q: %+v (%s)", c.name, got, c.want, d, why)
		}
	}
}

func TestRouteStartAndUsersConfig(t *testing.T) {
	for cfg, ok := range map[string]bool{
		`{"start":"mention"}`: true,
		`{"start":"all","channels":["` + chanA + `"],"direct_messages":true}`: true,
		`{"users":["` + alice + `"],"direct_messages":true}`:                  true,
		`{"start":"never"}`:                           false,
		`{"start":"all","direct_messages":true}`:      false,
		`{"users":["alice"]}`:                         false,
		`{"users":["` + alice + `","` + alice + `"]}`: false,
	} {
		if err := slack.ValidateRoute(json.RawMessage(cfg)); (err == nil) != ok {
			t.Errorf("ValidateRoute(%s) = %v, want ok %v", cfg, err, ok)
		}
	}
	// A mention can't be told without bot_user_id, and the trace says so.
	sc := withRoutes(t, "", "quiet", `{"start":"mention"}`)
	sc.Config.Data = json.RawMessage(strings.Replace(string(sc.Config.Data), `"bot_user_id":"`+botUser+`"`, `"start":"all"`, 1))
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	p := slack.MessagePayload{TS: slack.TS(written), User: alice, Text: "help", Mentions: []string{botUser}}
	if got, _, why := routed(t, sc, event(t, slack.TypeMessageHuman, p, written), nil); got != "" || !strings.Contains(why, "bot_user_id") {
		t.Errorf("went to %q: %s", got, why)
	}
}
