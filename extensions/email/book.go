package email

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// book is an entry's log of the mail for its addresses, in the extension's own
// durable records: every message taken in and every answer sent, each with
// what was made of it, for History. The mailbox (or the platform) keeps the
// messages themselves; the log keeps what is needed to tell threads apart, to
// show an agent its mail and an operator what happened to it.
//
// Its keys:
//
//	mail/<day>/<time>/<message>  record, in the order it arrived
//	at/<message>                 where in mail/ a message is
//	ref/<digest>                 the message the transport calls by a Ref
//	id/<digest>                  the thread a Message-ID belongs to
//	thread/<thread>              thread
//	subject/<digest>             the threads of a subject, latest first
//	once/<digest>                when a message known by a mark was heard, or its
//	                             sender told that its run failed (failures.go)
//	heard/<sender>               when the sender was heard in the last day
//	told/<sender>                when they were last sent an acknowledgement
//	pending/<time>/<message>     a message the host has yet to accept: its
//	                             name, or refusedMark
//	out/, queue/                 what is sent (outbox.go)
//	mailbox                      how far the mailbox is read (imap.go)
//	pruned                       the day up to which old mail is gone
type book struct{ ns string }

func newBook(namespace string) book { return book{ns: "email.mail." + digest(namespace)[:16]} }

// record is a message in the log.
type record struct {
	MessagePayload
	// Kind is its Event type.
	Kind    string    `json:"kind"`
	Arrived time.Time `json:"arrived"`
	// Ref is where the transport finds the message again: its place in the
	// mailbox, or the platform's ID for it.
	Ref string `json:"ref,omitempty"`
	// Refs are the messages its answers name before it (References).
	Refs []string `json:"refs,omitempty"`
	// SendFrom is the address its answers come from.
	SendFrom string `json:"send_from,omitempty"`
	// Erased is that its words were taken out with its Work's (EraseWork). It
	// is no news to anybody from then on.
	Erased bool `json:"erased,omitempty"`
}

const (
	// threadKept is how long after its last message a thread is remembered.
	// A later answer still finds its Work when it names the thread's first
	// message, which is what the thread is called after.
	threadKept = 180 * 24 * time.Hour
	// subjectKept is how long after its last message a thread is found by its
	// subject alone.
	subjectKept = 30 * 24 * time.Hour
	// maxThreadMessages bounds the messages a thread lists, the latest kept.
	maxThreadMessages = 500
	maxSubjectThreads = 20
	maxRefs           = 50
	day               = 24 * time.Hour
	dayLayout         = "20060102"
	arrivalLayout     = "20060102T150405.000000000Z"
)

// thread is what the log knows of a thread.
type thread struct {
	ID string `json:"id"`
	// Subject is its base subject.
	Subject string `json:"subject"`
	// People are those heard in it, for finding it by its subject.
	People []string `json:"people,omitempty"`
	// Systems are those whose automatic mail was heard in it, whom its Work
	// never writes to (automaticSender).
	Systems  []string  `json:"systems,omitempty"`
	Messages []string  `json:"messages,omitempty"`
	IDs      []string  `json:"ids,omitempty"`
	LastAt   time.Time `json:"last_at"`
}

func get[T any](tx storage.Tx, ns, key string) (v T, found bool, err error) {
	data, err := tx.Get(ns, key)
	if errors.Is(err, storage.ErrNotFound) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	return v, true, json.Unmarshal(data, &v)
}

func put(tx storage.Tx, ns, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Put(ns, key, data)
}

func (r record) key() string {
	at := r.Arrived.UTC()
	return "mail/" + at.Format(dayLayout) + "/" + at.Format(arrivalLayout) + "/" + r.Message
}

func (r record) pendingKey() string {
	return "pending/" + r.Arrived.UTC().Format(arrivalLayout) + "/" + r.Message
}

func idKey(messageID string) string { return "id/" + digest(messageID)[:32] }
func refKey(ref string) string      { return "ref/" + digest(ref)[:32] }

// threadOf is what a thread is called: after the message that began it, so an
// answer that names that message finds the thread with nothing remembered.
func threadOf(messageID string) string { return digest("thread", messageID)[:32] }

// message is a message's record.
func (b book) message(tx storage.Tx, name string) (record, bool, error) {
	at, found, err := get[string](tx, b.ns, "at/"+name)
	if err != nil || !found {
		return record{}, false, err
	}
	return get[record](tx, b.ns, at)
}

