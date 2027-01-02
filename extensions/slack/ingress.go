package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// IngressOptions tune scan pacing (zero values select defaults).
type IngressOptions struct {
	// BatchUnits bounds Web API calls per reconcile page.
	BatchUnits int
	// PageBudget bounds wall time spent on one page before yielding a cursor.
	PageBudget time.Duration
	// PushBudget bounds how long a pushed message waits on Slack for its
	// files (wholeFiles), its thread (learnForeign) and its author's name
	// (learnNames), all together and counted from when it came in (default
	// 2s). Slack wants a push answered within three seconds; the rest is for
	// the host to accept it.
	PushBudget time.Duration
	// MaxScanAge restarts a generation that has not completed in time.
	MaxScanAge time.Duration
	// MaxRepeats restarts a generation whose same page keeps being
	// re-requested after a successful answer (the runtime rejected it).
	MaxRepeats int
	// PageSize is the history and replies page size (default the entry's
	// history_page_size).
	PageSize int
	// PageItems and PageBytes bound what a reconcile page holds: its
	// observations and their JSON (default what the host accepts).
	PageItems, PageBytes int
	// DirectPages bounds one listing of the app's direct messages, in
	// pages of 200 (default 50).
	DirectPages int
	// ActiveThreads lists, per channel, the threads live Work owns. Their
	// replies are reconciled even when the parent is older than
	// history_hours, so a multi-day wait still recovers missed replies. It is
	// a read of durable state supplied by the host; nil means none.
	ActiveThreads func(context.Context) (map[string][]string, error)
	// StartPoint is a channel's start point (Settings.StartPoint); nil or
	// false means none is known, and every thread counts as begun after it.
	StartPoint func(channel string) (time.Time, bool)
	// Unowned reports which of a channel's threads no Work here holds a
	// key for. It reads durable state; nil means every thread is owned, so
	// nothing is marked or counted.
	Unowned func(ctx context.Context, channel string, threads []string) (map[string]bool, error)
	// Foreign is given a channel's threads no Work here owns that hold
	// replies marked by a Work, with what their markers name. It records,
	// durably, those whose markers name Work this daemon has no record of,
	// before the page they are in is returned, so the route decides by them,
	// and returns what is recorded of each thread that has a record. An error
	// fails the page.
	Foreign func(ctx context.Context, channel string, marked map[string]Marks) (map[string]ForeignReplies, error)
	// Recorded is what Foreign recorded of a thread, if it did. nil means none
	// is recorded.
	Recorded func(channel, thread string) (ForeignReplies, bool)
	// Posted reports whether an app of one of this daemon's entries posted a
	// message; nil asks only about the entry's own.
	Posted func(context.Context, Message) bool
	// Log is told of a message passed on although its thread couldn't be read
	// (learnForeign); nil logs nothing.
	Log *slog.Logger
}

// Unclaimed is what a channel's last complete reconcile found that no Work
// here owns and the entry will not claim for its start point: threads that
// began before it and hold a message the start policy asks for, other than
// those another daemon's replies keep from being claimed (Foreign).
type Unclaimed struct {
	BeforeStart int
}

// Ingress is one app installation's (push, reconcile) pair.
type Ingress struct {
	settings *liveSettings
	c        *Client
	now      func() time.Time
	o        IngressOptions

	mu       sync.Mutex
	threads  map[string]*threadMemo // by thread key, across generations
	page     *pageMemo
	directs  *directMemo
	answered map[string]int
	memoID   string
	lastID   string
	// staged collects a generation's unclaimed threads per channel;
	// unclaimed is the last complete generation's.
	stagedID  string
	staged    map[string]map[string]bool
	unclaimed map[string]Unclaimed
	// reads are this generation's thread reads, whole or as far as a rate
	// limit let them go, so a page Slack defers resumes rather than pays
	// for them again. pacedID is the generation a rate limit has deferred.
	readsID string
	reads   map[string]*threadRead
	pacedID string
	// holes are what this generation's pages named unread, and unread the
	// last one's that ended.
	holes, unread []extension.UnreadItem
}

// threadRead is one thread's replies read so far in a generation, or why
// Slack wouldn't return it (unreadable). That is kept too, or a page deferred
// after it would ask again, and spend the request the rest of it waits for.
type threadRead struct {
	messages []Message
	next     string
	done     bool
	err      error
}

type threadMemo struct {
	// asks says whether the replies hold a message the start policy asks
	// for, and marked what their markers name.
	asks   bool
	marked Marks
	latest string
	count  int
	readAt time.Time
	seen   string // generation that last used it
	obs    []extension.Observation
}

// directMemo is the direct messages a generation reads, and why Slack
// wouldn't list the app's (unlistable), when it wouldn't.
type directMemo struct {
	scanID   string
	channels []string
	unread   []extension.UnreadItem
}

// pageMemo is the history page last read, or why Slack wouldn't return it
// (unreadable).
type pageMemo struct {
	key      string
	messages []Message
	next     string
	err      error
}

var _ extension.Ingress = (*Ingress)(nil)

// NewIngress binds an extension entry to a client.
func NewIngress(s Settings, c *Client, now func() time.Time, o IngressOptions) *Ingress {
	if now == nil {
		now = time.Now
	}
	if o.BatchUnits <= 0 {
		o.BatchUnits = 20
	}
	if o.PageBudget <= 0 {
		o.PageBudget = 10 * time.Second
	}
	if o.PushBudget <= 0 {
		o.PushBudget = 2 * time.Second
	}
	if o.MaxScanAge <= 0 {
		o.MaxScanAge = 6 * time.Hour
	}
	if o.MaxRepeats <= 0 {
		o.MaxRepeats = 3
	}
	if o.PageSize <= 0 || o.PageSize > 999 {
		o.PageSize = s.PageSize
	}
	if o.PageSize <= 0 {
		o.PageSize = 200
	}
	if o.PageItems <= 0 {
		o.PageItems = extension.MaxPageItems
	}
	if o.PageBytes <= 0 {
		// What is left is for the cursor and the unread items.
		o.PageBytes = extension.MaxPageBytes - 1<<20
	}
	if o.DirectPages <= 0 {
		o.DirectPages = 50
	}
	return &Ingress{settings: live(s), c: c, now: now, o: o, threads: map[string]*threadMemo{}, answered: map[string]int{}}
}

