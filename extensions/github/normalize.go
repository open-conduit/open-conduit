package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Comment kinds carried in CommentPayload.Kind.
const (
	KindIssue         = "issue"
	KindPullRequest   = "pull_request"
	KindReviewComment = "review_comment"
	KindReview        = "review"
)

// Event families. Types name observed state (or author class / check outcome)
// rather than webhook actions, because reconcile sees state, not actions.
const (
	TypeIssueOpen     = "github.issue.open"
	TypeIssueClosed   = "github.issue.closed"
	TypePullOpen      = "github.pull_request.open"
	TypePullClosed    = "github.pull_request.closed"
	TypePullMerged    = "github.pull_request.merged"
	TypePullConflicts = "github.pull_request.conflicts"
	TypePullDequeued  = "github.pull_request.dequeued"
	TypeCommentHuman  = "github.comment.human"
	TypeCommentBot    = "github.comment.bot"
	TypeCommentAgent  = "github.comment.agent"
	TypeChecksPending = "github.checks.pending"
	TypeChecksPassed  = "github.checks.passed"
	TypeChecksFailed  = "github.checks.failed"
	TypeChecksNone    = "github.checks.none"
	TypeChecksMissing = "github.checks.missing"
	TypeDelivery      = "github.delivery"
)

// Payload schemas.
const (
	SchemaIssue    = "github.issue.v1"
	SchemaPull     = "github.pull_request.v1"
	SchemaComment  = "github.comment.v1"
	SchemaChecks   = "github.checks.v1"
	SchemaConflict = "github.conflicts.v1"
	SchemaDequeued = "github.dequeued.v1"
	SchemaDelivery = "github.delivery.v1"
)

// Schemas is every payload schema the extension writes: its observations and
// events, the tools' input and output, and the hold executor's recovery
// state. The package manifest declares exactly these, and the host refuses
// a payload whose schema it doesn't declare, so a schema missing here
// fails every write of it.
func Schemas() []string {
	return []string{SchemaIssue, SchemaPull, SchemaComment, SchemaChecks, SchemaConflict, SchemaDequeued, SchemaDelivery,
		SchemaClaim, SchemaDependencyMet, SchemaFilter, SchemaHold, SchemaHoldRecovery, SchemaHoldReleased, SchemaPullOwned, SchemaTool}
}

// DeliveryLoss is the declared loss limitation of raw webhook deliveries.
const DeliveryLoss = "Raw webhook deliveries (github.delivery, the trigger input for webhook jobs) are not replayed by reconcile. GitHub keeps the deliveries of a repository's own webhook for three days, and one that failed is sent again where the connection may administer the repository's webhooks; anywhere else, and to the webhook of an App or an organisation, a raw delivery missed while push is unavailable is lost. The issue, pull request, comment, review and check state deliveries carry is recovered by reconcile as canonical observations."

// Families declares every emitted event family.
func Families() []extension.EventFamily {
	var out []extension.EventFamily
	for _, t := range []string{TypeIssueOpen, TypeIssueClosed, TypePullOpen, TypePullClosed, TypePullMerged, TypePullConflicts, TypePullDequeued,
		TypeCommentHuman, TypeCommentBot, TypeCommentAgent, TypeChecksPending, TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing} {
		out = append(out, extension.EventFamily{Type: t, ReDerivable: true})
	}
	return append(out, extension.EventFamily{Type: TypeDelivery, Loss: DeliveryLoss})
}

// IssuePayload is the canonical observed issue state. It deliberately omits
// updated_at, comment counts and projected status labels, so neither comments
// nor status projection create issue observations. Lifecycle recurrences stay
// distinct through closed_at and the reopen generation.
type IssuePayload struct {
	Repo        string   `json:"repo"`
	Number      int      `json:"number"`
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	State       string   `json:"state"`
	StateReason string   `json:"state_reason,omitempty"`
	Labels      []string `json:"labels"`
	Assignees   []string `json:"assignees"`
	Milestone   string   `json:"milestone,omitempty"`
	IssueType   string   `json:"issue_type,omitempty"`
	Author      string   `json:"author"`
	AuthorType  string   `json:"author_type,omitempty"`
	// AuthorAssociation is the author's relation to the repository
	// (OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR, NONE…) as the API tells this
	// connection (normalizer.association), which admission reads.
	AuthorAssociation string `json:"author_association,omitempty"`
	// AuthorPermission is the author's permission on the repository
	// (admin, write, read, none), read only when the association alone
	// wouldn't admit them: GitHub reports a private org member as
	// CONTRIBUTOR, and admission takes write or admin as COLLABORATOR.
	AuthorPermission string `json:"author_permission,omitempty"`
	// ByConnection marks an author who is this connection's own App bot:
	// what the connection's agents file is admitted whatever admit.authors.
	ByConnection bool `json:"by_connection,omitempty"`
	// OtherAccount marks the author of an open issue who has a login the
	// config names, and isn't the account it named (namedAccounts.other): no
	// route names them.
	OtherAccount bool       `json:"other_account,omitempty"`
	URL          string     `json:"url"`
	CreatedAt    time.Time  `json:"created_at"`
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
	// Generation is the reopen generation ("" before any reopening);
	// Predecessor is the previous generation's external ID.
	Generation  string `json:"generation,omitempty"`
	Predecessor string `json:"predecessor,omitempty"`
	// ReopenedAt is set only on a close found in the issue's history once it
	// was open again (endedObservation), and is when that was. Such a close
	// has no title, body, labels or author.
	ReopenedAt *time.Time `json:"reopened_at,omitempty"`
}

// IssueRef names a tracker issue a pull request belongs to.
type IssueRef struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

// PullPayload is the canonical observed pull request state.
type PullPayload struct {
	Repo     string     `json:"repo"`
	Number   int        `json:"number"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	State    string     `json:"state"`
	Merged   bool       `json:"merged"`
	MergedAt *time.Time `json:"merged_at,omitempty"`
	ClosedAt *time.Time `json:"closed_at,omitempty"`
	Draft    bool       `json:"draft"`
	HeadRef  string     `json:"head_ref"`
	HeadSHA  string     `json:"head_sha"`
	BaseRef  string     `json:"base_ref"`
	Labels   []string   `json:"labels"`
	Author   string     `json:"author"`
	// AuthorType, AuthorAssociation, AuthorPermission and OtherAccount are
	// as on IssuePayload; Fork marks
	// a head in another repository (or one since deleted).
	AuthorType        string    `json:"author_type,omitempty"`
	AuthorAssociation string    `json:"author_association,omitempty"`
	AuthorPermission  string    `json:"author_permission,omitempty"`
	ByConnection      bool      `json:"by_connection,omitempty"`
	OtherAccount      bool      `json:"other_account,omitempty"`
	Fork              bool      `json:"fork,omitempty"`
	URL               string    `json:"url"`
	CreatedAt         time.Time `json:"created_at"`
	Issue             *IssueRef `json:"issue,omitempty"`
	// IssueBranch says Issue is the one whose branch the head is, by the entry's
	// branch_pattern, rather than one the body names.
	IssueBranch bool `json:"issue_branch,omitempty"`
}

// CommentPayload is a conversation comment, inline review comment or review.
type CommentPayload struct {
	Repo       string    `json:"repo"`
	ID         int64     `json:"id"`
	Kind       string    `json:"kind"`
	Number     int       `json:"number"`
	Author     string    `json:"author"`
	AuthorType string    `json:"author_type,omitempty"`
	Body       string    `json:"body"`
	URL        string    `json:"url"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	Edited     bool      `json:"edited,omitempty"`
	State      string    `json:"state,omitempty"`
	Path       string    `json:"path,omitempty"`
	Line       int       `json:"line,omitempty"`
	InReplyTo  int64     `json:"in_reply_to,omitempty"`
	CommitID   string    `json:"commit_id,omitempty"`
	Agent      *Agent    `json:"agent,omitempty"`
	// Closes are the inline replies with which the author of an approving
	// review had closed points of their own when the review was first
	// observed (closedReplies).
	Closes []int64 `json:"closes,omitempty"`
	// Standing is what the author was to the entry when it first observed
	// the comment. It is absent from a comment accepted before it was
	// recorded.
	Standing Standing `json:"author_standing,omitempty"`
}

