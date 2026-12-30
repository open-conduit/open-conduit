package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// ReplySchema is the outcome data schema an execution uses to declare one
// reply to post in its conversation's thread. The projector posts it exactly
// once per execution, recovering an ambiguous post through its marker.
const ReplySchema = "slack.reply.v1"

// ReplyDeclaration is the ReplySchema payload.
type ReplyDeclaration struct {
	Text      string `json:"text"`
	Broadcast bool   `json:"broadcast,omitempty"`
}

// ErrIntentConflict means a stable intent ID was reused for different content.
var ErrIntentConflict = errors.New("slack intent reused with different content")

// Intent states. A reply is pending until a post is attempted; attempted
// (recorded before the call) until the post's answer or its marker proves it
// was published; posted once proven. failed records a definitive Slack
// refusal (the post did not happen), so it is never retried blindly.
const (
	IntentPending   = "pending"
	IntentAttempted = "attempted"
	IntentPosted    = "posted"
	IntentFailed    = "failed"
	// IntentRecovered is returned (never stored) when the marker search
	// found a post whose answer was lost.
	IntentRecovered = "recovered"
)

// ProjectorOptions configure a Projector.
type ProjectorOptions struct {
	// Wake asks for a projection pass soon, after leaving a delivery for one.
	Wake     func()
	Store    storage.Store
	Client   *Client
	Settings Settings
	Now      func() time.Time
	// Log is told of a message Slack refuses with no tool call waiting for
	// the answer; nil logs nothing.
	Log *slog.Logger
	// SearchDelay is how long after an ambiguous post the marker search
	// waits, so the thread listing reflects a reply that was created
	// (default 30s).
	SearchDelay time.Duration
	// AfterPost runs after a reply was created and before local completion
	// is recorded. Tests use it to crash at exactly that boundary.
	AfterPost func(intent string)
	// Actions lists the actions offered on a waiting conversation's Work,
	// to prompt them in its thread; nil prompts nothing.
	Actions ActionsFunc
	// Act takes a prompt's button press for the person who pressed it.
	Act ActFunc
	// Requests lists the requests reported on child Work, to show them in
	// the conversation's thread (child_requests); nil shows none.
	Requests RequestsFunc
	// Opened declares the thread of a post to the host, in the transaction that
	// records the post as made (inproc.Host.OpenedInTx). Nil declares nothing.
	Opened func(tx storage.Tx, o extension.Opened) error
	// Accept accepts an Event of the extension's sealed families: the
	// TypeThreadOpened that gives a posting Work the thread of its new
	// top-level message, in the transaction that records the post as made,
	// a reply's TypeFeedback and a refused message's TypeRefused.
	// It is derived from parent when there is one, else a root
	// (inproc.Host.AcceptDerivedInTx and AcceptInTx). nil:
	// top-level posts are refused, since their thread could not become the
	// Work's, feedback presses are not taken, and a refused message is
	// missing from the Work's history.
	Accept func(tx storage.Tx, scope, parent domain.ID, e domain.Event) error
	// Cancel cancels a conversation's Work when a person the entry's
	// progress stop lists presses a progress message's Stop button
	// (inproc.Host.CancelWork); nil takes no press.
	Cancel CancelFunc
	// Retry is what the runtime will do about a conversation's failed run
	// (inproc.Host.Retry), so one that won't be tried again soon is shown
	// as failed and, with failure_replies, told in its thread; nil tells
	// neither.
	Retry RetryFunc
	// Hold is what keeps a conversation's Work from starting
	// (inproc.Host.Hold), so Work waiting for a usage limit to lift or for
	// a runner is shown so and, with failure_replies and Pending, told in its
	// thread; nil tells neither.
	Hold HoldFunc
	// Pending is a conversation's input that no attempt has read
	// (inproc.Host.Pending), which says whether the run going on took a
	// person's message in, and whether one waits on a hold; nil
	// takes it that the run did, and tells nobody they wait.
	Pending PendingFunc
}

// Projector publishes conversation replies. A reply is not re-derivable: each
// has a stable intent ID, a durable intent record and a discoverable marker
// (Slack message metadata), so a post whose local completion was lost is
// found again by reading the thread instead of being repeated.
type Projector struct {
	o        ProjectorOptions
	settings *liveSettings
	ns       string
	// mu guards refused: what the host refused this pass when asked what
	// is offered or requested on Work, as codes the pass reports.
	mu      sync.Mutex
	refused map[string]bool
	// holds is each live Work's hold, as held last read it.
	holds map[domain.ID]heldAt
	// offNoted: progress is off, and nothing says since when it was on.
	offNoted bool
}

// hostRefused notes that the host refused to list what (actions or
// requests) for this pass, so the pass reports it instead of the thread
// silently showing nothing. A host that doesn't serve the listing at all
// (unsupported) offers nothing to show, which is no failure.
func (p *Projector) hostRefused(what string, err error) {
	if protocol.ErrorCode(err) == protocol.CodeUnsupported {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refused == nil {
		p.refused = map[string]bool{}
	}
	p.refused[what+":"+ErrorCode(err)] = true
}

// takeRefused returns and clears what the host refused since the last call.
func (p *Projector) takeRefused() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.refused))
	for c := range p.refused {
		out = append(out, c)
	}
	p.refused = nil
	sort.Strings(out)
	return out
}

