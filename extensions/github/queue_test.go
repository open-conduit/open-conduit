package github_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// left is the item of res's observations that says the PR left the queue.
func left(obs []extension.Observation, item string) *extension.Observation {
	for i := range obs {
		if obs[i].ID == item {
			return &obs[i]
		}
	}
	return nil
}

// A PR that leaves the merge queue without merging is observed once for each
// time it leaves, alike from the webhook and from a scan, with GitHub's
// reason. Pushing to it afterwards isn't news of the queue (#1614).
func TestLeavingTheMergeQueueIsObservedOnce(t *testing.T) {
	f := newFixture(t, "")
	fk := f.fake
	fk.OpenIssue("Header", "", alice)
	fk.SetMergeQueue("main", true)
	pr := fk.OpenPull("Blue header", "Closes #1", "agent/issue-1", "sha1", alice)
	item := "pr/" + strconv.Itoa(pr) + "/queue"
	absent := func(when string) {
		t.Helper()
		if _, ok := f.scan(t)[item]; ok {
			t.Fatalf("%s observed as having left the queue", when)
		}
	}
	absent("a PR that never joined")
	fk.QueuePull(pr)
	absent("a queued PR")

	fk.LeaveQueue(pr, "failed_checks")
	scanned, ok := f.scan(t)[item]
	if !ok || scanned.Event.Type != gh.TypePullDequeued || key(scanned) != "issue/1" {
		t.Fatalf("leaving not observed for the issue: %+v", scanned)
	}
	if p := payload[gh.DequeuedPayload](t, scanned); p.Number != pr || p.Repo != repo || p.Reason != "failed_checks" {
		t.Fatalf("payload: %+v", p)
	}
	// The webhook's own reason isn't one of the history's, and isn't used.
	pushed := left(f.push(t, "pull_request", "d-left", fk.PullHook("dequeued", pr)).Observations, item)
	if pushed == nil {
		t.Fatal("the webhook did not observe the leaving")
	}
	sameIdentity(t, "left the queue", *pushed, scanned)
	// Any other webhook of the PR doesn't ask about the queue.
	asked := len(fk.Requests())
	if o := left(f.push(t, "pull_request", "d-edit", fk.PullHook("edited", pr)).Observations, item); o != nil {
		t.Fatal("an edit was observed as leaving the queue")
	}
	for _, r := range fk.Requests()[asked:] {
		if r == "POST /graphql" {
			t.Fatal("an edit asked about the merge queue")
		}
	}

	fk.PushPull(pr, "sha2")
	if again := f.scan(t)[item]; again.Version != scanned.Version {
		t.Fatal("a push made the same leaving a new version")
	}
	fk.QueuePull(pr)
	absent("a PR that joined again")
	fk.LeaveQueue(pr, "manual")
	if again := f.scan(t)[item]; again.Version == scanned.Version || payload[gh.DequeuedPayload](t, again).Reason != "manual" {
		t.Fatalf("leaving again kept the old version: %+v", again)
	}
}

// GitHub records a PR that the queue merged as leaving the queue, and sends
// the webhook for it, which may still have the PR as open. It is
// observed as merged, and never as leaving without merging.
func TestMergingFromTheQueueIsNotLeavingIt(t *testing.T) {
	f := newFixture(t, "")
	fk := f.fake
	fk.OpenIssue("Header", "", alice)
	fk.SetMergeQueue("main", true)
	pr := fk.OpenPull("Blue header", "Closes #1", "agent/issue-1", "sha1", alice)
	item := "pr/" + strconv.Itoa(pr)
	// Each is told of and scanned for as GitHub stands at that moment.
	check := func(when string) (scanned map[string]extension.Observation) {
		t.Helper()
		if o := left(f.push(t, "pull_request", "d-"+when, fk.PullHook("dequeued", pr)).Observations, item+"/queue"); o != nil {
			t.Errorf("%s: a webhook of a merge was observed as leaving the queue: %+v", when, o)
		}
		scanned = f.scan(t)
		if _, ok := scanned[item+"/queue"]; ok {
			t.Errorf("%s: a scan observed a merge as leaving the queue", when)
		}
		return scanned
	}
	fk.QueuePull(pr)
	check("queued")
	fk.LeaveQueue(pr, "merged")
	check("taken-off")
	fk.MergePull(pr)
	if o := check("merged")[item]; o.Event.Type != gh.TypePullMerged {
		t.Errorf("the merge was observed as %s", o.Event.Type)
	}
}

// What the queue did before the scan's horizon is old news: a daemon that
// starts reading a repository isn't told of last week's.
func TestLeavingTheQueueLongAgoIsNotNews(t *testing.T) {
	f := newFixture(t, "")
	fk := f.fake
	pr := fk.OpenPull("Old", "", "old", "sha1", alice)
	fk.QueuePull(pr)
	fk.LeaveQueue(pr, "failed_checks")
	f.now = fk.Now().Add(3 * time.Hour)
	if _, ok := f.scan(t)["pr/"+strconv.Itoa(pr)+"/queue"]; ok {
		t.Fatal("a leaving from before the horizon was observed")
	}
}

// A connection that may not ask about the queue, and a GitHub that has none,
// still read everything else. So does one GitHub fails for a moment, whose
// scan names what it couldn't read.
func TestScanWithoutTheMergeQueue(t *testing.T) {
	for name, c := range map[string]struct {
		upset  func(*fixture)
		unread string
	}{
		"no merge queues": {upset: func(f *fixture) { f.fake.WithoutMergeQueues() }},
		"refused":         {upset: func(f *fixture) { f.fake.Answer("/graphql", http.StatusForbidden) }},
		"failing":         {upset: func(f *fixture) { f.fake.Answer("/graphql", http.StatusBadGateway) }, unread: "http_502"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "")
			pr := f.fake.OpenPull("Header", "", "feature", "sha1", alice)
			f.fake.SetCheck("sha1", "ci", "completed", "success")
			c.upset(f)
			obs, unread := f.scanUnread(t)
			item := "pr/" + strconv.Itoa(pr)
			for _, want := range []string{item, item + "/checks"} {
				if _, ok := obs[want]; !ok {
					t.Errorf("%s was not observed", want)
				}
			}
			if unread["pulls/queue"] != c.unread {
				t.Errorf("unread: %v, want the queue as %q", unread, c.unread)
			}
		})
	}
}