// CheckRun is one check run or commit status in a checks observation.
type CheckRun struct {
	Kind  string `json:"kind"`
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
	URL   string `json:"url,omitempty"`
}

// ChecksPayload is the evaluated check state of a pull request's head.
type ChecksPayload struct {
	Repo     string     `json:"repo"`
	Number   int        `json:"number"`
	SHA      string     `json:"sha"`
	Complete bool       `json:"complete"`
	Failed   []string   `json:"failed"`
	Preview  string     `json:"preview,omitempty"`
	Runs     []CheckRun `json:"runs"`
	// None marks a head that has had no checks at all for no_checks_minutes
	// (the repository has no CI): "No checks ran".
	None bool `json:"none,omitempty"`
	// Missing are checks the base branch requires (branch protection,
	// rulesets) that have not reported on the head at all. A head missing
	// one is pending until no_checks_minutes, then github.checks.missing,
	// or failed when something also failed. Omitted when empty, so a head
	// with nothing missing keeps its observation identity.
	Missing []string `json:"missing,omitempty"`
}

// ConflictsPayload is an open PR whose head no longer merges cleanly into
// its base. It names the head but not the base's commit, so one conflicting
// head is observed once however often the base branch moves after it.
type ConflictsPayload struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	HeadSHA string `json:"head_sha"`
	BaseRef string `json:"base_ref"`
	URL     string `json:"url"`
}

// DeliveryPayload is a raw webhook delivery (non-re-derivable).
type DeliveryPayload struct {
	Event    string `json:"event"`
	Action   string `json:"action,omitempty"`
	Delivery string `json:"delivery"`
	Repo     string `json:"repo"`
	Ref      string `json:"ref,omitempty"`
	Before   string `json:"before,omitempty"`
	// After is the commit a push moved the branch to, or the commit a check
	// suite or run is for.
	After string `json:"after,omitempty"`
	// Conclusion is a finished check suite's or run's conclusion (success,
	// failure, timed_out, cancelled, action_required, neutral, skipped,
	// stale, startup_failure); empty for other events.
	Conclusion string   `json:"conclusion,omitempty"`
	Files      []string `json:"files,omitempty"`
	// Commits is how many commits the push listed. Files covers only those,
	// capped at MaxDeliveryFiles, so a consumer can tell a possibly
	// truncated list from a complete one.
	Commits int `json:"commits,omitempty"`
}

// MaxDeliveryFiles caps DeliveryPayload.Files; GitHub itself lists at most
// MaxPushCommits commits in a push delivery.
const (
	MaxDeliveryFiles = 1000
	MaxPushCommits   = 2048
)

// IssueKey is the correlation external ID of an issue generation.
func IssueKey(number int, generation string) string {
	if generation == "" {
		return "issue/" + strconv.Itoa(number)
	}
	return "issue/" + strconv.Itoa(number) + "/generation/" + generation
}

// PullKey is the correlation external ID of a PR no tracker issue claims.
func PullKey(number int) string { return "pr/" + strconv.Itoa(number) }

// PullRequestKey is the correlation external ID of a PR's own Work: the key
// the copies of its observations carry (Settings.TrackPulls), apart from the
// issue key (or `pr/N`) its originals carry, which an issue's Work may own.
func PullRequestKey(number int) string { return "pull_request/" + strconv.Itoa(number) }

var pullRequestKeyPattern = regexp.MustCompile(`^pull_request/([0-9]+)(?:/claim/[0-9]+)?$`)

// ParsePullRequestKey extracts the PR number from a PullRequestKey, or from
// the key of a later claim of the PR (claimKey).
func ParsePullRequestKey(id string) (int, bool) {
	m := pullRequestKeyPattern.FindStringSubmatch(id)
	if m == nil {
		return 0, false
	}
	return parseNumber(m[1])
}

// pullItemPrefix replaces the `pr/` of a copied item's ID. Copies sort
// after every original, and a PR's copy before the copies of its comments,
// so a newly observed PR (which may create Work) precedes them.
const pullItemPrefix = "pull_request/"

// withPullCopies appends, when the entry tracks pull requests, a copy of
// every observation of a PR (its state, comments, inline comments, reviews,
// checks and conflicts): the same type and payload under the PR's own key.
// Every PR family is copied alike; what to make of them is the consumer's
// choice. A copy's identity derives from the original's, so push and
// reconcile agree on it as they do on the original.
func (n *normalizer) withPullCopies(obs []extension.Observation) ([]extension.Observation, error) {
	if !n.s.TrackPulls {
		return obs, nil
	}
	out := obs
	for _, o := range obs {
		number, rest, ok := pullItem(o.ID)
		if !ok {
			continue
		}
		c, err := n.observation(pullItemPrefix+strconv.Itoa(number)+rest, o.Event.Type, domain.CorrelationKey{Source: n.s.Namespace, ExternalID: PullRequestKey(number)},
			o.Event.OccurredAt, o.Event.Data.Schema, json.RawMessage(o.Event.Data.Data))
		if err != nil {
			return nil, err
		}
		c.Event.RouteOnly = o.Event.RouteOnly
		out = append(out, c)
	}
	return out, nil
}

// IssueAckKey is the correlation external ID of an issue's acknowledgement
// Work: the key the copy of the issue's opening carries (Settings.AckIssues),
// apart from the issue's own key, which only the Work that claims the issue
// owns. The copy is of the opening, not of a generation, so a reopened issue
// is not acknowledged again.
func IssueAckKey(number int) string { return "issue/" + strconv.Itoa(number) + "/ack" }

var issueAckKeyPattern = regexp.MustCompile(`^issue/([0-9]+)/ack$`)

// ParseIssueAckKey extracts the issue number from an IssueAckKey.
func ParseIssueAckKey(id string) (int, bool) {
	m := issueAckKeyPattern.FindStringSubmatch(id)
	if m == nil {
		return 0, false
	}
	return parseNumber(m[1])
}

// AckWindow is how long after an issue was opened its opening is still
// copied for acknowledgement: an entry that starts acknowledging, or a
// reconcile after a long outage, doesn't thank the authors of old issues.
const AckWindow = 72 * time.Hour

// ackItemPrefix names the copy of an issue's opening. It sorts after the
// issue's own item, so the original is delivered first.
const ackItemPrefix = "issue_ack/"