// Settings returns the entry's settings as they stand.
func (g *Ingress) Settings() Settings { return g.settings.get() }

// Spec declares every family; only push-only deletions are non-re-derivable.
func (g *Ingress) Spec() extension.IngressSpec { return extension.IngressSpec{Families: Families()} }

func (g *Ingress) checkSource(src extension.Source) error {
	if src.Namespace != g.Settings().Namespace || string(src.ScopeID) != g.Settings().Scope {
		return extension.ErrInvalid
	}
	return nil
}

type pushEvent struct {
	Message
	Channel   string   `json:"channel"`
	Changed   *Message `json:"message"`
	Previous  *Message `json:"previous_message"`
	DeletedTS string   `json:"deleted_ts"`
}

type callback struct {
	Type   string `json:"type"`
	TeamID string `json:"team_id"`
	// ContextTeamID and Authorizations say which installation of the app
	// the callback came through (installations).
	ContextTeamID  string `json:"context_team_id"`
	Authorizations []struct {
		TeamID string `json:"team_id"`
	} `json:"authorizations"`
	EventID   string    `json:"event_id"`
	EventTime int64     `json:"event_time"`
	Event     pushEvent `json:"event"`
}

// For reports whether a callback for workspaces teams (Target) about channel
// is this entry's: its team, and a channel it watches or a direct message it
// takes.
func (g *Ingress) For(teams []string, channel string) bool {
	s := g.Settings()
	return s.Team != "" && slices.Contains(teams, s.Team) && channel != "" && s.Observes(channel)
}

// origin is who wrote m, beyond what it says.
func (g *Ingress) origin(ctx context.Context, m Message) origin {
	return originOf(ctx, g.Settings(), g.c, g.o.Posted, m)
}

// own reports whether the entry's own app may have posted a marked message,
// whichever daemon runs it. Another entry's app here is another app.
func (g *Ingress) own(ctx context.Context) func(Message) bool {
	return func(m Message) bool { return g.c.mayHavePosted(ctx, g.Settings().BotUser, m) }
}

// Target is who a verified callback (VerifyDelivery's) is for: the
// workspaces (callback.installations) and the channel its event is in ("" for
// an event in none, such as team_join or app_uninstalled).
func Target(d extension.Delivery) (teams []string, channel string, err error) {
	var cb struct {
		callback
		Event struct {
			Channel any `json:"channel"`
		} `json:"event"`
	}
	if d.ContentType != DeliveryContentType || json.Unmarshal(d.Body, &cb) != nil {
		return nil, "", extension.ErrInvalid
	}
	// Most events name their channel by ID; a few (channel_created) carry
	// the channel object, which no entry takes.
	if ch, ok := cb.Event.Channel.(string); ok {
		channel = ch
	}
	return cb.installations(), channel, nil
}

// nameTimeout bounds how long taking messages in waits for their authors'
// names, a pushed one for no longer than its PushBudget has left.
const nameTimeout = 1500 * time.Millisecond

// learnNames reads the names of the people who wrote the messages want
// picks, so the route, which calls no service, can say who asked
// (Client.KnownName). A name never becomes part of an observation: a person
// may change it, and an observation's identity is its content. One that
// can't be read in time is left out, and the message is taken all the same.
func (g *Ingress) learnNames(ctx context.Context, obs []extension.Observation, want func(domain.Event, MessagePayload) bool) {
	if g.c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	for _, o := range obs {
		var p MessagePayload
		if o.Event.Type != TypeMessageHuman || json.Unmarshal(o.Event.Data.Data, &p) != nil || p.User == "" || !want(o.Event, p) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		g.c.UserName(ctx, p.User)
	}
}

// Push normalizes one verified Events API callback. It reads the author's name
// (learnNames), the files Slack gave only the IDs of (wholeFiles), and for a
// message that may claim a thread partway through, that thread, whose record is
// its one coordination write (learnForeign). All share PushBudget. The caller
// must have verified the signature (VerifyDelivery). Retries of one callback
// share its event ID, and every message's identity is its own observed state,
// so a retried or overlapping delivery deduplicates.
func (g *Ingress) Push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	var out extension.PushResult
	if err := g.checkSource(src); err != nil {
		return out, err
	}
	if d.ContentType != DeliveryContentType {
		return out, extension.ErrInvalid
	}
	var cb callback
	if err := json.Unmarshal(d.Body, &cb); err != nil || cb.Type != "event_callback" || cb.EventID == "" || cb.EventID != d.ID {
		return out, extension.ErrInvalid
	}
	e := cb.Event
	if !g.For(cb.installations(), e.Channel) || e.Type != "message" {
		return out, nil
	}
	received := d.ReceivedAt.UTC()
	if received.IsZero() {
		received = g.now().UTC()
	}
	var m Message
	switch e.Subtype {
	case "message_changed":
		if e.Changed == nil {
			return out, nil
		}
		m = *e.Changed
	case "message_deleted":
		ts := e.DeletedTS
		thread := ""
		if e.Previous != nil {
			if ts == "" {
				ts = e.Previous.TS
			}
			thread = e.Previous.ThreadTS
		}
		if thread == "" {
			thread = ts
		}
		if !tsPattern.MatchString(ts) || !tsPattern.MatchString(thread) {
			return out, nil
		}
		at := received
		if cb.EventTime > 0 {
			at = time.Unix(cb.EventTime, 0)
		}
		out.Events = []domain.Event{removedEvent(g.Settings(), e.Channel, thread, ts, at, received)}
		return out, nil
	default:
		m = e.Message
	}
	m = cb.authored(m)
	// Who wrote a message decides what it is, so origin isn't cut short, but
	// what it takes comes out of what the others have.
	reading, cancel := context.WithTimeout(ctx, g.o.PushBudget)
	defer cancel()
	m, err := g.wholeFiles(reading, e.Channel, m)
	if err != nil {
		return out, err
	}
	o, err := normalize(g.Settings(), e.Channel, m, g.origin(ctx, m), received)
	if errors.Is(err, errSkip) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := g.learnForeign(ctx, reading, e.Channel, o); err != nil {
		return out, err
	}
	out.Observations = []extension.Observation{o}
	g.learnNames(reading, out.Observations, func(domain.Event, MessagePayload) bool { return true })
	return out, nil
}

