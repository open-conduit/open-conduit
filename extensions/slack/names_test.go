package slack_test

import (
	"context"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/slack"
)

// A message pushed or reconciled leaves its author's name where the route
// reads it, and never in the observation, whose identity a rename must not
// change.
func TestIngressLearnsWhoWrote(t *testing.T) {
	f := newFixture(t, "", slack.IngressOptions{})
	f.fake.SetUserName(alice, "Alice Example")
	root := f.fake.Post(chanA, alice, "can you look at the build?")
	f.sync()
	pushed := f.push(f.fake.MessageEvent(chanA, root)).Observations[0]
	if got := f.client.KnownName(alice); got != "Alice Example" {
		t.Fatalf("after a push alice is %q", got)
	}
	f.fake.SetUserName(alice, "Alice Renamed")
	f.clock.Add(2 * time.Hour)
	sameIdentity(t, "renamed", pushed, byItem(f.scan())[pushed.ID])
	if got := f.client.KnownName(alice); got != "Alice Renamed" {
		t.Fatalf("after a reconcile alice is %q", got)
	}
}

// Reconcile reads only the names of people whose message may start Work now,
// however many wrote in the window.
func TestReconcileNamesOnlyWhoMayStart(t *testing.T) {
	f := newFixture(t, `,"start":"mention"`, slack.IngressOptions{})
	f.fake.SetUserName(alice, "Alice")
	f.fake.SetUserName(bob, "Bob")
	f.fake.Post(chanA, bob, "lunch?")
	f.fake.Post(chanA, alice, "<@"+botUser+"> can you help?")
	f.sync()
	f.scan()
	if a, b := f.client.KnownName(alice), f.client.KnownName(bob); a != "Alice" || b != "" {
		t.Fatalf("alice is %q and bob %q", a, b)
	}
}

// A person Slack can't name costs one call in a while, their message is
// taken all the same, and a name once read outlives a failed read.
func TestUnreadableNames(t *testing.T) {
	f := newFixture(t, "", slack.IngressOptions{})
	for range 2 {
		ts := f.fake.Post(chanA, alice, "hello")
		f.sync()
		if got := f.push(f.fake.MessageEvent(chanA, ts)); len(got.Observations) != 1 {
			t.Fatalf("pushed %+v", got)
		}
	}
	if n := f.fake.Calls("users.info"); n != 1 || f.client.KnownName(alice) != "" {
		t.Fatalf("%d calls, alice is %q", n, f.client.KnownName(alice))
	}
	f.fake.SetUserName(alice, "Alice")
	f.clock.Add(10 * time.Minute)
	if got := f.client.UserName(context.Background(), alice); got != "Alice" {
		t.Fatalf("asked again, alice is %q", got)
	}
	f.clock.Add(2 * time.Hour)
	f.fake.RateLimit("users.info", 60, 1)
	if got := f.client.UserName(context.Background(), alice); got != "Alice" {
		t.Fatalf("after a failed read alice is %q", got)
	}
}

// The display names the person when their name is known, and Work that
// started under their ID takes the name once a message of theirs brings it.
func TestRouteNamesTheRequester(t *testing.T) {
	sc, now := scopeWith(t, ""), time.Now()
	known := map[string]string{}
	r := registered()
	r.Names = func(namespace, user string) string {
		if namespace != ns {
			t.Errorf("asked for a name in %q", namespace)
		}
		return known[user]
	}
	try := func(p slack.MessagePayload, w *domain.Work) *domain.WorkDisplay {
		t.Helper()
		d, err := r.Match(context.Background(), extension.RouteInput{Event: event(t, slack.TypeMessageHuman, p, now), Scope: sc, Work: w})
		if err != nil || !d.Match {
			t.Fatalf("%+v %v", d, err)
		}
		return d.Display
	}
	ts := slackTS(now)
	root := slack.MessagePayload{TS: ts, User: alice, Text: "fix the build"}
	reply := func(user string) slack.MessagePayload {
		return slack.MessagePayload{TS: slackTS(now.Add(time.Second)), Thread: ts, User: user, Text: "any news?"}
	}
	d := try(root, nil)
	if d.Requester != alice {
		t.Fatalf("an unknown person is %q", d.Requester)
	}
	w := &domain.Work{ID: "w", Kind: slack.WorkKind, Display: d, CorrelationKeys: ownThread(chanA, ts)}
	known[alice], known[bob] = "Alice", "Bob"
	if d := try(reply(bob), w); d != nil {
		t.Fatalf("another person's reply changed the display: %+v", d)
	}
	named := try(reply(alice), w)
	if named == nil || named.Requester != "Alice" || named.Title != d.Title || len(named.Links) != 1 || w.Display.Requester != alice {
		t.Fatalf("the requester's reply gave %+v", named)
	}
	w.Display = named
	if d := try(reply(alice), w); d != nil {
		t.Fatalf("a named requester's reply changed the display: %+v", d)
	}
	delete(known, alice)
	edited := root
	edited.Text, edited.Edited = "fix the deploy", ts
	if d := try(edited, w); d == nil || d.Title != "fix the deploy" || d.Requester != "Alice" {
		t.Fatalf("an edit while the name is unknown gave %+v", d)
	}
	known[alice] = "Alice"
	if d := try(root, nil); d.Requester != "Alice" {
		t.Fatalf("a known person is %q", d.Requester)
	}
}
