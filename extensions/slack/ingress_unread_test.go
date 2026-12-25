package slack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/slack"
)

// generation is what one generation's pages gave.
type generation struct {
	pages  []extension.Snapshot
	seen   map[string]int // by item ID
	unread []extension.UnreadItem
}

// generation reads one to its end, a page at a time from what next returns.
func (f *fixture) generation(next func() *slack.Ingress) (generation, error) {
	f.t.Helper()
	out := generation{seen: map[string]int{}}
	scan := extension.Scan{Source: src}
	cursors := map[string]bool{}
	for i := 0; i < 1000; i++ {
		page, err := next().Reconcile(context.Background(), scan)
		if err != nil {
			return out, err
		}
		out.pages = append(out.pages, page)
		out.unread = append(out.unread, page.Unread...)
		for _, o := range page.Observations {
			out.seen[o.ID]++
		}
		if page.Complete {
			return out, nil
		}
		if !page.NotBefore.IsZero() {
			f.clock.Set(page.NotBefore)
		} else if page.NextCursor == "" || cursors[page.NextCursor] {
			f.t.Fatalf("scan stalled at %q", page.NextCursor)
		}
		cursors[page.NextCursor] = true
		scan.ScanID, scan.Cursor, scan.Checkpoint = page.ScanID, page.NextCursor, page.Checkpoint
	}
	f.t.Fatal("the generation did not end")
	return out, nil
}

func (f *fixture) same() *slack.Ingress { return f.in }

// restarted is an Ingress that remembers nothing, as after a restart.
func (f *fixture) restarted(o slack.IngressOptions) *slack.Ingress {
	o.ActiveThreads = func(context.Context) (map[string][]string, error) { return f.active, nil }
	return slack.NewIngress(f.s, f.client, f.clock.Now, o)
}

// Slack refusing one channel names it and reads the others. Any other error
// fails the scan, or a fault of the token's, or of Slack's own, would pass for
// a channel's.
func TestOnlyAChannelsOwnRefusalIsUnread(t *testing.T) {
	for code, said := range map[string]string{
		"not_in_channel":            "the bot isn't in C0OTHER: invite it, or take the channel off the entry",
		"channel_not_found":         "Slack finds no channel C0OTHER",
		"missing_scope":             "the app lacks the scope to read C0OTHER",
		"access_denied":             "Slack won't let the bot read C0OTHER (access_denied)",
		"channel_is_limited_access": "Slack won't let the bot read C0OTHER (channel_is_limited_access)",
		"internal_error":            "",
		"no_permission":             "",
		"team_access_not_granted":   "",
		"invalid_arguments":         "",
	} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t, "", slack.IngressOptions{})
			ts := f.fake.Post(chanA, alice, "hello")
			f.fake.RefuseReads(chanB, "", code) // read before chanA
			f.sync()
			got, err := f.generation(f.same)
			if said == "" {
				if !slack.IsCode(err, code) || len(got.unread) != 0 || len(got.seen) != 0 {
					t.Fatalf("%+v, %v; want the scan to fail with %s", got, err, code)
				}
				return
			}
			if err != nil || got.seen[item(chanA, ts, ts)] != 1 {
				t.Fatalf("the other channel wasn't read: %+v %v", got, err)
			}
			if len(got.unread) != 1 || got.unread[0].ID != "channel/"+chanB || got.unread[0].Code != code || !strings.HasPrefix(got.unread[0].Message, said) {
				t.Fatalf("unread %+v", got.unread)
			}
		})
	}
}

