package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// recordReads notes which records of one kind the store answers with: what an
// extension in a process of its own is sent.
type recordReads struct {
	storage.Store
	namespace, prefix string
	sent              map[string]bool
}

func (s *recordReads) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(recordReadsTx{tx, s}) })
}

type recordReadsTx struct {
	storage.Tx
	s *recordReads
}

func (t recordReadsTx) note(namespace, key string) {
	if t.s.sent != nil && namespace == t.s.namespace && strings.HasPrefix(key, t.s.prefix) {
		t.s.sent[key] = true
	}
}

func (t recordReadsTx) Get(namespace, key string) ([]byte, error) {
	v, err := t.Tx.Get(namespace, key)
	if err == nil {
		t.note(namespace, key)
	}
	return v, err
}

func (t recordReadsTx) List(namespace, prefix string) ([]storage.Entry, error) {
	rows, err := t.Tx.List(namespace, prefix)
	for _, row := range rows {
		t.note(namespace, row.Key)
	}
	return rows, err
}

// during is the records of the kind fn is sent, in order.
func (s *recordReads) during(fn func()) []string {
	s.sent = map[string]bool{}
	fn()
	return slices.Sorted(maps.Keys(s.sent))
}

// intentRecordKey is the key a post's record is kept under, in every
// extension that posts.
func intentRecordKey(id string) string { return "intent/" + githubDigest(id)[:40] }