// learnForeign finds out, before a pushed message is passed on, whether another
// daemon has replied in the thread the message may claim, and records it as
// reconcile does. No scan may have read the thread: the message can come before
// the scan does, and none reads one that began before the window and that no
// Work here owns. A record may be out of date for the same reason, which matters
// once earlier_daemon_stopped_at may let the thread be claimed. The start point
// isn't asked: the route goes by the applied config's, and this entry's may wait
// for a restart.
//
// Slack is read under reading, the push's budget, and this daemon's records
// under ctx. If Slack can't be read in time, what is known by then stands, and
// that includes the part of the thread it did return. With nothing known the
// message is passed on, because most threads somebody asks the app into are
// between people, and refusing the delivery would lose or delay each of those.
// A record that doesn't say what the route needs (when the latest reply was
// posted, or for a mention which are the app's own) is the exception: it would
// have the message refused for good, so the delivery fails, and Slack makes it
// again. A thread Slack won't return at all is left to the route.
func (g *Ingress) learnForeign(ctx, reading context.Context, channel string, o extension.Observation) error {
	s := g.Settings()
	var p MessagePayload
	if g.o.Recorded == nil || g.o.Unowned == nil || g.o.Foreign == nil || json.Unmarshal(o.Event.Data.Data, &p) != nil || !s.mayStart(o.Event, p) {
		return nil
	}
	was, recorded := g.o.Recorded(channel, p.Thread)
	last, counts := s.against(was, s.mentioned(p))
	written, _ := TSTime(p.TS)
	// Only a message written since the earlier daemon stopped turns on when the
	// latest reply was posted.
	since := !s.EarlierStopped.IsZero() && written.After(s.EarlierStopped)
	vague := recorded && (s.mentioned(p) && !s.tellsOwn(was) || since && counts && last.IsZero())
	switch {
	case recorded && counts && !vague && !(since && s.covers(last)):
		return nil // refused whatever was posted since
	case !recorded && p.Root && p.Edited == "" && !p.lostFile():
		return nil // it begins the thread, so nobody has replied yet
	}
	unowned, err := g.o.Unowned(ctx, channel, []string{p.Thread})
	if err != nil || !unowned[p.Thread] {
		return err
	}
	oldest := ""
	if !vague && !was.Last.IsZero() {
		oldest = TS(was.Last) // the record has what was posted up to then
	}
	messages, _, unread := g.c.Thread(reading, channel, p.Thread, oldest, "")
	if unread != nil && vague {
		// Part of the thread doesn't say when its latest reply was posted, or
		// that none is the app's.
		if _, _, refused := unreadable(channel, p.Thread, unread); refused {
			return nil
		}
		return unread
	}
	marks := Marks{}
	for _, m := range messages {
		marks.add(m, g.own(ctx)) // not cut short, as origin isn't
	}
	if len(marks) > 0 {
		now, err := g.o.Foreign(ctx, channel, map[string]Marks{p.Thread: marks})
		if err != nil {
			return err
		}
		if r, ok := now[p.Thread]; ok {
			was, recorded = r, true
		}
	}
	if unread != nil && !(recorded && s.foreignRefusal(was, p) != "") && g.o.Log != nil {
		g.o.Log.Warn("slack message taken without knowing whether another daemon replied in its thread", "namespace", s.Namespace, "channel", channel, "thread", p.Thread, "code", ErrorCode(unread))
	}
	return nil
}

// ---- reconcile ------------------------------------------------------------

const (
	phaseHistory = "h"
	phaseActive  = "a"
)

// cursor is "<channel>:h:<offset>:<slack cursor>" for a history page
// (re-read deterministically from its Slack cursor, resumed at offset) or
// "<channel>:a:<thread>" for owned threads older than the window, resumed
// after thread. A page that ended inside a thread adds the last message of it
// that it gave: "<channel>:h:<offset>@<thread>@<message>:<slack cursor>" or
// "<channel>:a:<thread>@<message>".
// <channel> is the ID of a watched channel or a direct message: an apply may
// change the channels while a generation runs, and the app's direct messages
// are listed afresh, so neither can shift what a cursor names.
type cursor struct {
	channel string
	phase   string
	offset  int
	slack   string
	thread  string
	// message is the last one given of thread, when it has more to give.
	message string
}

func (c cursor) String() string {
	if c.phase == phaseActive {
		if c.message == "" {
			return c.channel + ":a:" + c.thread
		}
		return c.channel + ":a:" + c.thread + "@" + c.message
	}
	at := strconv.Itoa(c.offset)
	if c.message != "" {
		at += "@" + c.thread + "@" + c.message
	}
	return c.channel + ":h:" + at + ":" + c.slack
}