// ProjectionResult reports one pass.
type ProjectionResult struct {
	Posted, Recovered, Failed int
	// Progress counts the progress message writes (a post, an update, a
	// reaction changed).
	Progress int
	Codes    []string
}

// NewProjector validates options.
func NewProjector(o ProjectorOptions) (*Projector, error) {
	if o.Store == nil || o.Client == nil || o.Settings.Namespace == "" {
		return nil, storage.ErrInvalid
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.SearchDelay <= 0 {
		o.SearchDelay = 30 * time.Second
	}
	return &Projector{o: o, settings: live(o.Settings), ns: projectionNamespace(o.Settings.Namespace)}, nil
}

// Settings returns the entry's settings as they stand: o's are those it
// registered with.
func (p *Projector) Settings() Settings { return p.settings.get() }

// Intent is one non-re-derivable reply, or with no Thread a new top-level
// message (slack.post). ID must be stable across retries and restarts (for
// example "outcome/<execution id>").
type Intent struct {
	ID              string
	Work, Execution domain.ID
	Channel, Thread string
	Text            string
	// Mrkdwn says Text is in Slack's own syntax whatever the entry's format:
	// it is posted as it is, with no markdown block.
	Mrkdwn    bool
	Broadcast bool
	// Durable keeps the text in the intent record so Converge finishes a
	// delivery whose caller is gone (tool calls); outcome intents are
	// re-derived from durable outcomes instead.
	Durable bool
	// Caller: a tool call waits for the answer, so a message that can't be
	// posted ends there and its agent, told why, decides what to do. Without
	// one nobody is told: a refusal by Slack is kept for doctor and the
	// Work's history, and a message the token lacks a scope for waits for it.
	Caller bool
	// Blocks lay the message out (a prompt's buttons); they are derived
	// again on every pass, never stored, and replace the text's layout.
	Blocks []map[string]any
	// Content is the display blocks an agent sends after the text
	// (checkBlocks): part of the intent's identity, and kept with the text
	// when Durable.
	Content []json.RawMessage
	// Cause is the Event a top-level post derives from (the posting
	// attempt's trigger), so the thread's attachment joins its chain, or a
	// progress message (the message its run began with).
	Cause domain.ID
	// Binding is the binding the writing attempt ran on (the Work's
	// latest, for a prompt), read from its stored Execution, never from a
	// caller: the message posts under that binding's identity, and a
	// post's thread attachment names it, so a reply's follow-up is checked
	// against that binding's post config.
	Binding string
	// Feedback puts the feedback buttons below the reply (issue #675).
	// It is not part of the intent's identity: the buttons are the host's
	// layout, not what the agent said.
	Feedback bool
	// Find only settles a post whose answer was lost: it is looked for by
	// its marker, and never posted if it isn't there.
	Find bool
	// Asks is the request a prompt asks, and Shown the prompt without its
	// buttons: once the request settles, the prompt is changed to Shown
	// and a line saying how it ended (issue #762). Nil for anything else.
	Asks  *promptAsks
	Shown []map[string]any
	// Replies is a prompt's without buttons (Settings.Presses): the action
	// a reply in the thread naming one of its choices answers.
	Replies *promptReplies
}

// promptAsks names the request a prompt asks: its provider and ID.
type promptAsks struct {
	Provider string `json:"provider"`
	Request  string `json:"request"`
}

type intentRecord struct {
	ID         string    `json:"id"`
	Work       domain.ID `json:"work"`
	Execution  domain.ID `json:"execution,omitempty"`
	Channel    string    `json:"channel"`
	Thread     string    `json:"thread"`
	TextDigest string    `json:"text_digest"`
	// BlocksDigest identifies the intent's Content ("" for none).
	BlocksDigest string            `json:"blocks_digest,omitempty"`
	Content      []json.RawMessage `json:"content,omitempty"`
	Broadcast    bool              `json:"broadcast,omitempty"`
	State        string            `json:"state"`
	Code         string            `json:"code,omitempty"`
	// Detail is what Slack said about a refusal (sanitized), so an agent
	// can correct the blocks it sent.
	Detail string `json:"detail,omitempty"`
	// Refused is Slack's refusal when no tool call was told of it.
	Refused     *slackRefusal `json:"refused,omitempty"`
	Attempts    int           `json:"attempts"`
	CreatedAt   time.Time     `json:"created_at"`
	AttemptedAt time.Time     `json:"attempted_at,omitempty"`
	TS          string        `json:"ts,omitempty"`
	Text        string        `json:"text,omitempty"`
	Mrkdwn      bool          `json:"mrkdwn,omitempty"`
	Cause       domain.ID     `json:"cause,omitempty"`
	Binding     string        `json:"binding,omitempty"`
	Feedback    bool          `json:"feedback,omitempty"`
	// Asks and Shown are a prompt's (Intent.Asks, Intent.Shown); Closed
	// marks a prompt changed to say how its request ended.
	Asks   *promptAsks       `json:"asks,omitempty"`
	Shown  []json.RawMessage `json:"shown,omitempty"`
	Closed bool              `json:"closed,omitempty"`
	// Replies is a prompt's answered by a reply (Intent.Replies); Answered
	// marks one a reply has answered, so later replies are not taken.
	Replies  *promptReplies `json:"replies,omitempty"`
	Answered bool           `json:"answered,omitempty"`
	// SettledAt is when the prompt was Answered or Closed: a reply written
	// before then may have meant it.
	SettledAt time.Time `json:"settled_at,omitzero"`
	// Passed marks a settled prompt no reply can have meant any more: its
	// thread has no other still open (answerReplies).
	Passed bool `json:"passed,omitempty"`
	// Erased: the words were taken out with the Work's (EraseWork), so what
	// is derived from the Work again is neither compared with them nor posted.
	Erased bool `json:"erased,omitempty"`
}

// undelivered says whether a pass has the reply to post from its record.
func (r intentRecord) undelivered() bool {
	return r.Text != "" && r.State != IntentPosted && r.State != IntentFailed
}

// asking says whether the message is a prompt posted with its request open,
// so that a pass closes it (closePrompts).
func (r intentRecord) asking() bool {
	return r.Asks != nil && !r.Closed && r.State == IntentPosted && r.TS != ""
}

// awaitsReply says whether a reply may answer the prompt, or have meant it
// before it was settled (answerReplies). A pending prompt was never posted:
// Deliver marks one attempted before posting it, and only a post Slack
// refused outright (a rate limit, a credential) goes back to pending. So
// nobody can have replied to it, and it doesn't hold the cursor, which a
// prompt held pending for good (its identity's scope missing) would otherwise
// hold forever. One whose answer was lost stays attempted, and holds it.
func (r intentRecord) awaitsReply() bool {
	if r.Replies == nil || r.State == IntentFailed || r.State == IntentPending {
		return false
	}
	// One without SettledAt was settled by a release that didn't say when.
	return !r.settled() || !r.SettledAt.IsZero() && !r.Passed
}

func (r intentRecord) settled() bool { return r.Answered || r.Closed }

// intents, uploads and requested are the records of the replies and prompts,
// the files and the request messages. put keeps the index of each.
func (p *Projector) intents() storage.Unfinished[intentRecord] {
	return storage.Unfinished[intentRecord]{Namespace: p.ns, Prefix: "intent/", Is: func(r intentRecord) bool {
		return r.undelivered() || r.asking() || r.awaitsReply()
	}}
}

func (p *Projector) uploads() storage.Unfinished[uploadRecord] {
	return storage.Unfinished[uploadRecord]{Namespace: p.ns, Prefix: "upload/", Is: uploadRecord.unfinished}
}

func (p *Projector) requested() storage.Unfinished[requestMessage] {
	return storage.Unfinished[requestMessage]{Namespace: p.ns, Prefix: "dm/", Is: requestMessage.unfinished}
}

// indexMessages indexes what was recorded before there was an index, once.
func (p *Projector) indexMessages(ctx context.Context) error {
	if err := p.intents().Build(ctx, p.o.Store, p.o.Now); err != nil {
		return err
	}
	if err := p.uploads().Build(ctx, p.o.Store, p.o.Now); err != nil {
		return err
	}
	return p.requested().Build(ctx, p.o.Store, p.o.Now)
}

func (p *Projector) get(tx storage.Tx, key string, v any) (bool, error) {
	data, err := tx.Get(p.ns, key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, v)
}

func (p *Projector) put(tx storage.Tx, key string, v any) error {
	switch v := v.(type) {
	case intentRecord:
		return p.intents().Put(tx, key, v)
	case uploadRecord:
		return p.uploads().Put(tx, key, v)
	case requestMessage:
		return p.requested().Put(tx, key, v)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Put(p.ns, key, data)
}

func (p *Projector) transact(ctx context.Context, fn func(storage.Tx) error) error {
	return p.o.Store.Transact(ctx, storage.Guard{Now: p.o.Now()}, fn)
}

// CodeIdentityScope is the failed intent code when a binding posts under its
// own identity and the token lacks CustomizeScope: nothing was posted.
const CodeIdentityScope = "identity_scope_missing"

// CodeUnwatched is the failed intent and upload code when the entry no longer
// watches the channel (Settings.Reaches): nothing more was posted there.
const CodeUnwatched = "channel_not_watched"

// ErrIdentityScope is returned for an outcome reply or prompt held pending
// because its binding's identity needs CustomizeScope, which the token lacks.
var ErrIdentityScope = errors.New("slack token lacks " + CustomizeScope)

// MarkerID is the marker form of an intent ID carried in reply metadata.
func MarkerID(intent string) string { return "i" + digest(intent)[:32] }

var markerPattern = regexp.MustCompile(`^i[0-9a-f]{32}$`)

// PostedBy is the Work that posted message ts in channel carrying a's
// marker, "" when none did. Any app in the workspace can send the same
// metadata, so the marker only finds the intent's record, whose key it
// begins; the record holds the one message the intent published.
func (p *Projector) PostedBy(ctx context.Context, a *Agent, channel, ts string) (domain.ID, error) {
	if a == nil || ts == "" || !markerPattern.MatchString(a.Intent) {
		return "", nil
	}
	var work domain.ID
	err := p.transact(ctx, func(tx storage.Tx) error {
		work = ""
		rows, err := tx.List(p.ns, "intent/"+a.Intent[1:])
		for _, row := range rows {
			var rec intentRecord
			if json.Unmarshal(row.Value, &rec) == nil && rec.State == IntentPosted && rec.Channel == channel && rec.TS == ts {
				work = rec.Work
			}
		}
		return err
	})
	return work, err
}

func intentKey(id string) string { return "intent/" + digest(id)[:40] }

// Marker returns the metadata an agent reply carries.
func Marker(work, execution domain.ID, intent string) *Metadata {
	data, _ := json.Marshal(Agent{Work: string(work), Execution: string(execution), Intent: MarkerID(intent)})
	return &Metadata{EventType: MarkerEventType, EventPayload: data}
}

// Deliver publishes an intent at most once as observed through its marker.
// It returns the durable record state: posted (or recovered), attempted or
// pending while delivery is in progress or waiting for its marker search, or
// failed after a definitive refusal.
func (p *Projector) Deliver(ctx context.Context, in Intent) (string, error) {
	state, err := p.deliver(ctx, in)
	if (err != nil || state != IntentPosted && state != IntentFailed) && p.o.Wake != nil {
		p.o.Wake() // left for a later pass, which may be asleep
	}
	return state, err
}

func (p *Projector) deliver(ctx context.Context, in Intent) (string, error) {
	// No Thread posts a new top-level message, which can't be broadcast.
	if in.ID == "" || strings.TrimSpace(in.Text) == "" || !slackIDPattern.MatchString(in.Channel) || in.Thread != "" && !tsPattern.MatchString(in.Thread) || in.Thread == "" && (in.Broadcast || in.Work == "" || p.o.Accept == nil) {
		return "", storage.ErrInvalid
	}
	key, textDigest, blocks := intentKey(in.ID), digest(in.Text), blocksDigest(in.Content)
	var rec intentRecord
	err := p.transact(ctx, func(tx storage.Tx) error {
		rec = intentRecord{}
		found, err := p.get(tx, key, &rec)
		if err != nil {
			return err
		}
		if !found {
			rec = intentRecord{ID: in.ID, Work: in.Work, Execution: in.Execution, Channel: in.Channel, Thread: in.Thread, TextDigest: textDigest,
				BlocksDigest: blocks, Broadcast: in.Broadcast, State: IntentPending, CreatedAt: p.o.Now().UTC(), Cause: in.Cause, Binding: in.Binding, Feedback: in.Feedback,
				Asks: in.Asks, Shown: raws(in.Shown), Replies: in.Replies}
			if in.Durable {
				rec.Text, rec.Mrkdwn, rec.Content = in.Text, in.Mrkdwn, in.Content
			}
			return p.put(tx, key, rec)
		}
		if rec.Erased {
			return nil
		}
		if rec.TextDigest != textDigest || rec.BlocksDigest != blocks || rec.Channel != in.Channel || rec.Thread != in.Thread || rec.Broadcast != in.Broadcast {
			return ErrIntentConflict
		}
		return nil
	})
	if errors.Is(err, ErrIntentConflict) {
		// The stored record is another call's: its state is not this one's,
		// so a caller never takes it for an answer still being confirmed.
		return "", err
	}
	if err != nil || rec.State == IntentPosted || rec.State == IntentFailed {
		return rec.State, err
	}
	if !p.Settings().Reaches(in.Channel) {
		// Ended, not held: a reply would come long after what it answers
		// if the channel were ever watched again.
		if p.o.Log != nil {
			p.o.Log.Info("slack message not posted: the entry no longer watches its channel", "namespace", p.Settings().Namespace, "channel", in.Channel, "work", in.Work)
		}
		return p.finish(ctx, key, IntentFailed, "", CodeUnwatched, false)
	}
	marker := MarkerID(in.ID)
	if rec.State == IntentAttempted {
		if p.o.Now().Sub(rec.AttemptedAt) < p.o.SearchDelay {
			return rec.State, nil
		}
		messages, err := p.since(ctx, in.Channel, in.Thread, TS(rec.CreatedAt.Add(-time.Minute)))
		if err != nil {
			return rec.State, err
		}
		if ts, ok := p.find(ctx, messages, marker, in.Text); ok {
			return p.finish(ctx, key, IntentPosted, ts, "", true)
		}
	}
	if in.Find {
		return p.finish(ctx, key, IntentPending, "", "", false)
	}
	if p.Settings().Projection.DryRun {
		return rec.State, nil
	}
	post := Post{Channel: in.Channel, ThreadTS: in.Thread, Text: in.Text, Broadcast: in.Broadcast, Blocks: raws(in.Blocks), Metadata: Marker(in.Work, in.Execution, in.ID)}
	if post.Blocks == nil {
		post.Blocks = layout(p.Settings().Projection.Format, in.Text, in.Content)
		// The record's choice, so a retried or recovered post has the
		// buttons the first attempt had.
		if fb, ok := feedbackBlock(in.Work, in.Execution, in.ID); ok && rec.Feedback && in.Thread != "" && p.o.Accept != nil {
			post.Blocks = withFeedback(p.Settings().Projection.Format, in.Text, in.Content, fb)
		}
		if ownSyntax(in) {
			post.Blocks = nil
		}
	}
	if id, ok := p.Settings().IdentityOf(rec.Binding); ok {
		// Slack posts under the app's name when the token lacks the
		// scope, so the scope is checked first: a binding with its own
		// identity is never shown as the app.
		self, err := p.o.Client.Self(ctx)
		if err != nil {
			return rec.State, err
		}
		if !self.Grants(CustomizeScope) {
			if in.Caller {
				return p.finish(ctx, key, IntentFailed, "", CodeIdentityScope, false)
			}
			// It stays pending and is posted once the scope is granted.
			return rec.State, ErrIdentityScope
		}
		post.Username, post.IconEmoji, post.IconURL = id.Username, id.IconEmoji, id.IconURL
	}
	var cur intentRecord
	claimed := false
	err = p.transact(ctx, func(tx storage.Tx) error {
		cur, claimed = intentRecord{}, false
		if _, err := p.get(tx, key, &cur); err != nil {
			return err
		}
		if cur.State != rec.State || cur.Attempts != rec.Attempts {
			return nil
		}
		claimed = true
		cur.State, cur.Attempts, cur.AttemptedAt = IntentAttempted, cur.Attempts+1, p.o.Now().UTC()
		return p.put(tx, key, cur)
	})
	if err != nil {
		return rec.State, err
	}
	if !claimed {
		// Another caller (a pass, or the tool call itself) is delivering
		// this intent, or has: that is its state, not a failure.
		return cur.State, nil
	}
	ts, err := p.o.Client.PostMessage(ctx, post)
	var limit *RateLimitError
	refused, isRefused := refusedBy(err)
	switch {
	case errors.As(err, &limit), errors.Is(err, ErrCredential):
		// Refused before Slack published anything: not ambiguous.
		if _, e := p.finish(ctx, key, IntentPending, "", "", false); e != nil {
			return IntentAttempted, e
		}
		return IntentPending, err
	case isRefused:
		// Slack refused the post; nothing was posted.
		return p.finishRefused(ctx, in, refused)
	case err != nil:
		// Ambiguous (a lost answer, or a fault of Slack's own): the marker
		// search decides after SearchDelay.
		return IntentAttempted, err
	}
	if p.o.AfterPost != nil {
		p.o.AfterPost(in.ID)
	}
	return p.finish(ctx, key, IntentPosted, ts, "", false)
}

// since lists the messages a post may have created since oldest: the
// thread's, or for a top-level post the channel's own messages.
func (p *Projector) since(ctx context.Context, channel, thread, oldest string) ([]Message, error) {
	if thread != "" {
		messages, _, err := p.o.Client.Thread(ctx, channel, thread, oldest, "")
		return messages, err
	}
	var out []Message
	cursor := ""
	for range 10 {
		page, next, err := p.o.Client.History(ctx, channel, oldest, "", cursor, 200)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if next == "" {
			break
		}
		cursor = next
	}
	return out, nil
}

// find locates a published reply: by its metadata marker, or, when Slack
// returned no metadata at all for the app's messages (a token or workspace
// that withholds it), by the app's bot user posting exactly this text.
func (p *Projector) find(ctx context.Context, messages []Message, marker, text string) (string, bool) {
	fallback := ""
	for _, m := range messages {
		if a := markerOf(m.Metadata); a != nil {
			if a.Intent == marker {
				return m.TS, true
			}
			continue
		}
		if fallback == "" && p.own(ctx, m) && m.Metadata == nil && m.Text == text {
			fallback = m.TS
		}
	}
	return fallback, fallback != ""
}

// own reports whether the entry's app posted m.
func (p *Projector) own(ctx context.Context, m Message) bool {
	return p.o.Client.posted(ctx, p.Settings().BotUser, m)
}

// finishRefused ends in, whose post Slack refused, keeping what Slack said:
// for the tool call waiting on it or, with none, for doctor and the Work's
// history.
func (p *Projector) finishRefused(ctx context.Context, in Intent, refused *APIError) (string, error) {
	key, r := intentKey(in.ID), p.refusalOf(refusedAs(in.ID), refused)
	end := func(tx storage.Tx) error {
		var cur intentRecord
		if _, err := p.get(tx, key, &cur); err != nil {
			return err
		}
		cur.State, cur.TS, cur.Code, cur.Detail = IntentFailed, "", r.Code, r.Detail
		if !in.Caller {
			cur.Refused = &r
			if err := p.tellRefused(tx, r, cur.ID, cur.Work, cur.Execution, cur.Cause, cur.Channel, cur.Thread); err != nil {
				return err
			}
		}
		return p.put(tx, key, cur)
	}
	var err error
	if in.Caller {
		err = p.transact(ctx, end)
	} else {
		err = p.recordRefusal(ctx, r, in.Work, end)
	}
	if err != nil {
		return IntentAttempted, err
	}
	return IntentFailed, nil
}

func (p *Projector) finish(ctx context.Context, key, state, ts, code string, recovered bool) (string, error) {
	err := p.transact(ctx, func(tx storage.Tx) error {
		var cur intentRecord
		if _, err := p.get(tx, key, &cur); err != nil {
			return err
		}
		cur.State, cur.TS, cur.Code, cur.Detail = state, ts, code, ""
		if state == IntentPosted && cur.Thread == "" {
			// A top-level post is made: its thread becomes the posting
			// Work's in the same transaction, however it was confirmed.
			if err := p.opened(tx, cur); err != nil {
				return err
			}
		}
		return p.put(tx, key, cur)
	})
	if err != nil {
		return IntentAttempted, err
	}
	if recovered {
		return IntentRecovered, nil
	}
	return state, nil
}

// opened accepts TypeThreadOpened for the Work that made post rec. Its
// delivery is the thread's, so it is accepted once however many passes
// confirm the post. A chain over its causal bounds is recorded by the host
// and does not undo the post.
func (p *Projector) opened(tx storage.Tx, rec intentRecord) error {
	if p.o.Accept == nil || rec.Work == "" || rec.TS == "" {
		return storage.ErrInvalid
	}
	data, err := json.Marshal(ThreadOpened{Namespace: p.Settings().Namespace, Team: p.Settings().Team, Channel: rec.Channel, TS: rec.TS, Binding: rec.Binding})
	if err != nil {
		return err
	}
	thread := ThreadKey(rec.Channel, rec.TS)
	at := p.o.Now().UTC()
	if p.o.Opened != nil {
		s := p.Settings()
		if err := p.o.Opened(tx, extension.Opened{ID: rec.ID, WorkID: rec.Work, ExecutionID: rec.Execution, ScopeID: domain.ID(s.Scope),
			Keys:    []domain.CorrelationKey{{Source: s.Namespace, ExternalID: thread}},
			Display: &domain.WorkDisplay{Title: extension.Clip(rec.Text, extension.MaxDisplayTitle), Ref: "Slack thread", Links: threadLinks(s.Team, rec.Channel, rec.TS, rec.TS)}}); err != nil {
			return err
		}
	}
	e := domain.Event{Type: TypeThreadOpened, Source: p.Settings().Namespace, DeliveryID: "thread/" + digest(p.Settings().Namespace, thread)[:32],
		WorkID: rec.Work, OccurredAt: at, ReceivedAt: at, Data: domain.Payload{Schema: SchemaThreadOpened, Data: data}}
	err = p.o.Accept(tx, domain.ID(p.Settings().Scope), rec.Cause, e)
	if errors.Is(err, inproc.ErrCausalLimit) {
		return nil
	}
	return err
}

// IntentState is an intent's durable record: its state, the thread it is
// for, the posted message's ts, a refusal's code and what Slack said about
// it.
type IntentState struct {
	State, Channel, Thread, TS, Code, Detail string
}

// Lookup reads an intent's durable record (State is "" when unknown).
func (p *Projector) Lookup(ctx context.Context, id string) (IntentState, error) {
	var rec intentRecord
	err := p.transact(ctx, func(tx storage.Tx) error {
		rec = intentRecord{}
		_, e := p.get(tx, intentKey(id), &rec)
		return e
	})
	return IntentState{State: rec.State, Channel: rec.Channel, Thread: rec.Thread, TS: rec.TS, Code: rec.Code, Detail: rec.Detail}, err
}

func replyDeclaration(x domain.Execution) (ReplyDeclaration, bool) {
	var d ReplyDeclaration
	if x.Outcome == nil || x.Outcome.Data.Schema != ReplySchema || json.Unmarshal(x.Outcome.Data.Data, &d) != nil || strings.TrimSpace(d.Text) == "" {
		return d, false
	}
	return d, true
}

// MovedNotice is posted once in the thread of a conversation that ended
// because its entry moved to another scope.
const MovedNotice = "I've had to stop here: this Slack workspace moved to another project in Open Conduit, and my work can't move with it. " +
	"I won't see replies in this thread. To carry on, start a new one."

// worksCursor keys the projector's change cursor: the since of its next
// read of Work for outcome replies (storage.LiveOrChanged).
const worksCursor = "works/cursor"

type changeCursor struct {
	Since time.Time `json:"since"`
}

// outcomePass is what outcomeIntents read: the Work, and the cursor it read
// them from.
type outcomePass struct {
	works []domain.Work
	since time.Time
}

// outcomeIntents re-derives replies declared by durable outcomes, from the
// Work of the scope that is live or changed since the change cursor, not
// every Work ever made: a finished Work's replies are derived until they
// are delivered, and the cursor passes it then (saveWorksCursor). Work the
// entry left behind when it moved to this scope is read with it, and its
// thread is told (MovedNotice).
func (p *Projector) outcomeIntents(ctx context.Context) ([]Intent, outcomePass, error) {
	var out []Intent
	var read outcomePass
	err := p.transact(ctx, func(tx storage.Tx) error {
		out, read = nil, outcomePass{}
		var cur changeCursor
		if _, err := p.get(tx, worksCursor, &cur); err != nil {
			return err
		}
		works, err := storage.LiveOrChanged(tx, storage.WorkQuery{ScopeID: domain.ID(p.Settings().Scope)}, cur.Since)
		if err != nil {
			return err
		}
		ended, err := storage.EndedByMove(tx, p.Settings().Namespace, cur.Since)
		if err != nil {
			return err
		}
		moved := map[domain.ID]bool{}
		for _, w := range ended {
			moved[w.ID] = true
			if string(w.ScopeID) != p.Settings().Scope {
				works = append(works, w)
			}
		}
		read = outcomePass{works: works, since: cur.Since}
		for _, w := range works {
			if string(w.ScopeID) != p.Settings().Scope && !moved[w.ID] {
				continue
			}
			channel, thread, ok := p.Thread(w)
			if !ok {
				continue
			}
			xs, err := tx.ListExecutions(w.ID)
			if err != nil {
				return err
			}
			sort.Slice(xs, func(i, j int) bool { return xs[i].Attempt < xs[j].Attempt })
			if moved[w.ID] {
				in := Intent{ID: "moved/" + string(w.ID), Work: w.ID, Channel: channel, Thread: thread, Text: MovedNotice}
				if len(xs) > 0 {
					in.Binding = xs[len(xs)-1].ExecutorBinding
				}
				out = append(out, in)
			}
			for _, x := range xs {
				if d, ok := replyDeclaration(x); ok {
					id := "outcome/" + string(x.ID)
					var rec intentRecord
					if _, err := p.get(tx, intentKey(id), &rec); err != nil {
						return err
					}
					if rec.State == IntentPosted || rec.State == IntentFailed {
						continue
					}
					channel, thread, _, err := p.threadFor(tx, w, x)
					if err != nil {
						return err
					}
					out = append(out, Intent{ID: id, Work: w.ID, Execution: x.ID, Channel: channel, Thread: thread, Text: d.Text, Broadcast: d.Broadcast, Binding: x.ExecutorBinding,
						Feedback: p.Settings().AsksFeedback(x.ExecutorBinding)})
				}
			}
		}
		return nil
	})
	return out, read, err
}

// saveWorksCursor moves the change cursor past the finished Work whose
// outcome replies the pass settled and whose messages it recorded for
// progress (storage.NextChangeCursor).
func (p *Projector) saveWorksCursor(ctx context.Context, read outcomePass, unsettled map[domain.ID]bool) error {
	next := storage.NextChangeCursor(read.since, time.Time{}, read.works, func(w domain.Work) bool { return unsettled[w.ID] })
	if next.Equal(read.since) {
		return nil
	}
	return p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, worksCursor, changeCursor{Since: next}) })
}

