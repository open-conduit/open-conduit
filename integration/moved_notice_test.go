package integration_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// movedFrom gives items of a source unfinished Work in another scope that
// heard of them, as the scope an entry moved from has, then registers the
// source again in its own, which ends that Work. cancelled items' Work ended
// before that, by hand.
type movedFrom struct {
	t       *testing.T
	store   *sqlite.Store
	now     func() time.Time
	ns      string
	ingress *runtime.Ingress
}

func (m movedFrom) work(kind, item string, ended bool) {
	m.t.Helper()
	key := domain.CorrelationKey{Source: m.ns, ExternalID: item}
	if err := m.store.Transact(context.Background(), storage.Guard{Now: m.now()}, func(tx storage.Tx) error {
		if _, err := tx.Scope("old"); err != nil {
			if err = tx.PutScope(domain.Scope{ID: "old", Name: "old"}, 0); err != nil {
				return err
			}
		}
		w := domain.Work{ID: domain.ID("left/" + item), ScopeID: "old", Kind: kind, State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{key}}
		if err := tx.PutWork(w, 0); err != nil {
			return err
		}
		if _, _, err := runtime.AcceptInTx(tx, "old", domain.Event{ID: domain.ID("before/" + item), Type: "fixture.before", Source: m.ns, DeliveryID: "before/" + item,
			CorrelationKey: &key, OccurredAt: m.now(), ReceivedAt: m.now()}); err != nil || !ended {
			return err
		}
		w, err := tx.Work(w.ID)
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	}); err != nil {
		m.t.Fatal(err)
	}
}

func (m movedFrom) end(source string, register func()) {
	m.t.Helper()
	m.ingress.Unregister(source)
	register()
}

// The entry that moved is the only one left to tell people that the agent on
// their issue has gone, since its Work is in the scope the entry left (#1408).
// It says so once, and takes off the labels that promise an agent. Work an
// operator had cancelled there says nothing new.
func TestGitHubMovedEntryTellsTheIssuesItLeft(t *testing.T) {
	e := newGitHubEnv(t)
	fk, l := e.fake, e.settings.Labels
	issue, held, byHand := fk.OpenIssue("Waiting", "", ghAlice, "bug", l.Claimed, l.Review), fk.OpenIssue("Held", "", ghAlice, l.Scheduled), fk.OpenIssue("Cancelled", "", ghAlice, l.Claimed)
	pull := fk.OpenPull("A PR of its own", "", "topic", "abc1234def", ghAlice)
	m := movedFrom{t, e.store, e.clock.Now, ghNS, e.ingress}
	m.work(gh.WorkKind, "issue/"+strconv.Itoa(issue), false)
	m.work(gh.WorkKindHeld, "issue/"+strconv.Itoa(held), false)
	m.work(gh.WorkKind, "issue/"+strconv.Itoa(byHand), true)
	m.work(gh.WorkKindPull, gh.PullRequestKey(pull), false)
	m.end(ghSource, e.register)
	for range 3 {
		e.converge()
		e.clock.Add(time.Hour)
	}
	for _, tc := range []struct {
		number int
		notice string
		labels []string
	}{
		{issue, gh.MovedNotice, []string{"bug"}},
		{held, gh.MovedNotice, []string{l.Scheduled}},
		{byHand, "", []string{l.Claimed}},
		{pull, gh.MovedPullNotice, nil},
	} {
		if got := fk.Labels(tc.number); !slices.Equal(got, tc.labels) && len(got)+len(tc.labels) > 0 {
			t.Errorf("#%d is labelled %v, want %v", tc.number, got, tc.labels)
		}
		cs := fk.Comments(tc.number)
		if tc.notice == "" && len(cs) != 0 || tc.notice != "" && (len(cs) != 1 || !strings.Contains(cs[0].Body, tc.notice)) {
			t.Errorf("#%d was told %+v, want %q once", tc.number, cs, tc.notice)
		}
	}
}

func TestTrackerMovedEntryTellsTheIssuesItLeft(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, make, false)
			f, l := e.f, e.f.settings.Labels
			f.addIssue(f.key1, "Waiting", f.open, l.Claimed, l.Status("review"))
			f.addIssue(f.key2, "Cancelled", f.open, l.Claimed)
			m := movedFrom{t, e.store, e.clock.Now, f.ns, e.ingress}
			m.work(f.typ+".issue", tracker.IssueKey(f.key1, ""), false)
			m.work(f.typ+".issue", tracker.IssueKey(f.key2, ""), true)
			m.end(e.source, e.register)
			for range 3 {
				e.converge()
				e.clock.Add(time.Hour)
			}
			labels, status, bodies := f.snapshot(f.key1)
			if len(labels) != 0 || status != f.open || len(bodies) != 1 || !strings.Contains(bodies[0], "close and reopen it") {
				t.Errorf("the issue left behind: labels %v, status %s, comments %q", labels, status, bodies)
			}
			if labels, _, bodies := f.snapshot(f.key2); !slices.Equal(labels, []string{l.Claimed}) || len(bodies) != 0 {
				t.Errorf("an issue cancelled by hand: labels %v, comments %q", labels, bodies)
			}
		})
	}
}

func TestSlackMovedEntryTellsTheThreadsItLeft(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	left, byHand := e.fake.Post(slChannel, slAlice, "The VPN drops"), e.fake.Post(slChannel, slAlice, "Never mind")
	m := movedFrom{t, e.store, e.clock.Now, slNS, e.ingress}
	m.work(sl.WorkKind, sl.ThreadKey(slChannel, left), false)
	m.work(sl.WorkKind, sl.ThreadKey(slChannel, byHand), true)
	m.end(slSource, e.register)
	for range 3 {
		e.converge()
		e.clock.Add(time.Hour)
	}
	if got := e.fake.AgentReplies(slChannel, left); len(got) != 1 || got[0].Text != sl.MovedNotice {
		t.Errorf("the thread left behind was told %+v", got)
	}
	if got := e.fake.AgentReplies(slChannel, byHand); len(got) != 0 {
		t.Errorf("a thread cancelled by hand was told %+v", got)
	}
}