// A thread Slack won't return costs only itself, in the window or older and
// owned, unless the refusal is of its channel.
func TestAnUnreadableThreadCostsOnlyItself(t *testing.T) {
	f := newFixture(t, `,"history_hours":24`, slack.IngressOptions{})
	oldGone, oldKept := f.fake.Post(chanB, alice, "old, gone"), f.fake.Post(chanB, alice, "old, kept")
	f.fake.Advance(72 * time.Hour)
	oldReply := f.fake.Reply(chanB, oldKept, alice, "any news?")
	f.active[chanB] = []string{oldGone, oldKept}
	kept := f.fake.Post(chanB, alice, "kept")
	keptReply := f.fake.Reply(chanB, kept, bob, "reply")
	gone := f.fake.Post(chanB, alice, "gone")
	f.fake.Reply(chanB, gone, bob, "reply")
	other := f.fake.Post(chanA, alice, "other")
	f.fake.RefuseReads(chanB, gone, "thread_not_found")
	f.fake.RefuseReads(chanB, oldGone, "thread_not_found")
	f.sync()
	got, err := f.generation(f.same)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{item(chanB, gone, gone), item(chanB, kept, kept), item(chanB, kept, keptReply), item(chanB, oldKept, oldKept), item(chanB, oldKept, oldReply), item(chanA, other, other)} {
		if got.seen[id] != 1 {
			t.Errorf("%s observed %d times, want once", id, got.seen[id])
		}
	}
	if len(got.unread) != 2 || got.unread[0].ID != slack.ThreadKey(chanB, gone) || got.unread[1].ID != slack.ThreadKey(chanB, oldGone) || got.unread[0].Code != "thread_not_found" {
		t.Fatalf("unread %+v", got.unread)
	}

	// The bot was removed after the channel's history was read.
	f.fake.RefuseReads(chanB, gone, "not_in_channel")
	f.clock.Add(2 * time.Hour) // past refresh_minutes, so threads are read again
	if got, err = f.generation(f.same); err != nil {
		t.Fatal(err)
	}
	if len(got.unread) != 1 || got.unread[0].ID != "channel/"+chanB || got.seen[item(chanB, kept, keptReply)] != 0 || got.seen[item(chanA, other, other)] != 1 {
		t.Fatalf("a channel lost partway: unread %+v, seen %v", got.unread, got.seen)
	}
}

// A page holds no more than it may, and the next goes on inside the thread it
// ended in, whether or not the daemon restarted between them.
func TestPagesEndInsideAThread(t *testing.T) {
	const most = 4
	o := slack.IngressOptions{PageItems: most}
	f := newFixture(t, `,"history_hours":24`, o)
	want := map[string]bool{}
	thread := func(channel string, replies int) string {
		root := f.fake.Post(channel, alice, "root")
		want[item(channel, root, root)] = true
		for i := 0; i < replies; i++ {
			want[item(channel, root, f.fake.Reply(channel, root, bob, "reply "+strconv.Itoa(i)))] = true
		}
		return root
	}
	f.active[chanA] = []string{thread(chanA, 0), thread(chanA, 9), thread(chanA, most), thread(chanA, 1)}
	f.fake.Advance(72 * time.Hour)
	for _, replies := range []int{0, 11, 2, most - 1, most, 0, 0, 1} {
		thread(chanA, replies)
	}
	thread(chanB, 6)
	f.sync()
	for name, next := range map[string]func() *slack.Ingress{
		"one process":               f.same,
		"from memory":               f.same,
		"a restart after each page": func() *slack.Ingress { return f.restarted(o) },
	} {
		got, err := f.generation(next)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for i, p := range got.pages {
			if len(p.Observations) > most {
				t.Fatalf("%s: page %d holds %d items, over %d", name, i, len(p.Observations), most)
			}
		}
		for id := range want {
			if got.seen[id] != 1 {
				t.Errorf("%s: %s observed %d times, want once", name, id, got.seen[id])
			}
		}
		if len(got.seen) != len(want) || len(got.unread) != 0 {
			t.Fatalf("%s: observed %d of %d, unread %+v", name, len(got.seen), len(want), got.unread)
		}
	}
}

// Long messages fill a page before there are many of them. One longer than a
// page is still given, on a page of its own.
func TestPagesAreBoundedInBytes(t *testing.T) {
	const most = 8 << 10
	f := newFixture(t, "", slack.IngressOptions{PageBytes: most})
	root := f.fake.Post(chanA, alice, "root")
	for i := 0; i < 12; i++ {
		f.fake.Reply(chanA, root, bob, strings.Repeat("x", 3000))
	}
	huge := f.fake.Reply(chanA, root, bob, strings.Repeat("x", 2*most))
	f.fake.Reply(chanA, root, bob, "after it")
	f.sync()
	got, err := f.generation(f.same)
	if err != nil || len(got.seen) != 15 {
		t.Fatalf("observed %d of 15: %v", len(got.seen), err)
	}
	for i, p := range got.pages {
		alone := len(p.Observations) == 1 && p.Observations[0].ID == item(chanA, root, huge)
		if data, _ := json.Marshal(p.Observations); len(data) > most+2 && !alone {
			t.Fatalf("page %d holds %d items of %d bytes, over %d", i, len(p.Observations), len(data), most)
		}
	}
}

