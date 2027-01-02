package slack_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// liveStore keeps the extension's records, has no Work, and fails while
// failing is set.
type liveStore struct {
	storage.Store
	kv      map[string][]byte
	failing bool
	// during, if set, runs once in the next transaction.
	during func()
	// owned says some Work here holds every thread.
	owned bool
}

type liveTx struct {
	recordsTx
	owned bool
}

func (s *liveStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	if s.failing {
		return errors.New("database is locked")
	}
	if during := s.during; during != nil {
		s.during = nil
		defer during()
	}
	return fn(liveTx{recordsTx{kv: s.kv}, s.owned})
}

func (liveTx) QueryWorks(storage.WorkQuery) ([]domain.Work, error) { return nil, nil }
func (liveTx) Work(domain.ID) (domain.Work, error)                 { return domain.Work{}, storage.ErrNotFound }
func (t liveTx) WorkByCorrelation(domain.CorrelationKey) (domain.Work, error) {
	if t.owned {
		return domain.Work{ID: "w-here"}, nil
	}
	return domain.Work{}, storage.ErrNotFound
}
func (t liveTx) List(ns, prefix string) ([]storage.Entry, error) {
	var out []storage.Entry
	for k, v := range t.kv {
		if rest, ok := strings.CutPrefix(k, ns+"|"); ok && strings.HasPrefix(rest, prefix) {
			out = append(out, storage.Entry{Key: rest, Value: v})
		}
	}
	return out, nil
}

// liveEntry is one registered entry whose config a test changes.
type liveEntry struct {
	x     *slack.Extension
	fake  *slacktest.Server
	store *liveStore
	code  string // the last reported
}

func newLiveEntry(t *testing.T) *liveEntry {
	t.Helper()
	l := &liveEntry{x: slack.New(), fake: slacktest.New(team, "xoxb-test"), store: &liveStore{kv: map[string][]byte{}}}
	t.Cleanup(l.fake.Close)
	t.Cleanup(l.x.Stop)
	if err := l.x.Start(context.Background(), inproc.Host{Store: l.store, Now: l.fake.Now, Report: func(c string) { l.code = c },
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{slack.SecretBotToken: "xoxb-test", slack.SecretSigning: "signing"}, nil
		},
		Deliver: func(context.Context, string, extension.Delivery) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	return l
}

// configure applies the entry watching channels, with extra config fields.
func (l *liveEntry) configure(extra string, channels ...string) {
	list, _ := json.Marshal(channels)
	conn := &protocol.ConnectionEntry{ID: "app", Type: slack.Type, Config: json.RawMessage(`{"api_url":"` + l.fake.URL + `"}`), Secrets: []string{slack.SecretBotToken}}
	l.x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: scope, Type: slack.Type, Name: "helpdesk", Connection: conn,
		Config: json.RawMessage(`{"namespace":"` + ns + `","scope":"` + scope + `","team":"` + team + `","receiver":"none","claim_from":"all","channels":` + string(list) + extra + `}`)}}})
}

func (l *liveEntry) ingress(t *testing.T) *slack.Ingress {
	t.Helper()
	sources := l.x.Sources()
	if len(sources) != 1 {
		t.Fatalf("sources %+v", sources)
	}
	return sources[0].Ingress.(*slack.Ingress)
}

// watched are those of channels a callback is taken for.
func (l *liveEntry) watched(t *testing.T, channels ...string) string {
	t.Helper()
	in := l.ingress(t)
	return strings.Join(slices.DeleteFunc(slices.Clone(channels), func(ch string) bool { return !in.For([]string{team}, ch) }), " ")
}

func (l *liveEntry) doctor() inproc.CheckResult {
	return l.x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
}

