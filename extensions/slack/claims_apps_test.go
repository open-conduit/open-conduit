package slack_test

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// taken is what the entry, configured with extra, makes of the message at ts:
// pushed to it, or found by its next scan. The Event goes to the extension's
// own route, which reads the records the ingress has just made.
func (l *liveEntry) taken(t *testing.T, extra, ts string, scanned bool) extension.RouteDecision {
	t.Helper()
	in, source := l.ingress(t), extension.Source{Namespace: ns, ScopeID: scope}
	var obs []extension.Observation
	if scanned {
		for s := (extension.Scan{Source: source}); ; {
			page, err := in.Reconcile(context.Background(), s)
			if err != nil || !page.Complete && page.NextCursor == "" {
				t.Fatalf("%+v %v", page, err)
			}
			obs = append(obs, page.Observations...)
			if page.Complete {
				break
			}
			s.ScanID, s.Cursor = page.ScanID, page.NextCursor
		}
	} else {
		body := l.fake.MessageEvent(chanA, ts)
		v, err := slack.VerifyDelivery(secret, slacktest.Headers(secret, body, l.fake.Now()), body, l.fake.Now())
		if err != nil {
			t.Fatal(err)
		}
		res, err := in.Push(context.Background(), source, v.Delivery)
		if err != nil {
			t.Fatal(err)
		}
		obs = res.Observations
	}
	for _, o := range obs {
		var p slack.MessagePayload
		if json.Unmarshal(o.Event.Data.Data, &p) != nil || p.TS != ts {
			continue
		}
		d, err := l.x.Routes()[slack.Type].Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: o.Event}, Scope: scopeWith(t, `,"claim_from":"all"`+extra)})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	t.Fatalf("message %s wasn't taken in", ts)
	return extension.RouteDecision{}
}

const marked = "replies marked by Work this daemon has no record of"

func eachWay(t *testing.T, test func(t *testing.T, scanned bool)) {
	t.Run("pushed", func(t *testing.T) { test(t, false) })
	t.Run("scanned", func(t *testing.T) { test(t, true) })
}

// A mention is for the app it names, so only that app's replies, from another
// daemon that runs it, keep the thread from being claimed.
func TestAMentionIsAnsweredWhereAnotherDaemonsOtherAppReplied(t *testing.T) {
	const start = `,"start":"mention"`
	other, own, named := [2]string{"UOTHER", "BOTHER"}, [2]string{botUser, "BAPP"}, [2]string{"", "BAPP"}
	for name, tc := range map[string]struct {
		replies [][2]string // the bot user and bot ID of each
		claimed bool
	}{
		"another app":                       {[][2]string{other}, true},
		"another app, under a name":         {[][2]string{{"", "BOTHER"}}, true},
		"the same app":                      {[][2]string{own}, false},
		"the same app, under a name":        {[][2]string{named}, false},
		"the same app, and then another":    {[][2]string{own, other}, false},
		"another app, and then this one":    {[][2]string{other, own}, false},
		"another app, twice, in one thread": {[][2]string{other, other}, true},
	} {
		t.Run(name, func(t *testing.T) {
			eachWay(t, func(t *testing.T, scanned bool) {
				l := newLiveEntry(t)
				l.configure(`,"bot_user_id":"`+botUser+`"`+start, chanA)
				root := l.fake.Post(chanA, alice, "<@UOTHER> question")
				for i, app := range tc.replies {
					l.fake.AppReply(chanA, root, app[0], app[1], "answer", slack.Marker(domain.ID("w-elsewhere-"+app[1]), "x", "i"+string(rune('0'+i))))
				}
				ask := l.fake.Reply(chanA, root, alice, "<@"+botUser+"> and you?")
				l.fake.Advance(time.Second)
				if d := l.taken(t, start, ask, scanned); d.Match != tc.claimed || !tc.claimed && !strings.Contains(d.Reason, marked) {
					t.Fatalf("%+v, want claimed %v", d, tc.claimed)
				}
				// Doctor counts the threads that can't be claimed, and no others.
				if code := l.doctor().Code; (code == "state_not_moved") == tc.claimed {
					t.Fatalf("doctor says %s", code)
				}
			})
		})
	}
}