// parseCursor reads a cursor of an entry with settings set. Its channel may
// be one the entry has since stopped watching.
func parseCursor(s string, set Settings) (cursor, bool) {
	parts := strings.SplitN(s, ":", 4)
	if len(parts) < 3 || len(s) > 4096 {
		return cursor{}, false
	}
	channel := parts[0]
	if n, err := strconv.Atoi(channel); err == nil {
		// An earlier version's, which names a watched channel by its place.
		if n < 0 || n >= len(set.Channels) {
			return cursor{}, false
		}
		channel = set.Channels[n]
	}
	if !slackIDPattern.MatchString(channel) || IsDirect(channel) && !set.DirectMessages {
		return cursor{}, false
	}
	switch parts[1] {
	case phaseActive:
		thread, message, within := strings.Cut(parts[2], "@")
		if len(parts) != 3 || (thread != "" || within) && !tsPattern.MatchString(thread) || within && !tsPattern.MatchString(message) {
			return cursor{}, false
		}
		return cursor{channel: channel, phase: phaseActive, thread: thread, message: message}, true
	case phaseHistory:
		if len(parts) != 4 {
			return cursor{}, false
		}
		at, place, within := strings.Cut(parts[2], "@")
		thread, message, _ := strings.Cut(place, "@")
		off, err := strconv.Atoi(at)
		if err != nil || off < 0 || off > 1000 || within && !(tsPattern.MatchString(thread) && tsPattern.MatchString(message)) {
			return cursor{}, false
		}
		return cursor{channel: channel, phase: phaseHistory, offset: off, slack: parts[3], thread: thread, message: message}, true
	}
	return cursor{}, false
}

// maxLookback is how far back a generation may look to reach the last
// complete one when history_hours is shorter.
const maxLookback = 168 * time.Hour

// A generation's ID is gen-<start>-<oldest> (Unix nanoseconds), so every page
// of it, in any process, reads the same window. An ID without oldest is an
// earlier version's, which read history_hours back.
func generationID(start, oldest time.Time) string {
	return "gen-" + strconv.FormatInt(start.UnixNano(), 10) + "-" + strconv.FormatInt(oldest.UnixNano(), 10)
}

func parseGeneration(id string) (start, oldest time.Time, ok bool) {
	v, ok := strings.CutPrefix(id, "gen-")
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	startPart, oldestPart, both := strings.Cut(v, "-")
	nanos, err := strconv.ParseInt(startPart, 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, time.Time{}, false
	}
	start = time.Unix(0, nanos).UTC()
	if !both {
		return start, time.Time{}, true
	}
	o, err := strconv.ParseInt(oldestPart, 10, 64)
	if err != nil || o <= 0 || o > nanos {
		return time.Time{}, time.Time{}, false
	}
	return start, time.Unix(0, o).UTC(), true
}

// oldestFor is where a generation starting at start reads from: history_hours
// back or, when the last complete generation (checkpoint) began before that,
// that generation's start, so neither a long paced generation nor an outage
// leaves a stretch no pass reads. It never reaches back further than
// maxLookback, history_hours or two of the entry's intervals, whichever is
// longest.
func (g *Ingress) oldestFor(start time.Time, checkpoint string) time.Time {
	oldest := start.Add(-g.Settings().History)
	if last, _, ok := parseGeneration(checkpoint); ok && last.Before(oldest) {
		oldest = last
	}
	if floor := start.Add(-max(g.Settings().History, maxLookback, 2*g.Settings().Reconcile)); oldest.Before(floor) {
		oldest = floor
	}
	return oldest
}

// budget is what a page may still cost, and what it holds so far.
type budget struct {
	started time.Time
	limit   time.Duration
	units   int
	max     int

	obs    []extension.Observation
	size   int // of obs as JSON
	items  int // the most of obs, and of unread
	bytes  int // the most of size
	unread []extension.UnreadItem
}

// spent reports whether the page ends here. Threads taken from memory cost no
// calls, so what the page holds ends it too.
func (b *budget) spent() bool {
	return b.units >= b.max || time.Since(b.started) >= b.limit || len(b.obs) >= b.items || len(b.unread) >= b.items
}

// take adds obs to the page until it is full, and returns how many it took. An
// empty page takes at least one, so each page gets further than the last.
func (b *budget) take(obs []extension.Observation) (int, error) {
	for i, o := range obs {
		data, err := json.Marshal(o)
		if err != nil {
			return i, err
		}
		if size := b.size + len(data) + 1; len(b.obs) == 0 || len(b.obs) < b.items && size <= b.bytes {
			b.obs, b.size = append(b.obs, o), size
			continue
		}
		return i, nil
	}
	return len(obs), nil
}

