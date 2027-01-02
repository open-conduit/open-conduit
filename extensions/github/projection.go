package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// ErrIntentConflict means a stable intent ID was reused for different content.
var ErrIntentConflict = errors.New("github intent reused with different content")

// ProjectorOptions configure a Projector.
type ProjectorOptions struct {
	// Wake asks for a projection pass soon, after leaving a delivery for one.
	Wake     func()
	Store    storage.Store
	Client   *Client
	Settings Settings
	Now      func() time.Time
	// Writers supplies the client of the binding's own `github` connection
	// an intent names as its writer (a reviewer's App), in Scope. Nil
	// refuses every intent that names one.
	Writers *Writers
	Scope   domain.ID
	// SearchDelay is how long after an ambiguous post the marker search waits,
	// so GitHub's listing reflects a comment that was created (default 30s).
	SearchDelay time.Duration
	// Act invokes an action for the author of a human comment that asks
	// for one ("/answer approve"), as the caller github:<login>
	// (inproc.Host.Act). Nil leaves such comments as ordinary comments.
	Act func(ctx context.Context, r extension.ActRequest) (extension.ActResult, error)
	// Retry and Hold say whether a Work whose run failed has stopped for
	// good (settleFailures). Nil says nothing of a failed run.
	Retry RetryFunc
	Hold  HoldFunc
	// Opened declares the issues agents open to the host.
	Opened Opener
	// AfterPost runs after a comment was created and before local completion
	// is recorded. Tests use it to crash at exactly that boundary.
	AfterPost func(intent string)
	// grant is set for a repository only a binding grants, which no entry
	// registers: there is only what agents post there to finish
	// (finishGrant), kept apart from any entry's.
	grant *grant
	// live, when set, is what the projector reads its settings from in place
	// of Settings: its entry's, which an apply changes.
	live *liveSettings
}

// Projector converges tracker projections from durable Work state. Labels are
// level-triggered (re-read and re-applied, no marker needed). Comments are
// not re-derivable: each has a stable intent ID, a durable intent record and
// a discoverable marker, so a post whose local completion was lost is found
// again instead of repeated. Comment reactions acknowledge routed human input.
type Projector struct {
	o  ProjectorOptions // but its Settings, which are s
	s  *liveSettings
	ns string
	// unheld is the revision of each Work at which the host last said nothing
	// of it is to be told (mayBeOver). One pass runs at a time.
	unheld map[domain.ID]domain.Revision
}

// ProjectionResult reports one pass.
type ProjectionResult struct {
	Labeled, Posted, Recovered, Reacted int
	Codes                               []string
}

// fail records a write that failed as stage:code, and returns err when the
// pass must stop, since no other write would get further.
func (r *ProjectionResult) fail(stage string, err error) error {
	var limitErr *RateLimitError
	if errors.As(err, &limitErr) {
		r.Codes = append(r.Codes, stage+":rate_limited")
		return err
	}
	if errors.Is(err, ErrCredential) {
		r.Codes = append(r.Codes, stage+":credential")
		return err
	}
	r.Codes = append(r.Codes, stage+":"+errorCode(err))
	return nil
}