// withIssueAcks appends, when the entry acknowledges issues, a copy of each
// newly opened issue's first generation under IssueAckKey. The copy carries
// only what the opening fixed (who opened which issue, and when) plus the
// title, so later edits, labels and comments don't re-observe it; its
// identity is the same from push and reconcile. Whether the author is
// acknowledged is the route's decision. An opening whose author's
// permission couldn't be read is not copied yet: the next observation, once
// it reads, copies it, so a maintainer is never mistaken for an outsider by
// a failed read.
func (n *normalizer) withIssueAcks(obs []extension.Observation) ([]extension.Observation, error) {
	if !n.s.AckIssues {
		return obs, nil
	}
	out := obs
	for _, o := range obs {
		e := o.Event
		if e.Type != TypeIssueOpen || e.Data.Schema != SchemaIssue || e.CorrelationKey == nil {
			continue
		}
		var p IssuePayload
		if json.Unmarshal(e.Data.Data, &p) != nil || p.Generation != "" || p.State != "open" || e.CorrelationKey.ExternalID != IssueKey(p.Number, "") {
			continue
		}
		if !n.received.IsZero() && n.received.Sub(p.CreatedAt) > AckWindow {
			continue
		}
		if p.AuthorPermission == "" && n.needsPermission(p.AuthorType, p.Author, p.AuthorAssociation, p.State) {
			continue
		}
		ack := IssuePayload{Repo: p.Repo, Number: p.Number, Title: p.Title, State: "open", Labels: []string{}, Assignees: []string{},
			Author: p.Author, AuthorType: p.AuthorType, AuthorAssociation: p.AuthorAssociation, AuthorPermission: p.AuthorPermission,
			ByConnection: p.ByConnection, URL: p.URL, CreatedAt: p.CreatedAt}
		c, err := n.observation(ackItemPrefix+strconv.Itoa(p.Number), TypeIssueOpen, domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueAckKey(p.Number)},
			p.CreatedAt, SchemaIssue, ack)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// withCopies appends the copies the entry observes under keys of their own:
// PRs' (withPullCopies) and issue openings' (withIssueAcks).
func (n *normalizer) withCopies(obs []extension.Observation) ([]extension.Observation, error) {
	obs, err := n.withPullCopies(obs)
	if err != nil {
		return nil, err
	}
	return n.withIssueAcks(obs)
}

var pullItemPattern = regexp.MustCompile(`^pr/([0-9]+)(/.*)?$`)

// pullItem splits a PR-scoped item ID (`pr/N`, `pr/N/...`) into the PR's
// number and the rest.
func pullItem(item string) (int, string, bool) {
	m := pullItemPattern.FindStringSubmatch(item)
	if m == nil {
		return 0, "", false
	}
	n, ok := parseNumber(m[1])
	return n, m[2], ok
}

var issueKeyPattern = regexp.MustCompile(`^issue/([0-9]+)(?:/generation/(reopen-[0-9]+))?(?:/claim/[0-9]+)?$`)

// ParseIssueKey extracts the issue number and generation from an external ID:
// an IssueKey, or the key of a later claim of the issue (claimKey).
func ParseIssueKey(id string) (int, string, bool) {
	m := issueKeyPattern.FindStringSubmatch(id)
	if m == nil {
		return 0, "", false
	}
	n, ok := parseNumber(m[1])
	return n, m[2], ok
}

func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func utc(t time.Time) time.Time { return t.UTC() }
func utcPtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// memo caches service reads for one push or one scan generation. It is a
// performance aid only; identity never depends on what it contains.
type memo struct {
	mu       sync.Mutex
	issues   map[string]rawIssue
	pulls    map[int]rawPull
	pullsAt  map[string][]int
	reopens  map[string][]rawIssueEvent
	notFound map[string]bool
	required map[string]RequiredChecks
	// writer is the connection's own bot login ("" for none or unknown),
	// once writerRead.
	writer     string
	writerRead bool
	// permissions are authors' repository permissions by lower-case
	// login; permissionReads counts the reads made, which a scan spends
	// from its page budget.
	permissions     map[string]permissionRead
	permissionReads int
	// associations are the author associations read for a webhook's items,
	// by the item's path (association).
	associations map[string]associationRead
	// listedOpen is the issue and PR numbers a generation's open listings
	// observed, which its closed listings then leave alone.
	listedOpen map[int]bool
}

// permissionRead is a repository permission as read: "" for an account that has
// none or whose permission GitHub won't say, or why the read failed when that
// may pass.
type permissionRead struct {
	level string
	err   error
}

// associationRead is an author association as read, or why the read failed
// when that may pass, with the one the webhook gave.
type associationRead struct {
	association string
	err         error
}

// forgetFailedPermissions drops the permission reads that failed, for the next
// one to be tried.
func (m *memo) forgetFailedPermissions() {
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.permissions, func(_ string, r permissionRead) bool { return r.err != nil })
}

func newMemo() *memo {
	return &memo{issues: map[string]rawIssue{}, pulls: map[int]rawPull{}, pullsAt: map[string][]int{}, reopens: map[string][]rawIssueEvent{}, notFound: map[string]bool{}, required: map[string]RequiredChecks{}, permissions: map[string]permissionRead{}, associations: map[string]associationRead{}, listedOpen: map[int]bool{}}
}

// listed records that the open listing observed number, or (open false)
// reports whether it did.
func (m *memo) listed(number int, open bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if open {
		m.listedOpen[number] = true
	}
	return m.listedOpen[number]
}

// normalizer turns service objects into canonical observations. Push and
// reconcile share it, so equal external state yields equal identity.
type normalizer struct {
	s        Settings
	c        *Client
	m        *memo
	received time.Time
	// accounts tells this daemon's own accounts (ours), nil for the
	// client's alone.
	accounts AccountsFunc
	// named is the logins the route that created the Work owning a key
	// names (authorsNamedFor), nil for none.
	named func(context.Context, domain.CorrelationKey) ([]string, error)
	// names are the accounts the logins in the entry's config name.
	names namedAccounts
	// held reports whether any Work holds a key (keyHeld), nil for none.
	held func(context.Context, domain.CorrelationKey) (bool, error)
	// accepted is the first of some deliveries the host has accepted, ""
	// for none; nil when that can't be told (acceptedStanding).
	accepted func(ctx context.Context, deliveries []string) (string, error)
	// closes is what a review's Event says it closes (CommentPayload.Closes)
	// and whether the review, an item ID, was observed before; nil when that
	// can't be told, and then no review closes anything.
	closes func(ctx context.Context, item string) (replies []int64, observed bool, err error)
	// approvalsSince is the earliest an approval with no text is observed
	// from (approvalsSince), zero for any.
	approvalsSince time.Time
	// refused is what a scan remembers GitHub refusing, nil outside one.
	refused *refusals
	// exact makes a commit time that couldn't be read for now an error, for a
	// caller that won't look again (checksDue).
	exact bool
	// unread are the items a scan page came to and could not read (skip).
	unread []extension.UnreadItem
}

var errGone = errors.New("github object gone")

// skip reports whether err is the fault of the one item being read, and if
// so records it as unread, so the page carries on without it. A rate limit,
// a refusal (401, or 403 for a repository the connection can't read), a
// renamed repository (the 301 Client.transferred keeps) or a failed
// connection would meet every item, so it fails the page instead.
func (n *normalizer) skip(item string, err error) bool {
	u := extension.UnreadItem{ID: item, Code: "unreadable"}
	var status *StatusError
	var limit *RateLimitError
	switch {
	case errors.As(err, &limit), IsStatus(err, http.StatusUnauthorized), IsStatus(err, http.StatusForbidden), IsStatus(err, http.StatusMovedPermanently):
		return false
	case errors.As(err, &status):
		u.Code, u.Message = "http_"+strconv.Itoa(status.Status), status.Error()
	case errors.Is(err, errUnreadable):
		u.Message = err.Error()
	default:
		return false
	}
	n.unread = append(n.unread, u)
	return true
}

// byConnection reports whether user is this connection's own App bot, the
// identity its agents' writes (github.issue.create) go out as. Only a Bot
// is looked up; an identity that can't be resolved reads as not ours, so
// admission fails closed and a later observation, once it resolves, admits.
func (n *normalizer) byConnection(ctx context.Context, user rawUser) bool {
	if user.Type != "Bot" || user.Login == "" || n.c == nil {
		return false
	}
	n.m.mu.Lock()
	login, read := n.m.writer, n.m.writerRead
	n.m.mu.Unlock()
	if !read {
		var err error
		if login, err = n.c.WriterBot(ctx, n.s.Repo); err != nil {
			login = ""
		}
		n.m.mu.Lock()
		n.m.writer, n.m.writerRead = login, true
		n.m.mu.Unlock()
	}
	return login != "" && strings.EqualFold(login, user.Login)
}

