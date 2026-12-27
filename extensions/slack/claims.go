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
	// LastReply is when the latest reply marked by unknown Work was posted
	// in a marked thread, of those seen so far. A record made before it was
	// kept has none.
	LastReply time.Time `json:"last_reply_at,omitzero"`
}

// Marks are, by the Work their markers name, when a thread's latest reply
// marked by it was posted.
type Marks map[string]time.Time

// add counts msg among the replies, if it has a marker that names Work.
func (m Marks) add(msg Message) {
	a := markerOf(msg.Metadata)
	if a == nil || a.Work == "" {
		return
	}
	if at, ok := TSTime(msg.TS); ok && at.After(m[a.Work]) {
		m[a.Work] = at
	}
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
// when the latest of those was posted (zero when the record doesn't say).
// The extension records both durably before any Event they bear on is
// accepted. A start point never moves and a latest reply only moves later, so
// under the same config a route evaluated again claims no thread it refused
// for a reply posted since the earlier daemon stopped.
type StartBook interface {
	StartPoint(namespace, channel string) (time.Time, bool)
	Foreign(namespace, channel, thread string) (last time.Time, ok bool)
}

// Book is the extension's in-memory copy of its claim records, loaded at
// registration and kept in step with every record it writes, so the route
// reads it without a transaction.
type Book struct {
	mu      sync.RWMutex
	starts  map[string]time.Time
	foreign map[string]time.Time // by thread, its latest such reply
}

var _ StartBook = (*Book)(nil)

// NewBook returns an empty book.
func NewBook() *Book {
	return &Book{starts: map[string]time.Time{}, foreign: map[string]time.Time{}}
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
// Work this daemon has no record of, and when the latest was posted.
func (b *Book) Foreign(namespace, channel, thread string) (last time.Time, ok bool) {
	if b == nil {
		return time.Time{}, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	last, ok = b.foreign[foreignKey(namespace, channel, thread)]
	return last, ok
}

// ForeignThreads are the threads of the entry's channel so marked, each with
// when its latest such reply was posted.
func (b *Book) ForeignThreads(namespace, channel string) map[string]time.Time {
	out := map[string]time.Time{}
	if b == nil {
		return out
	}
	prefix := foreignPrefix(namespace) + channel + "/"
	b.mu.RLock()
	defer b.mu.RUnlock()
	for k, last := range b.foreign {
		if thread, ok := strings.CutPrefix(k, prefix); ok {
			out[thread] = last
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
	foreign map[string]time.Time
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
	r := Registration{starts: starts, foreign: map[string]time.Time{}}
	for _, e := range entries {
		var rec claimRecord
		if json.Unmarshal(e.Value, &rec) != nil {
			return Registration{}, storage.ErrInvalid
		}
		r.foreign[e.Key] = rec.LastReply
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
	for k, last := range r.foreign {
		b.markLocked(k, last)
	}
}

// markLocked puts a marked thread in the book. Its latest reply only moves
// later: another call may have put a later one there first.
func (b *Book) markLocked(key string, last time.Time) {
	if was, ok := b.foreign[key]; !ok || last.After(was) {
		b.foreign[key] = last
	}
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
// daemon has no record of, each with when the latest was posted. One recorded
// before keeps when it was found, and its latest reply only moves later. The
// caller puts them in the book once tx has committed (Remember).
func MarkForeign(tx storage.Tx, namespace, channel string, threads map[string]time.Time, now time.Time) error {
	for t, last := range threads {
		key := foreignKey(namespace, channel, t)
		rec := claimRecord{Namespace: namespace, Channel: channel, Thread: t, At: now.UTC()}
		if raw, err := tx.Get(ClaimNamespace, key); err == nil {
			if json.Unmarshal(raw, &rec) != nil {
				return storage.ErrInvalid
			}
			if !last.After(rec.LastReply) {
				continue
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		rec.LastReply = last.UTC()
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
func (b *Book) Remember(namespace, channel string, threads map[string]time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for t, last := range threads {
		b.markLocked(foreignKey(namespace, channel, t), last)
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

// foreignRefusal says why a message written at ts may not claim a thread
// whose latest reply by Work this daemon has no record of was posted at last
// ("" when it may). A message from before the earlier daemon stopped was
// written to that one, and would be answered late.
func (s Settings) foreignRefusal(last time.Time, ts string) string {
	const marked = "the thread has replies marked by Work this daemon has no record of: "
	stopped := "earlier_daemon_stopped_at (" + s.EarlierStopped.Format(time.RFC3339Nano) + ")"
	written, ok := TSTime(ts)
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

// claimRefusal says why a message written at ts may not claim the thread
// for the entry ("" when it may): the thread holds replies marked by Work
// this daemon has no record of (foreignRefusal), or it began before the
// channel's start point. note qualifies a claim
// made with no recorded start point: the channel is not registered yet,
// as when a route trace evaluates a config not yet applied. Its start
// point will be recorded when it registers, before its source ingests
// anything, so no real Event of the channel reaches the route without one
// (an entry that cannot record its start points never registers its
// source), and the trace answers for a thread begun after registration.
func (s Settings) claimRefusal(book StartBook, channel, thread, ts string) (refusal, note string) {
	if book != nil {
		if last, ok := book.Foreign(s.Namespace, channel, thread); ok {
			if refusal := s.foreignRefusal(last, ts); refusal != "" {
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