// add puts a message in the log, and in its thread. host says that the host
// has yet to accept its Event.
func (b book) add(tx storage.Tx, r record, host bool) error {
	t, _, err := get[thread](tx, b.ns, "thread/"+r.Thread)
	if err != nil {
		return err
	}
	base, _ := baseSubject(r.Subject)
	if t.ID == "" {
		t = thread{ID: r.Thread, Subject: base}
	}
	t.Messages = latest(append(t.Messages, r.Message), maxThreadMessages)
	if r.MessageID != "" {
		t.IDs = latest(append(t.IDs, r.MessageID), maxThreadMessages)
		if err := put(tx, b.ns, idKey(r.MessageID), r.Thread); err != nil {
			return err
		}
	}
	// Only those heard are people of the thread: anyone can write a From.
	if r.Heard && !slices.Contains(t.People, r.From.Address) {
		t.People = latest(append(t.People, r.From.Address), maxPeople)
	}
	if r.Heard && r.Kind == TypeMessageAuto && !slices.Contains(t.Systems, r.From.Address) {
		t.Systems = latest(append(t.Systems, r.From.Address), maxPeople)
	}
	if r.Arrived.After(t.LastAt) {
		t.LastAt = r.Arrived
	}
	if err := put(tx, b.ns, "thread/"+t.ID, t); err != nil {
		return err
	}
	if t.Subject != "" && r.Heard {
		key := "subject/" + digest(t.Subject)[:32]
		ids, _, err := get[[]string](tx, b.ns, key)
		if err != nil {
			return err
		}
		ids = append([]string{t.ID}, slices.DeleteFunc(ids, func(id string) bool { return id == t.ID })...)
		if err := put(tx, b.ns, key, ids[:min(len(ids), maxSubjectThreads)]); err != nil {
			return err
		}
	}
	if host {
		if err := put(tx, b.ns, r.pendingKey(), r.Message); err != nil {
			return err
		}
	}
	if r.Ref != "" {
		if err := put(tx, b.ns, refKey(r.Ref), r.Message); err != nil {
			return err
		}
	}
	if err := put(tx, b.ns, "at/"+r.Message, r.key()); err != nil {
		return err
	}
	return put(tx, b.ns, r.key(), r)
}

// latest is the end of list, at most n of it.
func latest(list []string, n int) []string { return list[max(0, len(list)-n):] }

// threadFor is the thread a message taken in at now belongs to, and whether it
// begins it. In order:
//
//  1. the thread of the nearest message it says it answers that is known here
//     (In-Reply-To, then References from the last);
//  2. for a subject with an answer's prefix, the latest thread of that subject
//     its sender has been heard in lately, for a client that names no message
//     and a server that renames them;
//  3. a thread called after the first message it names, or after itself.
func (b book) threadFor(tx storage.Tx, p parsed, now time.Time) (id string, first bool, err error) {
	named := slices.Clone(p.inReplyTo)
	for _, m := range slices.Backward(p.references) {
		if !slices.Contains(named, m) {
			named = append(named, m)
		}
	}
	for _, m := range named {
		if t, found, err := get[string](tx, b.ns, idKey(m)); err != nil || found {
			return t, false, err
		}
	}
	if base, reply := baseSubject(p.subject); reply && base != "" {
		ids, _, err := get[[]string](tx, b.ns, "subject/"+digest(base)[:32])
		if err != nil {
			return "", false, err
		}
		for _, id := range ids {
			t, found, err := get[thread](tx, b.ns, "thread/"+id)
			if err != nil {
				return "", false, err
			}
			if found && now.Sub(t.LastAt) <= subjectKept && slices.Contains(t.People, p.from.Address) {
				return id, false, nil
			}
		}
	}
	if len(p.references) > 0 {
		return threadOf(p.references[0]), false, nil
	}
	if len(p.inReplyTo) > 0 {
		return threadOf(p.inReplyTo[0]), false, nil
	}
	return threadOf(p.messageID), true, nil
}

// answersOwn reports whether automatic mail in a thread answers mail the entry
// sent: it names some, or it names nothing, is in the thread by its subject and
// the entry has written there.
func (b book) answersOwn(tx storage.Tx, p parsed, in string, first bool) (bool, error) {
	var names []string
	for _, id := range p.answered() {
		names = append(names, "m-"+digest(id)[:24])
	}
	if len(names) == 0 && !first {
		t, _, err := get[thread](tx, b.ns, "thread/"+in)
		if err != nil {
			return false, err
		}
		names = t.Messages
	}
	for _, name := range names {
		if r, found, err := b.message(tx, name); err != nil || found && r.Kind == TypeMessageAgent {
			return err == nil, err
		}
	}
	return false, nil
}

// count takes a message of sender's as heard at now, and reports false, taking
// nothing, once limit were in the day before it.
func (b book) count(tx storage.Tx, sender string, limit int, now time.Time) (bool, error) {
	key := "heard/" + digest(sender)[:32]
	times, _, err := get[[]time.Time](tx, b.ns, key)
	if err != nil {
		return false, err
	}
	times = slices.DeleteFunc(times, func(t time.Time) bool { return now.Sub(t) >= day })
	if len(times) >= limit {
		return false, nil
	}
	return true, put(tx, b.ns, key, append(times, now.UTC()))
}