// Reconcile returns one bounded page of a generation. A generation reads a
// fixed window [oldest, start] of every channel (oldestFor): each page of
// top-level messages (newest first, cursor-stable) and, for each thread
// parent, the thread's replies up to start; then the threads live Work owns
// whose parent is older than the window. Unchanged threads (same reply count
// and latest reply) are taken from memory for refresh_minutes, so a quiet
// channel costs one history read per page. A page ends before it holds more
// than the host accepts, inside a thread if need be. Slack has no snapshot
// token: Complete certifies that every listing was read to its end within this
// generation's window. A channel or thread Slack won't return, or the list of
// the app's direct messages, is named in the page's Unread and the rest are read
// (unreadable, unlistable); any other failed read is an error. Either way no
// absence is inferred.
func (g *Ingress) Reconcile(ctx context.Context, scan extension.Scan) (extension.Snapshot, error) {
	if err := g.checkSource(scan.Source); err != nil {
		return extension.Snapshot{}, err
	}
	now := g.now().UTC()
	scanID := scan.ScanID
	start, oldest, ok := parseGeneration(scanID)
	if scanID == "" {
		start, oldest = now, g.oldestFor(now, scan.Checkpoint)
		scanID = generationID(start, oldest)
	} else if !ok {
		return extension.Snapshot{ScanID: scanID}, nil // foreign generation: restart
	}
	if oldest.IsZero() {
		oldest = start.Add(-g.Settings().History)
	}
	var c cursor // before the first channel
	if scan.Cursor != "" {
		if c, ok = parseCursor(scan.Cursor, g.Settings()); !ok {
			return extension.Snapshot{ScanID: scanID}, nil
		}
	}
	g.mu.Lock()
	if scan.ScanID == "" {
		// A new generation never reuses an earlier one's identity.
		for scanID == g.lastID {
			start = start.Add(time.Microsecond)
			scanID = generationID(start, oldest)
		}
		g.lastID = scanID
	}
	answerKey := scanID + "|" + scan.Cursor
	if g.memoID != scanID {
		g.memoID, g.answered, g.page, g.holes = scanID, map[string]int{}, nil, nil
	}
	repeats := g.answered[answerKey]
	g.mu.Unlock()
	g.mu.Lock()
	paced := g.pacedID == scanID
	g.mu.Unlock()
	// A generation Slack is pacing is old because it is waiting, not stuck.
	if scan.ScanID != "" && (now.Sub(start) > g.o.MaxScanAge && !paced || repeats >= g.o.MaxRepeats) {
		// An exhausted partial page discards staging; the next scan starts afresh.
		return extension.Snapshot{ScanID: scanID}, nil
	}
	b := &budget{started: time.Now(), limit: g.o.PageBudget, max: g.o.BatchUnits, items: g.o.PageItems, bytes: g.o.PageBytes}
	var err error
	next, done := "", false
	if !g.Settings().Reaches(c.channel) {
		// The first page, or a channel no longer watched: the next one's.
		if c, done, err = g.nextChannel(ctx, scanID, c.channel, b); err != nil {
			return g.deferred(scan, scanID, err)
		}
	}
	switch {
	case done:
	case c.phase == phaseActive:
		next, done, err = g.activePage(ctx, scanID, oldest, start, c, b)
	default:
		next, done, err = g.historyPage(ctx, scanID, oldest, start, c, b)
	}
	if err != nil {
		return g.deferred(scan, scanID, err)
	}
	snap := extension.Snapshot{ScanID: scanID, Checkpoint: scanID, Observations: dedupe(b.obs), NextCursor: next, Complete: done, Unread: b.unread}
	// History holds everyone who wrote in the window; only those whose
	// message may start Work now, by the entry's own start, are worth a call.
	s := g.Settings()
	g.learnNames(ctx, snap.Observations, func(e domain.Event, p MessagePayload) bool { return s.Starts(e, p) || s.Reopens(e, p) })
	g.mu.Lock()
	if g.memoID == scanID {
		if g.answered[answerKey]++; repeats == 0 {
			g.holes = append(g.holes, b.unread...)
		}
	}
	if snap.Complete {
		g.unread = g.holes
		for key, m := range g.threads {
			if m.seen != scanID {
				delete(g.threads, key)
			}
		}
		g.readsID, g.reads = "", nil
		if g.stagedID == scanID {
			out := map[string]Unclaimed{}
			for ch, u := range g.staged {
				out[ch] = Unclaimed{BeforeStart: len(u)}
			}
			g.unclaimed = out
		}
	}
	g.mu.Unlock()
	return snap, nil
}

// deferred is a page Slack rate limited: the same page again once the limit
// lifts. What it read before the limit stays in memory (the history page and
// reads), so each retry gets further and a one-request-a-minute app still
// finishes. Any other error stays the page's failure.
func (g *Ingress) deferred(scan extension.Scan, scanID string, err error) (extension.Snapshot, error) {
	var limit *RateLimitError
	if !errors.As(err, &limit) {
		return extension.Snapshot{}, err
	}
	g.mu.Lock()
	g.pacedID = scanID
	g.mu.Unlock()
	return extension.Snapshot{ScanID: scanID, NextCursor: scan.Cursor, NotBefore: limit.Until}, nil
}

// next advances past a finished phase of c's channel: its owned threads
// after its history, then the next channel.
func (g *Ingress) next(ctx context.Context, scanID string, c cursor, b *budget) (string, bool, error) {
	if c.phase == phaseHistory {
		return cursor{channel: c.channel, phase: phaseActive}.String(), false, nil
	}
	n, done, err := g.nextChannel(ctx, scanID, c.channel, b)
	if err != nil || done {
		return "", done, err
	}
	return n.String(), false, nil
}

// nextChannel is the history cursor of the channel after after (the first of
// all when empty), or done when there is none: the watched channels in ID
// order, then the app's direct messages in theirs. A channel added behind
// after is left to the next generation, whose window reaches back past this
// one's start.
func (g *Ingress) nextChannel(ctx context.Context, scanID, after string, b *budget) (cursor, bool, error) {
	if IsDirect(after) {
		return g.nextDirect(ctx, scanID, after, b)
	}
	for _, ch := range g.Settings().Channels {
		if ch > after {
			return cursor{channel: ch, phase: phaseHistory}, false, nil
		}
	}
	return g.nextDirect(ctx, scanID, "", b)
}

// nextDirect is the history cursor of the first direct message after
// after (the first of all when empty), or done when there is none. The
// DMs read are computed once per generation (directsFor). The page that comes
// to the first of them names the list as unread if Slack refused it, each time
// that page is asked for.
func (g *Ingress) nextDirect(ctx context.Context, scanID, after string, b *budget) (cursor, bool, error) {
	if !g.Settings().DirectMessages {
		return cursor{}, true, nil
	}
	g.mu.Lock()
	memo := g.directs
	g.mu.Unlock()
	if memo == nil || memo.scanID != scanID {
		list, unread, err := g.directsFor(ctx, b)
		if err != nil {
			return cursor{}, false, err
		}
		memo = &directMemo{scanID: scanID, channels: list, unread: unread}
		g.mu.Lock()
		g.directs = memo
		g.mu.Unlock()
	}
	if after == "" {
		b.unread = append(b.unread, memo.unread...)
	}
	for _, ch := range memo.channels {
		if IsDirect(ch) && ch > after {
			return cursor{channel: ch, phase: phaseHistory}, false, nil
		}
	}
	return cursor{}, true, nil
}

