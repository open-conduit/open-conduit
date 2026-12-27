package email

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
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
		sent.Work, sent.Thread, sent.State, sent.Erased = "work", id, statePending, false
		told.ID, told.Work, told.State, told.Erased = "told/m-nobody", "", stateSent, false
		if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			for _, name := range names {
				r := conformance.Said[record](word)
				r.Message, r.Thread, r.Heard, r.Arrived, r.Erased = name, id, true, now, false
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
		says("out/sent", "address", "execution", "from", "id", "message_id", "refs")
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

// Work opened in a thread whose conversation had ended doesn't hold the thread's
// own key. What it was written goes all the same, before it has answered, and
// the key its Events carry is named to the host.
func TestEraseWorkOpenedInAnEndedThread(t *testing.T) {
	const word, ns, id = "zanzibar", "email/gone", "0123456789abcdef0123456789abcdef"
	ctx, b := context.Background(), newBook(ns)
	store := &conformance.Records{Events: map[string]domain.AcceptedEvent{"message/m-ours": {Routed: true, RoutedWorkID: "work", Erased: &domain.Erasure{}}}}
	x := New()
	if err := x.Start(ctx, inproc.Host{Store: store}); err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
		return b.add(tx, record{MessagePayload: MessagePayload{Message: "m-ours", Thread: id, Subject: word, Text: word, Heard: true}}, false)
	}); err != nil {
		t.Fatal(err)
	}
	held := domain.CorrelationKey{Source: ns, ExternalID: ReopenedKey(id, "m-0123456789abcdef01234567")}
	keys, err := x.EraseWork(ctx, extension.WorkErasure{Work: "work", Keys: []domain.CorrelationKey{held}})
	if want := []domain.CorrelationKey{{Source: ns, ExternalID: ThreadKey(id)}}; err != nil || !reflect.DeepEqual(keys, want) {
		t.Fatalf("Events are on %v %v, want %v", keys, err, want)
	}
	if got := store.Saying(word); len(got) > 0 {
		t.Fatalf("still said %q", got)
	}
}

// A message of the thread that the host has no Event of is waited for while the
// host may yet take it, as it may be the Work's. One it never will goes at
// once, whatever the reason, or the erasure would never be done.
func TestEraseWorkWaitsOnlyForAMessageTheHostMayTake(t *testing.T) {
	const word, ns, id = "zanzibar", "email/gone", "0123456789abcdef0123456789abcdef"
	b, arrived := newBook(ns), time.Unix(1, 0).UTC()
	reply := record{Arrived: arrived, MessagePayload: MessagePayload{Message: "m-reply", Thread: id, Subject: word, Heard: true}}
	for name, c := range map[string]struct {
		of    *entry
		mark  string // the reply's mark that the host has yet to take it, "" for none
		after time.Duration
		waits bool
	}{
		"not handed to the host yet":             {of: &entry{}, mark: "m-reply", waits: true},
		"refused by the host":                    {of: &entry{}, mark: refusedMark},
		"of an entry the config no longer has":   {mark: "m-reply"},
		"a platform may hand it over again":      {of: &entry{}, waits: true},
		"no platform hands it over again by now": {of: &entry{}, after: handedOverFor},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := &conformance.Records{Events: map[string]domain.AcceptedEvent{"message/m-ours": {Routed: true, RoutedWorkID: "work", Erased: &domain.Erasure{}}}}
			x := New()
			if err := x.Start(ctx, inproc.Host{Store: store, Now: func() time.Time { return arrived.Add(c.after) }}); err != nil {
				t.Fatal(err)
			}
			ours := reply
			ours.Message = "m-ours"
			if err := store.Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
				if err := errors.Join(b.add(tx, ours, false), b.add(tx, reply, false)); err != nil || c.mark == "" {
					return err
				}
				return put(tx, b.ns, reply.pendingKey(), c.mark)
			}); err != nil {
				t.Fatal(err)
			}
			erase := func() error { return x.eraseMail(ctx, ns, c.of, "work", []string{id}) }
			if c.waits {
				if err := erase(); !errors.Is(err, errNotTaken) {
					t.Fatalf("with a message the host may yet take: %v", err)
				}
				if got, want := store.Saying(word), []string{reply.key() + ": subject", "thread/" + id + ": subject"}; !reflect.DeepEqual(got, want) {
					t.Fatalf("still said %q, want the untaken message's and its thread's %q", got, want)
				}
				store.Events["message/m-reply"] = domain.AcceptedEvent{Routed: true} // which no Work took
			}
			if err := erase(); err != nil {
				t.Fatal(err)
			}
			if got := store.Saying(word); len(got) > 0 {
				t.Fatalf("still said %q", got)
			}
			// Handed over after all, it is history and no news to anybody.
			var left record
			if err := store.Record(b.ns, reply.key(), &left); err != nil {
				t.Fatal(err)
			}
			if e, err := event(ns, left); err != nil || !e.RouteOnly {
				t.Fatalf("the erased message's Event could start Work: %+v %v", e, err)
			}
			if e, err := event(ns, reply); err != nil || e.RouteOnly {
				t.Fatalf("the message's own Event couldn't: %+v %v", e, err)
			}
		})
	}
}

// What the host refuses for what it is stays to be tried again, marked so an
// erasure needn't wait for it, and the mark goes once the host takes it.
func TestAMessageTheHostRefusesIsMarked(t *testing.T) {
	r := newRig(t, emailtest.Options{}, nil)
	m := emailtest.Message{From: ana, To: []string{support}, MessageID: "first@customer.example", Date: r.now(), Subject: "Hi", Plain: "Hi"}
	if err := r.mail.Put(support, r.mail.Signed(emailtest.Write(m), domainOf(ana)), r.now()); err != nil {
		t.Fatal(err)
	}
	marks := func() (out []string) {
		t.Helper()
		e := r.x.list()[0]
		if err := e.view(t.Context(), func(tx storage.Tx) error {
			out = nil
			rows, err := tx.List(e.book.ns, "pending/")
			for _, row := range rows {
				out = append(out, string(row.Value))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	r.refuse = errors.New("no disk")
	r.receive()
	if got := marks(); len(got) != 1 || got[0] == `"`+refusedMark+`"` {
		t.Fatalf("while the host is down: %q", got)
	}
	r.refuse = extension.ErrInvalid
	r.receive()
	if got := marks(); !slices.Equal(got, []string{`"` + refusedMark + `"`}) {
		t.Fatalf("once the host has refused it: %q", got)
	}
	r.refuse = nil
	r.receive()
	if got := marks(); len(got) != 0 || len(r.accepted()) != 1 {
		t.Fatalf("once the host has taken it: %q, %d Events", got, len(r.accepted()))
	}
}