// NewProjector validates options.
func NewProjector(o ProjectorOptions) (*Projector, error) {
	if o.Store == nil || o.Client == nil || o.Settings.Namespace == "" && o.grant == nil {
		return nil, storage.ErrInvalid
	}
	of := digest(o.Settings.Namespace)
	if o.grant != nil {
		of = o.grant.digest()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.SearchDelay <= 0 {
		o.SearchDelay = 30 * time.Second
	}
	s := o.live
	if s == nil {
		s = live(o.Settings)
	}
	o.Settings = Settings{} // so nothing reads what an apply has changed
	return &Projector{o: o, s: s, ns: projectionNamespace(of)}, nil
}

type labelState struct {
	Work       domain.ID `json:"work"`
	Applied    string    `json:"applied"`
	VerifiedAt time.Time `json:"verified_at"`
	// Closed is the issue's state when the labels were last applied.
	Closed bool `json:"closed,omitempty"`
}

type intentRecord struct {
	ID          string    `json:"id"`
	Work        domain.ID `json:"work"`
	Repo        string    `json:"repo"`
	Number      int       `json:"number"`
	BodyDigest  string    `json:"body_digest"`
	State       string    `json:"state"`
	Attempts    int       `json:"attempts"`
	CreatedAt   time.Time `json:"created_at"`
	AttemptedAt time.Time `json:"attempted_at,omitempty"`
	CommentID   int64     `json:"comment_id,omitempty"`
	URL         string    `json:"url,omitempty"`
	// Durable intents (agent tool calls) keep their body, so a pass can
	// finish an ambiguous delivery after the call returned. So does a
	// derived one refused for lack of access, for a later pass to try again
	// whether or not it still reads the Work.
	Body    string  `json:"body,omitempty"`
	ReplyTo int64   `json:"reply_to,omitempty"`
	Review  *Review `json:"review,omitempty"`
	// Derived is the intent's (Intent.Derived).
	Derived bool `json:"derived,omitempty"`
	// Stopped is the intent's (Intent.Stopped), and Waiting (Intent.Waiting).
	Stopped domain.ID `json:"stopped,omitempty"`
	Waiting bool      `json:"waiting,omitempty"`
	// Writer is the connection the write goes out as, when it isn't the
	// entry's own.
	Writer string `json:"writer,omitempty"`
	// Agent is the intent's (Intent.Agent), kept because the Work may be
	// another executor's by the time a pass finishes the delivery.
	Agent bool `json:"agent,omitempty"`
	// Erased: the words were taken out with the Work's (EraseWork), so what
	// is derived from the Work again is neither compared with them nor posted.
	Erased bool `json:"erased,omitempty"`
}

const (
	intentPending   = "pending"
	intentAttempted = "attempted"
	intentPosted    = "posted"
	// intentRefused is a comment GitHub refused that every pass derives
	// again (an outcome's), kept so a pass doesn't try it again at once. A
	// record with a body is due again after retryAfter: GitHub refused the
	// connection, not the comment. Any other refused intent is forgotten.
	intentRefused = "refused"
	// intentOvertaken is what Deliver answers for one it forgot because it
	// was no longer true (Intent.Stopped, Intent.Waiting). No record holds it.
	intentOvertaken = "overtaken"
)

// retryAfter is how long a comment refused for lack of access waits after
// its nth attempt: a minute, doubling up to a day.
func retryAfter(attempts int) time.Duration {
	d := time.Minute
	for ; attempts > 1 && d < 24*time.Hour; attempts-- {
		d *= 2
	}
	return min(d, 24*time.Hour)
}

// due is when a pass may next try the record: the zero time for one it may
// try now, and ok false for one that is finished or that no pass finishes
// from its record.
func (r intentRecord) due() (at time.Time, ok bool) {
	if r.State == intentPosted || r.Body == "" && r.Review == nil {
		return time.Time{}, false
	}
	if r.State == intentRefused {
		at = r.AttemptedAt.Add(retryAfter(r.Attempts))
	}
	return at, true
}

// Intent is one non-re-derivable comment. ID must be stable across retries
// and restarts (for example "outcome/<execution id>").
type Intent struct {
	ID     string
	Work   domain.ID
	Number int
	Body   string
	// ReplyTo replies in the inline review thread of that comment on PR
	// Number instead of posting to the conversation.
	ReplyTo int64
	// Review submits a review on PR Number instead: Body is its summary
	// (which may be empty for an approval) and the record's ID is the
	// review's.
	Review *Review
	// Durable keeps the body in the intent record so Converge finishes a
	// delivery whose caller is gone (tool calls); outcome intents are
	// re-derived from durable outcomes instead.
	Durable bool
	// Derived marks an intent with no caller to correct it (an outcome's
	// comment, the finished notice): a refusal is recorded, and tried again
	// later unless it was of the content, rather than forgotten.
	Derived bool
	// Stopped is the failed attempt an intent says its Work stopped at. It
	// is forgotten, unposted, once the Work has started again.
	Stopped domain.ID
	// Waiting marks an intent that says what its Work waits for. It is
	// forgotten, unposted, once the Work no longer does.
	Waiting bool
	// Writer names the binding's own `github` connection to post as
	// (ProjectorOptions.Writers resolves it); empty posts as the entry's
	// connection.
	Writer string
	// Agent says the words are an agent's (isAgent), for the signature.
	// Others, such as the daemon's own notices, are signed without it.
	Agent bool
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

// intents are the records of comments and reviews, and issues those of the
// issues agents open. put and forget keep the index of both.
func (p *Projector) intents() storage.Unfinished[intentRecord] {
	return storage.Unfinished[intentRecord]{Namespace: p.ns, Prefix: "intent/", Is: func(r intentRecord) bool {
		_, ok := r.due()
		return ok
	}}
}

func (p *Projector) issues() storage.Unfinished[issueRecord] {
	return storage.Unfinished[issueRecord]{Namespace: p.ns, Prefix: "issue-intent/", Is: issueRecord.unfinished}
}

// indexPosts indexes the posts recorded before there was an index, once.
func (p *Projector) indexPosts(ctx context.Context) error {
	if err := p.intents().Build(ctx, p.o.Store, p.o.Now); err != nil {
		return err
	}
	return p.issues().Build(ctx, p.o.Store, p.o.Now)
}

func (p *Projector) put(tx storage.Tx, key string, v any) error {
	switch v := v.(type) {
	case intentRecord:
		return p.intents().Put(tx, key, v)
	case issueRecord:
		return p.issues().Put(tx, key, v)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Put(p.ns, key, data)
}

// forget drops the record of a post, or of an issue, that wasn't made.
func (p *Projector) forget(tx storage.Tx, key string) error { return p.intents().Delete(tx, key) }

// record keeps a new post's record. In a repository only a binding grants,
// the grant is kept with it: no entry leads a later pass to the post, and
// the execution whose binding did may be gone by then.
func (p *Projector) record(tx storage.Tx, key string, v any) error {
	if err := p.put(tx, key, v); err != nil || p.o.grant == nil {
		return err
	}
	return p.o.grant.keep(tx, key)
}

func (p *Projector) transact(ctx context.Context, fn func(storage.Tx) error) error {
	return p.o.Store.Transact(ctx, storage.Guard{Now: p.o.Now()}, fn)
}

// What an intent's ID begins with when its words are the Work's own.
const (
	callPrefix    = "call/"
	outcomePrefix = "outcome/"
)

func markerID(intent string) string { return "i" + digest(intent)[:32] }

var markerPattern = regexp.MustCompile(`^i[0-9a-f]{32}$`)

// PostedBy is the Work that posted comment or review id carrying a's marker,
// "" when none did. Anyone can copy a marker into a comment of their own, so
// the marker only finds the intent's record, whose key it begins; the record
// holds the ID of the one comment the intent published.
func (p *Projector) PostedBy(ctx context.Context, a *Agent, id int64) (domain.ID, error) {
	rec, _, err := p.posted(ctx, a, id)
	return rec.Work, err
}

// posted is the record PostedBy goes by, false when there is none.
func (p *Projector) posted(ctx context.Context, a *Agent, id int64) (found intentRecord, ok bool, err error) {
	if a == nil || id == 0 || !markerPattern.MatchString(a.Intent) {
		return intentRecord{}, false, nil
	}
	err = p.transact(ctx, func(tx storage.Tx) error {
		found, ok = intentRecord{}, false
		rows, err := tx.List(p.ns, "intent/"+a.Intent[1:])
		for _, row := range rows {
			var rec intentRecord
			if json.Unmarshal(row.Value, &rec) == nil && rec.State == intentPosted && rec.CommentID == id {
				found, ok = rec, true
			}
		}
		return err
	})
	return found, ok, err
}

// byAgent reports whether the words posted are the Work's own, from a call
// (intentID) or its outcome, rather than a notice about it.
func (r intentRecord) byAgent() bool {
	return strings.HasPrefix(r.ID, callPrefix) || strings.HasPrefix(r.ID, outcomePrefix)
}

// Review is a pull request review an intent submits: its event (APPROVE,
// REQUEST_CHANGES or COMMENT) and any inline comments, which GitHub
// publishes with the review as one.
type Review struct {
	Event    string         `json:"event"`
	Comments []ReviewInline `json:"comments,omitempty"`
}

// ReviewInline is one inline comment of a review, on a line of the diff.
type ReviewInline struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side,omitempty"`
	Body string `json:"body"`
}

// intentDigest identifies what an intent publishes, so a retry that changes
// it is a conflict rather than a second post.
func intentDigest(in Intent) string {
	if in.Review == nil {
		return digest(in.Body)
	}
	spec, _ := json.Marshal(in.Review)
	return digest(in.Body + "\x00" + string(spec))
}

// refused reports a write GitHub definitely turned down: it answered with a
// client error, so nothing was published and no marker search can find one.
func refused(err error) bool {
	var s *StatusError
	if !errors.As(err, &s) || unsent(err) {
		return false
	}
	return s.Status >= 400 && s.Status < 500 && s.Status != http.StatusRequestTimeout
}

// refusedContent reports a refusal of what was written, which the same write
// would always meet. Any other refusal is of the connection (no permission,
// or an item it can't see), which someone can put right.
func refusedContent(err error) bool {
	return IsStatus(err, http.StatusBadRequest) || IsStatus(err, http.StatusRequestEntityTooLarge) || IsStatus(err, http.StatusUnprocessableEntity)
}

// unsent reports a write GitHub did not perform for a reason that passes: a
// rate limit or a credential. It may be made later without a marker search.
// A failure that is neither refused nor unsent is ambiguous.
func unsent(err error) bool {
	var limit *RateLimitError
	return errors.As(err, &limit) || errors.Is(err, ErrCredential) || IsStatus(err, http.StatusUnauthorized)
}

// settle records what a failed write left of its intent, whose record edit
// changes to a state: a refusal is forgotten, or kept as refused when it is
// derived again on every pass, an unsent write is pending again, and an
// ambiguous one stays attempted. It returns that state ("" when forgotten).
// The caller's end must not leave a definite answer looking ambiguous.
func (p *Projector) settle(ctx context.Context, key string, derived bool, err error, edit func(tx storage.Tx, state string) error) (string, error) {
	state := intentPending
	switch {
	case refused(err) && derived:
		state = intentRefused
	case refused(err):
		state = ""
	case !unsent(err):
		// The marker search decides after SearchDelay.
		return intentAttempted, err
	}
	if e := p.transact(context.WithoutCancel(ctx), func(tx storage.Tx) error {
		if state == "" {
			return p.forget(tx, key)
		}
		return edit(tx, state)
	}); e != nil {
		return intentAttempted, e
	}
	return state, err
}

// Deliver publishes an intent at most once as observed through its marker.
// It returns the durable record state ("posted", or "attempted"/"pending"
// when delivery is still in progress, here or by another caller such as a
// pass, or waiting for its marker search). An error with "" or "refused"
// means GitHub turned the intent down: a forgotten one can be delivered
// again, and Converge tries a refused one again when it is due.
func (p *Projector) Deliver(ctx context.Context, in Intent) (string, error) {
	state, err := p.deliver(ctx, in)
	if (state == intentPending || state == intentAttempted) && p.o.Wake != nil {
		p.o.Wake() // left for a later pass, which may be asleep
	}
	return state, err
}

func (p *Projector) deliver(ctx context.Context, in Intent) (string, error) {
	if in.ID == "" || in.Number <= 0 || (strings.TrimSpace(in.Body) == "" && in.Review == nil) {
		return "", storage.ErrInvalid
	}
	repo, key, bodyDigest := p.s.get().Repo, "intent/"+digest(in.ID)[:40], intentDigest(in)
	var rec intentRecord
	err := p.transact(ctx, func(tx storage.Tx) error {
		rec = intentRecord{}
		found, err := p.get(tx, key, &rec)
		if err != nil {
			return err
		}
		if !found {
			rec = intentRecord{ID: in.ID, Work: in.Work, Repo: repo, Number: in.Number, BodyDigest: bodyDigest, State: intentPending, CreatedAt: p.o.Now().UTC(), ReplyTo: in.ReplyTo, Derived: in.Derived, Stopped: in.Stopped, Waiting: in.Waiting, Writer: in.Writer, Agent: in.Agent}
			if in.Durable {
				rec.Body, rec.Review = in.Body, in.Review
			}
			if p.s.get().Projection.DryRun {
				return nil // a record would have a pass post it once the dry run is over
			}
			return p.record(tx, key, rec)
		}
		if rec.Erased {
			return nil
		}
		if rec.BodyDigest != bodyDigest || rec.Number != in.Number || rec.Repo != repo || rec.ReplyTo != in.ReplyTo || rec.Writer != in.Writer {
			return ErrIntentConflict
		}
		return nil
	})
	if err != nil || rec.State == intentPosted {
		return rec.State, err
	}
	if rec.State == intentRefused {
		if at, ok := rec.due(); !ok || p.o.Now().Before(at) {
			return rec.State, nil
		}
	}
	marker := markerID(in.ID)
	if rec.State == intentAttempted {
		if p.o.Now().Sub(rec.AttemptedAt) < p.o.SearchDelay {
			return rec.State, nil
		}
		var comments []rawComment
		var err error
		if in.Review != nil {
			comments, err = p.o.Client.Reviews(ctx, repo, in.Number)
		} else if in.ReplyTo != 0 {
			comments, err = p.o.Client.PullComments(ctx, repo, in.Number)
		} else {
			comments, err = p.o.Client.IssueComments(ctx, repo, in.Number, rec.CreatedAt.Add(-time.Minute))
		}
		if err != nil {
			return rec.State, err
		}
		for _, c := range comments {
			if hasIntent(c.Body, marker) {
				return p.complete(ctx, key, c.ID, c.HTMLURL, true)
			}
		}
	}
	if p.s.get().Projection.DryRun {
		return rec.State, nil
	}
	if gone, err := p.overtaken(ctx, in); err != nil {
		return rec.State, err
	} else if gone {
		return intentOvertaken, p.transact(ctx, func(tx storage.Tx) error { return p.forget(tx, key) })
	}
	writer := p.o.Client
	if in.Writer != "" {
		if writer, err = p.o.Writers.Client(p.o.Scope, in.Writer, p.o.Client); err != nil {
			return rec.State, ErrWriter
		}
	}
	var cur intentRecord
	claimed := false
	err = p.transact(ctx, func(tx storage.Tx) error {
		cur, claimed = intentRecord{}, false
		found, err := p.get(tx, key, &cur)
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrConflict // refused by GitHub meanwhile, and forgotten
		}
		if cur.State != rec.State || cur.Attempts != rec.Attempts {
			return nil
		}
		claimed = true
		cur.State, cur.Attempts, cur.AttemptedAt = intentAttempted, cur.Attempts+1, p.o.Now().UTC()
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
	// Signed at the write, like the marker, so neither is in the digest and a
	// retry still matches. A reply in a review thread isn't signed, nor are a
	// review's inline comments: the review is, once.
	signed := in
	if in.ReplyTo == 0 && writer.Signs() {
		signed.Body = sign(in.Body, in.Agent)
	}
	var posted PostedComment
	switch {
	case in.Review != nil:
		posted, err = writer.CreateReview(ctx, repo, in.Number, markReview(signed, marker))
	case in.ReplyTo != 0:
		posted, err = writer.ReplyReview(ctx, repo, in.Number, in.ReplyTo, WithMarker(in.Body, string(in.Work), marker))
	default:
		posted, err = writer.Comment(ctx, repo, in.Number, WithMarker(signed.Body, string(in.Work), marker))
	}
	if err != nil {
		return p.settle(ctx, key, in.Derived, err, func(tx storage.Tx, state string) error {
			var cur intentRecord
			if found, err := p.get(tx, key, &cur); err != nil || !found || cur.State != intentAttempted {
				return err // settled by another caller
			}
			cur.State = state
			if state == intentRefused {
				cur.Body, cur.Derived = in.Body, true
				if refusedContent(err) {
					cur.Body = ""
				}
			}
			return p.put(tx, key, cur)
		})
	}
	if p.o.AfterPost != nil {
		p.o.AfterPost(in.ID)
	}
	return p.complete(ctx, key, posted.ID, posted.URL, false)
}

// markReview marks the review and each of its inline comments as the
// Work's, so neither the review nor GitHub's thread around each inline
// comment is handed back to anyone as news from a person.
func markReview(in Intent, marker string) ReviewRequest {
	r := ReviewRequest{Event: in.Review.Event, Body: WithMarker(in.Body, string(in.Work), marker)}
	for _, c := range in.Review.Comments {
		c.Body = WithMarker(c.Body, string(in.Work), "")
		r.Comments = append(r.Comments, c)
	}
	return r
}

// IntentComment returns the comment an intent published, once its durable
// record is posted (ok is false while delivery is pending or attempted).
func (p *Projector) IntentComment(ctx context.Context, id string) (commentID int64, url string, ok bool, err error) {
	var rec intentRecord
	err = p.transact(ctx, func(tx storage.Tx) error {
		rec = intentRecord{}
		found, err := p.get(tx, "intent/"+digest(id)[:40], &rec)
		ok = found && rec.State == intentPosted && rec.CommentID != 0
		return err
	})
	return rec.CommentID, rec.URL, ok, err
}

func (p *Projector) complete(ctx context.Context, key string, id int64, url string, recovered bool) (string, error) {
	err := p.transact(ctx, func(tx storage.Tx) error {
		var cur intentRecord
		if _, err := p.get(tx, key, &cur); err != nil {
			return err
		}
		cur.State, cur.CommentID, cur.URL = intentPosted, id, url
		return p.put(tx, key, cur)
	})
	if err != nil {
		return intentAttempted, err
	}
	if recovered {
		return "recovered", nil
	}
	return intentPosted, nil
}

type projected struct {
	work domain.Work
	// number is the issue's, or the PR's of pull.
	number  int
	latest  *domain.Execution
	intents []Intent
	held    bool
	// queued is Work the core holds for admission: it owns the issue but
	// no agent has it yet.
	queued bool
	// moved is Work the runtime ended because this entry came from its
	// scope (storage.EndedByMove). It may be in another scope than the
	// entry, which alone can still say so on the issue.
	moved bool
	// pull is a PR's own Work, or Work that an issue's or PR's handed on, which
	// has no labels to show there.
	pull bool
	// failure is the latest attempt when it failed. settleFailures finds
	// out what follows it: stopped when nothing does, or leave when that
	// can't be said now and the labels stay as they are.
	failure        *failure
	stopped, leave bool
	// mayWait: a secret, or its person's own budget, may be what keeps the Work
	// from starting, which settleWaits asks the host.
	mayWait bool
}

// projects are the managed labels the item's Work projects. An issue whose
// Work the entry's move ended has no agent, so it keeps none, except the
// scheduled label of one still held: it says what the issue waits for, which
// stands for whoever claims the issue next.
func (l Labels) projects(item projected) []string {
	if item.moved {
		if item.held {
			return []string{l.Scheduled}
		}
		return nil
	}
	return l.desired(item)
}

// declaration is an execution's declared turn (domain.TurnSchema): the
// projected status and, optionally, one comment, which the projector
// publishes exactly once per execution, recovering ambiguous posts through
// its marker.
func declaration(x *domain.Execution) (domain.TurnDeclaration, bool) {
	if x == nil {
		return domain.TurnDeclaration{}, false
	}
	return domain.TurnOf(x.Outcome)
}

// Desired returns the managed labels a Work's durable state projects: the
// claimed label while the Work owns the issue, and at most one status label,
// absent while an attempt runs (the status comes off while a turn runs).
// It assumes the issue is open.
func (p *Projector) Desired(w domain.Work, latest *domain.Execution) []string {
	return p.s.get().Labels.desired(projected{work: w, latest: latest})
}

// desired adds the hold projections: a held issue carries only the
// scheduled label until its first agent turn starts (then it is claimed),
// and Work parked on an agent's wait carries scheduled with no status.
// Completed Work drops the claimed label, open issue or not: nothing hears
// the issue any more, so the label would promise an agent who isn't there.
// Its Work still owns the issue's generation, so admission never claims it
// again; a reopening starts a new generation, which is admitted with or
// without the label. Work queued for admission carries no claimed label
// either, since no agent has the issue until a place frees; cancelled there,
// it never had one. Work that stopped for good asks for help, a hold that
// can't be kept included.
func (l Labels) desired(item projected) []string {
	w := item.work
	if item.held && !w.State.Terminal() {
		if item.stopped {
			return []string{l.Scheduled, l.Help}
		}
		return []string{l.Scheduled}
	}
	var out []string
	if w.State != domain.WorkCompleted && !item.queued {
		out = append(out, l.Claimed)
	}
	if w.State == domain.WorkRunning || w.State == domain.WorkCancelled {
		return out
	}
	if w.State == domain.WorkWaiting {
		return append(out, l.Scheduled)
	}
	status := ""
	if d, ok := declaration(item.latest); ok {
		status = d.Status
	}
	if status == "" {
		switch {
		case w.State == domain.WorkCompleted:
			status = "done"
		case w.State == domain.WorkFailed, item.stopped:
			status = "help"
		}
	}
	if label := l.Status(status); label != "" {
		out = append(out, label)
	}
	return out
}

// worksCursor keys the projection's change cursor: the since of its next
// read of Work (storage.LiveOrChanged).
const worksCursor = "works/cursor"

type changeCursor struct {
	Since time.Time `json:"since"`
}

// pass is what one projection pass read: the issues to project, the Work
// it read for them, and the cursor it read them from. commented and comments
// are commentsSince's.
type pass struct {
	items     []projected
	works     []domain.Work
	since     time.Time
	commented time.Time
	comments  bool
}

// snapshot reads the Work of the projector's scope that is live or changed
// since its cursor, not every Work ever made: finished Work is projected
// once it settles, and the cursor only passes it then (saveWorksCursor). Work
// the entry left behind when it moved here is read with it.
func (p *Projector) snapshot(ctx context.Context) (pass, error) {
	var out pass
	err := p.transact(ctx, func(tx storage.Tx) error {
		out = pass{}
		var cur changeCursor
		if _, err := p.get(tx, worksCursor, &cur); err != nil {
			return err
		}
		commented, comments, err := p.commentsSince(tx)
		if err != nil {
			return err
		}
		out.commented, out.comments = commented, comments
		works, err := storage.LiveOrChanged(tx, storage.WorkQuery{ScopeID: domain.ID(p.s.get().Scope)}, cur.Since)
		if err != nil {
			return err
		}
		ended, err := storage.EndedByMove(tx, p.s.get().Namespace, cur.Since)
		if err != nil {
			return err
		}
		moved := map[domain.ID]bool{}
		for _, w := range ended {
			moved[w.ID] = true
			if string(w.ScopeID) != p.s.get().Scope {
				works = append(works, w)
			}
		}
		out.works, out.since = works, cur.Since
		byIssue := map[int]projected{}
		for _, w := range works {
			if string(w.ScopeID) != p.s.get().Scope && !moved[w.ID] {
				continue
			}
			if n, ok := ownPull(w, p.s.get().Namespace); ok {
				item := projected{work: w, number: n, moved: moved[w.ID], pull: true}
				if item.moved {
					item.intents = []Intent{movedIntent(w.ID, n, MovedPullNotice)}
				} else if w.State == domain.WorkReady || w.State == domain.WorkFailed {
					xs, err := tx.ListExecutions(w.ID)
					if err != nil {
						return err
					}
					sort.Slice(xs, func(i, j int) bool { return xs[i].Attempt < xs[j].Attempt })
					if item.failure, err = p.failureInTx(tx, w, xs, commented, comments); err != nil {
						return err
					}
					item.mayWait = mayWait(w, xs) || p.mayBeOver(w)
				}
				if item.moved || item.failure != nil || item.mayWait {
					out.items = append(out.items, item)
				}
				continue
			}
			number := 0
			for _, k := range w.CorrelationKeys {
				if k.Source != p.s.get().Namespace {
					continue
				}
				if n, _, ok := ParseIssueKey(k.ExternalID); ok {
					number = n
					break
				}
			}
			if number == 0 {
				if item, ok, err := p.handedOn(tx, w); err != nil {
					return err
				} else if ok {
					out.items = append(out.items, item)
				}
				continue
			}
			xs, err := tx.ListExecutions(w.ID)
			if err != nil {
				return err
			}
			sort.Slice(xs, func(i, j int) bool { return xs[i].Attempt < xs[j].Attempt })
			item := projected{work: w, number: number, held: !agentStarted(tx, w, xs) && w.Kind == WorkKindHeld, moved: moved[w.ID]}
			for i := range xs {
				x := xs[i]
				if x.Outcome != nil {
					item.latest = &x
				}
				if d, ok := declaration(&x); ok && strings.TrimSpace(d.Comment) != "" {
					item.intents = append(item.intents, Intent{ID: outcomePrefix + string(x.ID), Work: w.ID, Number: number, Body: d.Comment, Derived: true, Agent: isAgent(x.Executor)})
				}
			}
			if n := len(xs); n > 0 && (xs[n-1].State == domain.ExecutionPending || xs[n-1].State == domain.ExecutionRunning) {
				// The newest attempt is live: project no stale status.
				item.latest = nil
			}
			if len(xs) == 0 {
				// Admission holds Work only before its first attempt.
				if item.queued, err = storage.HeldForAdmission(tx, w.ID); err != nil {
					return err
				}
			}
			if item.moved {
				item.intents = append(item.intents, movedIntent(w.ID, number, MovedNotice))
			} else if item.failure, err = p.failureInTx(tx, w, xs, commented, comments); err != nil {
				return err
			} else {
				item.mayWait = mayWait(w, xs) || p.mayBeOver(w)
			}
			prev, ok := byIssue[number]
			switch {
			case !ok:
				byIssue[number] = item
			case supersedes(w, prev.work):
				item.intents = append(prev.intents, item.intents...)
				byIssue[number] = item
			default:
				prev.intents = append(prev.intents, item.intents...)
				byIssue[number] = prev
			}
		}
		numbers := make([]int, 0, len(byIssue))
		for n := range byIssue {
			numbers = append(numbers, n)
		}
		sort.Ints(numbers)
		for _, n := range numbers {
			out.items = append(out.items, byIssue[n])
		}
		return nil
	})
	return out, err
}

// supersedes says whether w, rather than prev, is the Work an issue's labels
// project: live Work over finished, else the later created.
func supersedes(w, prev domain.Work) bool {
	return prev.State.Terminal() && !w.State.Terminal() ||
		prev.State.Terminal() == w.State.Terminal() && w.CreatedAt.After(prev.CreatedAt)
}

// saveWorksCursor moves the change cursor past the finished Work the pass
// settled (storage.NextChangeCursor).
func (p *Projector) saveWorksCursor(ctx context.Context, read pass, unsettled map[domain.ID]bool) error {
	next := storage.NextChangeCursor(read.since, time.Time{}, read.works, func(w domain.Work) bool { return unsettled[w.ID] })
	if next.Equal(read.since) {
		return nil
	}
	return p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, worksCursor, changeCursor{Since: next}) })
}

