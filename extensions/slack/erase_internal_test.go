package slack

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// What was said is taken out of the records of every kind of message a Work
// sent, and other Work's stays. Nothing is posted again, and nothing that
// waited to be posted or changed still does.
func TestEraseWork(t *testing.T) {
	ctx, now := context.Background(), func() time.Time { return time.Unix(1, 0) }
	store := &conformance.Records{}
	x := New()
	if err := x.Start(ctx, inproc.Host{Store: store, Now: now}); err != nil {
		t.Fatal(err)
	}
	defer x.Stop()
	const word = "zanzibar"
	ns := projectionNamespace("slack/gone")
	reply, file, asked, shown := conformance.Said[intentRecord](word), conformance.Said[uploadRecord](word), conformance.Said[requestMessage](word), conformance.Said[progressRecord](word)
	reply.Work, file.Work, asked.Work, shown.Work, shown.Run = "work", "work", "work", "work", "run"
	asked.ID, asked.User = requestMessageID("work", "decisions", "r1", word), word
	reply.State, file.State, asked.State = IntentAttempted, IntentAttempted, messagePosted
	for key, record := range map[string]any{
		"intent/ours": reply, "upload/ours": file, "dm/ours": asked, progressKey("work", "run"): shown,
		"intent/theirs": intentRecord{Work: "other", Text: word}, "upload/theirs": uploadRecord{Work: "other", Title: word},
		"dm/theirs": requestMessage{Work: "other", Title: word}, "progress/theirs": progressRecord{Work: "other", Steps: []progressStep{{Title: word}}},
	} {
		if err := store.Keep(ns, key, record); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := x.EraseWork(ctx, extension.WorkErasure{Work: "work", Keys: []domain.CorrelationKey{{Source: "slack/gone", ExternalID: "thread/C1/1.2"}}}); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"dm/theirs: title", "intent/theirs: text", "progress/theirs: steps.title", "upload/theirs: title"}
	stays := func(key string, fields ...string) {
		for _, f := range append(fields, "refused.code", "refused.message", "refused.method") {
			want = append(want, key+": "+f)
		}
	}
	stays("intent/ours", "asks.provider", "asks.request", "binding", "cause", "channel", "code", "execution", "id", "thread", "ts")
	stays("upload/ours", "channel", "code", "execution", "file", "id", "thread")
	stays("dm/ours", "channel", "code", "provider", "request", "ts")
	stays(progressKey("work", "run"), "binding", "channel", "heard", "message", "reaction", "thread", "with")
	slices.Sort(want)
	if got := store.Saying(word); !reflect.DeepEqual(got, want) {
		t.Fatalf("still said:\n%q\nwant only what names something:\n%q", got, want)
	}
	var r intentRecord
	var u uploadRecord
	var m requestMessage
	for key, record := range map[string]any{"intent/ours": &r, "upload/ours": &u, "dm/ours": &m} {
		if err := store.Record(ns, key, record); err != nil {
			t.Fatal(err)
		}
	}
	if r.State != IntentFailed || !r.Closed || u.State != IntentFailed || m.State != messageClosed {
		t.Fatalf("a message is still to be sent or changed: %+v %+v %+v", r, u, m)
	}
	// A pass that read the run before it was erased, and writes it after.
	p := &Projector{o: ProjectorOptions{Store: store, Now: now}, ns: ns}
	if err := p.saveRun(ctx, shown); err != nil {
		t.Fatal(err)
	}
	if got := store.Saying(word); !reflect.DeepEqual(got, want) {
		t.Fatalf("a pass already going brought back:\n%q", got)
	}
	// The outcome's reply derived again from the erased Work.
	if err := p.transact(ctx, func(tx storage.Tx) error {
		return p.put(tx, intentKey("outcome/1"), intentRecord{ID: "outcome/1", Work: "work", Channel: "C012345", Thread: "1.2", State: IntentPosted, Erased: true})
	}); err != nil {
		t.Fatal(err)
	}
	if state, err := p.deliver(ctx, Intent{ID: "outcome/1", Work: "work", Channel: "C012345", Thread: "1700000000.000100", Text: "Erased"}); state != IntentPosted || err != nil {
		t.Fatalf("an erased reply derived again: %q %v", state, err)
	}
}
