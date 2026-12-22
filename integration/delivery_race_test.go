package integration_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	gh "github.com/open-conduit/open-conduit/extensions/github"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// betweenStore runs between once, before the second transaction made through
// it: a delivery records its intent in the first and claims it in the
// second, so between is another caller getting there first.
type betweenStore struct {
	storage.Store
	calls   *int
	between func()
}

func newBetweenStore(s storage.Store, between func()) betweenStore {
	return betweenStore{Store: s, calls: new(int), between: between}
}

func (s betweenStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if *s.calls++; *s.calls == 2 {
		s.between()
	}
	return s.Store.Transact(ctx, g, fn)
}

// A tool call records a durable intent, and a projector pass may claim it
// before the call does. The write is then being made, or is made, once, so
// the call answers with the intent's state. It used to fail with
// storage.ErrConflict, which an agent read as GitHub being unreachable and
// to try again (#1138).

func TestGitHubCommentAPassDeliversFirst(t *testing.T) {
	for _, lost := range []bool{false, true} {
		e := newGitHubEnv(t)
		n := e.fake.OpenIssue("Header", "", ghAlice)
		want := "posted"
		if lost {
			// The pass's post is ambiguous, so its marker search is due later.
			e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues/"+strconv.Itoa(n)+"/comments", 1)
			want = "attempted"
		}
		p, err := gh.NewProjector(gh.ProjectorOptions{Store: newBetweenStore(e.store, func() { _, _ = e.projector.Converge(context.Background(), 50) }),
			Client: e.client, Settings: e.settings, Now: e.clock.Now, SearchDelay: 30 * time.Second, Writers: e.writers, Scope: ghScope})
		if err != nil {
			t.Fatal(err)
		}
		state, err := p.Deliver(context.Background(), gh.Intent{ID: "call/x/start", Work: "w", Number: n, Body: "Working on this.", Durable: true})
		if err != nil || state != want || len(e.fake.Comments(n)) != 1 {
			t.Fatalf("lost %v: state %q, want %q; err %v; %d comments", lost, state, want, err, len(e.fake.Comments(n)))
		}
	}
}

func TestGitHubIssueAPassOpensFirst(t *testing.T) {
	e := newGitHubEnv(t)
	p, err := gh.NewProjector(gh.ProjectorOptions{Store: newBetweenStore(e.store, func() { _, _ = e.projector.Converge(context.Background(), 50) }),
		Client: e.client, Settings: e.settings, Now: e.clock.Now, SearchDelay: 30 * time.Second, Writers: e.writers, Scope: ghScope})
	if err != nil {
		t.Fatal(err)
	}
	in := gh.IssueIntent{ID: "call/x/create", Work: "w", Title: "Follow-up", Body: "Later."}
	issue, state, err := p.CreateIssue(context.Background(), in)
	if err != nil || state != "posted" || issue.Number == 0 || issue.URL == "" {
		t.Fatalf("issue %+v, state %q, err %v", issue, state, err)
	}
	again, _, err := e.projector.CreateIssue(context.Background(), in)
	if err != nil || again != issue {
		t.Fatalf("the intent's issue is %+v (%v), the call answered %+v", again, err, issue)
	}
}

func TestTrackerCommentAPassDeliversFirst(t *testing.T) {
	e := newTrackerEnv(t, linearFake, false)
	e.f.addIssue(e.f.key1, "Header", e.f.open)
	p, err := tracker.NewProjector(tracker.ProjectorOptions{Store: newBetweenStore(e.store, func() { _, _ = e.projector.Converge(context.Background(), 50) }),
		Service: e.service, Settings: e.f.settings, Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	state, err := p.Deliver(context.Background(), tracker.Intent{ID: "call/x/start", Work: "w", Issue: e.f.key1, Body: "Working on this.", Durable: true})
	_, _, bodies := e.f.snapshot(e.f.key1)
	if err != nil || state != tracker.StatePosted || len(bodies) != 1 {
		t.Fatalf("state %q, err %v, comments %q", state, err, bodies)
	}
}

func TestSlackReplyAPassDeliversFirst(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Exports time out")
	p, err := sl.NewProjector(sl.ProjectorOptions{Store: newBetweenStore(e.store, func() { _, _ = e.projector.Converge(context.Background(), 50) }),
		Client: e.client, Settings: e.settings, Now: e.clock.Now, SearchDelay: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	state, err := p.Deliver(context.Background(), sl.Intent{ID: "call/x/post", Work: "w", Channel: slChannel, Thread: root, Text: "Done.", Durable: true})
	if err != nil || state != sl.IntentPosted {
		t.Fatalf("state %q, err %v", state, err)
	}
}
