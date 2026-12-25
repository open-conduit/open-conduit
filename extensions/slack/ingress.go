package slack

import (
	"context"
	"encoding/json"
	"errors"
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
	// MaxScanAge restarts a generation that has not completed in time.
	MaxScanAge time.Duration
	// MaxRepeats restarts a generation whose same page keeps being
	// re-requested after a successful answer (the runtime rejected it).
	MaxRepeats int
	// PageSize is the history and replies page size (default the entry's
	// history_page_size).
	PageSize int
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
	// replies marked by a Work, with the Work IDs the markers name. It
	// records, durably, those whose markers name Work this daemon has no
	// record of, before the page they are in is returned, so the route
	// refuses to claim them, and returns the threads it recorded. An error
	// fails the page.
	Foreign func(ctx context.Context, channel string, marked map[string][]string) ([]string, error)
	// Posted reports whether an app of one of this daemon's entries posted a
	// message; nil asks only about the entry's own.
	Posted func(context.Context, Message) bool
}

// Unclaimed is what a channel's last complete reconcile found that no Work
// here owns and the entry will not claim for its start point: threads that
// began before it and hold a message the start policy asks for, other than
// those with marked replies (which Foreign records durably).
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
}

// threadRead is one thread's replies read so far in a generation.
type threadRead struct {
	messages []Message
	next     string
	done     bool
}

type threadMemo struct {
	// asks says whether the replies hold a message the start policy asks
	// for, and marked the Work IDs their markers name.
	asks   bool
	marked []string
	latest string
	count  int
	readAt time.Time
	seen   string // generation that last used it
	obs    []extension.Observation
}

// directMemo is a generation's listing of the app's direct messages.
type directMemo struct {
	scanID   string
	channels []string
}

type pageMemo struct {
	key      string
	messages []Message
	next     string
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
// names. Slack wants a push answered within three seconds.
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

// Push normalizes one verified Events API callback. It makes no coordination
// writes, and its one service call reads the author's name (learnNames). The caller must have verified the signature
// (VerifyDelivery). Retries of one callback share its event ID, and every
// message's identity is its own observed state, so a retried or overlapping
// delivery deduplicates.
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
	o, err := normalize(g.Settings(), e.Channel, m, g.origin(ctx, m), received)
	if errors.Is(err, errSkip) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Observations = []extension.Observation{o}
	g.learnNames(ctx, out.Observations, func(domain.Event, MessagePayload) bool { return true })
	return out, nil
}

// ---- reconcile ------------------------------------------------------------

const (
	phaseHistory = "h"
	phaseActive  = "a"
)

// cursor is "<channel>:h:<offset>:<slack cursor>" for a history page
// (re-read deterministically from its Slack cursor, resumed at offset) or
// "<channel>:a:<after ts>" for owned threads older than the window.
// <channel> is the ID of a watched channel or a direct message: an apply may
// change the channels while a generation runs, and the app's direct messages
// are listed afresh, so neither can shift what a cursor names.
type cursor struct {
	channel string
	phase   string
	offset  int
	slack   string
	after   string
}