// A mention refused for nothing stays answerable, and one is refused once the
// app's own reply is there, however much of the thread was read before.
func TestAnOwnReplyAfterAnotherAppsIsSeen(t *testing.T) {
	const start = `,"start":"mention"`
	l := newLiveEntry(t)
	l.configure(`,"bot_user_id":"`+botUser+`"`+start, chanA)
	root := l.fake.Post(chanA, alice, "<@UOTHER> question")
	l.fake.AppReply(chanA, root, "UOTHER", "BOTHER", "answer", slack.Marker("w-other", "x", "i1"))
	if d := l.taken(t, start, l.fake.Reply(chanA, root, alice, "<@"+botUser+"> and you?"), false); !d.Match {
		t.Fatalf("refused for another app's reply: %+v", d)
	}
	l.fake.AppReply(chanA, root, botUser, "BAPP", "me", slack.Marker("w-elsewhere", "x", "i2"))
	if d := l.taken(t, start, l.fake.Reply(chanA, root, alice, "<@"+botUser+"> go on"), false); d.Match {
		t.Fatalf("claimed though another daemon's reply by this app came since: %+v", d)
	}
}

// Decision: once the app itself is replaced, by a new daemon with a new one, a
// top-level message the old app answered is not answered again, since it names
// nobody and the old app may have been who answered it. A message that mentions
// the new app was written to it, so it is answered, in such a thread too.
func TestAReplacedAppIsAnsweredForOnlyWhereItIsNamed(t *testing.T) {
	const start = `,"start":"all"`
	for name, tc := range map[string]struct {
		text    string
		claimed bool
	}{
		"names nobody":      {"the build is broken", false},
		"names the old app": {"<@UOLD> the build is broken", false},
		"names the new app": {"<@" + botUser + "> the build is broken", true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLiveEntry(t)
			root := l.fake.Post(chanA, alice, tc.text)
			l.fake.AppReply(chanA, root, "UOLD", "BOLD", "on it", slack.Marker("w-old", "x", "i1"))
			l.fake.Advance(time.Minute)
			l.configure(`,"bot_user_id":"`+botUser+`"`+start, chanA)
			if d := l.taken(t, start, root, true); d.Match != tc.claimed || !tc.claimed && !strings.Contains(d.Reason, marked) {
				t.Fatalf("%+v, want claimed %v", d, tc.claimed)
			}
		})
	}
	// With start mention, the same goes for a mention in the old app's thread.
	eachWay(t, func(t *testing.T, scanned bool) {
		const start = `,"start":"mention"`
		l := newLiveEntry(t)
		root := l.fake.Post(chanA, alice, "<@UOLD> question")
		l.fake.AppReply(chanA, root, "UOLD", "BOLD", "answer", slack.Marker("w-old", "x", "i1"))
		ask := l.fake.Reply(chanA, root, alice, "<@"+botUser+"> still there?")
		l.fake.Advance(time.Minute)
		l.configure(`,"bot_user_id":"`+botUser+`"`+start, chanA)
		if d := l.taken(t, start, ask, scanned); !d.Match {
			t.Fatalf("a mention of the new app: %+v", d)
		}
	})
}

// A record that doesn't say whose the replies were, from an earlier version or
// from before the entry had this app, is completed from the thread before a
// mention is decided by it.
func TestARecordOfNoAppIsCompleted(t *testing.T) {
	const start = `,"start":"mention"`
	for name, app := range map[string]string{"an earlier version's": "", "another app's": `,"app":"UOLD"`} {
		for _, own := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", replied by another app", true: ", replied by this one"}[own], func(t *testing.T) {
				eachWay(t, func(t *testing.T, scanned bool) {
					l := newLiveEntry(t)
					root := l.fake.Post(chanA, alice, "question")
					user, bot := "UOTHER", "BOTHER"
					if own {
						user, bot = botUser, "BAPP"
					}
					at, _ := slack.TSTime(l.fake.AppReply(chanA, root, user, bot, "answer", slack.Marker("w-elsewhere", "x", "i1")))
					l.store.kv[slack.ClaimNamespace+"|foreign/"+url.PathEscape(ns)+"/"+chanA+"/"+root] = []byte(`{"namespace":"` + ns + `","channel":"` + chanA + `","thread_ts":"` + root + `","at":"2026-10-01T12:00:00Z","last_reply_at":"` + at.Format(time.RFC3339Nano) + `"` + app + `}`)
					l.configure(`,"bot_user_id":"`+botUser+`"`+start, chanA)
					ask := l.fake.Reply(chanA, root, alice, "<@"+botUser+"> and you?")
					l.fake.Advance(time.Second)
					if d := l.taken(t, start, ask, scanned); d.Match == own {
						t.Fatalf("%+v, want claimed %v", d, !own)
					}
				})
			})
		}
	}
}