// association is what the author of an item is to the repository, as the API
// tells this connection, which is how a scan reads it. A webhook's body has
// the public's view: GitHub says a member whose org membership is private is a
// CONTRIBUTOR there, and a MEMBER to a connection that may see it. Taking the
// body's word would make a second version of every such item, and admit its
// author by one way in and not the other (#1418). So for an item a webhook
// brought (pushed) the API is asked, unless the body already says all there is
// to say: an OWNER or a MEMBER, or a bot, which can't be a member.
//
// When GitHub can't say, this is the body's word, and an error if it may yet
// say.
func (n *normalizer) association(ctx context.Context, user rawUser, said, pushed string) (string, error) {
	if pushed == "" || user.Type == "Bot" || user.Login == "" || n.c == nil || strings.EqualFold(said, "OWNER") || strings.EqualFold(said, "MEMBER") {
		return said, nil
	}
	n.m.mu.Lock()
	r, read := n.m.associations[pushed]
	n.m.mu.Unlock()
	if read {
		return r.association, r.err
	}
	var err error
	if r.association, err = n.c.Association(ctx, n.s.Repo, pushed); err != nil || r.association == "" {
		r.association = said
	}
	if passes(err) {
		r.err = err
	}
	n.m.mu.Lock()
	n.m.associations[pushed] = r
	n.m.mu.Unlock()
	return r.association, r.err
}

// permission reads a person's permission on the repository when their
// association alone wouldn't admit them but COLLABORATOR would, on an
// open issue or PR (a closed one is never claimed; its reopening is a new
// observation, which reads it): GitHub
// reports a member whose org membership is private as CONTRIBUTOR (or
// NONE) to an App, though their access is the same (#432). It returns ""
// when no read is needed or the read fails, so admission fails closed and
// a later observation, once it resolves, admits.
func (n *normalizer) permission(ctx context.Context, user rawUser, association, state string) string {
	if !n.needsPermission(user.Type, user.Login, association, state) {
		return ""
	}
	perm, _ := n.readPermission(ctx, user.Login)
	return perm
}

// readPermission is login's permission on the repository, read once: "" when
// GitHub won't say, and an error when it can't for now.
func (n *normalizer) readPermission(ctx context.Context, login string) (string, error) {
	key := strings.ToLower(login)
	n.m.mu.Lock()
	r, read := n.m.permissions[key]
	n.m.mu.Unlock()
	if read {
		return r.level, r.err
	}
	level, err := n.c.CollaboratorPermission(ctx, n.s.Repo, login)
	if err != nil {
		level = ""
		if !passes(err) {
			err = nil
		}
	}
	n.m.mu.Lock()
	n.m.permissions[key] = permissionRead{level, err}
	n.m.permissionReads++
	n.m.mu.Unlock()
	return level, err
}

// needsPermission reports whether admission needs an author's repository
// permission: an open issue or PR by a person whose association alone
// wouldn't admit them but COLLABORATOR would.
func (n *normalizer) needsPermission(userType, login, association, state string) bool {
	authors := n.s.Authors
	return state == "open" && userType != "Bot" && login != "" && n.c != nil && !slices.Contains(authors, AnyAuthor) &&
		slices.Contains(authors, CollaboratorAssociation) && !slices.Contains(authors, strings.ToUpper(association))
}

// permissionReads is how many permission reads the normalizer has made.
func (n *normalizer) permissionReads() int {
	n.m.mu.Lock()
	defer n.m.mu.Unlock()
	return n.m.permissionReads
}

func (n *normalizer) issue(ctx context.Context, repo string, number int) (rawIssue, error) {
	key := repo + "#" + strconv.Itoa(number)
	n.m.mu.Lock()
	i, ok := n.m.issues[key]
	gone := n.m.notFound["issue:"+key]
	n.m.mu.Unlock()
	if gone {
		return i, errGone
	}
	if ok {
		return i, nil
	}
	i, err := n.c.Issue(ctx, repo, number)
	if IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusGone) {
		n.m.mu.Lock()
		n.m.notFound["issue:"+key] = true
		n.m.mu.Unlock()
		return i, errGone
	}
	if err != nil {
		return i, err
	}
	n.m.mu.Lock()
	n.m.issues[key] = i
	n.m.mu.Unlock()
	return i, nil
}

func (n *normalizer) pull(ctx context.Context, number int) (rawPull, error) {
	n.m.mu.Lock()
	p, ok := n.m.pulls[number]
	gone := n.m.notFound["pull:"+strconv.Itoa(number)]
	n.m.mu.Unlock()
	if gone {
		return p, errGone
	}
	if ok {
		return p, nil
	}
	p, err := n.c.Pull(ctx, n.s.Repo, number)
	if IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusGone) {
		n.m.mu.Lock()
		n.m.notFound["pull:"+strconv.Itoa(number)] = true
		n.m.mu.Unlock()
		return p, errGone
	}
	if err != nil {
		return p, err
	}
	n.remember(p)
	return p, nil
}

// pullsAt is the numbers of the open PRs whose head commit sha is, none for
// one the repository doesn't have.
func (n *normalizer) pullsAt(ctx context.Context, sha string) ([]int, error) {
	n.m.mu.Lock()
	numbers, ok := n.m.pullsAt[sha]
	n.m.mu.Unlock()
	if ok {
		return numbers, nil
	}
	pulls, err := n.c.pullsForCommit(ctx, n.s.Repo, sha)
	if err != nil && !IsStatus(err, http.StatusNotFound) && !IsStatus(err, http.StatusUnprocessableEntity) {
		return nil, err
	}
	for _, p := range pulls {
		// GitHub also lists the PRs whose history has the commit, such as the
		// merged one of each commit on the base branch.
		if p.State == "open" && p.Head.SHA == sha {
			numbers = append(numbers, p.Number)
		}
	}
	slices.Sort(numbers)
	n.m.mu.Lock()
	n.m.pullsAt[sha] = numbers
	n.m.mu.Unlock()
	return numbers, nil
}

func (n *normalizer) remember(p rawPull) {
	n.m.mu.Lock()
	n.m.pulls[p.Number] = p
	n.m.mu.Unlock()
}

func (n *normalizer) reopenings(ctx context.Context, repo string, number int) ([]rawIssueEvent, error) {
	key := repo + "#" + strconv.Itoa(number)
	n.m.mu.Lock()
	r, ok := n.m.reopens[key]
	n.m.mu.Unlock()
	if ok {
		return r, nil
	}
	r, err := n.c.reopenings(ctx, repo, number)
	if IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusGone) {
		return nil, errGone
	}
	if err != nil {
		return nil, err
	}
	sort.SliceStable(r, func(i, j int) bool {
		if !r[i].CreatedAt.Equal(r[j].CreatedAt) {
			return r[i].CreatedAt.Before(r[j].CreatedAt)
		}
		return r[i].ID < r[j].ID
	})
	n.m.mu.Lock()
	n.m.reopens[key] = r
	n.m.mu.Unlock()
	return r, nil
}

// generation resolves an issue's reopen generation at a time (zero: latest).
// The answer depends only on immutable history (reopened events), so push and
// reconcile agree. An open issue whose state_reason is not "reopened" has
// never been reopened and needs no history read.
func (n *normalizer) generation(ctx context.Context, repo string, issue rawIssue, at time.Time) (gen, predecessor string, reopenedAt time.Time, err error) {
	if issue.State == "open" && !strings.EqualFold(issue.StateReason, "reopened") {
		return "", "", time.Time{}, nil
	}
	events, err := n.reopenings(ctx, repo, issue.Number)
	if err != nil {
		return "", "", time.Time{}, err
	}
	for _, e := range events {
		if !at.IsZero() && e.CreatedAt.After(at) {
			break
		}
		predecessor = IssueKey(issue.Number, gen)
		gen, reopenedAt = generationOf(e), e.CreatedAt
	}
	return gen, predecessor, reopenedAt, nil
}

// generationOf is the generation a reopening starts.
func generationOf(reopened rawIssueEvent) string {
	return "reopen-" + strconv.FormatInt(reopened.ID, 10)
}