// directsFor is the sorted DMs a generation reads: those with a person
// direct_messages lets start Work, since only they can start it or be its input,
// and every DM live Work owns a thread in, whoever it is with. Reconcile
// therefore costs one history read per admitted person's DM, not per
// person who ever wrote to the app. A listing longer than DirectPages
// keeps what it read rather than failing the generation, so the watched
// channels are still reconciled and live conversations still recovered;
// DMs past the bound go unread and are recovered only by push. So do those
// no live Work owns when Slack refuses the listing, which unread then names.
func (g *Ingress) directsFor(ctx context.Context, b *budget) (channels []string, unread []extension.UnreadItem, err error) {
	listed, calls, _, err := g.c.DirectMessages(ctx, g.o.DirectPages)
	b.units += calls
	if hole, ok := unlistable(err); ok {
		listed, unread = nil, []extension.UnreadItem{hole}
	} else if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	var out []string
	add := func(ch string) {
		if IsDirect(ch) && !seen[ch] {
			seen[ch] = true
			out = append(out, ch)
		}
	}
	for _, d := range listed {
		if g.Settings().AdmitsDirect(d.User) {
			add(d.ID)
		}
	}
	if g.o.ActiveThreads != nil {
		active, err := g.o.ActiveThreads(ctx)
		if err != nil {
			return nil, nil, err
		}
		for ch := range active {
			add(ch)
		}
	}
	sort.Strings(out)
	return out, unread, nil
}

// historyPage reads the page of a channel's history c names into b, and
// returns the cursor of the next, or done when there is none.
func (g *Ingress) historyPage(ctx context.Context, scanID string, oldest, latest time.Time, c cursor, b *budget) (next string, done bool, err error) {
	channel := c.channel
	// left is c once nothing more is to be read of the channel.
	left := cursor{channel: channel, phase: phaseActive}
	messages, more, err := g.history(ctx, scanID, oldest, latest, c, b)
	if hole, _, ok := unreadable(channel, "", err); ok {
		b.unread = append(b.unread, hole)
		return g.next(ctx, scanID, left, b)
	}
	if err != nil {
		return "", false, err
	}
	if c.offset > len(messages) {
		return "", false, extension.ErrInvalid
	}
	var before []string
	marked := map[string]Marks{}
	start, bounded := time.Time{}, false
	if g.o.StartPoint != nil {
		start, bounded = g.o.StartPoint(channel)
	}
	i, lost := c.offset, false
	at := cursor{channel: channel, phase: phaseHistory, slack: c.slack}
	for ; i < len(messages) && !lost; i++ {
		if i > c.offset && b.spent() {
			break
		}
		m := messages[i]
		if m.ThreadTS != "" && m.ThreadTS != m.TS {
			continue // a broadcast reply: observed with its thread
		}
		var found []extension.Observation
		var holes []extension.UnreadItem
		asks := false
		if o, err := normalize(g.Settings(), channel, m, g.origin(ctx, m), g.now()); err == nil {
			found = append(found, o)
			asks = g.asks(o)
		} else if !errors.Is(err, errSkip) {
			return "", false, err
		}
		if m.ReplyCount != 0 || m.LatestReply != "" {
			replies, err := g.thread(ctx, scanID, channel, m.TS, m, latest, false, b)
			if hole, whole, ok := unreadable(channel, m.TS, err); ok {
				holes, lost = append(holes, hole), whole
			} else if err != nil {
				return "", false, err
			} else {
				found = append(found, replies...)
				g.mu.Lock()
				if memo := g.threads[ThreadKey(channel, m.TS)]; memo != nil {
					asks = asks || memo.asks
					if len(memo.marked) > 0 {
						marked[m.TS] = memo.marked
					}
				}
				g.mu.Unlock()
			}
		}
		if began, ok := TSTime(m.TS); ok && asks && bounded && began.Before(start) {
			before = append(before, m.TS)
		}
		if c.message != "" && c.thread == m.TS {
			found = after(found, c.message)
		}
		took, err := b.take(found)
		if err != nil {
			return "", false, err
		}
		if took < len(found) {
			// The rest of the thread, or all of it, is the next page's.
			lost = false
			if took > 0 {
				at.thread, at.message = m.TS, messageTS(found[took-1])
			}
			break
		}
		b.unread = append(b.unread, holes...)
	}
	if err := g.unclaimedThreads(ctx, scanID, channel, before, marked); err != nil {
		return "", false, err
	}
	switch {
	case lost:
		return g.next(ctx, scanID, left, b)
	case i < len(messages):
		at.offset = i
		return at.String(), false, nil
	case more != "":
		return cursor{channel: channel, phase: phaseHistory, slack: more}.String(), false, nil
	}
	return g.next(ctx, scanID, c, b)
}

// history is the page of a channel's top-level messages c names, from memory
// when it was the last one read, and Slack's cursor for the one after it.
func (g *Ingress) history(ctx context.Context, scanID string, oldest, latest time.Time, c cursor, b *budget) ([]Message, string, error) {
	key := scanID + "|" + c.channel + "|" + c.slack
	g.mu.Lock()
	memo := g.page
	g.mu.Unlock()
	if memo == nil || memo.key != key {
		messages, next, err := g.c.History(ctx, c.channel, TS(oldest), TS(latest), c.slack, g.o.PageSize)
		b.units++
		if _, _, ok := unreadable(c.channel, "", err); err != nil && !ok {
			return nil, "", err
		}
		memo = &pageMemo{key: key, messages: messages, next: next, err: err}
		g.mu.Lock()
		g.page = memo
		g.mu.Unlock()
	}
	return memo.messages, memo.next, memo.err
}