func (c cursor) String() string {
	if c.phase == phaseActive {
		return c.channel + ":a:" + c.after
	}
	return c.channel + ":h:" + strconv.Itoa(c.offset) + ":" + c.slack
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
		if len(parts) != 3 || (parts[2] != "" && !tsPattern.MatchString(parts[2])) {
			return cursor{}, false
		}
		return cursor{channel: channel, phase: phaseActive, after: parts[2]}, true
	case phaseHistory:
		if len(parts) != 4 {
			return cursor{}, false
		}
		off, err := strconv.Atoi(parts[2])
		if err != nil || off < 0 || off > 1000 {
			return cursor{}, false
		}
		return cursor{channel: channel, phase: phaseHistory, offset: off, slack: parts[3]}, true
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

type budget struct {
	started time.Time
	limit   time.Duration
	units   int
	max     int
}

func (b *budget) spent() bool { return b.units >= b.max || time.Since(b.started) >= b.limit }

// Reconcile returns one bounded page of a generation. A generation reads a
// fixed window [oldest, start] of every channel (oldestFor): each page of
// top-level messages (newest first, cursor-stable) and, for each thread
// parent, the thread's replies up to start; then the threads live Work owns
// whose parent is older than the window. Unchanged threads (same reply count
// and latest reply) are taken from memory for refresh_minutes, so a quiet
// channel costs one history read per page. Slack has no snapshot token:
// Complete certifies that every listing was read to its end within this
// generation's window. Rate limits and failed reads return errors, so no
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
		g.memoID, g.answered, g.page = scanID, map[string]int{}, nil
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
	b := &budget{started: time.Now(), limit: g.o.PageBudget, max: g.o.BatchUnits}
	var snap extension.Snapshot
	var err error
	done := false
	if !g.Settings().Reaches(c.channel) {
		// The first page, or a channel no longer watched: the next one's.
		if c, done, err = g.nextChannel(ctx, scanID, c.channel, b); err != nil {
			return g.deferred(scan, scanID, err)
		}
	}
	switch {
	case done:
		snap.Complete = true
	case c.phase == phaseActive:
		snap, err = g.activePage(ctx, scanID, oldest, start, c, b)
	default:
		snap, err = g.historyPage(ctx, scanID, oldest, start, c, b)
	}
	if err != nil {
		return g.deferred(scan, scanID, err)
	}
	snap.ScanID, snap.Checkpoint = scanID, scanID
	snap.Observations = dedupe(snap.Observations)
	// History holds everyone who wrote in the window; only those whose
	// message may start Work now are worth a call.
	g.learnNames(ctx, snap.Observations, g.Settings().Starts)
	g.mu.Lock()
	if g.memoID == scanID {
		g.answered[answerKey]++
	}
	if snap.Complete {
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
// DMs read are computed once per generation (directsFor).
func (g *Ingress) nextDirect(ctx context.Context, scanID, after string, b *budget) (cursor, bool, error) {
	if !g.Settings().DirectMessages {
		return cursor{}, true, nil
	}
	g.mu.Lock()
	memo := g.directs
	g.mu.Unlock()
	var list []string
	if memo != nil && memo.scanID == scanID {
		list = memo.channels
	} else {
		var err error
		if list, err = g.directsFor(ctx, b); err != nil {
			return cursor{}, false, err
		}
		g.mu.Lock()
		g.directs = &directMemo{scanID: scanID, channels: list}
		g.mu.Unlock()
	}
	for _, ch := range list {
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
// DMs past the bound go unread and are recovered only by push.
func (g *Ingress) directsFor(ctx context.Context, b *budget) ([]string, error) {
	listed, calls, _, err := g.c.DirectMessages(ctx, g.o.DirectPages)
	b.units += calls
	if err != nil {
		return nil, err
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
			return nil, err
		}
		for ch := range active {
			add(ch)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (g *Ingress) historyPage(ctx context.Context, scanID string, oldest, latest time.Time, c cursor, b *budget) (extension.Snapshot, error) {
	channel := c.channel
	key := scanID + "|" + c.channel + "|" + c.slack
	g.mu.Lock()
	memo := g.page
	g.mu.Unlock()
	var messages []Message
	var next string
	if memo != nil && memo.key == key {
		messages, next = memo.messages, memo.next
	} else {
		var err error
		messages, next, err = g.c.History(ctx, channel, TS(oldest), TS(latest), c.slack, g.o.PageSize)
		b.units++
		if err != nil {
			return extension.Snapshot{}, err
		}
		g.mu.Lock()
		g.page = &pageMemo{key: key, messages: messages, next: next}
		g.mu.Unlock()
	}
	if c.offset > len(messages) {
		return extension.Snapshot{}, extension.ErrInvalid
	}
	var out []extension.Observation
	var before []string
	marked := map[string][]string{}
	start, bounded := time.Time{}, false
	if g.o.StartPoint != nil {
		start, bounded = g.o.StartPoint(channel)
	}
	i := c.offset
	for ; i < len(messages); i++ {
		if i > c.offset && b.spent() {
			break
		}
		m := messages[i]
		if m.ThreadTS != "" && m.ThreadTS != m.TS {
			continue // a broadcast reply: observed with its thread
		}
		asks := false
		if o, err := normalize(g.Settings(), channel, m, g.origin(ctx, m), g.now()); err == nil {
			out = append(out, o)
			asks = g.asks(o)
		} else if !errors.Is(err, errSkip) {
			return extension.Snapshot{}, err
		}
		if m.ReplyCount != 0 || m.LatestReply != "" {
			obs, err := g.thread(ctx, scanID, channel, m.TS, m, latest, false, b)
			if err != nil {
				return extension.Snapshot{}, err
			}
			out = append(out, obs...)
			g.mu.Lock()
			if memo := g.threads[ThreadKey(channel, m.TS)]; memo != nil {
				asks = asks || memo.asks
				if len(memo.marked) > 0 {
					marked[m.TS] = memo.marked
				}
			}
			g.mu.Unlock()
		}
		if began, ok := TSTime(m.TS); ok && asks && bounded && began.Before(start) {
			before = append(before, m.TS)
		}
	}
	if err := g.unclaimedThreads(ctx, scanID, channel, before, marked); err != nil {
		return extension.Snapshot{}, err
	}
	snap := extension.Snapshot{Observations: out}
	switch {
	case i < len(messages):
		snap.NextCursor = cursor{channel: c.channel, phase: phaseHistory, offset: i, slack: c.slack}.String()
	case next != "":
		snap.NextCursor = cursor{channel: c.channel, phase: phaseHistory, slack: next}.String()
	default:
		var err error
		if snap.NextCursor, snap.Complete, err = g.next(ctx, scanID, c, b); err != nil {
			return extension.Snapshot{}, err
		}
	}
	return snap, nil
}

func (g *Ingress) activePage(ctx context.Context, scanID string, oldest, latest time.Time, c cursor, b *budget) (extension.Snapshot, error) {
	channel := c.channel
	var threads []string
	if g.o.ActiveThreads != nil {
		all, err := g.o.ActiveThreads(ctx)
		if err != nil {
			return extension.Snapshot{}, err
		}
		after, _ := TSTime(c.after)
		for _, ts := range all[channel] {
			t, ok := TSTime(ts)
			// Threads whose parent is inside the window were read with history.
			if !ok || !t.Before(oldest) || (c.after != "" && !t.After(after)) {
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
	var out []extension.Observation
	done := 0
	for ; done < len(threads); done++ {
		if done > 0 && b.spent() {
			break
		}
		obs, err := g.thread(ctx, scanID, channel, threads[done], Message{}, latest, true, b)
		if err != nil {
			return extension.Snapshot{}, err
		}
		out = append(out, obs...)
	}
	snap := extension.Snapshot{Observations: out}
	if done < len(threads) {
		snap.NextCursor = cursor{channel: c.channel, phase: phaseActive, after: threads[done-1]}.String()
	} else {
		var err error
		if snap.NextCursor, snap.Complete, err = g.next(ctx, scanID, c, b); err != nil {
			return extension.Snapshot{}, err
		}
	}
	return snap, nil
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
	asks, marked := false, []string(nil)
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
		if a := markerOf(msg.Metadata); a != nil && a.Work != "" && !slices.Contains(marked, a.Work) {
			marked = append(marked, a.Work)
		}
	}
	if !withParent {
		g.mu.Lock()
		g.threads[key] = &threadMemo{asks: asks, marked: marked, latest: parent.LatestReply, count: parent.ReplyCount, readAt: now, seen: scanID, obs: out}
		g.mu.Unlock()
	}
	return out, nil
}

// readThread reads a thread up to latest, resuming from where this generation
// last got to. An unfinished read is an error, never a short success.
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
	for !r.done {
		page, next, err := g.c.Replies(ctx, channel, thread, "", TS(latest), r.next, g.o.PageSize)
		b.units++
		if err != nil {
			return nil, err
		}
		r.messages = append(r.messages, page...)
		// Slack can return fewer than asked, so the bound is on messages.
		if next != "" && (len(page) == 0 || len(r.messages) >= maxThreadMessages) {
			return nil, ErrThreadTooLong
		}
		r.next, r.done = next, next == ""
	}
	return r.messages, nil
}

// asks reports whether an observation is a person's message the start
// policy asks for (Settings.asks), whatever its age.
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
func (g *Ingress) unclaimedThreads(ctx context.Context, scanID, channel string, before []string, marked map[string][]string) error {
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
	candidates := map[string][]string{}
	for t, works := range marked {
		if unowned[t] {
			candidates[t] = works
		}
	}
	var foreign []string
	if len(candidates) > 0 && g.o.Foreign != nil {
		if foreign, err = g.o.Foreign(ctx, channel, candidates); err != nil {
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
		if unowned[t] && !slices.Contains(foreign, t) {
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