// reopenedSince reports whether i, read while the issue was closed, is out of
// date: the issue has been reopened. GitHub gives whole seconds, so a reopening
// in the second of the close may have come before it, and counts too: a scan
// sees an issue that is still closed.
func (n *normalizer) reopenedSince(ctx context.Context, i rawIssue) (bool, error) {
	if i.State != "closed" || i.ClosedAt == nil {
		return false, nil
	}
	reopened, err := n.reopenings(ctx, n.s.Repo, i.Number)
	if err != nil || len(reopened) == 0 {
		return false, err
	}
	return !reopened[len(reopened)-1].CreatedAt.Before(*i.ClosedAt), nil
}

// endsFrom is the earliest a merge or close of PR p counts, by GitHub's clock:
// when p was last reopened, since a close from before then is over. Nil is any.
func (n *normalizer) endsFrom(ctx context.Context, p rawPull) (*time.Time, error) {
	reopened, err := n.reopenings(ctx, n.s.Repo, p.Number)
	if err != nil || len(reopened) == 0 {
		return nil, err
	}
	at := reopened[len(reopened)-1].CreatedAt.UTC()
	if p.State == "open" {
		// GitHub gives whole seconds, so a PR closed and reopened within one
		// has both at the same time. It is open, so that close came first.
		at = at.Add(time.Second)
	}
	return &at, nil
}

// observation builds a canonical observation. The version hashes the whole
// normalized envelope, so any change is a new version and identical state is
// the same version (and delivery) from either transport.
func (n *normalizer) observation(item, typ string, key domain.CorrelationKey, occurred time.Time, schema string, payload any) (extension.Observation, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return extension.Observation{}, err
	}
	occurred = occurred.UTC()
	version := digest(typ, key.Source, key.ExternalID, occurred.Format(time.RFC3339Nano), schema, string(data))[:32]
	delivery := item + "@" + version
	k := key
	return extension.Observation{ID: item, Version: version, Event: domain.Event{
		ID: domain.ID("github-" + digest(n.s.Namespace, delivery)[:40]), Type: typ, Source: n.s.Namespace, DeliveryID: delivery,
		OccurredAt: occurred, ReceivedAt: n.received, CorrelationKey: &k, Data: domain.Payload{Schema: schema, Data: data},
	}}, nil
}

func (n *normalizer) labels(ls []rawLabel) []string {
	skip := map[string]bool{}
	for _, s := range n.s.Labels.Statuses() {
		skip[strings.ToLower(s)] = true
	}
	out := []string{}
	for _, l := range ls {
		if !skip[strings.ToLower(l.Name)] {
			out = append(out, l.Name)
		}
	}
	sort.Strings(out)
	return out
}

// issueObservation normalizes a (non-PR) issue of the tracked repository. One
// read while it was closed is of the generation that ended then, though it may
// have been reopened since.
func (n *normalizer) issueObservation(ctx context.Context, i rawIssue) (extension.Observation, error) {
	var at time.Time
	if i.State == "closed" && i.ClosedAt != nil {
		at = *i.ClosedAt
	}
	gen, pred, reopenedAt, err := n.generation(ctx, n.s.Repo, i, at)
	if err != nil {
		return extension.Observation{}, err
	}
	// News of an issue isn't held up for its author: if the API can't say now
	// what it will say to the next scan, that scan observes the issue again.
	association, _ := n.association(ctx, i.User, i.Association, i.pushed)
	p := IssuePayload{Repo: n.s.Repo, Number: i.Number, Title: i.Title, Body: i.Body, State: i.State, StateReason: i.StateReason,
		Labels: n.labels(i.Labels), Assignees: []string{}, Author: i.User.Login, AuthorType: i.User.Type,
		AuthorAssociation: association, AuthorPermission: n.permission(ctx, i.User, association, i.State), ByConnection: n.byConnection(ctx, i.User), OtherAccount: i.State == "open" && n.names.other(i.User), URL: i.HTMLURL,
		CreatedAt: utc(i.CreatedAt), ClosedAt: utcPtr(i.ClosedAt), Generation: gen, Predecessor: pred}
	if i.State != "closed" {
		p.ClosedAt = nil
	}
	for _, a := range i.Assignees {
		p.Assignees = append(p.Assignees, a.Login)
	}
	sort.Strings(p.Assignees)
	if i.Milestone != nil {
		p.Milestone = i.Milestone.Title
	}
	if i.Type != nil {
		p.IssueType = i.Type.Name
	}
	typ, occurred := TypeIssueOpen, i.CreatedAt
	switch {
	case i.State == "closed":
		typ = TypeIssueClosed
		if p.ClosedAt != nil {
			occurred = *p.ClosedAt
		}
	case gen != "":
		occurred = reopenedAt
	}
	// A repository's own issues are always keyed in its own namespace (equal
	// to the tracker namespace unless a shared tracker is configured).
	key := domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueKey(i.Number, gen)}
	return n.observation("issue/"+strconv.Itoa(i.Number), typ, key, occurred, SchemaIssue, p)
}

// endedObservation is the close of an issue's earlier generation, which
// reopened ended, for one that nobody saw while the issue was closed. It says
// only what the issue's history does. What the issue said when it closed isn't
// known, and what it says now is the reopened issue's. So every reading of it
// is the same observation too, however the issue changes. It is an item of its
// own, beside the issue's current state.
func (n *normalizer) endedObservation(i rawIssue, gen, predecessor string, reopened time.Time) (extension.Observation, error) {
	reopened = reopened.UTC()
	p := IssuePayload{Repo: n.s.Repo, Number: i.Number, State: "closed", Labels: []string{}, Assignees: []string{}, URL: i.HTMLURL,
		CreatedAt: utc(i.CreatedAt), Generation: gen, Predecessor: predecessor, ReopenedAt: &reopened}
	key := domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueKey(i.Number, gen)}
	return n.observation(key.ExternalID+"/closed", TypeIssueClosed, key, reopened, SchemaIssue, p)
}

var refsPattern = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?|refs?)\s+([\w.-]+/[\w.-]+)?#(\d+)\b`)

// pullIssue finds the tracker issue a PR names: its branch, then a
// closing/reference keyword in its body. A shared tracker accepts only
// owner/repo#N references naming it, since a bare #N names this repository.
func (n *normalizer) pullIssue(p rawPull) (int, bool) {
	if v, ok := n.branchIssue(p); ok {
		return v, true
	}
	if refs := bodyRefs(n.s, p.Body); len(refs) > 0 {
		return refs[0], true
	}
	return 0, false
}

// branchIssue is the tracker issue whose branch a PR is from.
func (n *normalizer) branchIssue(p rawPull) (int, bool) {
	if n.s.Branch == nil {
		return 0, false
	}
	m := n.s.Branch.FindStringSubmatch(p.Head.Ref)
	if m == nil {
		return 0, false
	}
	return parseNumber(m[1])
}

// bodyRefs is every tracker issue a PR body names with a closing or
// reference keyword (`Closes #N`, `Refs #N`), in order.
func bodyRefs(s Settings, body string) []int {
	var out []int
	for _, m := range refsPattern.FindAllStringSubmatch(body, -1) {
		if v, ok := parseNumber(m[2]); ok && inTracker(s, m[1]) {
			out = append(out, v)
		}
	}
	return out
}

// closingRef matches what makes GitHub close an issue on merge: a closing
// keyword, with or without a colon, then the issue as #N, owner/repo#N or
// its link. Its groups are the repository (one for each form) and the number.
const closingRef = `\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?[ \t]+(?:([\w.-]+/[\w.-]+)?#|https?://[^/\s]+/([\w.-]+/[\w.-]+)/issues/)(\d+)\b`

var (
	closingPattern = regexp.MustCompile(`(?i)` + closingRef)
	// A line that holds nothing but the link, with the blank lines after it.
	closingLine = regexp.MustCompile(`(?im)^[ \t]*` + closingRef + `\.?[ \t]*(?:\n+|\z)`)
	refsLine    = regexp.MustCompile(`(?im)^[ \t]*\brefs?[ \t]+([\w.-]+/[\w.-]+)?()#(\d+)\b\.?[ \t]*(?:\n+|\z)`)
)