func labelDigest(labels []string) string {
	sorted := append([]string(nil), labels...)
	sort.Strings(sorted)
	return digest(sorted...)
}

// converge applies one issue's managed labels against what GitHub shows,
// returning the labels it projected and whether the issue is closed (a
// deleted issue counts as closed: there is nothing left to project).
func (p *Projector) converge(ctx context.Context, item projected) ([]string, bool, error) {
	s := p.s.get() // one read: an apply may change the labels meanwhile
	l := s.Labels
	desired := l.projects(item)
	issue, err := p.o.Client.Issue(ctx, s.Repo, item.number)
	if IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusGone) {
		return desired, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	closed := issue.State == "closed"
	managed := append([]string{l.Claimed, l.Scheduled}, l.Statuses()...)
	var current []string
	for _, x := range issue.Labels {
		current = append(current, x.Name)
	}
	var add, remove []string
	for _, m := range managed {
		want, present := has(desired, m), has(current, m)
		if item.held && m == l.Scheduled && want && !present {
			// The owner took the scheduled label off a held issue: that
			// releases the hold (github.hold), so it is never put back.
			continue
		}
		switch {
		case want && !present:
			add = append(add, m)
		case !want && present:
			remove = append(remove, m)
		}
	}
	if (len(add) == 0 && len(remove) == 0) || s.Projection.DryRun {
		return desired, closed, nil
	}
	return desired, closed, p.o.Client.EditLabels(ctx, s.Repo, item.number, add, remove)
}

