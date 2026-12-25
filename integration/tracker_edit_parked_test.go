package integration_test

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	bb "github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// An edit of a comment a parked agent has already read leaves it parked with
// nothing unread, on a Linear or Jira issue and on its Bitbucket PR, whether a
// webhook or a scan brings it. A new comment wakes it, and so does one edited
// before Open Conduit first saw it (#1434).
func TestTrackerEditLeavesAParkedAgentParked(t *testing.T) {
	for name, fake := range trackerKinds() {
		for _, on := range []string{"issue", "pull request"} {
			for way, webhook := range map[string]bool{"webhook": true, "scan": false} {
				t.Run(name+" "+on+" by "+way, func(t *testing.T) {
					ctx := context.Background()
					e := newTrackerEnv(t, fake, true)
					f := e.f
					bbSource := "bitbucket/" + f.scope + "/app"
					say := func(body string) string { return f.comment(f.key1, "Ada", body) }
					edit := f.edit
					typ := f.typ + ".comment.human"
					push := func(delivery, id string) (string, extension.Delivery) {
						body, _ := json.Marshal(tracker.Hook{ID: delivery, Event: "comment", Comments: []tracker.CommentRef{{ID: id, Issue: f.key1}}})
						return e.source, extension.Delivery{ID: delivery, ReceivedAt: e.clock.Now(), ContentType: tracker.DeliveryContentType(f.typ), Body: body}
					}
					if on == "pull request" {
						number := func(id string) int { n, _ := strconv.Atoi(id); return n }
						say = func(body string) string { return strconv.Itoa(e.bb.AddComment(1, "Ada", body).ID) }
						edit = func(id, body string) { e.bb.EditComment(number(id), body) }
						typ = bb.TypeCommentHuman
						push = func(delivery, id string) (string, extension.Delivery) {
							body, _ := json.Marshal(map[string]any{"id": delivery, "event": "comment", "pr": 1, "comment": number(id)})
							return bbSource, extension.Delivery{ID: delivery, ReceivedAt: e.clock.Now(), ContentType: bb.DeliveryContentType, Body: body}
						}
					}
					deliveries := 0
					tell := func(id string) {
						t.Helper()
						if webhook && id != "" {
							deliveries++
							source, d := push("d-"+strconv.Itoa(deliveries), id)
							if _, err := e.ingress.Push(ctx, source, d); err != nil {
								t.Fatal(err)
							}
							e.route()
						}
						e.reconcile(e.source)
						e.reconcile(bbSource)
						e.route()
					}

					executor := &schedulerExecutor{}
					executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
						return &schedulerHandle{}, r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
					}
					scheduler, err := runtime.NewScheduler(e.store, e.clock.Now, e.router, runtime.SchedulerOptions{Owner: "test", LeaseDuration: time.Hour, Generation: "1",
						Executors: map[string]extension.Executor{"fixture": executor}})
					if err != nil {
						t.Fatal(err)
					}
					f.addIssue(f.key1, "Fix the header", f.open)
					e.bb.AddPR(1, "Fix it", "agent/issue/"+f.key1, "aaa1111abc")
					tell("")
					w, ok := e.workFor("issue/" + f.key1)
					if !ok {
						t.Fatal("the issue was not claimed")
					}
					// park takes a turn on what is queued, then waits for comments.
					waits := 0
					park := func() {
						t.Helper()
						a, err := scheduler.Start(ctx, w.ID)
						if err != nil {
							t.Fatal(err)
						}
						var after uint64
						e.read(func(tx storage.Tx) (err error) {
							if w, err = tx.Work(w.ID); err == nil {
								after, err = tx.LatestSequence()
							}
							return err
						})
						waits++
						if err := scheduler.Wait(ctx, a.Lease, domain.Wait{ID: domain.ID("wait/" + strconv.Itoa(waits)), AfterSequence: after,
							Match: domain.EventMatch{Keys: w.CorrelationKeys, Types: []string{typ}}}, false); err != nil {
							t.Fatal(err)
						}
					}
					want := func(when string, state domain.WorkState, queued int) {
						t.Helper()
						w, _ := e.workFor("issue/" + f.key1)
						if q := e.queued(w.ID); w.State != state || len(q) != queued || queued == 1 && q[0] != typ {
							t.Fatalf("%s left the agent %v with %v queued, want %v with %d", when, w.State, q, state, queued)
						}
					}

					park()
					id := say("make it bleu")
					tell(id)
					want("a new comment", domain.WorkReady, 1)

					park()
					e.clock.Add(time.Minute)
					edit(id, "make it blue")
					tell(id)
					want("an edit of it", domain.WorkWaiting, 0)

					id = say("and bodl")
					e.clock.Add(time.Minute)
					edit(id, "and bold")
					tell(id)
					want("a comment edited before it was seen", domain.WorkReady, 1)
				})
			}
		}
	}
}