// At one request a minute, a page is deferred at every thread and asked for
// again. What Slack refused isn't, or it would take each minute's request and
// the threads after it would never be read.
func TestAnUnreadableThreadDoesNotStallAPacedScan(t *testing.T) {
	f := newFixture(t, "", slack.IngressOptions{})
	limiter := &perMinute{base: http.DefaultTransport, now: f.clock.Now, next: map[string]time.Time{}}
	cfg, err := slack.ParseConnection([]byte(`{"api_url":"` + f.fake.URL + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	client, err := slack.NewClient(cfg, func(context.Context, string) (string, error) { return "xoxb-test", nil },
		slack.ClientOptions{Now: f.clock.Now, HTTP: &http.Client{Transport: limiter}})
	if err != nil {
		t.Fatal(err)
	}
	in := slack.NewIngress(f.s, client, f.clock.Now, slack.IngressOptions{})
	last := f.fake.Post(chanA, alice, "read last")
	reply := f.fake.Reply(chanA, last, bob, "reply")
	for i := 0; i < 3; i++ {
		gone := f.fake.Post(chanA, alice, "gone")
		f.fake.Reply(chanA, gone, bob, "reply")
		f.fake.RefuseReads(chanA, gone, "thread_not_found")
	}
	f.sync()
	got, err := f.generation(func() *slack.Ingress { return in })
	if err != nil || got.seen[item(chanA, last, reply)] != 1 || len(got.unread) != 3 {
		t.Fatalf("seen %v, unread %+v, %v", got.seen, got.unread, err)
	}
	if n := f.fake.Calls("conversations.replies"); n != 4 {
		t.Fatalf("%d threads asked for, want each of 4 once", n)
	}
}

// The slack check names every channel the last scan couldn't read, not only
// the first, until one reads it or the entry stops watching it.
func TestDoctorNamesEachUnreadChannel(t *testing.T) {
	l := newLiveEntry(t)
	channels := []string{"C0A", "C0B", "C0C"}
	for _, ch := range channels {
		l.fake.Join(ch, bob)
	}
	l.configure("", channels...)
	scan := func() {
		t.Helper()
		in, scan := l.ingress(t), extension.Scan{Source: src}
		for i := 0; i < 50; i++ {
			page, err := in.Reconcile(context.Background(), scan)
			if err != nil {
				t.Fatal(err)
			}
			if page.Complete {
				return
			}
			scan.ScanID, scan.Cursor, scan.Checkpoint = page.ScanID, page.NextCursor, page.Checkpoint
		}
		t.Fatal("scan did not complete")
	}
	named := func() string {
		all := strings.Join(l.doctor().Items, "\n")
		return strings.Join(slices.DeleteFunc(slices.Clone(channels), func(ch string) bool { return !strings.Contains(all, "the bot isn't in "+ch+": invite it") }), " ")
	}
	l.fake.RefuseReads("C0A", "", "not_in_channel")
	l.fake.RefuseReads("C0C", "", "not_in_channel")
	scan()
	if c := l.doctor(); named() != "C0A C0C" || c.Status != inproc.CheckWarn || c.Code != "channels_unread" {
		t.Fatalf("doctor names %q: %+v", named(), c)
	}
	l.configure("", "C0B", "C0C")
	if got := named(); got != "C0C" {
		t.Fatalf("with C0A off the entry doctor names %q", got)
	}
	l.fake.RefuseReads("C0C", "", "")
	scan()
	if c := l.doctor(); named() != "" || c.Code == "channels_unread" {
		t.Fatalf("doctor after a whole scan: %+v", c)
	}
}