// Doctor's state_not_moved goes once earlier_daemon_stopped_at covers the
// threads it counts, at the apply that sets it, and stays gone for one claimed
// since if the setting is taken out again. It stays while a reply posted since
// says another daemon may run, and a thread whose record says nothing of when
// is a note and no warning.
func TestDoctorLeavesOutThreadsOfADaemonThatStopped(t *testing.T) {
	l := newLiveEntry(t)
	root := l.fake.Post("C0A", alice, "<@"+botUser+"> question")
	replied, _ := slack.TSTime(l.fake.AppReply("C0A", root, botUser, "B0APP", "answer", slack.Marker("w-gone", "x", "i1")))
	l.fake.Advance(time.Minute)
	set := func(at time.Time) string { return `,"earlier_daemon_stopped_at":"` + at.Format(time.RFC3339) + `"` }
	expect := func(when, code string, says ...string) {
		t.Helper()
		c := l.doctor()
		items := strings.Join(c.Items, "\n")
		if c.Code != code || l.code != "" {
			t.Fatalf("%s: doctor says %s and the entry reports %q, want %s\n%s", when, c.Code, l.code, code, items)
		}
		for _, say := range says {
			if !strings.Contains(items, say) {
				t.Fatalf("%s: doctor doesn't say %q\n%s", when, say, items)
			}
		}
		if len(says) == 0 && strings.Contains(items, "no record of") {
			t.Fatalf("%s: doctor still counts the thread\n%s", when, items)
		}
	}
	l.configure("", "C0A")
	scan := extension.Scan{Source: extension.Source{Namespace: ns, ScopeID: scope}}
	for complete := false; !complete; {
		page, err := l.ingress(t).Reconcile(context.Background(), scan)
		if err != nil || !page.Complete && page.NextCursor == "" {
			t.Fatalf("%+v %v", page, err)
		}
		complete, scan.ScanID, scan.Cursor = page.Complete, page.ScanID, page.NextCursor
	}
	expect("without the setting", "state_not_moved", "1 thread in C0A has replies marked by Work this daemon has no record of", "set the entry's earlier_daemon_stopped_at")
	l.configure(set(replied.Add(-time.Minute)), "C0A")
	expect("with a reply since", "state_not_moved", "another daemon may still run")
	l.configure(set(replied.Add(time.Minute)), "C0A")
	expect("with the time it stopped", "ok")
	l.store.owned = true
	l.configure("", "C0A")
	expect("claimed, and the setting taken out", "ok")

	earlier := newLiveEntry(t)
	earlier.store.kv[slack.ClaimNamespace+"|foreign/"+url.PathEscape(ns)+"/C0A/"+root] = []byte(`{"namespace":"` + ns + `","channel":"C0A","thread_ts":"` + root + `","at":"2026-10-01T12:00:00Z"}`)
	l = earlier
	l.configure(set(replied.Add(time.Minute)), "C0A")
	expect("with a record that has no time", "ok", "1 thread in C0A has replies", "when they were posted isn't recorded")
}

// An added channel is taken only once its start point is recorded, or its
// history would be claimed. One taken away goes at once whatever becomes of
// that, and the next apply finishes the rest.
func TestAnAddedChannelWaitsForItsStartPoint(t *testing.T) {
	l := newLiveEntry(t)
	l.configure("", "C0A", "C0B")
	in := l.ingress(t)
	l.store.failing = true
	l.configure("", "C0B", "C0C")
	if got := l.watched(t, "C0A", "C0B", "C0C"); got != "C0B" || l.code != "slack_state_unavailable" {
		t.Fatalf("with no start point recorded it watches %q and reports %q", got, l.code)
	}
	if c := l.doctor(); c.Status != inproc.CheckFail || !strings.Contains(strings.Join(c.Items, "\n"), "added channels not watched yet (slack_state_unavailable)") {
		t.Fatalf("doctor: %+v", c)
	}
	l.store.failing = false
	l.configure("", "C0B", "C0C")
	if got := l.watched(t, "C0A", "C0B", "C0C"); got != "C0B C0C" || l.code != "" {
		t.Fatalf("after the next apply it watches %q and reports %q", got, l.code)
	}
	if l.ingress(t) != in {
		t.Fatal("the entry was registered anew")
	}
}