// Converge runs one bounded projection pass: labels, comment intents and
// acknowledgement reactions. Rate limits stop the pass; other per-item
// failures are reported as safe codes and retried on the next pass.
func (p *Projector) Converge(ctx context.Context, limit int) (ProjectionResult, error) {
	var res ProjectionResult
	if p.s.get().Projection.Disabled {
		return res, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if err := p.recall(ctx); err != nil {
		return res, err
	}
	read, err := p.snapshot(ctx)
	if err != nil {
		return res, err
	}
	items := read.items
	// unsettled is the Work whose labels or outcome comments this pass
	// left to a later one; the change cursor stays before it.
	unsettled := map[domain.ID]bool{}
	fail := res.fail
	p.settleFailures(ctx, items, &res, unsettled)
	p.settleWaits(ctx, items, read, &res, unsettled)
	budget := limit
	if p.s.get().TrackIssues {
		for _, item := range items {
			if item.pull {
				continue
			}
			if budget <= 0 {
				unsettled[item.work.ID] = true
				continue
			}
			key := "labels/" + strconv.Itoa(item.number)
			var st labelState
			superseded := false
			if err := p.transact(ctx, func(tx storage.Tx) error {
				st, superseded = labelState{}, false
				if _, e := p.get(tx, key, &st); e != nil {
					return e
				}
				if !item.work.State.Terminal() || st.Work == "" || st.Work == item.work.ID {
					return nil
				}
				// The pass reads finished Work only once it changes, so
				// the Work the labels last projected may be one it didn't
				// read; when that one still wins, the labels stand.
				last, e := tx.Work(st.Work)
				if errors.Is(e, storage.ErrNotFound) {
					return nil
				}
				superseded = e == nil && supersedes(last, item.work)
				return e
			}); err != nil {
				return res, err
			}
			if superseded || item.leave && st.Work == item.work.ID {
				continue
			}
			want := labelDigest(p.s.get().Labels.projects(item))
			// Terminal Work is settled: its labels are applied once.
			verifyDue := !item.work.State.Terminal() && p.o.Now().Sub(st.VerifiedAt) >= p.s.get().VerifyInterval
			if st.Applied == want && st.Work == item.work.ID && !verifyDue {
				continue
			}
			budget--
			desired, closed, err := p.converge(ctx, item)
			if err != nil {
				unsettled[item.work.ID] = true
				if stop := fail("labels", err); stop != nil {
					return res, stop
				}
				continue
			}
			if p.s.get().Projection.DryRun {
				continue
			}
			if item.work.State == domain.WorkCompleted && !closed {
				// Completed Work on an issue that is still open (its PR
				// didn't close it): say so once, or a comment there goes
				// unheard. Delivery finishes as a durable intent.
				if _, err := p.Deliver(ctx, finishedIntent(item)); err != nil {
					if stop := fail("comment", err); stop != nil {
						return res, stop
					}
				}
			}
			res.Labeled++
			if err := p.transact(ctx, func(tx storage.Tx) error {
				return p.put(tx, key, labelState{Work: item.work.ID, Applied: labelDigest(desired), VerifiedAt: p.o.Now().UTC(), Closed: closed})
			}); err != nil {
				return res, err
			}
		}
	}
	intents := 0
	for _, item := range items {
		for _, in := range item.intents {
			if intents >= limit {
				unsettled[in.Work] = true
				continue
			}
			state, err := p.state(ctx, in.ID)
			if err != nil {
				return res, err
			}
			if state == intentPosted || state == intentRefused {
				continue // a refused one that is due is finished below
			}
			intents++
			state, err = p.Deliver(ctx, in)
			switch {
			case err != nil:
				if state != intentRefused { // the record says whether it is tried again
					unsettled[in.Work] = true
				}
				if stop := fail("comment", err); stop != nil {
					return res, stop
				}
			case state == "recovered":
				res.Recovered++
			case state == intentPosted:
				res.Posted++
			case state == intentOvertaken:
			default:
				unsettled[in.Work] = true // attempted: its search is not due yet
			}
		}
	}
	if !p.s.get().Projection.DryRun {
		if err := p.saveWorksCursor(ctx, read, unsettled); err != nil {
			return res, err
		}
	}
	if err := p.finishPosts(ctx, limit, intents, &res); err != nil {
		return res, err
	}
	reacted, err := p.acknowledge(ctx, 200)
	res.Reacted = reacted
	if err != nil {
		if stop := fail("react", err); stop != nil {
			return res, stop
		}
	}
	return res, nil
}

// finishPosts delivers the intents whose delivery is unfinished and whose
// record keeps the body (agent tool calls, finished notices, and outcome
// comments refused for lack of access), up to the pass's limit less the
// intents it has spent, then opens the issues whose caller is gone.
func (p *Projector) finishPosts(ctx context.Context, limit, spent int, res *ProjectionResult) error {
	if err := p.indexPosts(ctx); err != nil {
		return err
	}
	var pending []intentRecord
	if err := p.transact(ctx, func(tx storage.Tx) error {
		pending = nil
		rows, err := p.intents().List(tx)
		for _, row := range rows {
			if at, ok := row.Record.due(); ok && !p.o.Now().Before(at) {
				pending = append(pending, row.Record)
			}
		}
		return err
	}); err != nil {
		return err
	}
	for _, rec := range pending[:min(len(pending), max(limit-spent, 0))] {
		state, err := p.Deliver(ctx, Intent{ID: rec.ID, Work: rec.Work, Number: rec.Number, Body: rec.Body, ReplyTo: rec.ReplyTo, Review: rec.Review, Durable: true, Derived: rec.Derived, Stopped: rec.Stopped, Waiting: rec.Waiting, Writer: rec.Writer, Agent: rec.Agent})
		switch {
		case err != nil:
			if stop := res.fail("comment", err); stop != nil {
				return stop
			}
		case state == "recovered":
			res.Recovered++
		case state == intentPosted:
			res.Posted++
		}
	}
	return p.redriveIssues(ctx, limit, func(err error) error { return res.fail("issue", err) })
}

// Quiet says whether the projector has nothing to do until Work changes or a
// comment arrives: no live issue Work (its labels are verified on a clock),
// no delivery unfinished, and no comment left to acknowledge. next is when a
// refused comment is due another try, zero when none is.
func (p *Projector) Quiet(ctx context.Context) (quiet bool, next time.Time, err error) {
	if p.s.get().Projection.Disabled {
		return true, time.Time{}, nil
	}
	err = p.transact(ctx, func(tx storage.Tx) error {
		quiet, next = false, time.Time{}
		live, err := tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(p.s.get().Scope), States: storage.LiveWorkStates})
		if err != nil {
			return err
		}
		for _, w := range live {
			for _, k := range w.CorrelationKeys {
				if k.Source != p.s.get().Namespace {
					continue
				}
				if _, _, ok := ParseIssueKey(k.ExternalID); ok {
					return nil
				}
			}
		}
		var due bool
		if due, next, err = p.unfinished(tx); err != nil || due {
			return err
		}
		var cur ackCursor
		if _, err = p.get(tx, ackKey, &cur); err != nil || len(cur.Unanswered) > 0 {
			return err
		}
		waiting, err := p.comments(tx, cur.After, 1)
		quiet = err == nil && len(waiting) == 0
		return err
	})
	return quiet, next, err
}