// once takes a message known by marks as heard at now, and reports false, taking
// nothing, when one that shares any of them already was. A message is never
// heard twice, so a signed one can't be sent at the entry again by whoever has
// a copy.
func (b book) once(tx storage.Tx, marks []string, now time.Time) (bool, error) {
	keys := make([]string, len(marks))
	for i, m := range marks {
		keys[i] = "once/" + digest(m)[:32]
		if _, heard, err := get[time.Time](tx, b.ns, keys[i]); err != nil || heard {
			return false, err
		}
	}
	for _, k := range keys {
		if err := put(tx, b.ns, k, now.UTC()); err != nil {
			return false, err
		}
	}
	return true, nil
}

// tell reports whether sender may be sent an acknowledgement at now, and takes
// it as sent: one a day.
func (b book) tell(tx storage.Tx, sender string, now time.Time) (bool, error) {
	key := "told/" + digest(sender)[:32]
	last, found, err := get[time.Time](tx, b.ns, key)
	if err != nil || found && now.Sub(last) < day {
		return false, err
	}
	return true, put(tx, b.ns, key, now.UTC())
}

// since lists the messages that arrived from from and before to, oldest first.
func (b book) since(tx storage.Tx, from, to time.Time) ([]record, error) {
	var out []record
	for d := from.UTC().Truncate(day); d.Before(to); d = d.Add(day) {
		rows, err := tx.List(b.ns, "mail/"+d.Format(dayLayout)+"/")
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			var r record
			if err := json.Unmarshal(row.Value, &r); err != nil {
				return nil, err
			}
			if !r.Arrived.Before(from) && r.Arrived.Before(to) {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// refusedMark is what stands for a message in pending/ once the host has
// refused it for what it is.
const refusedMark = "refused"

// waiting lists the messages the host has yet to accept, oldest first.
func (b book) waiting(tx storage.Tx) ([]record, error) {
	rows, err := tx.List(b.ns, "pending/")
	if err != nil {
		return nil, err
	}
	var out []record
	for _, row := range rows {
		r, found, err := b.message(tx, row.Key[strings.LastIndexByte(row.Key, '/')+1:])
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, r)
		}
	}
	return out, nil
}

// old are the keys of the log that history no longer covers at now: whole days
// of mail, and threads nobody has written in for threadKept with what finds
// them. It reads more than one transaction should also write, so forget
// deletes them.
func (b book) old(tx storage.Tx, history time.Duration, now time.Time) ([]string, error) {
	var keys []string
	cutoff := now.Add(-history).UTC().Format(dayLayout)
	from, found, err := get[time.Time](tx, b.ns, "pruned")
	if err != nil {
		return nil, err
	}
	if !found {
		from = now.Add(-maxHistory - 2*day)
	}
	for d := from.UTC().Truncate(day); d.Format(dayLayout) < cutoff; d = d.Add(day) {
		rows, err := tx.List(b.ns, "mail/"+d.Format(dayLayout)+"/")
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			keys = append(keys, row.Key, "at/"+row.Key[strings.LastIndexByte(row.Key, '/')+1:])
			var r record
			if json.Unmarshal(row.Value, &r) == nil && r.Ref != "" {
				keys = append(keys, refKey(r.Ref))
			}
		}
	}
	rows, err := tx.List(b.ns, "thread/")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var t thread
		if json.Unmarshal(row.Value, &t) != nil || now.Sub(t.LastAt) <= threadKept {
			continue
		}
		keys = append(keys, row.Key)
		for _, id := range t.IDs {
			keys = append(keys, idKey(id))
		}
		// The threads of a subject are listed latest first, so none is left
		// once this is the first.
		subject := "subject/" + digest(t.Subject)[:32]
		if ids, _, err := get[[]string](tx, b.ns, subject); err != nil {
			return nil, err
		} else if len(ids) > 0 && ids[0] == t.ID {
			keys = append(keys, subject)
		}
	}
	if rows, err = tx.List(b.ns, "out/"); err != nil {
		return nil, err
	}
	for _, row := range rows {
		var o outgoing
		if json.Unmarshal(row.Value, &o) == nil && now.Sub(o.CreatedAt) > history && o.State != statePending && o.State != stateAttempted {
			keys = append(keys, row.Key)
		}
	}
	for _, prefix := range []string{"heard/", "told/", "once/"} {
		if rows, err = tx.List(b.ns, prefix); err != nil {
			return nil, err
		}
		for _, row := range rows {
			if spent(prefix, row.Value, now) {
				keys = append(keys, row.Key)
			}
		}
	}
	return keys, nil
}

// spent reports whether a sender's count or acknowledgement, or what was done
// once, no longer matters.
func spent(prefix string, value []byte, now time.Time) bool {
	if kept, ok := map[string]time.Duration{"told/": day, "once/": threadKept}[prefix]; ok {
		var at time.Time
		return json.Unmarshal(value, &at) == nil && now.Sub(at) >= kept
	}
	var times []time.Time
	return json.Unmarshal(value, &times) == nil && !slices.ContainsFunc(times, func(t time.Time) bool { return now.Sub(t) < day })
}
