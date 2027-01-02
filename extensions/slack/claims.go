package slack

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// ClaimNamespace is the extension's durable KV namespace for what limits
// the threads an entry claims: each channel's start point (when this
// daemon first registered it) and the threads found with replies marked by
// Work this daemon has no record of. It lives in the coordination database,
// so a backup bundle carries it and a restore keeps it.
const ClaimNamespace = "slack.claims"

// claimRecord is one stored start point or marked thread.
type claimRecord struct {
	Namespace string    `json:"namespace"`
	Channel   string    `json:"channel"`
	Thread    string    `json:"thread_ts,omitempty"`
	At        time.Time `json:"at"`
	// ForeignReplies are a marked thread's, of those seen so far.
	ForeignReplies
}

// Replies are when the latest of some of a thread's marked replies were posted.
type Replies struct {
	// Last is the latest's, whichever app posted it.
	Last time.Time `json:"last_reply_at,omitzero"`
	// Own is the latest's of those by the entry's own app, zero for none. It is
	// never after Last.
	Own time.Time `json:"last_own_reply_at,omitzero"`
}

// latest is, for each of Replies' times, the later of r's and o's.
func (r Replies) latest(o Replies) Replies {
	if o.Last.After(r.Last) {
		r.Last = o.Last
	}
	if o.Own.After(r.Own) {
		r.Own = o.Own
	}
	return r
}

// ForeignReplies are a thread's replies marked by Work this daemon has no
// record of.
type ForeignReplies struct {
	Replies
	// App is the bot user whose replies Own counts. A record made before Own
	// was kept has none, and one made before the entry's app was replaced has
	// the old app's: neither says which replies are the entry's app's. One
	// made before Last was kept has no time at all.
	App string `json:"app,omitempty"`
}

// merge is r brought up to date with next, a later reading of the thread. The
// times only move later. When the two count different apps' replies as Own,
// next's stand, provided it reaches the latest reply r knows of: a reading
// that stops short of it can't say whose that one was.
func (r ForeignReplies) merge(next ForeignReplies) ForeignReplies {
	switch {
	case r.App == next.App:
		r.Replies = r.latest(next.Replies)
	case !next.Last.Before(r.Last):
		r = next
	}
	return r
}

func (r ForeignReplies) equal(o ForeignReplies) bool {
	return r.App == o.App && r.Last.Equal(o.Last) && r.Own.Equal(o.Own)
}

// Marks are, by the Work their markers name, when a thread's latest replies
// marked by it were posted.
type Marks map[string]Replies

// add counts msg among the replies, if it has a marker that names Work. own
// reports whether the entry's own app posted it.
func (m Marks) add(msg Message, own func(Message) bool) {
	a := markerOf(msg.Metadata)
	if a == nil || a.Work == "" {
		return
	}
	at, ok := TSTime(msg.TS)
	if !ok {
		return
	}
	r := Replies{Last: at}
	if own(msg) {
		r.Own = at
	}
	m[a.Work] = m[a.Work].latest(r)
}

// DirectStart stands for every direct message with the app in an entry's
// start points: they share one, the entry's first registration with
// direct messages on, since no direct message is known before one
// arrives. Slack IDs are upper case, so it names no channel.
const DirectStart = "direct"

// startChannel is the start point a channel's threads are claimed from.
func startChannel(channel string) string {
	if IsDirect(channel) {
		return DirectStart
	}
	return channel
}

func startKey(namespace, channel string) string {
	return "start/" + url.PathEscape(namespace) + "/" + startChannel(channel)
}

// StartChannels are the start points the entry records: one per watched
// channel, and DirectStart when it takes direct messages.
func (s Settings) StartChannels() []string {
	out := append([]string{}, s.Channels...)
	if s.DirectMessages {
		out = append(out, DirectStart)
	}
	return out
}

func foreignPrefix(namespace string) string {
	return "foreign/" + url.PathEscape(namespace) + "/"
}

func foreignKey(namespace, channel, thread string) string {
	return foreignPrefix(namespace) + channel + "/" + thread
}