// unfinished says whether a post has a pass to finish it now, and when one
// that was refused is next due another try, zero when none is.
func (p *Projector) unfinished(tx storage.Tx) (due bool, next time.Time, err error) {
	rows, err := p.intents().List(tx)
	if err != nil {
		return false, time.Time{}, err
	}
	for _, row := range rows {
		at, ok := row.Record.due()
		switch {
		case !ok:
		case !p.o.Now().Before(at):
			return true, time.Time{}, nil
		case next.IsZero() || at.Before(next):
			next = at
		}
	}
	issues, err := p.issues().List(tx)
	if err != nil || len(issues) > 0 {
		return len(issues) > 0, time.Time{}, err
	}
	return false, next, nil
}

// FinishedNotice is posted once on an issue that is still open when its
// Work completes.
const FinishedNotice = "The agent's work on this issue has finished, so nothing is listening here any more: " +
	"a comment won't reach an agent. To have an agent pick the issue up again, claim it by hand in Open Conduit, or close and reopen it."

func finishedIntent(item projected) Intent {
	return Intent{ID: "finished/" + string(item.work.ID), Work: item.work.ID, Number: item.number, Body: FinishedNotice, Durable: true, Derived: true}
}

// MovedNotice is posted once on an issue, and MovedPullNotice on a PR with
// Work of its own, when the repository's entry moved to another scope and so
// ended the Work.
const (
	MovedNotice = "The agent working on this issue has stopped: this repository moved to another project in Open Conduit, and an agent's work can't move with it. " +
		"A comment here won't reach an agent. To have one pick the issue up in the new project, close and reopen it."
	MovedPullNotice = "The agent working on this pull request has stopped: this repository moved to another project in Open Conduit, and an agent's work can't move with it. " +
		"A comment here won't reach an agent."
)