// Who may post follows the channels, and another setting changed with them
// waits for a restart without holding them back.
func TestPostGrantsFollowTheConfigAndOtherSettingsWait(t *testing.T) {
	l := newLiveEntry(t)
	l.configure("", "C0A")
	set := func() slack.Settings { return l.ingress(t).Settings() }
	l.configure(`,"post":[{"binding":"job","channels":["C0B"],"follow_up":{"grants":["notes"]}}]`, "C0A", "C0B")
	if grants, ok := set().FollowsUp("job", "C0B"); !ok || len(grants) != 1 || l.code != "" {
		t.Fatalf("follow-ups %v %v, reported %q", grants, ok, l.code)
	}
	l.configure(`,"history_hours":48`, "C0A", "C0C")
	if s := set(); l.code != "restart_required" || l.watched(t, "C0A", "C0B", "C0C") != "C0A C0C" || s.MayPost("job", "C0B") || s.History != 336*time.Hour {
		t.Fatalf("reported %q, settings %+v", l.code, s)
	}
	// Channels go on following while the restart is awaited, and nothing is
	// left to restart for once the other setting is back.
	l.configure(`,"history_hours":48`, "C0A")
	if l.code != "restart_required" || l.watched(t, "C0A", "C0C") != "C0A" {
		t.Fatalf("reported %q, watching %q", l.code, l.watched(t, "C0A", "C0C"))
	}
	l.configure(`,"history_hours":336`, "C0A")
	if l.code != "" {
		t.Fatalf("reported %q for the settings it runs with", l.code)
	}
}

// A scan under way when the channels change goes on from the channel it had
// reached: it neither reads one taken away nor passes over one that stays,
// and the next scan reads one added behind it.
func TestAScanGoesOnWhileItsChannelsChange(t *testing.T) {
	l := newLiveEntry(t)
	for _, ch := range []string{"C0A", "C0B", "C0C", "C0D", "C0E"} {
		l.fake.Post(ch, alice, "hello from "+ch)
	}
	l.fake.Advance(time.Minute)
	l.configure("", "C0B", "C0C", "C0D")
	in := l.ingress(t)
	// scan reads from s to the end, for the channels it found messages in.
	scan := func(s extension.Scan) string {
		t.Helper()
		var found []string
		for range 50 {
			page, err := in.Reconcile(context.Background(), s)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range page.Observations {
				ch, _, _ := slack.ParseThreadKey(o.Event.CorrelationKey.ExternalID)
				found = append(found, ch)
			}
			if page.Complete {
				return strings.Join(found, " ")
			}
			if page.NextCursor == "" {
				t.Fatalf("the scan started over after %v", found)
			}
			s.ScanID, s.Cursor = page.ScanID, page.NextCursor
		}
		t.Fatal("the scan did not complete")
		return ""
	}
	// Read C0B, and stop at C0C.
	s := extension.Scan{Source: src}
	for !strings.HasPrefix(s.Cursor, "C0C:") {
		page, err := in.Reconcile(context.Background(), s)
		if err != nil || page.Complete || page.NextCursor == "" {
			t.Fatalf("page %+v %v", page, err)
		}
		s.ScanID, s.Cursor = page.ScanID, page.NextCursor
	}
	// A cursor stored by an earlier version names a channel by its place.
	if got := scan(extension.Scan{Source: src, ScanID: s.ScanID, Cursor: "2:h:0:"}); got != "C0D" {
		t.Fatalf("an earlier version's cursor read %q", got)
	}
	l.configure("", "C0A", "C0B", "C0D", "C0E")
	if got := scan(s); got != "C0D C0E" {
		t.Fatalf("the rest of the scan read %q", got)
	}
	if got := scan(extension.Scan{Source: src}); got != "C0A C0B C0D C0E" {
		t.Fatalf("the next scan read %q", got)
	}
}

