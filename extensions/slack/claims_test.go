package slack_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/storage"
)

func TestClaimFromParses(t *testing.T) {
	for extra, want := range map[string]string{
		``:                                     slack.ClaimRegistration,
		`,"claim_from":"registration"`:         slack.ClaimRegistration,
		`,"claim_from":"all"`:                  slack.ClaimAll,
		`,"claim_from":"2026-11-13T00:00:00Z"`: "",
		`,"claim_from":"2026-11-13T01:00:00+01:00"`: "",
	} {
		s := settings(t, extra)
		if s.Claim != want {
			t.Fatalf("%s: claim %q, want %q", extra, s.Claim, want)
		}
		if want == "" && !s.ClaimSince.Equal(time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s: since %v", extra, s.ClaimSince)
		}
	}
	for _, bad := range []string{`"yesterday"`, `"2026-11-13"`, `""x`, `3`} {
		cfg := `{"namespace":"` + ns + `","scope":"` + scope + `","team":"` + team + `","channels":["` + chanA + `"],"claim_from":` + bad + `}`
		if _, err := slack.ParseExtension([]byte(cfg), nil); err == nil {
			t.Fatalf("claim_from %s accepted", bad)
		}
	}
}

// A thread no Work owns is claimed only when it began at or after its
// channel's start point: the recorded first registration by default, a
// configured time, or any age with claim_from all. Without a recorded
// start point nothing is claimed, and a thread with replies marked by
// Work this daemon has no record of is never claimed.
func TestRouteClaimsOnlyThreadsFromTheStartPoint(t *testing.T) {
	registeredAt := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	book := slack.NewBook()
	book.SetStart(ns, chanA, registeredAt)
	r := slack.Route{Book: book}
	mention := func(written, thread time.Time) domain.AcceptedEvent {
		p := slack.MessagePayload{TS: slack.TS(written), User: alice, Text: "<@" + botUser + "> help", Mentions: []string{botUser}}
		if !thread.Equal(written) {
			p.Thread = slack.TS(thread)
		}
		return event(t, slack.TypeMessageHuman, p, registeredAt.Add(time.Hour))
	}
	try := func(r slack.Route, sc domain.Scope, e domain.AcceptedEvent, w *domain.Work) extension.RouteDecision {
		t.Helper()
		d, err := r.Match(context.Background(), extension.RouteInput{Event: e, Scope: sc, Work: w})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	sc := scopeWith(t, `,"start":"mention"`)
	old := registeredAt.Add(-5 * time.Hour)
	if d := try(r, sc, mention(old, old), nil); d.Match || !strings.Contains(d.Reason, "start point") {
		t.Fatalf("a thread from before registration was claimed: %+v", d)
	}
	fresh := registeredAt.Add(time.Minute)
	if d := try(r, sc, mention(fresh, fresh), nil); !d.Match || d.Kind != slack.WorkKind {
		t.Fatalf("a mention after registration did not start Work: %+v", d)
	}
	// The thread decides, not the message: a new mention in an old thread
	// starts nothing.
	if d := try(r, sc, mention(fresh, old), nil); d.Match {
		t.Fatalf("a new mention in a thread begun before registration was claimed: %+v", d)
	}
	// Work that owns an old thread still takes its input.
	if d := try(r, sc, mention(fresh, old), &domain.Work{ID: "w", Kind: slack.WorkKind, CorrelationKeys: ownThread(chanA, slack.TS(old))}); !d.Match || d.Deliver == extension.DeliverNone {
		t.Fatalf("an owned thread lost its input: %+v", d)
	}
	// A channel not registered yet (a config trace) answers for a thread
	// begun after it registers, and says so.
	if d := try(slack.Route{Book: slack.NewBook()}, sc, mention(fresh, fresh), nil); !d.Match || !strings.Contains(d.Reason, "no start point yet") {
		t.Fatalf("an unregistered channel's mention: %+v", d)
	}
	all := scopeWith(t, `,"start":"mention","claim_from":"all"`)
	if d := try(slack.Route{}, all, mention(old, old), nil); !d.Match {
		t.Fatalf("claim_from all refused an old thread: %+v", d)
	}
	since := scopeWith(t, `,"start":"mention","claim_from":"2026-11-13T06:00:00Z"`)
	if d := try(r, since, mention(old, old), nil); !d.Match {
		t.Fatalf("a thread after the configured start point was refused: %+v", d)
	}
	if d := try(r, since, mention(old.Add(-2*time.Hour), old.Add(-2*time.Hour)), nil); d.Match {
		t.Fatalf("a thread before the configured start point was claimed: %+v", d)
	}
	book.Remember(ns, chanA, map[string]slack.ForeignReplies{slack.TS(fresh): byApp(fresh.Add(time.Second))})
	if d := try(r, all, mention(fresh, fresh), nil); d.Match || !strings.Contains(d.Reason, "marked") {
		t.Fatalf("a thread with replies marked by unknown Work was claimed: %+v", d)
	}
}

// byApp are replies by unknown Work, the latest at last, by the entry's own app.
func byApp(last time.Time) slack.ForeignReplies {
	return slack.ForeignReplies{Replies: slack.Replies{Last: last, Own: last}, App: botUser}
}

func TestEarlierDaemonStoppedAtParses(t *testing.T) {
	want := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	if s := settings(t, `,"earlier_daemon_stopped_at":"2026-12-01T10:00:00+01:00"`); !s.EarlierStopped.Equal(want) {
		t.Fatalf("stopped at %v, want %v", s.EarlierStopped, want)
	}
	if s := settings(t, ``); !s.EarlierStopped.IsZero() {
		t.Fatalf("stopped at %v without the setting", s.EarlierStopped)
	}
	for _, bad := range []string{`"2026-12-01"`, `"all"`, `true`} {
		cfg := `{"namespace":"` + ns + `","scope":"` + scope + `","team":"` + team + `","channels":["` + chanA + `"],"earlier_daemon_stopped_at":` + bad + `}`
		if _, err := slack.ParseExtension([]byte(cfg), nil); err == nil {
			t.Fatalf("earlier_daemon_stopped_at %s accepted", bad)
		}
	}
}

// Once the operator says when the earlier daemon stopped for good, a message
// written since may claim a thread whose latest reply by unknown Work was
// posted before then, as claim_from allows. Anything that says another daemon
// may still run, or that the message was for the earlier one, still refuses.
func TestRouteClaimsAnEarlierDaemonsThreadOnceItHasStopped(t *testing.T) {
	stopped := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	thread := stopped.Add(-3 * time.Hour)
	const set = `,"earlier_daemon_stopped_at":"2026-12-01T09:00:00Z"`
	for name, tc := range map[string]struct {
		extra   string
		replies slack.ForeignReplies
		written time.Time
		refusal string // "" when claimed
	}{
		"stopped since the reply":        {`,"claim_from":"all"` + set, byApp(stopped.Add(-time.Hour)), stopped.Add(time.Hour), ""},
		"not said to have stopped":       {`,"claim_from":"all"`, byApp(stopped.Add(-time.Hour)), stopped.Add(time.Hour), "set the entry's earlier_daemon_stopped_at"},
		"replied since":                  {`,"claim_from":"all"` + set, byApp(stopped.Add(time.Minute)), stopped.Add(time.Hour), "another daemon may still run"},
		"replied at that very time":      {`,"claim_from":"all"` + set, byApp(stopped), stopped.Add(time.Hour), "another daemon may still run"},
		"asked before it stopped":        {`,"claim_from":"all"` + set, byApp(stopped.Add(-time.Hour)), stopped.Add(-time.Minute), "written before earlier_daemon_stopped_at"},
		"asked at that very time":        {`,"claim_from":"all"` + set, byApp(stopped.Add(-time.Hour)), stopped, "written before earlier_daemon_stopped_at"},
		"replied nobody recorded when":   {`,"claim_from":"all"` + set, slack.ForeignReplies{}, stopped.Add(time.Hour), "earlier_daemon_stopped_at"},
		"begun before the start point":   {set, byApp(stopped.Add(-time.Hour)), stopped.Add(time.Hour), "claim_from registration"},
		"begun before a time it gives":   {`,"claim_from":"2026-12-01T08:00:00Z"` + set, byApp(stopped.Add(-time.Hour)), stopped.Add(time.Hour), "claim_from 2026-12-01T08:00:00Z"},
		"begun since the time it claims": {`,"claim_from":"2026-12-01T05:00:00Z"` + set, byApp(stopped.Add(-time.Hour)), stopped.Add(time.Hour), ""},
	} {
		t.Run(name, func(t *testing.T) {
			book := slack.NewBook()
			book.SetStart(ns, chanA, stopped.Add(10*time.Minute))
			book.Remember(ns, chanA, map[string]slack.ForeignReplies{slack.TS(thread): tc.replies})
			e := event(t, slack.TypeMessageHuman, slack.MessagePayload{TS: slack.TS(tc.written), Thread: slack.TS(thread), User: alice, Text: "<@" + botUser + "> still there?", Mentions: []string{botUser}}, tc.written.Add(time.Second))
			d, err := slack.Route{Book: book}.Match(context.Background(), extension.RouteInput{Event: e, Scope: scopeWith(t, `,"start":"mention"`+tc.extra)})
			if err != nil {
				t.Fatal(err)
			}
			if d.Match != (tc.refusal == "") || !strings.Contains(d.Reason, tc.refusal) {
				t.Fatalf("%+v, want refusal %q", d, tc.refusal)
			}
		})
	}
}

// A pushed message that may claim a thread partway through has the thread read
// before it is passed on, so the route goes by the replies in it now: no scan
// may have read it, and the record may be from a version that kept no times, or
// older than a reply since.
func TestPushReadsAThreadBeforeItIsClaimed(t *testing.T) {
	stopped := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	replied := stopped.Add(-time.Hour)
	set := `,"start":"mention","earlier_daemon_stopped_at":"` + stopped.Format(time.RFC3339) + `"`
	// Each case pushes one message in a thread an earlier daemon replied in.
	type result struct {
		reads int // of the thread
		names int // of its author's name
		marks slack.Marks
		taken int // the messages passed on
		log   string
		err   error
	}
	budget := time.Duration(0) // the default
	push := func(t *testing.T, extra string, last slack.ForeignReplies, recorded, owned bool, text string, at time.Time, before func(*fixture, string)) result {
		t.Helper()
		var got result
		var log bytes.Buffer
		f := newFixture(t, extra, slack.IngressOptions{PushBudget: budget, Log: slog.New(slog.NewTextHandler(&log, nil)),
			Recorded: func(string, string) (slack.ForeignReplies, bool) { return last, recorded },
			Unowned: func(_ context.Context, _ string, threads []string) (map[string]bool, error) {
				return map[string]bool{threads[0]: !owned}, nil
			},
			Foreign: func(_ context.Context, _ string, marked map[string]slack.Marks) (map[string]slack.ForeignReplies, error) {
				out := map[string]slack.ForeignReplies{}
				for t, marks := range marked {
					got.marks = marks
					out[t] = foreignIn(marks)
				}
				return out, nil
			},
		})
		f.fake.SetClock(stopped.Add(-2 * time.Hour))
		root := f.fake.Post(chanA, alice, "<@"+botUser+"> question")
		f.fake.SetClock(replied.Add(-time.Second))
		f.fake.AppReply(chanA, root, botUser, "B0APP", "answer", slack.Marker("w-gone", "x", "i1"))
		if before != nil {
			before(f, root)
		}
		f.fake.SetClock(at.Add(-time.Second))
		ts := f.fake.Reply(chanA, root, alice, text)
		f.sync()
		body := f.fake.MessageEvent(chanA, ts)
		v, err := slack.VerifyDelivery(secret, slacktest.Headers(secret, body, f.clock.Now()), body, f.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		res, err := f.in.Push(context.Background(), src, v.Delivery)
		got.taken, got.err, got.log = len(res.Observations), err, log.String()
		got.reads, got.names = f.fake.Calls("conversations.replies"), f.fake.Calls("users.info")
		return got
	}
	none := slack.ForeignReplies{} // or a record from before it kept times
	mention, since := "<@"+botUser+"> still there?", stopped.Add(time.Hour)
	for name, last := range map[string]slack.ForeignReplies{"a time it knows": byApp(replied), "no time": {}, "no app": {Replies: slack.Replies{Last: replied}}} {
		if got := push(t, set, last, true, false, mention, since, nil); got.err != nil || got.reads != 1 || got.names != 1 || !got.marks["w-gone"].Own.Equal(replied) {
			t.Fatalf("recorded with %s: %+v, want the reply at %v read once", name, got, replied)
		}
	}
	// One no scan has read is read whatever the setting, and the reply recorded.
	const unset = `,"start":"mention"`
	for name, extra := range map[string]string{"without the setting": unset, "with it": set} {
		for when, at := range map[string]time.Time{"since": since, "before it stopped": stopped.Add(-time.Minute)} {
			if got := push(t, extra, none, false, false, mention, at, nil); got.err != nil || got.reads != 1 || got.taken != 1 || !got.marks["w-gone"].Own.Equal(replied) || got.log != "" {
				t.Fatalf("not recorded, %s, asked %s: %+v, want the reply at %v read once", name, when, got, replied)
			}
		}
	}
	// A route may start conversations on a mention where the entry doesn't.
	if got := push(t, `,"start":"all"`, none, false, false, mention, since, nil); got.err != nil || got.reads != 1 || !got.marks["w-gone"].Own.Equal(replied) {
		t.Fatalf("a mention for an entry that starts on all: %+v, want the reply at %v read once", got, replied)
	}
	another := func(f *fixture, root string) {
		f.fake.SetClock(stopped.Add(time.Minute - time.Second))
		f.fake.AppReply(chanA, root, botUser, "B0APP", "me again", slack.Marker("w-running", "x", "i2"))
	}
	if got := push(t, set, byApp(replied), true, false, mention, since, another); got.err != nil || !got.marks["w-running"].Own.Equal(stopped.Add(time.Minute)) {
		t.Fatalf("another daemon's reply since the record: %+v", got)
	}
	// Nothing is read for a message that couldn't claim the thread, whatever
	// was posted in it.
	for name, got := range map[string]result{
		"without the setting":     push(t, unset, byApp(replied), true, false, mention, since, nil),
		"claimed already":         push(t, set, byApp(replied), true, true, mention, since, nil),
		"claimed, not recorded":   push(t, unset, none, false, true, mention, since, nil),
		"known to be replied in":  push(t, set, byApp(stopped.Add(time.Second)), true, false, mention, since, nil),
		"not asking":              push(t, set, byApp(replied), true, false, "thanks all", since, nil),
		"not asking or recorded":  push(t, unset, none, false, false, "thanks all", since, nil),
		"written to the last one": push(t, set, byApp(replied), true, false, mention, stopped.Add(-time.Minute), nil),
	} {
		if got.err != nil || got.reads != 0 || got.marks != nil {
			t.Errorf("%s: %+v, want nothing read", name, got)
		}
	}
	// Slack not answering now fails a delivery that the route could only
	// refuse for good, so that Slack makes it again. One with a time to go by
	// is passed on, and so is one in a thread Slack won't return.
	limited := func(f *fixture, _ string) { f.fake.RateLimit("conversations.replies", 30, 1) }
	var limit *slack.RateLimitError
	if got := push(t, set, none, true, false, mention, since, limited); !errors.As(got.err, &limit) {
		t.Errorf("rate limited with no time recorded: %+v, want the delivery refused", got)
	}
	if got := push(t, set, byApp(replied), true, false, mention, since, limited); got.err != nil {
		t.Errorf("rate limited with a time recorded: %v", got.err)
	}
	// So is one in a thread nothing is recorded of, which is most often between
	// people, and the log says so.
	const unknown = "without knowing whether another daemon replied"
	if got := push(t, unset, none, false, false, mention, since, limited); got.err != nil || got.taken != 1 || !strings.Contains(got.log, unknown) || !strings.Contains(got.log, "code=rate_limited") {
		t.Errorf("rate limited with nothing recorded: %+v, want it passed on and logged", got)
	}
	// The part Slack did return counts, but doesn't date the latest reply.
	part := func(f *fixture, _ string) { f.fake.OnePage("conversations.replies", 2) }
	if got := push(t, unset, none, false, false, mention, since, part); got.err != nil || got.reads != 2 || !got.marks["w-gone"].Own.Equal(replied) || got.log != "" {
		t.Errorf("rate limited partway with nothing recorded: %+v, want the reply at %v", got, replied)
	}
	if got := push(t, set, none, true, false, mention, since, part); !errors.As(got.err, &limit) || got.marks != nil {
		t.Errorf("rate limited partway with no time recorded: %+v, want the delivery refused", got)
	}
	gone := func(f *fixture, root string) { f.fake.RefuseReads(chanA, root, "thread_not_found") }
	if got := push(t, set, none, true, false, mention, since, gone); got.err != nil {
		t.Errorf("a thread Slack won't return: %v", got.err)
	}
	// The thread and its author's name come out of one budget, so two slow
	// answers never add up to more than Slack waits for a push. With none
	// left, neither is asked for, and the push does as when Slack can't answer.
	budget = time.Nanosecond
	if got := push(t, set, byApp(replied), true, false, mention, since, nil); got.err != nil || got.reads != 0 || got.names != 0 {
		t.Errorf("out of time with a time recorded: %+v, want it passed on with nothing asked", got)
	}
	if got := push(t, set, none, true, false, mention, since, nil); !errors.Is(got.err, context.DeadlineExceeded) || got.reads != 0 {
		t.Errorf("out of time with no time recorded: %+v, want the delivery refused", got)
	}
	if got := push(t, unset, none, false, false, mention, since, nil); got.err != nil || got.taken != 1 || got.reads != 0 {
		t.Errorf("out of time with nothing recorded: %+v, want it passed on with nothing asked", got)
	}
}

// A new thread's first message costs no read, since nobody can have replied. An
// edit of it can come after somebody has, and so can the loss of its file, which
// Slack doesn't mark as an edit.
func TestPushReadsAThreadForItsFirstMessageOnlyOnceChanged(t *testing.T) {
	var found []string
	f := newFixture(t, "", slack.IngressOptions{
		Recorded: func(string, string) (slack.ForeignReplies, bool) { return slack.ForeignReplies{}, false },
		Unowned: func(_ context.Context, _ string, threads []string) (map[string]bool, error) {
			return map[string]bool{threads[0]: true}, nil
		},
		Foreign: func(_ context.Context, _ string, marked map[string]slack.Marks) (map[string]slack.ForeignReplies, error) {
			found = slices.AppendSeq(found, maps.Keys(marked))
			return nil, nil
		},
	})
	root := f.fake.Post(chanA, alice, "question")
	f.sync()
	if f.push(f.fake.MessageEvent(chanA, root)); f.fake.Calls("conversations.replies") != 0 {
		t.Fatal("the thread was read for the message that begins it")
	}
	f.fake.AppReply(chanA, root, botUser, "B0APP", "answer", slack.Marker("w-elsewhere", "x", "i1"))
	f.fake.Edit(chanA, root, "another question")
	f.sync()
	if f.push(f.fake.ChangedEvent(chanA, root)); !slices.Equal(found, []string{root}) {
		t.Fatalf("found %v for an edit of a message another daemon answered, want %s", found, root)
	}
	found = nil
	other := f.fake.Post(chanA, alice, "what is this?")
	file := f.fake.Attach(chanA, other, "a.pdf", "application/pdf", []byte("%PDF-1.7"))
	f.sync()
	if f.push(f.fake.MessageEvent(chanA, other)); len(found) != 0 {
		t.Fatal("the thread was read for the message that begins it, with a file")
	}
	f.fake.AppReply(chanA, other, botUser, "B0APP", "answer", slack.Marker("w-elsewhere", "x", "i2"))
	f.fake.DeleteFile(chanA, other, file)
	f.sync()
	if f.push(f.fake.ChangedEvent(chanA, other)); !slices.Equal(found, []string{other}) {
		t.Fatalf("found %v for the lost file of a message another daemon answered, want %s", found, other)
	}
}

// Reconcile asks which threads no Work here owns among those that began
// before the start point and ask for a conversation, and those with marked
// replies; it records the marked ones before returning the page and counts
// the rest for doctor once the generation completes.
func TestReconcileFindsUnclaimedThreads(t *testing.T) {
	var asked, recorded []string
	var works []string
	owned := map[string]bool{}
	f := newFixture(t, `,"start":"mention"`, slack.IngressOptions{})
	start := f.fake.Now().Add(time.Hour)
	o := slack.IngressOptions{
		StartPoint: func(string) (time.Time, bool) { return start, true },
		Unowned: func(_ context.Context, _ string, threads []string) (map[string]bool, error) {
			asked = append(asked, threads...)
			out := map[string]bool{}
			for _, t := range threads {
				out[t] = !owned[t]
			}
			return out, nil
		},
		Foreign: func(_ context.Context, _ string, marked map[string]slack.Marks) (map[string]slack.ForeignReplies, error) {
			out := map[string]slack.ForeignReplies{}
			for t, marks := range marked {
				recorded = append(recorded, t)
				works = slices.AppendSeq(works, maps.Keys(marks))
				out[t] = foreignIn(marks)
			}
			return out, nil
		},
	}
	o.ActiveThreads = func(context.Context) (map[string][]string, error) { return nil, nil }
	f.in = slack.NewIngress(f.s, f.client, f.clock.Now, o)
	var old []string
	for i := 0; i < 10; i++ {
		old = append(old, f.fake.Post(chanA, alice, "<@"+botUser+"> question"))
	}
	f.fake.Post(chanA, bob, "chatter, no mention")
	marked := old[0]
	if _, err := f.client.PostMessage(context.Background(), slack.Post{Channel: chanA, ThreadTS: marked, Text: "answer", Metadata: slack.Marker("w-gone", "x", "i1")}); err != nil {
		t.Fatal(err)
	}
	mine := f.fake.Post(chanA, alice, "<@"+botUser+"> mine")
	owned[mine] = true
	if _, err := f.client.PostMessage(context.Background(), slack.Post{Channel: chanA, ThreadTS: mine, Text: "ours", Metadata: slack.Marker("w-here", "x", "i2")}); err != nil {
		t.Fatal(err)
	}
	f.fake.Advance(time.Minute)
	f.sync()
	f.scan()
	if len(recorded) != 1 || recorded[0] != marked || len(works) != 1 || works[0] != "w-gone" {
		t.Fatalf("offered %v naming %v, want only the marked thread no Work owns, naming its marker's Work", recorded, works)
	}
	got := f.in.Unclaimed()[chanA]
	if got.BeforeStart != 9 {
		t.Fatalf("unclaimed %+v, want 9 before the start point besides the marked one", got)
	}
	for _, a := range asked {
		if a != marked && a != mine && !contains(old, a) {
			t.Fatalf("asked about thread %s, which neither asks for a conversation nor holds marked replies", a)
		}
	}
}

// foreignIn is what is recorded of a thread with marks, all by unknown Work.
func foreignIn(marks slack.Marks) slack.ForeignReplies {
	r := slack.ForeignReplies{App: botUser}
	for _, m := range marks {
		if m.Last.After(r.Last) {
			r.Last = m.Last
		}
		if m.Own.After(r.Own) {
			r.Own = m.Own
		}
	}
	return r
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// kvTx is the slice of a storage.Tx Book.Register and MarkForeign use.
type kvTx struct {
	storage.Tx
	kv    map[string][]byte
	works []domain.Work
	read  int // how many Work it has answered with
}

func (t *kvTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.kv[ns+"|"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}

func (t *kvTx) Put(ns, key string, v []byte) error { t.kv[ns+"|"+key] = v; return nil }

func (t *kvTx) List(ns, prefix string) ([]storage.Entry, error) {
	var out []storage.Entry
	for k, v := range t.kv {
		if rest, ok := strings.CutPrefix(k, ns+"|"); ok && strings.HasPrefix(rest, prefix) {
			out = append(out, storage.Entry{Key: rest, Value: v})
		}
	}
	return out, nil
}

func (t *kvTx) ListWorks() ([]domain.Work, error) {
	t.read += len(t.works)
	return t.works, nil
}

func (t *kvTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	works, _ := storage.SelectWorks(t.works, q)
	t.read += len(works)
	return works, nil
}

// A new start point reads the earliest Work of its channel and no other, of
// thousands, and is what reading every Work gave: that Work's creation,
// whichever of a thread's keys it holds, in this entry's namespace alone.
func TestAStartPointReadsOnlyItsChannelsWork(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return now.Add(time.Duration(i-5000) * time.Minute) }
	const chanC, chanD, chanE, other = "C0QUIET", "C0POSTED", "C0REOPENED", "slack/T0OTHER"
	var works []domain.Work
	for i := range 4000 {
		works = append(works, domain.Work{ID: domain.ID(fmt.Sprintf("w%04d", i)), CreatedAt: at(i),
			CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: slack.ThreadKey(chanB, slack.TS(at(i)))}}})
	}
	own := func(i int, keys ...domain.CorrelationKey) { works[i].CorrelationKeys = keys }
	key := func(ns, id string) domain.CorrelationKey { return domain.CorrelationKey{Source: ns, ExternalID: id} }
	thread := slack.TS(now)
	own(100, key(other, slack.ThreadKey(chanA, thread)), key(other, slack.ThreadKey("D0ANYONE", thread)))
	own(200, key(ns, slack.ThreadKey(chanA, thread)+"/other")) // no thread's owner
	own(300, key("github.issue", "issue/1"), key(ns, slack.ThreadKey(chanA, thread)))
	own(400, key(ns, slack.ThreadKey(chanA+"X", thread)))
	own(500, key(ns, slack.GenerationKey(chanD, thread, "nightly", 2)))
	own(600, key(ns, slack.ThreadKey("D0SOMEONE", thread)))
	own(650, key(ns, slack.JoinedKey(chanE, thread, thread)))
	own(700, key(ns, slack.ThreadKey("D0ANYONE", thread)), key(ns, slack.ThreadKey(chanA, thread+"1")))

	for _, c := range []struct {
		channel string
		want    time.Time
		read    int
	}{
		{chanA, at(300), 2}, // and the one with a key that is no owner's
		{chanB, at(0), 1},
		{chanC, now, 0},
		{chanD, at(500), 1},
		{chanE, at(650), 1},
		{slack.DirectStart, at(600), 1},
	} {
		tx := &kvTx{kv: map[string][]byte{}, works: works}
		reg, err := slack.Register(tx, ns, []string{c.channel}, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		b := slack.NewBook()
		b.Load(reg)
		if got, ok := b.StartPoint(ns, c.channel); !ok || !got.Equal(c.want) {
			t.Errorf("%s starts at %v %v, want %v", c.channel, got, ok, c.want)
		}
		if tx.read != c.read {
			t.Errorf("%s's start point read %d Work of %d, want %d", c.channel, tx.read, len(works), c.read)
		}
	}
}

// A channel's start point is recorded once: the first registration's time,
// or the creation of the earliest Work already holding one of its threads
// (an entry upgraded from before start points). Later registrations, in
// this daemon or after a restart, keep it, and load the marked threads.
func TestStartPointsAreRecordedOnce(t *testing.T) {
	first := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	earlier := first.Add(-48 * time.Hour)
	tx := &kvTx{kv: map[string][]byte{}, works: []domain.Work{{ID: "w", CreatedAt: earlier,
		CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: slack.ThreadKey(chanA, slack.TS(earlier))}}}}}
	b := slack.NewBook()
	if reg, err := slack.Register(tx, ns, []string{chanA, chanB}, nil, first); err != nil {
		t.Fatal(err)
	} else {
		b.Load(reg)
	}
	if at, ok := b.StartPoint(ns, chanA); !ok || !at.Equal(earlier) {
		t.Fatalf("upgraded channel's start point %v %v, want its earliest Work's creation %v", at, ok, earlier)
	}
	if at, ok := b.StartPoint(ns, chanB); !ok || !at.Equal(first) {
		t.Fatalf("new channel's start point %v %v, want %v", at, ok, first)
	}
	posted := first.Add(-time.Hour)
	for _, at := range []time.Time{posted, posted.Add(-time.Hour)} { // the latest stands
		if err := slack.MarkForeign(tx, ns, chanB, map[string]slack.ForeignReplies{"1794597426.185892": byApp(at)}, first); err != nil {
			t.Fatal(err)
		}
	}
	// A record an earlier version made says nothing of when.
	tx.kv[slack.ClaimNamespace+"|foreign/"+url.PathEscape(ns)+"/"+chanB+"/1794597000.000001"] = []byte(`{"namespace":"` + ns + `","channel":"` + chanB + `","thread_ts":"1794597000.000001","at":"2026-11-13T12:00:00Z"}`)
	restarted := slack.NewBook()
	if reg, err := slack.Register(tx, ns, []string{chanB}, nil, first.Add(time.Hour)); err != nil {
		t.Fatal(err)
	} else {
		restarted.Load(reg)
	}
	if at, _ := restarted.StartPoint(ns, chanB); !at.Equal(first) {
		t.Fatalf("a restart moved the start point to %v", at)
	}
	if got := restarted.ForeignThreads(ns, chanB); len(got) != 2 || got["1794597426.185892"] != byApp(posted) || got["1794597000.000001"] != (slack.ForeignReplies{}) {
		t.Fatalf("marked threads after a restart: %v, want the one's latest reply at %v and the other's unknown", got, posted)
	}
	if reg, err := slack.Register(tx, ns, []string{slack.DirectStart}, nil, first.Add(time.Minute)); err != nil {
		t.Fatal(err)
	} else {
		b.Load(reg)
	}
	if at, ok := b.StartPoint(ns, "D0ANYONE"); !ok || !at.Equal(first.Add(time.Minute)) {
		t.Fatalf("a direct message's start point %v %v, want the entry's registration with direct messages", at, ok)
	}
	if _, ok := restarted.StartPoint("slack/T0OTHER", chanB); ok {
		t.Fatal("another namespace shares the start point")
	}
}