// StartBook is what the route reads to decide whether an entry may claim
// a thread no Work owns: the channel's recorded start point and whether
// the thread holds replies marked by Work this daemon has no record of, with
// when the latest of those were posted.
// The extension records both durably before any Event they bear on is
// accepted. A start point never moves and a latest reply only moves later, so
// under the same config a route evaluated again claims no thread it refused
// for a reply posted since the earlier daemon stopped.
type StartBook interface {
	StartPoint(namespace, channel string) (time.Time, bool)
	Foreign(namespace, channel, thread string) (ForeignReplies, bool)
}

// Book is the extension's in-memory copy of its claim records, loaded at
// registration and kept in step with every record it writes, so the route
// reads it without a transaction.
type Book struct {
	mu      sync.RWMutex
	starts  map[string]time.Time
	foreign map[string]ForeignReplies // by thread
}

var _ StartBook = (*Book)(nil)

// NewBook returns an empty book.
func NewBook() *Book {
	return &Book{starts: map[string]time.Time{}, foreign: map[string]ForeignReplies{}}
}

// StartPoint is the time the channel was first registered for the entry.
func (b *Book) StartPoint(namespace, channel string) (time.Time, bool) {
	if b == nil {
		return time.Time{}, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	t, ok := b.starts[startKey(namespace, channel)]
	return t, ok
}

// Foreign reports whether the thread was found with replies marked by
// Work this daemon has no record of, and when the latest were posted.
func (b *Book) Foreign(namespace, channel, thread string) (ForeignReplies, bool) {
	if b == nil {
		return ForeignReplies{}, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	r, ok := b.foreign[foreignKey(namespace, channel, thread)]
	return r, ok
}

// ForeignThreads are the threads of the entry's channel so marked, each with
// when its latest such replies were posted.
func (b *Book) ForeignThreads(namespace, channel string) map[string]ForeignReplies {
	out := map[string]ForeignReplies{}
	if b == nil {
		return out
	}
	prefix := foreignPrefix(namespace) + channel + "/"
	b.mu.RLock()
	defer b.mu.RUnlock()
	for k, r := range b.foreign {
		if thread, ok := strings.CutPrefix(k, prefix); ok {
			out[thread] = r
		}
	}
	return out
}

// ForeignChannels are the channels of the entry with marked threads.
func (b *Book) ForeignChannels(namespace string) []string {
	if b == nil {
		return nil
	}
	prefix := foreignPrefix(namespace)
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out []string
	for k := range b.foreign {
		if rest, ok := strings.CutPrefix(k, prefix); ok {
			if ch, _, ok := strings.Cut(rest, "/"); ok && !slices.Contains(out, ch) {
				out = append(out, ch)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Registration is the entry's records Register read in its transaction:
// the start point of each channel it registered and the threads marked
// foreign. The caller puts them in the book once tx has committed (Load).
type Registration struct {
	starts  map[string]time.Time
	foreign map[string]ForeignReplies
}

// Register records, once, the start point of each of the entry's channels
// that has none, and reads the entry's records for the book. A channel
// registered before keeps its first start point, so neither a restart nor
// a config change moves it. A channel's first start point is now, or, when
// Work here already holds one of its threads (the entry ran before start
// points were recorded), when the earliest such Work was created, so a
// message missed during the upgrade is still claimed. refused is when the
// earliest message this daemon had just refused was written, by start point:
// the first start point is no later, or that message would be history once
// its channel is watched. It changes nothing outside tx: a transaction that
// runs again reads them afresh.
func Register(tx storage.Tx, namespace string, channels []string, refused map[string]time.Time, now time.Time) (Registration, error) {
	starts := map[string]time.Time{}
	for _, ch := range channels {
		key := startKey(namespace, ch)
		raw, err := tx.Get(ClaimNamespace, key)
		var rec claimRecord
		switch {
		case err == nil:
			if json.Unmarshal(raw, &rec) != nil || rec.At.IsZero() {
				return Registration{}, storage.ErrInvalid
			}
		case errors.Is(err, storage.ErrNotFound):
			at := now.UTC()
			if t, ok := refused[startChannel(ch)]; ok && t.Before(at) {
				at = t.UTC()
			}
			if t, ok, err := earliestWork(tx, namespace, ch); err != nil {
				return Registration{}, err
			} else if ok && t.Before(at) {
				at = t.UTC()
			}
			rec = claimRecord{Namespace: namespace, Channel: ch, At: at}
			data, err := json.Marshal(rec)
			if err != nil {
				return Registration{}, err
			}
			if err := tx.Put(ClaimNamespace, key, data); err != nil {
				return Registration{}, err
			}
		default:
			return Registration{}, err
		}
		starts[key] = rec.At
	}
	entries, err := tx.List(ClaimNamespace, foreignPrefix(namespace))
	if err != nil {
		return Registration{}, err
	}
	r := Registration{starts: starts, foreign: map[string]ForeignReplies{}}
	for _, e := range entries {
		var rec claimRecord
		if json.Unmarshal(e.Value, &rec) != nil {
			return Registration{}, storage.ErrInvalid
		}
		r.foreign[e.Key] = rec.ForeignReplies
	}
	return r, nil
}

// Load puts a committed registration's records in the book.
func (b *Book) Load(r Registration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, t := range r.starts {
		b.starts[k] = t
	}
	for k, foreign := range r.foreign {
		b.markLocked(k, foreign)
	}
}

// markLocked puts a marked thread in the book, merged with what another call
// may have put there first.
func (b *Book) markLocked(key string, r ForeignReplies) {
	if was, ok := b.foreign[key]; ok {
		r = was.merge(r)
	}
	b.foreign[key] = r
}

// earliestWork is when the earliest Work holding a thread of the channel (or,
// for DirectStart, of any direct message) in the namespace was created; ok is
// false when none does. It reads that Work alone.
func earliestWork(tx storage.Tx, namespace, channel string) (at time.Time, ok bool, err error) {
	prefix := ThreadKey(channel, "")
	if startChannel(channel) == DirectStart {
		prefix = "channel/D"
	}
	q := storage.WorkQuery{KeyPrefix: domain.CorrelationKey{Source: namespace, ExternalID: prefix}, Order: storage.WorkCreated, Limit: 1}
	for {
		works, err := tx.QueryWorks(q)
		if err != nil || len(works) == 0 {
			return time.Time{}, false, err
		}
		w := works[0]
		for _, k := range w.CorrelationKeys {
			if ch, _, ok := ParseOwnedKey(k.ExternalID); ok && k.Source == namespace && startChannel(ch) == startChannel(channel) {
				return w.CreatedAt, true, nil
			}
		}
		// It holds a key beneath the thread's that isn't an owner's.
		after := q.Order.Key(w)
		q.After = &after
	}
}

// MarkForeign records threads found with replies marked by Work this
// daemon has no record of, each with when the latest were posted. One recorded
// before keeps when it was found, and its replies are merged. The caller puts
// them in the book once tx has committed (Remember).
func MarkForeign(tx storage.Tx, namespace, channel string, threads map[string]ForeignReplies, now time.Time) error {
	for t, r := range threads {
		key := foreignKey(namespace, channel, t)
		rec := claimRecord{Namespace: namespace, Channel: channel, Thread: t, At: now.UTC()}
		if raw, err := tx.Get(ClaimNamespace, key); err == nil {
			if json.Unmarshal(raw, &rec) != nil {
				return storage.ErrInvalid
			}
			if r = rec.merge(r); r.equal(rec.ForeignReplies) {
				continue
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		rec.ForeignReplies = r
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := tx.Put(ClaimNamespace, key, data); err != nil {
			return err
		}
	}
	return nil
}

// Remember puts committed foreign threads in the book.
func (b *Book) Remember(namespace, channel string, threads map[string]ForeignReplies) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for t, r := range threads {
		b.markLocked(foreignKey(namespace, channel, t), r)
	}
}

// SetStart puts a start point in the book without recording it, for a
// route evaluated away from a daemon (tests, fixtures).
func (b *Book) SetStart(namespace, channel string, t time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.starts[startKey(namespace, channel)] = t.UTC()
}

// StartPoint is the start point of the entry's channel: the zero time for
// claim_from all (everything), the configured time, or the channel's
// recorded first registration. false when it is registration and none is
// recorded, so nothing is claimed.
func (s Settings) StartPoint(book StartBook, channel string) (time.Time, bool) {
	switch {
	case s.Claim == ClaimAll:
		return time.Time{}, true
	case s.Claim == "":
		return s.ClaimSince, true
	case book == nil:
		return time.Time{}, false
	}
	return book.StartPoint(s.Namespace, channel)
}

// covers reports whether a marked thread's replies, the latest at last, were
// all posted before the earlier daemon stopped for good, as the entry's
// earlier_daemon_stopped_at says, so they no longer keep the thread from being
// claimed. A reply posted since shows that another daemon runs.
func (s Settings) covers(last time.Time) bool {
	return !last.IsZero() && last.Before(s.EarlierStopped)
}

// tellsOwn reports whether r says which of the replies the entry's own app
// posted.
func (s Settings) tellsOwn(r ForeignReplies) bool { return r.App == s.BotUser }

// against is when the latest of a thread's replies r was posted, of those that
// count against a message claiming it; ok is false when none does.
//
// A message that mentions the app is for it alone, so only the app's own
// replies show that another daemon answers there. One that mentions nobody
// could have been answered by whichever app replied, and after a move to a new
// daemon with a new app it was: every reply counts. So does every reply while
// the record doesn't say whose they are.
func (s Settings) against(r ForeignReplies, mention bool) (last time.Time, ok bool) {
	if mention && s.tellsOwn(r) {
		return r.Own, !r.Own.IsZero()
	}
	return r.Last, true
}

// keeps reports whether a thread's replies r keep it from being claimed by the
// messages the entry starts conversations for, as things stand.
func (s Settings) keeps(r ForeignReplies) bool {
	last, ok := s.against(r, s.Start == StartMention)
	return ok && !s.covers(last)
}

// foreignRefusal says why message p may not claim a thread with replies r by
// Work this daemon has no record of ("" when it may). A message from before
// the earlier daemon stopped was written to that one, and would be answered
// late.
func (s Settings) foreignRefusal(r ForeignReplies, p MessagePayload) string {
	last, counts := s.against(r, s.mentioned(p))
	if !counts {
		return ""
	}
	const marked = "the thread has replies marked by Work this daemon has no record of: "
	stopped := "earlier_daemon_stopped_at (" + s.EarlierStopped.Format(time.RFC3339Nano) + ")"
	written, ok := TSTime(p.TS)
	switch {
	case s.EarlierStopped.IsZero():
		return marked + "a daemon whose state was not moved here owned it (if that daemon has stopped for good, set the entry's earlier_daemon_stopped_at to when it did)"
	case !ok || !written.After(s.EarlierStopped):
		return "the message was written before " + stopped + ", so to the daemon that answered in the thread until then"
	case last.IsZero():
		return marked + "when the latest was posted isn't known yet, and it may be after " + stopped
	case !s.covers(last):
		return marked + "the latest was posted at " + last.Format(time.RFC3339Nano) + ", not before " + stopped + ", so another daemon may still run"
	}
	return ""
}

// claimRefusal says why message p may not claim the thread
// for the entry ("" when it may): the thread holds replies marked by Work
// this daemon has no record of (foreignRefusal), or it began before the
// channel's start point. note qualifies a claim
// made with no recorded start point: the channel is not registered yet,
// as when a route trace evaluates a config not yet applied. Its start
// point will be recorded when it registers, before its source ingests
// anything, so no real Event of the channel reaches the route without one
// (an entry that cannot record its start points never registers its
// source), and the trace answers for a thread begun after registration.
func (s Settings) claimRefusal(book StartBook, channel, thread string, p MessagePayload) (refusal, note string) {
	if book != nil {
		if r, ok := book.Foreign(s.Namespace, channel, thread); ok {
			if refusal := s.foreignRefusal(r, p); refusal != "" {
				return refusal, ""
			}
		}
	}
	start, ok := s.StartPoint(book, channel)
	if !ok {
		return "", "channel " + channel + " has no start point yet: it is recorded when the entry registers, and only threads begun after it are claimed"
	}
	began, ok := TSTime(thread)
	if !ok {
		return "the thread has no readable time", ""
	}
	if began.Before(start) {
		return "the thread began before channel " + channel + "'s start point " + start.Format(time.RFC3339) + " (claim_from " + s.claimFrom() + ")", ""
	}
	return "", ""
}

func (s Settings) claimFrom() string {
	if s.Claim == "" {
		return s.ClaimSince.Format(time.RFC3339)
	}
	return s.Claim
}