// namesIssue reports whether a match of one of those patterns names the
// tracker's issue number, by the same rule as bodyRefs.
func namesIssue(s Settings, m []string, number int) bool {
	v, ok := parseNumber(m[3])
	return ok && v == number && inTracker(s, m[1]+m[2])
}

// inTracker reports whether an issue reference naming repo ("" for a bare
// #N) is to the tracker: a bare one names the PR's own repository.
func inTracker(s Settings, repo string) bool {
	if s.SharedTracker {
		return strings.EqualFold(repo, s.TrackerRepo)
	}
	return repo == "" || strings.EqualFold(repo, s.Repo)
}

// closesIssue reports whether merging a PR with this body closes the issue.
func closesIssue(s Settings, number int, body string) bool {
	for _, m := range closingPattern.FindAllStringSubmatch(body, -1) {
		if namesIssue(s, m, number) {
			return true
		}
	}
	return false
}

// rewriteLinks replaces each match of pattern that names the issue.
func rewriteLinks(s Settings, number int, body string, pattern *regexp.Regexp, with string) string {
	return pattern.ReplaceAllStringFunc(body, func(match string) string {
		if namesIssue(s, pattern.FindStringSubmatch(match), number) {
			return with
		}
		return match
	})
}

// forked reports whether a PR's head is in another repository, or in a fork
// since deleted.
func (s Settings) forked(p rawPull) bool {
	return p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, s.Repo)
}

// owned reports whether Work holds PR p's own key, as Work does for a PR it
// opened that isn't from its issue's branch (TypePullOwned). Finished Work keeps its keys, so
// once a PR is owned it stays so.
func (n *normalizer) owned(ctx context.Context, p rawPull) (bool, error) {
	if n.held == nil {
		return false, nil
	}
	return n.held(ctx, n.ownKey(p))
}

// ownKey is the key of PR p itself, whatever issue it names.
func (n *normalizer) ownKey(p rawPull) domain.CorrelationKey {
	return domain.CorrelationKey{Source: n.s.Namespace, ExternalID: PullKey(p.Number)}
}

// joins reports whether PR p is one of the PRs of the issue it names, whose
// key is issue. Anyone can open a PR whose branch or body names an issue, so
// its head is in the repository, which only someone who can push there makes,
// or admit.forks is on, or its author is admitted.
//
// A PR that is owned doesn't join an issue its body names: anyone may edit the
// body, and its news stays with the agent that opened it (#1426). One on an
// issue's branch joins all the same, because an agent chooses the keys of the
// child Work it creates and could otherwise take the PR from its issue.
func (n *normalizer) joins(ctx context.Context, p rawPull, issue domain.CorrelationKey) (bool, error) {
	if _, ok := n.branchIssue(p); !ok {
		if owned, err := n.owned(ctx, p); err != nil || owned {
			return false, err
		}
	}
	if n.s.Forks || !n.s.forked(p) {
		return true, nil
	}
	admitted, unread := n.admits(ctx, p.User, p.Association, p.pushed)
	if admitted || n.named == nil {
		return admitted, unread
	}
	named, err := n.named(ctx, issue)
	if err != nil {
		return false, err
	}
	if namesLogin(named, p.User.Login) && !n.names.other(p.User) {
		return true, nil
	}
	return false, unread
}

// pullKey correlates a PR (and everything on it) with its tracker issue's
// generation current when the PR was created, else, as for one that doesn't
// join the issue (joins), with the PR itself. This is the PR-to-issue
// attachment, derived identically by push and reconcile.
func (n *normalizer) pullKey(ctx context.Context, p rawPull) (domain.CorrelationKey, *IssueRef, error) {
	if number, ok := n.pullIssue(p); ok {
		var gen string
		issue, err := n.issue(ctx, n.s.TrackerRepo, number)
		joins := err == nil && issue.PullRequest == nil
		if joins {
			gen, _, _, err = n.generation(ctx, n.s.TrackerRepo, issue, p.CreatedAt)
		}
		key := domain.CorrelationKey{Source: n.s.TrackerNS, ExternalID: IssueKey(number, gen)}
		if joins && err == nil {
			joins, err = n.joins(ctx, p, key)
		}
		if joins && err == nil {
			return key, &IssueRef{Repo: n.s.TrackerRepo, Number: number}, nil
		}
		if err != nil && !errors.Is(err, errGone) {
			return domain.CorrelationKey{}, nil, err
		}
	}
	return n.ownKey(p), nil, nil
}

func (n *normalizer) pullObservation(ctx context.Context, p rawPull) (extension.Observation, error) {
	key, ref, err := n.pullKey(ctx, p)
	if err != nil {
		return extension.Observation{}, err
	}
	association, _ := n.association(ctx, p.User, p.Association, p.pushed) // as in issueObservation
	merged := p.MergedAt != nil
	payload := PullPayload{Repo: n.s.Repo, Number: p.Number, Title: p.Title, Body: p.Body, State: p.State, Merged: merged,
		MergedAt: utcPtr(p.MergedAt), ClosedAt: utcPtr(p.ClosedAt), Draft: p.Draft, HeadRef: p.Head.Ref, HeadSHA: p.Head.SHA,
		BaseRef: p.Base.Ref, Labels: n.labels(p.Labels), Author: p.User.Login,
		AuthorType: p.User.Type, AuthorAssociation: association, AuthorPermission: n.permission(ctx, p.User, association, p.State), ByConnection: n.byConnection(ctx, p.User), OtherAccount: p.State == "open" && n.names.other(p.User), Fork: n.s.forked(p),
		URL: p.HTMLURL, CreatedAt: utc(p.CreatedAt), Issue: ref}
	if p.State != "closed" {
		payload.ClosedAt, payload.MergedAt, payload.Merged = nil, nil, false
	}
	// Said only of a branch the name alone doesn't show to be the issue's, and of
	// an open PR, so that the events of any other stay what they were.
	if number, ok := n.branchIssue(p); ok && ref != nil && ref.Number == number && p.State == "open" && p.Head.Ref != issueBranch(number) {
		payload.IssueBranch = true
	}
	typ, occurred := TypePullOpen, p.CreatedAt
	switch {
	case payload.Merged:
		typ, occurred = TypePullMerged, *payload.MergedAt
	case p.State == "closed":
		typ = TypePullClosed
		if payload.ClosedAt != nil {
			occurred = *payload.ClosedAt
		}
	}
	return n.observation("pr/"+strconv.Itoa(p.Number), typ, key, occurred, SchemaPull, payload)
}

// conflictsKey is the key PR p's conflicts are observed under, and whether
// they are: only a PR that belongs to an issue or that Work opened has an
// agent to tell, unless the entry tracks every PR.
func (n *normalizer) conflictsKey(ctx context.Context, p rawPull) (key domain.CorrelationKey, told bool, err error) {
	key, ref, err := n.pullKey(ctx, p)
	if err != nil || ref != nil || n.s.TrackPulls {
		return key, err == nil, err
	}
	told, err = n.owned(ctx, p)
	return key, told, err
}

// conflictsObservation reports an open PR GitHub says cannot merge
// (mergeable false: its head conflicts with its base). p must come from a
// single PR's read or a webhook body, which carry mergeable. A PR that is
// mergeable, or whose mergeability GitHub has not worked out yet, observes
// nothing; the next read catches it. The occurrence is the head's commit
// time, so push and reconcile agree; a failed commit read is "not yet".
func (n *normalizer) conflictsObservation(ctx context.Context, p rawPull) (extension.Observation, bool, error) {
	if p.State != "open" || p.Head.SHA == "" || p.Mergeable == nil || *p.Mergeable {
		return extension.Observation{}, false, nil
	}
	key, told, err := n.conflictsKey(ctx, p)
	if err != nil || !told {
		return extension.Observation{}, false, err
	}
	at, err := n.c.CommitTime(ctx, n.s.Repo, p.Head.SHA)
	if err != nil || at.IsZero() {
		return extension.Observation{}, false, nil
	}
	out := ConflictsPayload{Repo: n.s.Repo, Number: p.Number, HeadSHA: p.Head.SHA, BaseRef: p.Base.Ref, URL: p.HTMLURL}
	o, err := n.observation("pr/"+strconv.Itoa(p.Number)+"/conflicts", TypePullConflicts, key, at, SchemaConflict, out)
	return o, err == nil, err
}