// Converge runs one bounded pass: outcome replies, replies for failed runs
// (failure_replies), unfinished durable
// (tool) intents, uploads whose share's answer was lost, request
// messages (request_messages), closing settled prompts and, for an entry
// without buttons, the replies that answer its prompts. Rate limits and credential failures stop the pass; other
// per-item failures are reported as safe codes and retried next pass, as
// is a host's refusal to list a Work's actions or requests.
func (p *Projector) Converge(ctx context.Context, limit int) (ProjectionResult, error) {
	p.takeRefused()
	res, err := p.converge(ctx, limit)
	res.Codes = append(res.Codes, p.takeRefused()...)
	return res, err
}

func (p *Projector) converge(ctx context.Context, limit int) (ProjectionResult, error) {
	var res ProjectionResult
	if p.Settings().Projection.Disabled {
		return res, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if err := p.indexMessages(ctx); err != nil {
		return res, err
	}
	intents, read, err := p.outcomeIntents(ctx)
	if err != nil {
		return res, err
	}
	// unsettled is the Work whose replies this pass left to a later one;
	// the change cursor stays before it.
	unsettled := map[domain.ID]bool{}
	prompts, err := p.promptIntents(ctx)
	if err != nil {
		return res, err
	}
	children, err := p.childPrompts(ctx)
	if err != nil {
		return res, err
	}
	// What a prompt asks stays open, so one for a channel no longer watched is
	// left out, not ended: it is asked if the channel comes back.
	intents = append(intents, slices.DeleteFunc(append(prompts, children...), func(in Intent) bool { return !p.Settings().Reaches(in.Channel) })...)
	failures, err := p.failureIntents(ctx, read.works)
	if err != nil {
		return res, err
	}
	intents = append(intents, failures...)
	var durable []Intent
	if err := p.transact(ctx, func(tx storage.Tx) error {
		durable = nil
		rows, err := p.intents().List(tx)
		for _, row := range rows {
			if rec := row.Record; rec.undelivered() {
				durable = append(durable, Intent{ID: rec.ID, Work: rec.Work, Execution: rec.Execution, Channel: rec.Channel, Thread: rec.Thread, Text: rec.Text, Mrkdwn: rec.Mrkdwn, Content: rec.Content, Broadcast: rec.Broadcast, Durable: true, Cause: rec.Cause, Binding: rec.Binding, Feedback: rec.Feedback})
			}
		}
		return err
	}); err != nil {
		return res, err
	}
	done := 0
	for _, in := range append(intents, durable...) {
		if done >= limit {
			unsettled[in.Work] = true
			continue
		}
		st, err := p.Lookup(ctx, in.ID)
		if err != nil {
			return res, err
		}
		if st.State == IntentPosted || st.State == IntentFailed {
			continue
		}
		if st.State != "" {
			// Begun for one thread, it is finished there, whichever the
			// Work acts in by now.
			in.Channel, in.Thread = st.Channel, st.Thread
		}
		done++
		state, err := p.Deliver(ctx, in)
		var rate *RateLimitError
		switch {
		case errors.As(err, &rate):
			res.Codes = append(res.Codes, "reply:rate_limited")
			return res, err
		case errors.Is(err, ErrCredential):
			res.Codes = append(res.Codes, "reply:credential")
			return res, err
		case err != nil:
			unsettled[in.Work] = true
			res.Codes = append(res.Codes, "reply:"+ErrorCode(err))
		case state != IntentRecovered && state != IntentPosted && state != IntentFailed:
			unsettled[in.Work] = true // attempted: its search is not due yet
		case state == IntentRecovered:
			res.Recovered++
		case state == IntentPosted:
			res.Posted++
		case state == IntentFailed:
			res.Failed++ // Slack refused it: finishRefused keeps why
		}
	}
	runs, left, progressErr := p.progressRuns(ctx, read.works)
	for _, id := range left {
		unsettled[id] = true
	}
	if !p.Settings().Projection.DryRun && progressErr == nil {
		if err := p.saveWorksCursor(ctx, read, unsettled); err != nil {
			return res, err
		}
	}
	if done < limit {
		if _, err := p.convergeUploads(ctx, limit-done, &res); err != nil {
			return res, err
		}
	}
	if done < limit {
		n, codes, err := p.requestMessages(ctx, limit-done)
		done += n
		res.Posted += n
		res.Codes = append(res.Codes, codes...)
		if err != nil {
			var rate *RateLimitError
			if errors.As(err, &rate) || errors.Is(err, ErrCredential) {
				return res, err
			}
		}
	}
	if done < limit {
		n, codes, err := p.closePrompts(ctx, limit-done)
		done += n
		res.Posted += n
		res.Codes = append(res.Codes, codes...)
		if err != nil {
			return res, err
		}
	}
	if done < limit {
		n, codes, err := p.answerReplies(ctx, limit-done)
		done += n
		res.Codes = append(res.Codes, codes...)
		if err != nil {
			return res, err
		}
	}
	if progressErr != nil {
		return res, progressErr
	}
	n, codes, err := p.syncProgress(ctx, runs, limit)
	res.Progress = n
	res.Codes = append(res.Codes, codes...)
	return res, err
}

// Quiet says whether the projector has nothing to do until Work changes: no
// live Work in a thread or under another Work (its prompts and progress move
// without a change to it), and no reply or upload unfinished.
func (p *Projector) Quiet(ctx context.Context) (bool, error) {
	if p.Settings().Projection.Disabled {
		return true, nil
	}
	quiet := false
	err := p.transact(ctx, func(tx storage.Tx) error {
		quiet = false
		live, err := tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(p.Settings().Scope), States: storage.LiveWorkStates})
		if err != nil {
			return err
		}
		for _, w := range live {
			if _, _, ok := p.Thread(w); ok || w.ParentID != "" {
				return nil
			}
		}
		messages, err := p.intents().List(tx)
		if err != nil || slices.ContainsFunc(messages, func(m storage.UnfinishedRecord[intentRecord]) bool { return m.Record.undelivered() }) {
			return err
		}
		files, err := p.uploads().List(tx)
		quiet = len(files) == 0
		return err
	})
	return quiet, err
}

// ErrorCode is a safe diagnostic code for an extension error.
func ErrorCode(err error) string {
	var s *StatusError
	var a *APIError
	var r *RateLimitError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &r):
		return "rate_limited"
	case errors.Is(err, ErrCredential):
		return "credential"
	case errors.As(err, &a):
		return "slack_" + a.Code
	case errors.As(err, &s):
		return fmt.Sprintf("http_%d", s.Status)
	case errors.Is(err, ErrIntentConflict):
		return "intent_conflict"
	case errors.Is(err, ErrIdentityScope):
		return CodeIdentityScope
	case errors.Is(err, ErrThreadTooLong):
		return "thread_too_long"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case protocol.ErrorCode(err) != "":
		// The host's refusal over the protocol (undeclared: a method the
		// package's manifest doesn't enable).
		return protocol.ErrorCode(err)
	}
	return unknownFailure
}

// unknownFailure is ErrorCode's code for an error it doesn't know.
const unknownFailure = "failed"