func movedIntent(work domain.ID, number int, notice string) Intent {
	return Intent{ID: "moved/" + string(work), Work: work, Number: number, Body: notice, Derived: true}
}

// ownPull is the PR w is the own Work of, in the entry with namespace.
func ownPull(w domain.Work, namespace string) (number int, ok bool) {
	if w.Kind != WorkKindPull {
		return 0, false
	}
	for _, k := range w.CorrelationKeys {
		if n, ok := ParsePullRequestKey(k.ExternalID); ok && k.Source == namespace {
			return n, true
		}
	}
	return 0, false
}

func (p *Projector) state(ctx context.Context, intent string) (string, error) {
	var rec intentRecord
	err := p.transact(ctx, func(tx storage.Tx) error {
		rec = intentRecord{}
		_, e := p.get(tx, "intent/"+digest(intent)[:40], &rec)
		return e
	})
	return rec.State, err
}

// delivered dispositions hand an Event to its Work as input.
var delivered = map[string]bool{"queue": true, "inject": true, "interrupt": true, "wake": true, "wait_context": true}

// ackKey keys the ackCursor.
const ackKey = "ack/cursor"

type ackCursor struct {
	After uint64 `json:"after"`
	// Unanswered are the comments up to After whose route has failed and has
	// yet to answer, which hold up no other.
	Unanswered []domain.ID `json:"unanswered,omitempty"`
}