// ageStore leaves the store as a release before posts were indexed left it
// after n more posts like the one with ID like: the records, and no index.
func ageStore(t *testing.T, s storage.Store, now time.Time, namespace, like string, n int) {
	t.Helper()
	if err := s.Transact(context.Background(), storage.Guard{Now: now}, func(tx storage.Tx) error {
		raw, err := tx.Get(namespace, intentRecordKey(like))
		if err != nil {
			return err
		}
		var record map[string]any
		if err = json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if record["state"] != "posted" {
			return fmt.Errorf("the post to copy is %v", record["state"])
		}
		for i := range n {
			record["id"] = "tool/old-" + strconv.Itoa(i)
			if raw, err = json.Marshal(record); err != nil {
				return err
			}
			if err = tx.Put(namespace, intentRecordKey(record["id"].(string)), raw); err != nil {
				return err
			}
		}
		index, err := tx.List(namespace, "unfinished/")
		for _, row := range index {
			if err = tx.Delete(namespace, row.Key); err != nil {
				return err
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// poster is one extension's posts, for TestAPassReadsOnlyUnfinishedPosts.
type poster struct {
	store     storage.Store
	namespace string
	clock     *ghClock
	// lose has the service make the next post and its answer get lost.
	lose func()
	// posted counts the posts the service has.
	posted func() int
	// on is a projector over a store: post makes one durable post, pass runs
	// a pass and returns how many posts it found made already, and quiet, if
	// the extension has it, says that nothing is left to do.
	on func(storage.Store) (post func(id string) (string, error), pass func() (recovered int, err error), quiet func() (bool, error))
}

// A pass, and the check that lets one sleep, are sent the posts that are
// unfinished and none of the 10,000 made before. One left unfinished by a
// release that kept no index is finished too, once, and a post asked for again
// is still known.
func TestAPassReadsOnlyUnfinishedPosts(t *testing.T) {
	ctx := context.Background()
	for name, open := range map[string]func(*testing.T) poster{
		"github": func(t *testing.T) poster {
			e := newGitHubEnv(t)
			n := e.fake.OpenIssue("Header wobbles", "", ghAlice)
			return poster{store: e.store, namespace: "github.projection." + githubDigest(ghNS)[:16], clock: e.clock,
				lose:   func() { e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues/"+strconv.Itoa(n)+"/comments", 1) },
				posted: func() int { return len(e.fake.Comments(n)) },
				on: func(s storage.Store) (func(string) (string, error), func() (int, error), func() (bool, error)) {
					p, err := gh.NewProjector(gh.ProjectorOptions{Store: s, Client: e.client, Settings: e.settings, Now: e.clock.Now, Scope: ghScope})
					if err != nil {
						t.Fatal(err)
					}
					return func(id string) (string, error) {
							return p.Deliver(ctx, gh.Intent{ID: id, Work: "work/1", Number: n, Body: "Said by " + id, Durable: true})
						}, func() (int, error) {
							res, err := p.Converge(ctx, 50)
							return res.Recovered, err
						}, func() (bool, error) {
							quiet, _, err := p.Quiet(ctx)
							return quiet, err
						}
				}}
		},
		"slack": func(t *testing.T) poster {
			e := newSlackEnv(t, "", sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
			return poster{store: e.store, namespace: "slack.projection." + slProjectionNS(), clock: e.clock,
				lose:   func() { e.fake.FailNextPost("lost") },
				posted: func() int { return len(e.fake.AgentReplies(slChannel, root)) },
				on: func(s storage.Store) (func(string) (string, error), func() (int, error), func() (bool, error)) {
					p, err := sl.NewProjector(sl.ProjectorOptions{Store: s, Client: e.client, Settings: e.settings, Now: e.clock.Now})
					if err != nil {
						t.Fatal(err)
					}
					return func(id string) (string, error) {
							return p.Deliver(ctx, sl.Intent{ID: id, Work: "work/1", Channel: slChannel, Thread: root, Text: "Said by " + id, Durable: true})
						}, func() (int, error) {
							res, err := p.Converge(ctx, 50)
							return res.Recovered, err
						}, func() (bool, error) { return p.Quiet(ctx) }
				}}
		},
		"linear": func(t *testing.T) poster {
			e := newTrackerEnv(t, linearFake, false)
			e.f.addIssue(e.f.key1, "Header wobbles", e.f.open)
			return poster{store: e.store, namespace: "linear.projection." + githubDigest(e.f.ns)[:16], clock: e.clock,
				lose: e.f.loseComment,
				posted: func() int {
					_, _, bodies := e.f.snapshot(e.f.key1)
					return len(bodies)
				},
				on: func(s storage.Store) (func(string) (string, error), func() (int, error), func() (bool, error)) {
					p, err := tracker.NewProjector(tracker.ProjectorOptions{Store: s, Service: e.service, Settings: e.f.settings, Now: e.clock.Now})
					if err != nil {
						t.Fatal(err)
					}
					return func(id string) (string, error) {
							return p.Deliver(ctx, tracker.Intent{ID: id, Work: "work/1", Issue: e.f.key1, Body: "Said by " + id, Durable: true})
						}, func() (int, error) {
							res, err := p.Converge(ctx, 50)
							return res.Recovered, err
						}, nil
				}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := open(t)
			reads := &recordReads{Store: o.store, namespace: o.namespace, prefix: "intent/"}
			post, pass, quiet := o.on(reads)
			has := func(when string, want int) {
				t.Helper()
				if n := o.posted(); n != want {
					t.Fatalf("%s: the service has %d posts, want %d", when, n, want)
				}
			}
			// lost makes a post whose answer never arrives, due a search.
			lost := func(id string) {
				t.Helper()
				o.lose()
				if state, _ := post(id); state != "attempted" {
					t.Fatalf("%s: %q, want its answer lost", id, state)
				}
				o.clock.Add(time.Minute)
			}
			// finds runs a pass that finds want posts made already.
			finds := func(when string, want int) {
				t.Helper()
				if n, err := pass(); n != want || err != nil {
					t.Fatalf("%s: a pass found %d posts made already (%v), want %d", when, n, err, want)
				}
			}
			rests := func(when string, want bool) {
				t.Helper()
				if quiet == nil {
					return
				}
				if got, err := quiet(); got != want || err != nil {
					t.Fatalf("%s: quiet %v (%v), want %v", when, got, err, want)
				}
			}
			only := func(when string, sent []string, want ...string) {
				t.Helper()
				if !slices.Equal(sent, want) {
					t.Fatalf("%s: sent %d records (%q), want %q", when, len(sent), sent[:min(len(sent), 3)], want)
				}
			}

			if state, err := post("tool/first"); state != "posted" || err != nil {
				t.Fatalf("%q %v", state, err)
			}
			lost("tool/before")
			ageStore(t, o.store, o.clock.Now(), o.namespace, "tool/first", 10_000)
			has("before the upgrade", 2)
			rests("just upgraded", false)
			finds("just upgraded", 1)
			has("just upgraded", 2)

			lost("tool/after")
			key := intentRecordKey("tool/after")
			if quiet != nil {
				only("asked whether to sleep", reads.during(func() { rests("one unfinished", false) }), key)
			}
			// A daemon started again builds nothing again.
			post, pass, quiet = o.on(reads)
			only("a pass", reads.during(func() { finds("one unfinished", 1) }), key)
			only("the next pass", reads.during(func() {
				finds("none unfinished", 0)
				rests("none unfinished", true)
			}))
			for _, id := range []string{"tool/first", "tool/before", "tool/after"} {
				if state, err := post(id); state != "posted" || err != nil {
					t.Fatalf("%s asked for again: %q %v", id, state, err)
				}
			}
			has("in the end", 3)
		})
	}
}

// A prompt that waits for a button or a reply is found the same way until it is
// settled, one asked before the upgrade included, and no pass is sent it after.
func TestASlackPassReadsOnlyOpenPrompts(t *testing.T) {
	for name, c := range map[string]struct{ extra, answered string }{
		"a button": {"", "requests"},
		"a reply":  {`,"receiver":"none"`, "thread"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newSlackEnv(t, c.extra, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Please deploy 1.2")
			e.sync()
			e.reconcile()
			e.route()
			state := extension.RequestOpen
			e.requests = func(context.Context, domain.ID, domain.ID) ([]extension.RequestOffer, error) {
				return []extension.RequestOffer{{Provider: "decisions", Request: extension.Request{ID: "ask/1", Label: "Approve or refuse", Action: "answer", Responders: []string{"slack"}, State: state}}}, nil
			}
			offered := true
			e.actions = func(context.Context, domain.ID, domain.ID) ([]extension.ActionOffer, error) {
				if !offered {
					return nil, nil
				}
				return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Approve or refuse", Choices: []string{"approve", "refuse"}}}}, nil
			}
			acts := 0
			e.act = func(context.Context, extension.ActRequest) (extension.ActResult, error) {
				acts++
				state, offered = extension.RequestAnswered, false
				return extension.ActResult{Added: true, Message: "answered"}, nil
			}
			if res := e.converge(); res.Posted != 1 {
				t.Fatalf("prompt: %+v", res)
			}
			ns := "slack.projection." + slProjectionNS()
			var key string
			e.read(func(tx storage.Tx) error {
				rows, err := tx.List(ns, "intent/")
				if len(rows) != 1 {
					t.Fatalf("%d records, want the prompt's", len(rows))
				}
				key = rows[0].Key
				return err
			})
			if _, err := e.projector.Deliver(context.Background(), sl.Intent{ID: "tool/first", Work: "work/1", Channel: slChannel, Thread: root, Text: "Looking", Durable: true}); err != nil {
				t.Fatal(err)
			}
			ageStore(t, e.store, e.clock.Now(), ns, "tool/first", 1000)
			e.converge()

			// The action is offered no more, so only its record leads to the
			// prompt.
			offered = false
			reads := &recordReads{Store: e.store, namespace: ns, prefix: "intent/"}
			p, err := sl.NewProjector(sl.ProjectorOptions{Store: reads, Client: e.client, Settings: e.settings, Now: e.clock.Now,
				Actions: e.actions, Requests: e.requests, Act: e.act})
			if err != nil {
				t.Fatal(err)
			}
			pass := func(when string, want ...string) {
				t.Helper()
				if sent := reads.during(func() {
					if res, err := p.Converge(context.Background(), 50); err != nil || len(res.Codes) > 0 {
						t.Fatalf("%s: %+v %v", when, res, err)
					}
				}); !slices.Equal(sent, want) {
					t.Fatalf("%s: a pass was sent %d records (%q), want %q", when, len(sent), sent[:min(len(sent), 3)], want)
				}
			}
			pass("while open", key)
			if c.answered == "thread" {
				e.fake.Reply(slChannel, root, slAlice, "approve")
				e.sync()
				e.reconcile()
				e.route()
			} else {
				state = extension.RequestAnswered
			}
			pass("answered", key)
			for range 3 { // to close it, and to see that no reply is for it
				e.converge()
			}
			pass("settled")
			if want := map[string]int{"requests": 0, "thread": 1}[c.answered]; acts != want || e.fake.Updates() != 1 {
				t.Fatalf("answered %d times, want %d, and the prompt changed %d times, want 1", acts, want, e.fake.Updates())
			}
		})
	}
}
