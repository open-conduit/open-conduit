package slack_test

import (
	"context"
	"encoding/json"
	"errors"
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
}

type liveTx struct{ recordsTx }

func (s *liveStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	if s.failing {
		return errors.New("database is locked")
	}
	return fn(liveTx{recordsTx{kv: s.kv}})
}

func (liveTx) QueryWorks(storage.WorkQuery) ([]domain.Work, error) { return nil, nil }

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
			return map[string]string{slack.SecretBotToken: "xoxb-test"}, nil
		}}); err != nil {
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
	return strings.Join(slices.DeleteFunc(slices.Clone(channels), func(ch string) bool { return !in.For(team, ch) }), " ")
}

func (l *liveEntry) doctor() inproc.CheckResult {
	return l.x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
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