func commentType(body string, user rawUser) (string, *Agent) {
	if a := ParseAgent(body); a != nil {
		return TypeCommentAgent, a
	}
	if user.Type == "Bot" {
		return TypeCommentBot, nil
	}
	return TypeCommentHuman, nil
}

func firstTime(ts ...*time.Time) time.Time {
	for _, t := range ts {
		if t != nil && !t.IsZero() {
			return t.UTC()
		}
	}
	return time.Time{}
}

// commentItem is the item ID of a comment or review. Items nest under their
// issue or PR: the runtime publishes a generation's changes in lexical item
// order, so a newly observed issue (which may create Work) precedes the
// comments that become its input.
func commentItem(kind string, number int, id int64) string {
	parent, name := "pr/", "/comment/"
	switch kind {
	case KindIssue:
		parent = "issue/"
	case KindReview:
		name = "/review/"
	case KindReviewComment:
		name = "/review_comment/"
	}
	return parent + strconv.Itoa(number) + name + strconv.FormatInt(id, 10)
}

func (n *normalizer) commentObservation(ctx context.Context, kind string, number int, c rawComment, key domain.CorrelationKey) (extension.Observation, error) {
	typ, agent := commentType(c.Body, c.User)
	created := firstTime(c.CreatedAt, c.SubmittedAt, c.UpdatedAt)
	updated := firstTime(c.UpdatedAt, c.SubmittedAt, c.CreatedAt)
	p := CommentPayload{Repo: n.s.Repo, ID: c.ID, Kind: kind, Number: number, Author: c.User.Login, AuthorType: c.User.Type,
		Body: c.Body, URL: c.HTMLURL, CreatedAt: created, UpdatedAt: updated, Edited: updated.After(created), Agent: agent}
	item := commentItem(kind, number, c.ID)
	switch kind {
	case KindReview:
		// A review carries no commit: GitHub moves a review's commit_id to
		// the PR's new head when a force-push drops the commit it was
		// submitted on, and reviews have no original_commit_id to fall back
		// on, so it would make a new version of an unchanged review and hand
		// it to the agent again (#408).
		p.State = c.State
		created = firstTime(c.SubmittedAt, c.CreatedAt)
		p.CreatedAt, p.UpdatedAt, p.Edited = created, created, false
		updated = created
		if strings.TrimSpace(c.Body) == "" {
			// An approval with no text is an item of its own, so text its
			// author adds later is still the review's first and is heard.
			item += "/approval"
		}
	case KindReviewComment:
		// An inline comment is observed where it was made: commit_id and
		// line follow the PR's head, so a push that moves the anchor would
		// otherwise be a new version of an unchanged comment and hand it to
		// the agent again (#402).
		p.Path, p.InReplyTo, p.CommitID = c.Path, c.InReplyTo, c.CommitID
		if c.OriginalCommitID != "" {
			p.CommitID = c.OriginalCommitID
		}
		if c.OriginalLine != nil {
			p.Line = *c.OriginalLine
		} else if c.Line != nil {
			p.Line = *c.Line
		}
	}
	if updated.IsZero() {
		return extension.Observation{}, fmt.Errorf("%w: comment without timestamps", errUnreadable)
	}
	// Threads are resolved and reopened later without the review changing,
	// so what it closes is read once, or each scan would make it a new
	// version (#408).
	mayClose := false
	if p.approves() && n.closes != nil {
		replies, observed, err := n.closes(ctx, item)
		if err != nil {
			return extension.Observation{}, err
		}
		p.Closes, mayClose = replies, !observed
	}
	as := func(at Standing, edited bool) (extension.Observation, error) {
		v := p
		v.Standing, v.Edited = at, p.Edited || edited
		o, err := n.observation(item, typ, key, updated, SchemaComment, v)
		// Only a route can say that the Work's own names them (heard).
		o.Event.RouteOnly = !at.admitted()
		return o, err
	}
	at, accepted, err := n.acceptedStanding(ctx, kind, as)
	if err == nil && !accepted {
		at, err = n.commentStanding(ctx, typ, c)
	}
	if err != nil {
		return extension.Observation{}, err
	}
	if mayClose && !accepted {
		p.Closes = n.closedReplies(ctx, number, c)
	}
	return as(at, false)
}

// conversationComment normalizes an issue/PR conversation comment given its
// parent issue object (the issue face of a PR for PR conversations).
func (n *normalizer) conversationComment(ctx context.Context, parent rawIssue, c rawComment) (extension.Observation, error) {
	if parent.PullRequest != nil {
		p, err := n.pull(ctx, parent.Number)
		if err != nil {
			return extension.Observation{}, err
		}
		key, _, err := n.pullKey(ctx, p)
		if err != nil {
			return extension.Observation{}, err
		}
		return n.commentObservation(ctx, KindPullRequest, parent.Number, c, key)
	}
	if n.s.SharedTracker {
		// A code repository's own issues are outside a shared tracker's claims.
		return n.commentObservation(ctx, KindIssue, parent.Number, c, domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueKey(parent.Number, "")})
	}
	gen, _, _, err := n.generation(ctx, n.s.Repo, parent, firstTime(c.CreatedAt, c.UpdatedAt))
	if err != nil {
		return extension.Observation{}, err
	}
	return n.commentObservation(ctx, KindIssue, parent.Number, c, domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueKey(parent.Number, gen)})
}

func (n *normalizer) pullComment(ctx context.Context, kind string, number int, c rawComment) (extension.Observation, error) {
	p, err := n.pull(ctx, number)
	if err != nil {
		return extension.Observation{}, err
	}
	key, _, err := n.pullKey(ctx, p)
	if err != nil {
		return extension.Observation{}, err
	}
	return n.commentObservation(ctx, kind, number, c, key)
}

var badConclusions = map[string]bool{"failure": true, "timed_out": true, "cancelled": true, "action_required": true, "startup_failure": true}

// checksPayload is what the runs and statuses of a PR's head say, and when the
// latest of them started or finished. It sorts them.
func (n *normalizer) checksPayload(p rawPull, h headChecks) (out ChecksPayload, occurred time.Time) {
	runs, statuses := h.runs, h.statuses
	out = ChecksPayload{Repo: n.s.Repo, Number: p.Number, SHA: p.Head.SHA, Complete: true, Failed: []string{}, Runs: []CheckRun{}}
	failed := map[string]bool{}
	later := func(ts ...*time.Time) {
		for _, t := range ts {
			if t != nil && t.After(occurred) {
				occurred = t.UTC()
			}
		}
	}
	sort.SliceStable(runs, func(i, j int) bool {
		if runs[i].Name != runs[j].Name {
			return runs[i].Name < runs[j].Name
		}
		return runs[i].ID < runs[j].ID
	})
	sort.SliceStable(statuses, func(i, j int) bool {
		if statuses[i].Context != statuses[j].Context {
			return statuses[i].Context < statuses[j].Context
		}
		return statuses[i].ID < statuses[j].ID
	})
	for _, r := range runs {
		state := "success"
		switch {
		case r.Status != "completed":
			state, out.Complete = "pending", false
		case badConclusions[r.Conclusion]:
			state = "failure"
			if !failed[r.Name] {
				failed[r.Name] = true
				out.Failed = append(out.Failed, r.Name)
			}
		case r.Conclusion == "success" && r.DetailsURL != "" && n.s.Preview != nil && n.s.Preview.MatchString(r.Name):
			out.Preview = r.DetailsURL
		}
		link := r.HTMLURL
		if link == "" {
			link = r.DetailsURL
		}
		later(r.StartedAt, r.CompletedAt)
		out.Runs = append(out.Runs, CheckRun{Kind: "run", ID: r.ID, Name: r.Name, State: state, URL: link})
	}
	for _, s := range statuses {
		state := "success"
		switch s.State {
		case "pending":
			state, out.Complete = "pending", false
		case "failure", "error":
			state = "failure"
			if !failed[s.Context] {
				failed[s.Context] = true
				out.Failed = append(out.Failed, s.Context)
			}
		case "success":
			if s.TargetURL != "" && n.s.Preview != nil && n.s.Preview.MatchString(s.Context) {
				out.Preview = s.TargetURL
			}
		}
		later(s.CreatedAt, s.UpdatedAt)
		out.Runs = append(out.Runs, CheckRun{Kind: "status", ID: s.ID, Name: s.Context, State: state, URL: s.TargetURL})
	}
	return out, occurred
}