// ackPage is how many comments acknowledge reads at once.
const ackPage = 200

// comments are the repository's own after a sequence. They are told by the
// Event's source: a pull request's comment may carry the key of an issue in
// another repository (pullKey).
func (p *Projector) comments(tx storage.Tx, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return tx.QueryEvents(storage.EventQuery{Type: TypeCommentHuman, Source: p.s.get().Namespace, After: after, Limit: limit})
}

// begin starts the acknowledgements of an entry the daemon has never had at
// the end of the log. Nothing accepts a comment of its repository before the
// entry is registered, so with this done first, every one comes after it.
// An entry that was here before goes on from its cursor, also after it was
// taken out and put back. One from an earlier version that never finished a
// pass has no cursor and may have comments waiting, so it reads from the
// beginning.
func (p *Projector) begin(ctx context.Context) error {
	return p.transact(ctx, func(tx storage.Tx) error {
		if found, err := p.get(tx, ackKey, &ackCursor{}); err != nil || found {
			return err
		}
		if had, err := registeredBefore(tx, p.s.get().Namespace); err != nil || had {
			return err
		}
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		return p.put(tx, ackKey, ackCursor{After: latest})
	})
}

// acknowledge reacts +1 to human comments the router delivered to Work, the
// "heard" signal, to at most limit of the repository's comments a pass.
// Reactions are idempotent at GitHub, so a lost cursor update only repeats a
// no-op. It never passes an unrouted comment of the repository's, except one
// set aside until its route answers, which it comes back to.
//
// It is sent the repository's own comments alone, however many were made in
// others since its cursor, which stays where it was while the entry is out of
// the config.
func (p *Projector) acknowledge(ctx context.Context, limit int) (int, error) {
	var cur, saved ackCursor
	var page []domain.AcceptedEvent
	var head uint64
	if err := p.transact(ctx, func(tx storage.Tx) error {
		cur, page = ackCursor{}, nil
		if _, err := p.get(tx, ackKey, &cur); err != nil {
			return err
		}
		saved = cur
		cur.Unanswered = nil
		for _, id := range saved.Unanswered {
			a, err := tx.Event(id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			page, cur.Unanswered = append(page, a), append(cur.Unanswered, id)
		}
		// Every comment up to here is among those read below, so the cursor
		// can move this far once they run out.
		var err error
		head, err = tx.LatestSequence()
		return err
	}); err != nil {
		return 0, err
	}
	save := func() error {
		if cur.After == saved.After && slices.Equal(cur.Unanswered, saved.Unanswered) {
			return nil
		}
		saved = ackCursor{After: cur.After, Unanswered: slices.Clone(cur.Unanswered)}
		return p.saveCursor(ctx, cur)
	}
	reacted, own := 0, 0
	// take deals with one comment, and says whether the pass goes on past it.
	take := func(a domain.AcceptedEvent) (bool, error) {
		switch {
		case !a.Routed && a.Disposition == storage.DispositionUnanswered:
			if !slices.Contains(cur.Unanswered, a.Event.ID) {
				cur.Unanswered = append(cur.Unanswered, a.Event.ID)
			}
		case !a.Routed || own == limit:
			return false, nil
		default:
			own++
			done, err := p.react(ctx, a)
			if err != nil {
				return false, err
			}
			if done {
				reacted++
			}
			cur.Unanswered = slices.DeleteFunc(cur.Unanswered, func(id domain.ID) bool { return id == a.Event.ID })
		}
		cur.After = max(cur.After, a.Sequence)
		return true, nil
	}
	// First the comments set aside before, then those after the cursor.
	for last := false; ; last = len(page) < ackPage {
		for _, a := range page {
			if on, err := take(a); err != nil || !on {
				// Retry this comment later; never skip it for a transient cause.
				if saveErr := save(); saveErr != nil {
					return reacted, saveErr
				}
				return reacted, err
			}
		}
		if last {
			cur.After = max(cur.After, head)
			return reacted, save()
		}
		// A pass cut short later carries on from here.
		if err := save(); err != nil {
			return reacted, err
		}
		if err := p.transact(ctx, func(tx storage.Tx) error {
			var err error
			page, err = p.comments(tx, cur.After, ackPage)
			return err
		}); err != nil {
			return reacted, err
		}
	}
}

// react acknowledges a when it is a comment a route has decided, and reports
// whether it did. An error is transient: the host or GitHub could not take it
// now.
func (p *Projector) react(ctx context.Context, a domain.AcceptedEvent) (bool, error) {
	e := a.Event
	if e.Source != p.s.get().Namespace || e.Type != TypeCommentHuman {
		return false, nil
	}
	var c CommentPayload
	if a.RoutedWorkID == "" || a.Disposition == extension.DispositionUnmatched || e.Revises || json.Unmarshal(e.Data.Data, &c) != nil || c.ID == 0 {
		return false, nil
	}
	reaction := ""
	if !c.Edited {
		// An edited comment asks for no action: someone other than its
		// author may have edited it, and the author would be the caller.
		var err error
		if reaction, err = p.command(ctx, a.RoutedWorkID, c); err != nil {
			return false, err
		}
	}
	if reaction == "" && delivered[a.Disposition] {
		reaction = "+1"
	}
	if reaction == "" || p.s.get().Projection.DryRun {
		return false, nil
	}
	err := p.o.Client.React(ctx, p.s.get().Repo, c.Kind, c.ID, reaction)
	var limitErr *RateLimitError
	if errors.As(err, &limitErr) || errors.Is(err, ErrCredential) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	// A permanent refusal (deleted comment, locked conversation) is
	// skipped: the acknowledgement is a courtesy, not durable state.
	return err == nil && c.Kind != KindReview, nil
}

// command answers a comment that asks for an action on its Work: a first
// line "/<action>" or "/<action> <input>" ("/answer approve"). The author
// is the caller, as github:<login>, and the action's provider decides
// whether they may act. It returns the reaction that acknowledges the
// comment: "+1" when the action was taken, "confused" when it was refused,
// "" for a comment that asks for no action here (an ordinary comment, or a
// "/word" nothing on the Work offers). An error is transient.
func (p *Projector) command(ctx context.Context, work domain.ID, c CommentPayload) (string, error) {
	action, input, ok := parseCommand(c.Body)
	if !ok || p.o.Act == nil || c.Author == "" {
		return "", nil
	}
	_, err := p.o.Act(ctx, extension.ActRequest{Scope: p.o.Scope, Work: work, Action: action, Input: input, Caller: c.Author, Key: fmt.Sprintf("%s/%d", c.Kind, c.ID)})
	var oe *extension.OperationError
	switch {
	case err == nil:
		return "+1", nil
	case errors.As(err, &oe) && oe.Code == extension.CodeNoAction:
		return "", nil
	case errors.As(err, &oe):
		return "confused", nil
	case errors.Is(err, storage.ErrConflict):
		// The comment was already taken as an action on other Work (its
		// Event was rerouted, say). Asking again would never change that.
		return "confused", nil
	case errors.Is(err, extension.ErrInvalid), errors.Is(err, storage.ErrNotFound), errors.Is(err, storage.ErrInvalid):
		return "", nil
	}
	return "", err
}

// commandLine is a comment's first line asking for an action.
var commandLine = regexp.MustCompile(`^/([a-z][a-z0-9_]{0,63})(?:[ \t]+(.*))?$`)

// parseCommand reads a "/<action> [input]" first line.
func parseCommand(body string) (action, input string, ok bool) {
	line, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	m := commandLine.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSpace(m[2]), true
}

func (p *Projector) saveCursor(ctx context.Context, cur ackCursor) error {
	return p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, ackKey, cur) })
}

func errorCode(err error) string {
	var s *StatusError
	switch {
	case errors.As(err, &s):
		return fmt.Sprintf("http_%d", s.Status)
	case errors.Is(err, ErrIntentConflict):
		return "intent_conflict"
	case errors.Is(err, ErrWriter):
		return "writer_unavailable"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	}
	return "failed"
}