// A message accepted before its channel was taken off the entry's list is
// routed after: it starts nothing, and wakes no Work.
func TestRouteTakesNothingInAChannelNoLongerWatched(t *testing.T) {
	sc := scopeWith(t, "")
	written := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	e := event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: slack.TS(written), User: alice, Text: "help"}, written)
	works := map[string]*domain.Work{"no Work": nil, "a conversation": {ID: "w", Kind: slack.WorkKind, CorrelationKeys: []domain.CorrelationKey{*e.Event.CorrelationKey}}}
	for name, w := range works {
		if d := match(t, sc, e, w); !d.Match {
			t.Fatalf("%s, while watched: %+v", name, d)
		}
	}
	sc.Config.Data = []byte(strings.ReplaceAll(string(sc.Config.Data), chanA, chanB))
	for name, w := range works {
		if d := match(t, sc, e, w); d.Match || !strings.Contains(d.Reason, "no longer watches channel "+chanA) {
			t.Errorf("%s, once taken away: %+v", name, d)
		}
	}
}

// configureHTTP applies an entry per connection, each on its connection's
// Request URL and claiming from its channels' own start points.
func (l *liveEntry) configureHTTP(channels map[string][]string) {
	var p protocol.ConfigureParams
	for conn, chans := range channels {
		list, _ := json.Marshal(chans)
		p.Entries = append(p.Entries, protocol.ConfigEntry{ScopeID: scope, Type: slack.Type, Name: conn,
			Connection: &protocol.ConnectionEntry{ID: conn, Type: slack.Type, Config: json.RawMessage(`{"api_url":"` + l.fake.URL + `"}`), Secrets: []string{slack.SecretBotToken, slack.SecretSigning}},
			Config:     json.RawMessage(`{"namespace":"slack/` + conn + `","scope":"` + scope + `","team":"` + team + `","receiver":"http","channels":` + string(list) + `}`)})
	}
	l.x.Configure(context.Background(), p)
}

// push sends a callback to conn's Request URL, for the answer it gets.
func (l *liveEntry) push(conn string, body []byte) int {
	r := httptest.NewRequest(http.MethodPost, "/slack/"+conn, strings.NewReader(string(body)))
	r.Header = slacktest.Headers("signing", body, l.fake.Now())
	w := httptest.NewRecorder()
	l.x.Webhook(conn).ServeHTTP(w, r)
	return w.Code
}

// start is the recorded start point of conn's channel.
func (l *liveEntry) start(t *testing.T, conn, channel string) time.Time {
	t.Helper()
	var rec struct{ At time.Time }
	for k, v := range l.store.kv {
		if strings.HasPrefix(k, slack.ClaimNamespace+"|start/") && strings.Contains(k, conn) && strings.HasSuffix(k, "/"+channel) && json.Unmarshal(v, &rec) == nil {
			return rec.At
		}
	}
	t.Fatalf("no start point for %s in %v", channel, l.store.kv)
	return time.Time{}
}