// checksObservation evaluates a PR head's runs and statuses.
// It reports false when there is nothing to observe yet. How the runs were
// read (checkState) matters: only with check runs are the base branch's
// required checks verified (08-01).
func (n *normalizer) checksObservation(ctx context.Context, p rawPull, h headChecks) (extension.Observation, bool, error) {
	if len(h.runs)+len(h.statuses) == 0 {
		return extension.Observation{}, false, nil
	}
	key, _, err := n.pullKey(ctx, p)
	if err != nil {
		return extension.Observation{}, false, err
	}
	out, occurred := n.checksPayload(p, h)
	if occurred.IsZero() {
		occurred = p.CreatedAt
	}
	typ := TypeChecksPending
	switch {
	case out.Complete && len(out.Failed) > 0:
		typ = TypeChecksFailed
	case out.Complete:
		typ = TypeChecksPassed
	}
	if out.Complete && h.from == RunsFromCheckRuns {
		// A required check that never started (a deploy skipped by
		// "[skip …]", say) is not a pass: hold the head as pending until
		// no_checks_minutes, then report which never reported.
		req, err := n.requiredChecks(ctx, p.Base.Ref)
		if err != nil {
			return extension.Observation{}, false, err
		}
		if out.Missing = missingChecks(out.Runs, req.Names); len(out.Missing) > 0 && typ == TypeChecksPassed {
			typ = TypeChecksPending
			due, ok, err := n.checksDue(ctx, p)
			if err != nil {
				return extension.Observation{}, false, err
			}
			if ok {
				typ = TypeChecksMissing
				if due.After(occurred) {
					occurred = due
				}
			}
		}
	}
	o, err := n.observation("pr/"+strconv.Itoa(p.Number)+"/checks", typ, key, occurred, SchemaChecks, out)
	return o, err == nil, err
}

// checksForPull reads and evaluates an open PR's current head.
func (n *normalizer) checksForPull(ctx context.Context, p rawPull) (extension.Observation, bool, error) {
	if p.State != "open" || p.Head.SHA == "" {
		return extension.Observation{}, false, nil
	}
	var h headChecks
	var err error
	if h.runs, h.statuses, h.from, err = n.c.checkState(ctx, n.s.Repo, p.Head.SHA, n.refused); err != nil {
		return extension.Observation{}, false, err
	}
	return n.checksObserved(ctx, p, h)
}

// checksObserved evaluates what was read of an open PR's current head.
func (n *normalizer) checksObserved(ctx context.Context, p rawPull, h headChecks) (extension.Observation, bool, error) {
	if len(h.runs)+len(h.statuses) == 0 {
		if h.from == RunsUnreadable {
			// Neither check runs nor workflow runs are readable with this
			// credential, so "no checks" cannot be told apart from checks
			// it may not see: observe nothing rather than a false none.
			return extension.Observation{}, false, nil
		}
		return n.noChecksObservation(ctx, p, h.from)
	}
	return n.checksObservation(ctx, p, h)
}

// checksDue reports when a head still short of checks stops being waited
// on: its commit time plus NoChecks, once the
// normalizer's receive time has reached it. The commit time makes it
// deterministic, so push and reconcile agree once both see it. It is a
// latency signal only, so a failed commit read is "not yet" rather than a
// failed scan, unless the normalizer is exact. One GitHub refuses is "not yet"
// for both: the scan is refused it too, so it never reports the head.
// NoChecks disabled (-1) never stops waiting.
func (n *normalizer) checksDue(ctx context.Context, p rawPull) (time.Time, bool, error) {
	if n.s.NoChecks <= 0 || n.received.IsZero() {
		return time.Time{}, false, nil
	}
	at, err := n.c.CommitTime(ctx, n.s.Repo, p.Head.SHA)
	if err != nil && n.exact && !refused(err) {
		return time.Time{}, false, err
	}
	if err != nil || at.IsZero() || n.received.Sub(at) < n.s.NoChecks {
		return time.Time{}, false, nil
	}
	return at.Add(n.s.NoChecks), true, nil
}

// noChecksObservation reports a head with no checks at all once checksDue
// says it is no longer waited on: a repository without CI is not waited on
// for ever. When the base branch requires checks, none of them reported, so
// the head is github.checks.missing naming every required check rather than
// "no checks ran". Before then nothing is observed.
func (n *normalizer) noChecksObservation(ctx context.Context, p rawPull, from string) (extension.Observation, bool, error) {
	due, ok, err := n.checksDue(ctx, p)
	if err != nil || !ok {
		return extension.Observation{}, false, err
	}
	key, _, err := n.pullKey(ctx, p)
	if err != nil {
		return extension.Observation{}, false, err
	}
	out := ChecksPayload{Repo: n.s.Repo, Number: p.Number, SHA: p.Head.SHA, Complete: true, Failed: []string{}, Runs: []CheckRun{}, None: true}
	typ := TypeChecksNone
	if from == RunsFromCheckRuns {
		req, err := n.requiredChecks(ctx, p.Base.Ref)
		if err != nil {
			return extension.Observation{}, false, err
		}
		if len(req.Names) > 0 {
			typ, out.None, out.Missing = TypeChecksMissing, false, req.Names
		}
	}
	o, err := n.observation("pr/"+strconv.Itoa(p.Number)+"/checks", typ, key, due, SchemaChecks, out)
	return o, err == nil, err
}

// observedReview reports whether a review is observed. A pending review is a
// private draft. A dismissed one is feedback that no longer stands, and
// dismissing it is not new feedback. An approval says something without any
// text, so it is observed with none, from approvalsSince on. Any other review
// without a body carries nothing to read (its inline comments are observed on
// their own): GitHub creates one around every inline comment and reply,
// including the agent's own, so observing it would wake waits with nothing.
// Webhooks write the state in lower case and the API in upper case.
func (n *normalizer) observedReview(r rawComment) bool {
	if r.ID == 0 || strings.EqualFold(r.State, "PENDING") || strings.EqualFold(r.State, "DISMISSED") {
		return false
	}
	return strings.TrimSpace(r.Body) != "" ||
		strings.EqualFold(r.State, "APPROVED") && !firstTime(r.SubmittedAt, r.CreatedAt).Before(n.approvalsSince)
}

// reviewObservations normalizes a PR's observed reviews (observedReview).
func (n *normalizer) reviewObservations(ctx context.Context, p rawPull) ([]extension.Observation, error) {
	reviews, err := n.c.Reviews(ctx, n.s.Repo, p.Number)
	if err != nil {
		return nil, err
	}
	key, _, err := n.pullKey(ctx, p)
	if err != nil {
		return nil, err
	}
	var out []extension.Observation
	for _, r := range reviews {
		if !n.observedReview(r) {
			continue
		}
		o, err := n.commentObservation(ctx, KindReview, p.Number, r, key)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

var trailingNumber = regexp.MustCompile(`/(?:issues|pulls)/([0-9]+)$`)

func numberFromURL(u string) (int, bool) {
	m := trailingNumber.FindStringSubmatch(u)
	if m == nil {
		return 0, false
	}
	return parseNumber(m[1])
}
