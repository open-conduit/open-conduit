package email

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

// Who wrote, to whom and what is taken out of the Work's mail, with the
// messages no Work took on its thread. A message on it that other Work has
// stays, and so then do the thread's subject and people. Nothing that waited
// to be sent is, and each message still finds its thread.
func TestEraseWork(t *testing.T) {
	const word, ns, id = "zanzibar", "email/gone", "0123456789abcdef0123456789abcdef"
	b := newBook(ns)
	for _, shared := range []bool{false, true} {
		ctx, now := context.Background(), time.Unix(1, 0).UTC()
		store := &conformance.Records{Events: map[string]domain.AcceptedEvent{
			"message/m-ours":   {Routed: true, RoutedWorkID: "work", Erased: &domain.Erasure{}},
			"message/m-nobody": {Routed: true},
			"message/m-new":    {}, // the next pass knows whose it is
		}}
		x := New()
		if err := x.Start(ctx, inproc.Host{Store: store, Now: func() time.Time { return now }}); err != nil {
			t.Fatal(err)
		}
		names := []string{"m-ours", "m-nobody"}
		if shared {
			names = append(names, "m-new")
		}
		sent, told := conformance.Said[outgoing](word), conformance.Said[outgoing](word)
		sent.Work, sent.State, sent.Erased = "work", statePending, false
		told.ID, told.Work, told.State, told.Erased = "told/m-nobody", "", stateSent, false
		if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			for _, name := range names {
				r := conformance.Said[record](word)
				r.Message, r.Thread, r.Heard, r.Arrived = name, id, true, now
				if err := b.add(tx, r, false); err != nil {
					return err
				}
			}
			if err := put(tx, b.ns, "out/sent", sent); err != nil {
				return err
			}
			return put(tx, b.ns, "out/told", told)
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Keep(b.ns, "out/theirs", outgoing{Work: "other", Text: word}); err != nil {
			t.Fatal(err)
		}
		key := domain.CorrelationKey{Source: ns, ExternalID: ThreadKey(id)}
		for range 2 {
			keys, err := x.EraseWork(ctx, extension.WorkErasure{Work: "work", Keys: []domain.CorrelationKey{key}})
			if err != nil || !reflect.DeepEqual(keys, []domain.CorrelationKey{key}) {
				t.Fatal(keys, err)
			}
		}
		want := []string{"out/theirs: text", "thread/" + id + ": ids"}
		says := func(key string, fields ...string) {
			for _, f := range fields {
				want = append(want, key+": "+f)
			}
		}
		says("out/sent", "address", "execution", "from", "id", "message_id", "refs", "thread")
		says("out/told", "address", "execution", "from", "message_id", "refs", "thread")
		at := func(name string) string {
			return record{MessagePayload: MessagePayload{Message: name}, Arrived: now}.key()
		}
		for _, name := range names[:2] {
			says(at(name), "address", "agent.execution", "agent.work", "kind", "message_id", "reason", "ref", "refs", "send_from", "sent_at", "tied_by")
		}
		if shared {
			says("thread/"+id, "people", "subject")
			says(at("m-new"), "address", "agent.execution", "agent.work", "cc.address", "cc.name", "detail", "files.id", "files.name", "files.type", "from.address", "from.name",
				"kind", "message_id", "reason", "ref", "refs", "send_from", "sent_at", "subject", "text", "tied_by", "to.address", "to.name")
		}
		slices.Sort(want)
		if got := store.Saying(word); !reflect.DeepEqual(got, want) {
			t.Fatalf("shared %v: still said:\n%q\nwant only what names something:\n%q", shared, got, want)
		}
		var o outgoing
		if err := store.Record(b.ns, "out/sent", &o); err != nil || o.State != stateFailed || len(o.Raw) > 0 {
			t.Fatalf("a message is still to be sent: %+v %v", o, err)
		}
		if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			thread, first, err := b.threadFor(tx, parsed{inReplyTo: []string{word}}, now)
			if thread != id || first {
				t.Fatalf("an answer to an erased message goes to thread %q", thread)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// A message in the log that the host has yet to take may be the Work's: the
// erasure isn't done until the host has said. One of an entry the config no
// longer has never reaches the host, so it goes.
func TestEraseWorkWaitsForTheHostToTakeAMessage(t *testing.T) {
	const word, ns, id = "zanzibar", "email/gone", "0123456789abcdef0123456789abcdef"
	b := newBook(ns)
	for name, of := range map[string]*entry{"configured": {}, "removed": nil} {
		ctx, now := context.Background(), time.Unix(1, 0).UTC()
		store := &conformance.Records{Events: map[string]domain.AcceptedEvent{"message/m-ours": {Routed: true, RoutedWorkID: "work", Erased: &domain.Erasure{}}}}
		x := New()
		if err := x.Start(ctx, inproc.Host{Store: store, Now: func() time.Time { return now }}); err != nil {
			t.Fatal(err)
		}
		if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			for _, message := range []string{"m-ours", "m-reply"} {
				r := record{Arrived: now, MessagePayload: MessagePayload{Message: message, Thread: id, Subject: word}}
				if err := b.add(tx, r, message == "m-reply"); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		erase := func() error { return x.eraseMail(ctx, ns, of, "work", []string{id}) }
		at := func(message string) string {
			return record{MessagePayload: MessagePayload{Message: message}, Arrived: now}.key()
		}
		if of != nil {
			if err := erase(); err == nil {
				t.Fatalf("%s: the erasure was done with a message the host hadn't taken", name)
			}
			if got, want := store.Saying(word), []string{at("m-reply") + ": subject", "thread/" + id + ": subject"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: still said %q, want %q", name, got, want)
			}
			store.Events["message/m-reply"] = domain.AcceptedEvent{Routed: true}
			if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
				return tx.Delete(b.ns, record{MessagePayload: MessagePayload{Message: "m-reply"}, Arrived: now}.pendingKey())
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := erase(); err != nil {
			t.Fatal(name, err)
		}
		if got := store.Saying(word); len(got) > 0 {
			t.Fatalf("%s: still said %q", name, got)
		}
	}
}