// An added channel starts no later than the earliest message this daemon
// refused there while its request could still be delivered again, so that
// message is claimed (#1351). Anything older is history, and so is a message
// that wasn't this entry's to refuse.
func TestAnAddedChannelStartsAtAMessageJustRefused(t *testing.T) {
	l := newLiveEntry(t)
	l.configureHTTP(map[string][]string{"app": {"C0A"}, "other": {"C0A"}})
	refuse := func(conn string, body []byte) {
		t.Helper()
		if code := l.push(conn, body); code != http.StatusMisdirectedRequest {
			t.Fatalf("answered %d for a channel no entry watches", code)
		}
	}
	say := func(conn, channel string) (written time.Time) {
		t.Helper()
		ts := l.fake.Post(channel, alice, "can you help?")
		refuse(conn, l.fake.MessageEvent(channel, ts))
		written, _ = slack.TSTime(ts)
		return written
	}
	stale := l.fake.Post("C0B", alice, "an old one")
	l.fake.Advance(slack.MaxSkew)
	say("app", "C0B") // refused in time for the first apply below, not the second
	say("app", "C0D")
	refuse("app", l.fake.MessageEvent("C0B", stale)) // held, and only now delivered
	l.fake.Advance(slack.MaxSkew - time.Minute)
	want := say("app", "C0B")
	first := l.fake.Now()
	l.fake.Advance(2 * time.Minute)
	say("app", "C0B")
	refuse("app", []byte(strings.Replace(string(l.fake.MessageEvent("C0C", l.fake.Post("C0C", alice, "elsewhere"))), team, "T0OTHER", 1)))
	say("other", "C0C")
	edited := l.fake.Post("C0E", alice, "befor")
	l.fake.Edit("C0E", edited, "before")
	refuse("app", l.fake.ChangedEvent("C0E", edited))
	l.fake.Advance(time.Minute)

	l.configureHTTP(map[string][]string{"app": {"C0A", "C0B", "C0C", "C0D", "C0E"}, "other": {"C0A"}})
	if got := l.start(t, "app", "C0B"); !got.Equal(want) {
		t.Errorf("start point %s, want the message refused %s before the apply", got, l.fake.Now().Sub(first))
	}
	for ch, why := range map[string]string{"C0C": "messages for another workspace and another app", "C0D": "a message too old to be delivered again", "C0E": "an edit"} {
		if got := l.start(t, "app", ch); !got.Equal(l.fake.Now()) {
			t.Errorf("%s moved the start point to %s, %s before the apply", why, got, l.fake.Now().Sub(got))
		}
	}
	// Once recorded it stays, whatever is refused while the channel is away.
	l.configureHTTP(map[string][]string{"app": {"C0A"}, "other": {"C0A"}})
	l.fake.Advance(time.Hour)
	say("app", "C0B")
	l.configureHTTP(map[string][]string{"app": {"C0A", "C0B"}, "other": {"C0A"}})
	if got := l.start(t, "app", "C0B"); !got.Equal(want) {
		t.Errorf("the start point moved to %s when the channel came back", got)
	}
}

// A callback that arrives while its channel is being added waits for it. It
// can't be refused then, because the start point is already settled without
// it: delivered again, it would be history.
func TestNoMessageIsRefusedWhileItsChannelIsAdded(t *testing.T) {
	l := newLiveEntry(t)
	l.configureHTTP(map[string][]string{"app": {"C0A"}})
	body := l.fake.MessageEvent("C0B", l.fake.Post("C0B", alice, "can you help?"))
	answered := make(chan int, 1)
	l.store.during = func() {
		go func() { answered <- l.push("app", body) }()
		for range 10000 { // time enough for an answer that doesn't wait
			runtime.Gosched()
		}
	}
	l.configureHTTP(map[string][]string{"app": {"C0A", "C0B"}})
	if code := <-answered; code != http.StatusOK {
		t.Fatalf("answered %d while the channel was being added", code)
	}
}

// What is said of a failed run follows the config: turned on, given other
// words and turned off again, with no restart asked for.
func TestFailureRepliesFollowTheConfig(t *testing.T) {
	l := newLiveEntry(t)
	l.configure("", "C0A")
	for _, step := range []struct {
		name, extra string
		on          bool
		auth, other string
	}{
		{"turned on", `,"failure_replies":{"enabled":true,"reasons":{"auth":"Connect Claude Code again."}}`, true, "Connect Claude Code again.", slack.DefaultFailureText},
		{"other words", `,"failure_replies":{"enabled":true,"text":"It broke.","reasons":{"no_credit":"Add credit."}}`, true, "It broke.", "It broke."},
		{"turned off", `,"failure_replies":{"enabled":false}`, false, slack.DefaultFailureText, slack.DefaultFailureText},
		{"taken out", "", false, "", ""},
	} {
		l.configure(step.extra, "C0A")
		s := l.ingress(t).Settings()
		if l.code != "" || s.FailureReplies != step.on || s.FailureReply("auth") != step.auth || s.FailureReply("") != step.other {
			t.Fatalf("%s: reported %q, on %v, says %q and %q", step.name, l.code, s.FailureReplies, s.FailureReply("auth"), s.FailureReply(""))
		}
		if c := l.doctor(); c.Code == "restart_required" {
			t.Fatalf("%s: doctor asks for a restart: %+v", step.name, c)
		}
	}
}