// activePage reads the threads of c's channel that live Work owns and that are
// older than the window, from c on, into b. It returns as historyPage does.
func (g *Ingress) activePage(ctx context.Context, scanID string, oldest, latest time.Time, c cursor, b *budget) (next string, done bool, err error) {
	channel := c.channel
	var threads []string
	if g.o.ActiveThreads != nil {
		all, err := g.o.ActiveThreads(ctx)
		if err != nil {
			return "", false, err
		}
		reached, _ := TSTime(c.thread)
		for _, ts := range all[channel] {
			t, ok := TSTime(ts)
			// Threads whose parent is inside the window were read with history.
			if !ok || !t.Before(oldest) || c.thread != "" && !t.After(reached) && !(c.message != "" && ts == c.thread) {
				continue
			}
			threads = append(threads, ts)
		}
	}
	sort.Slice(threads, func(i, j int) bool {
		a, _ := TSTime(threads[i])
		b, _ := TSTime(threads[j])
		return a.Before(b)
	})
	at := cursor{channel: channel, phase: phaseActive}
	for i, ts := range threads {
		if i > 0 && b.spent() {
			return at.String(), false, nil
		}
		found, err := g.thread(ctx, scanID, channel, ts, Message{}, latest, true, b)
		if hole, whole, ok := unreadable(channel, ts, err); ok {
			b.unread = append(b.unread, hole)
			if whole {
				break
			}
		} else if err != nil {
			return "", false, err
		}
		if c.message != "" && ts == c.thread {
			found = after(found, c.message)
		}
		took, err := b.take(found)
		if err != nil {
			return "", false, err
		}
		if took < len(found) {
			if took > 0 {
				at.thread, at.message = ts, messageTS(found[took-1])
			}
			return at.String(), false, nil
		}
		at.thread = ts
	}
	return g.next(ctx, scanID, c, b)
}

// messageTS is the ts of the message o observes (itemID).
func messageTS(o extension.Observation) string { return o.ID[strings.LastIndex(o.ID, "/")+1:] }

// after is what obs, a thread's messages, hold later than the message at ts.
func after(obs []extension.Observation, ts string) []extension.Observation {
	given, _ := TSTime(ts)
	return slices.DeleteFunc(obs, func(o extension.Observation) bool {
		t, _ := TSTime(messageTS(o))
		return !t.After(given)
	})
}

// channelRefusals are Slack's errors that are about the channel a read names,
// whichever of its threads was asked for. The app's scopes go by the kind of
// channel, so missing_scope is one too.
var channelRefusals = map[string]bool{"not_in_channel": true, "channel_not_found": true, "missing_scope": true, "channel_is_limited_access": true, "method_not_supported_for_channel_type": true}

// unreadable names what Slack wouldn't return when err is about the channel
// read, or the thread of it ("" for its history), and not about the token, the
// connection or Slack itself, which fail every other read too. whole says that
// nothing else of the channel can be read either.
func unreadable(channel, thread string, err error) (hole extension.UnreadItem, whole, ok bool) {
	var refused *APIError
	code := ""
	switch {
	case errors.Is(err, ErrThreadTooLong):
		code = "thread_too_long"
	case errors.As(err, &refused):
		code = refused.Code
	}
	whole = thread == "" || channelRefusals[code]
	hole = extension.UnreadItem{ID: "channel/" + channel, Code: code}
	if !whole {
		hole.ID = ThreadKey(channel, thread)
	}
	do := ", or take the channel off the entry"
	if IsDirect(channel) {
		do = "" // the entry doesn't name it
	}
	switch code {
	case "thread_too_long":
		hole.Message = fmt.Sprintf("thread %s in %s couldn't be read to its end in %d messages: go on in a new thread", thread, channel, maxThreadMessages)
	case "thread_not_found":
		hole.Message = "Slack has no thread " + thread + " in " + channel + ", so it was probably deleted: cancel any Work that still waits on it"
	case "not_in_channel":
		hole.Message = "the bot isn't in " + channel + ": invite it" + do
	case "channel_not_found":
		hole.Message = "Slack finds no channel " + channel + ", so it was deleted, or is private and the bot isn't in it: invite the bot" + do
	case "missing_scope":
		hole.Message = "the app lacks the scope to read " + channel + ": reinstall it from the manifest (open-conduit init slack prints its URL)" + do
	case "access_denied", "channel_is_limited_access", "method_not_supported_for_channel_type":
		what := channel
		if !whole {
			what = "thread " + thread + " in " + channel
		}
		hole.Message = "Slack won't let the bot read " + what + " (" + code + "): give it access" + do
	default:
		return extension.UnreadItem{}, false, false
	}
	return hole, whole, true
}

// directList is the ID an unread listing of the app's direct messages has.
const directList = "direct_messages"

// unlistable names the app's direct messages when err is Slack refusing to
// list them, and not about the token, the connection or Slack itself.
func unlistable(err error) (hole extension.UnreadItem, ok bool) {
	var refused *APIError
	if !errors.As(err, &refused) {
		return extension.UnreadItem{}, false
	}
	why, do := "", ""
	switch refused.Code {
	case "missing_scope", "invalid_types":
		// Slack documents both for a type the token's scopes don't cover, and
		// im is the only type asked for.
		why, do = "the app lacks the scope to list its direct messages (im:read)", "reinstall it from the manifest (open-conduit init slack prints its URL)"
	case "access_denied", "method_not_supported_for_channel_type":
		why, do = "Slack won't let the app list its direct messages ("+refused.Code+")", "give it access"
	default:
		return extension.UnreadItem{}, false
	}
	return extension.UnreadItem{ID: directList, Code: refused.Code, Message: why + ": " + do + ", or turn direct_messages off"}, true
}

// Unread is what the last reconcile that ended couldn't read, of what the
// entry still takes messages from.
func (g *Ingress) Unread() []extension.UnreadItem {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(g.unread), func(u extension.UnreadItem) bool {
		// Turning direct_messages off takes a restart, which forgets the list.
		return u.ID != directList && !g.Settings().Observes(strings.Split(u.ID, "/")[1])
	})
}

// thread returns a thread's observations up to latest. withParent includes
// the parent (owned threads older than the window, whose parent history did
// not list); otherwise history supplied the parent and its reply summary
// decides whether the remembered read is still current.
func (g *Ingress) thread(ctx context.Context, scanID, channel, thread string, parent Message, latest time.Time, withParent bool, b *budget) ([]extension.Observation, error) {
	key := ThreadKey(channel, thread)
	now := g.now()
	g.mu.Lock()
	m := g.threads[key]
	// A read earlier in this generation stands whatever its age: a paced
	// generation can outlast refresh_minutes.
	if !withParent && m != nil && m.latest == parent.LatestReply && m.count == parent.ReplyCount && (m.seen == scanID || now.Sub(m.readAt) < g.Settings().Refresh) {
		m.seen = scanID
		obs := m.obs
		g.mu.Unlock()
		return obs, nil
	}
	g.mu.Unlock()
	messages, err := g.readThread(ctx, scanID, channel, thread, latest, b)
	if err != nil {
		return nil, err
	}
	var out []extension.Observation
	asks, marked := false, Marks{}
	for _, msg := range messages {
		if msg.ThreadTS == "" {
			msg.ThreadTS = thread
		}
		if msg.ThreadTS != thread || (msg.TS == thread && !withParent) {
			continue
		}
		o, err := normalize(g.Settings(), channel, msg, g.origin(ctx, msg), now)
		if errors.Is(err, errSkip) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, o)
		asks = asks || g.asks(o)
		marked.add(msg, g.own(ctx))
	}
	// Oldest first, as Slack gives them: a page that ends inside the thread
	// goes on from the last one it gave (after).
	slices.SortStableFunc(out, func(a, b extension.Observation) int {
		at, _ := TSTime(messageTS(a))
		bt, _ := TSTime(messageTS(b))
		return at.Compare(bt)
	})
	if !withParent {
		g.mu.Lock()
		g.threads[key] = &threadMemo{asks: asks, marked: marked, latest: parent.LatestReply, count: parent.ReplyCount, readAt: now, seen: scanID, obs: out}
		g.mu.Unlock()
	}
	return out, nil
}

// readThread reads a thread up to latest, resuming from where this generation
// last got to. An unfinished read is an error, never a short success, and one
// Slack refused for the thread or its channel stays so for the generation.
func (g *Ingress) readThread(ctx context.Context, scanID, channel, thread string, latest time.Time, b *budget) ([]Message, error) {
	key := ThreadKey(channel, thread)
	g.mu.Lock()
	if g.readsID != scanID {
		g.readsID, g.reads = scanID, map[string]*threadRead{}
	}
	r := g.reads[key]
	if r == nil {
		r = &threadRead{}
		g.reads[key] = r
	}
	g.mu.Unlock()
	for !r.done && r.err == nil {
		page, next, err := g.c.Replies(ctx, channel, thread, "", TS(latest), r.next, g.o.PageSize)
		b.units++
		// Slack can return fewer than asked, so the bound is on messages.
		if err == nil && next != "" && (len(page) == 0 || len(r.messages)+len(page) >= maxThreadMessages) {
			err = ErrThreadTooLong
		}
		if _, _, ok := unreadable(channel, thread, err); ok {
			r.err, r.messages = err, nil
		} else if err != nil {
			return nil, err
		} else {
			r.messages = append(r.messages, page...)
			r.next, r.done = next, next == ""
		}
	}
	return r.messages, r.err
}

// asks reports whether an observation is a person's message the entry's own
// start policy asks for (Settings.asks), whatever its age. It counts threads
// for doctor, which a route's start leaves as the entry has them.
func (g *Ingress) asks(o extension.Observation) bool {
	if o.Event.Type != TypeMessageHuman {
		return false
	}
	var p MessagePayload
	return json.Unmarshal(o.Event.Data.Data, &p) == nil && g.Settings().asks(p)
}

// unclaimedThreads finds which of a page's threads (begun before the start
// point and asking for a conversation, or holding marked replies) no Work
// here owns, records the marked ones before the page is returned, and
// stages both for doctor (Unclaimed).
func (g *Ingress) unclaimedThreads(ctx context.Context, scanID, channel string, before []string, marked map[string]Marks) error {
	if g.o.Unowned == nil || len(before)+len(marked) == 0 {
		return nil
	}
	threads := append([]string{}, before...)
	for t := range marked {
		threads = append(threads, t)
	}
	unowned, err := g.o.Unowned(ctx, channel, threads)
	if err != nil {
		return err
	}
	candidates := map[string]Marks{}
	for t, marks := range marked {
		if unowned[t] {
			candidates[t] = marks
		}
	}
	var recorded map[string]ForeignReplies
	if len(candidates) > 0 && g.o.Foreign != nil {
		if recorded, err = g.o.Foreign(ctx, channel, candidates); err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stagedID != scanID {
		g.stagedID, g.staged = scanID, map[string]map[string]bool{}
	}
	u := g.staged[channel]
	if u == nil {
		u = map[string]bool{}
		g.staged[channel] = u
	}
	for _, t := range before {
		if r, ok := recorded[t]; unowned[t] && !(ok && g.Settings().keeps(r)) {
			u[t] = true
		}
	}
	return nil
}

// Unclaimed is, per channel, what the last complete reconcile found no
// Work here owns and the entry will not claim.
func (g *Ingress) Unclaimed() map[string]Unclaimed {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]Unclaimed, len(g.unclaimed))
	for ch, u := range g.unclaimed {
		out[ch] = u
	}
	return out
}

// dedupe drops exact repeats within one page (same item and version).
func dedupe(obs []extension.Observation) []extension.Observation {
	seen := map[string]bool{}
	out := []extension.Observation{}
	for _, o := range obs {
		if !seen[o.ID+"@"+o.Version] {
			seen[o.ID+"@"+o.Version] = true
			out = append(out, o)
		}
	}
	return out
}
