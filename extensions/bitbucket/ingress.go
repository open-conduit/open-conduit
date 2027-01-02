package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// Event families. Types name observed state, not webhook actions.
const (
	TypePullOpen      = "bitbucket.pull_request.open"
	TypePullClosed    = "bitbucket.pull_request.closed"
	TypePullMerged    = "bitbucket.pull_request.merged"
	TypeCommentHuman  = "bitbucket.comment.human"
	TypeCommentBot    = "bitbucket.comment.bot"
	TypeCommentAgent  = "bitbucket.comment.agent"
	TypeChecksPending = "bitbucket.checks.pending"
	TypeChecksPassed  = "bitbucket.checks.passed"
	TypeChecksFailed  = "bitbucket.checks.failed"
	TypeDelivery      = "bitbucket.delivery"
)

// Payload schemas.
const (
	SchemaPull     = "bitbucket.pull_request.v1"
	SchemaComment  = "bitbucket.comment.v1"
	SchemaChecks   = "bitbucket.checks.v1"
	SchemaDelivery = "bitbucket.delivery.v1"
)

// DeliveryContentType marks a Delivery body produced by VerifyDelivery.
const DeliveryContentType = "application/vnd.open-conduit.bitbucket-delivery+json"

// Families declares every emitted family; only raw deliveries are one-shot.
func Families() []extension.EventFamily {
	var out []extension.EventFamily
	for _, t := range []string{TypePullOpen, TypePullClosed, TypePullMerged, TypeCommentHuman, TypeCommentBot, TypeCommentAgent, TypeChecksPending, TypeChecksPassed, TypeChecksFailed} {
		out = append(out, extension.EventFamily{Type: t, ReDerivable: true})
	}
	return append(out, extension.EventFamily{Type: TypeDelivery, Loss: tracker.DeliveryLoss})
}

// PullPayload is the canonical observed PR state. It omits the update time,
// so comments never create PR observations.
type PullPayload struct {
	Repo      string    `json:"repo"`
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	HeadRef   string    `json:"head_ref"`
	HeadSHA   string    `json:"head_sha"`
	BaseRef   string    `json:"base_ref"`
	Author    string    `json:"author,omitempty"`
	URL       string    `json:"url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// Issue is the tracker issue key the PR belongs to ("" for none).
	Issue string `json:"issue,omitempty"`
	// AuthorKind is what an author outside the team is to the workspace
	// (KindExternal, KindApp), on a PR of an issue. It is left out for
	// everyone else.
	AuthorKind string `json:"author_kind,omitempty"`
}

// CommentPayload is one PR comment (conversation or inline).
type CommentPayload struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	ID     int    `json:"id"`
	Author string `json:"author,omitempty"`
	// AuthorKind is as on PullPayload, whatever the PR.
	AuthorKind string         `json:"author_kind,omitempty"`
	Bot        bool           `json:"bot,omitempty"`
	Body       string         `json:"body"`
	URL        string         `json:"url,omitempty"`
	Path       string         `json:"path,omitempty"`
	Line       int            `json:"line,omitempty"`
	InReplyTo  int            `json:"in_reply_to,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	Edited     bool           `json:"edited,omitempty"`
	Agent      *tracker.Agent `json:"agent,omitempty"`
}

// CheckRun is one commit status.
type CheckRun struct {
	Name  string `json:"name"`
	State string `json:"state"`
	URL   string `json:"url,omitempty"`
}

// ChecksPayload is a PR head's combined commit status.
type ChecksPayload struct {
	Repo    string     `json:"repo"`
	Number  int        `json:"number"`
	SHA     string     `json:"sha"`
	State   string     `json:"state"`
	Runs    []CheckRun `json:"runs"`
	Failed  []string   `json:"failed,omitempty"`
	Preview string     `json:"preview,omitempty"`
}

// DeliveryPayload is a raw webhook delivery (one-shot).
type DeliveryPayload struct {
	Event    string `json:"event"`
	Delivery string `json:"delivery"`
	Number   int    `json:"number,omitempty"`
}

// PullKey is the correlation external ID of a PR no tracker issue claims.
func PullKey(number int) string { return "pr/" + strconv.Itoa(number) }

var pullKeyPattern = regexp.MustCompile(`^pr/([0-9]{1,12})$`)

// ParsePullKey extracts a PR number.
func ParsePullKey(id string) (int, bool) {
	m := pullKeyPattern.FindStringSubmatch(id)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// Generations reads what resolves tracker issue generations (the tracker's
// reopen history), once for each push or reconcile page, so a PR
// correlates with the issue's live Work. Nil, or an error, keys the base
// generation.
type Generations func(ctx context.Context) (GenerationAt, error)

// GenerationAt is the generation of issue key current at a time; "" is the
// base generation.
type GenerationAt func(key string, at time.Time) string

// envelope is the verified delivery handed to Push.
type envelope struct {
	ID      string `json:"id"`
	Event   string `json:"event"`
	PR      int    `json:"pr,omitempty"`
	Comment int    `json:"comment,omitempty"`
	SHA     string `json:"sha,omitempty"`
}

var (
	deliveryID = regexp.MustCompile(`^[A-Za-z0-9{}-]{1,128}$`)
	shaPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
)

// signature is the signature Bitbucket sent with a delivery, "" for none.
func signature(h http.Header) string {
	if sig := h.Get("X-Hub-Signature"); sig != "" {
		return sig
	}
	return h.Get("X-Hub-Signature-256")
}

// signed reports whether a request carries a signature at all. One that
// doesn't is refused before its secret is looked up.
func signed(h http.Header) bool { return signature(h) != "" }

// VerifyDelivery authenticates a raw webhook request (X-Hub-Signature,
// HMAC-SHA256) and wraps what it reports into the Delivery Push accepts.
func VerifyDelivery(s Settings, secret string, h http.Header, body []byte, received time.Time) (extension.Delivery, error) {
	if !tracker.VerifyHMAC(secret, body, signature(h)) {
		return extension.Delivery{}, tracker.ErrSignature
	}
	var p struct {
		PullRequest *struct {
			ID int `json:"id"`
		} `json:"pullrequest"`
		Comment *struct {
			ID int `json:"id"`
		} `json:"comment"`
		CommitStatus *struct {
			Commit struct {
				Hash string `json:"hash"`
			} `json:"commit"`
		} `json:"commit_status"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return extension.Delivery{}, extension.ErrInvalid
	}
	env := envelope{Event: h.Get("X-Event-Key")}
	if id := h.Get("X-Request-UUID"); deliveryID.MatchString(id) {
		env.ID = strings.Trim(id, "{}")
	} else {
		env.ID = tracker.Digest(string(body))[:32]
	}
	if p.Repository.FullName == "" || strings.EqualFold(p.Repository.FullName, s.Repo) {
		if p.PullRequest != nil {
			env.PR = p.PullRequest.ID
		}
		if p.Comment != nil {
			env.Comment = p.Comment.ID
		}
		if p.CommitStatus != nil && shaPattern.MatchString(p.CommitStatus.Commit.Hash) {
			env.SHA = p.CommitStatus.Commit.Hash
		}
	}
	wrapped, _ := json.Marshal(env)
	return extension.Delivery{ID: env.ID, ReceivedAt: received.UTC(), ContentType: DeliveryContentType, Body: wrapped}, nil
}

// IngressOptions tune scan pacing.
type IngressOptions struct {
	BatchUnits  int
	PageBudget  time.Duration
	MaxScanAge  time.Duration
	MaxRepeats  int
	Generations Generations
	// Store has the config whose admit is followed as it stands. Nil keeps to
	// the entry's settings.
	Store storage.Store
}

// Ingress is one repository's (push, reconcile) pair.
type Ingress struct {
	s   Settings
	c   *Client
	now func() time.Time
	o   IngressOptions

	mu       sync.Mutex
	answered map[string]int
	memoID   string
}

var _ extension.Ingress = (*Ingress)(nil)

// NewIngress binds an entry to a client.
func NewIngress(s Settings, c *Client, now func() time.Time, o IngressOptions) *Ingress {
	if now == nil {
		now = time.Now
	}
	if o.BatchUnits <= 0 {
		o.BatchUnits = 25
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
	return &Ingress{s: s, c: c, now: now, o: o, answered: map[string]int{}}
}

// Settings returns the bound settings.
func (g *Ingress) Settings() Settings { return g.s }

// Spec declares every family.
func (g *Ingress) Spec() extension.IngressSpec { return extension.IngressSpec{Families: Families()} }

func (g *Ingress) checkSource(src extension.Source) error {
	if src.Namespace != g.s.Namespace || string(src.ScopeID) != g.s.Scope {
		return extension.ErrInvalid
	}
	return nil
}

type normalizer struct {
	s Settings
	c *Client
	// outbox records the comments the entry's agents posted.
	outbox *tracker.Outbox
	gens   Generations
	// at is gens' resolver, read on the first PR that needs it.
	at       GenerationAt
	atErr    error
	read     bool
	received time.Time
}

// normalizer is one for a delivery or a page. Whom the entry admits follows
// the config as it is now, as it does for the route.
func (g *Ingress) normalizer(ctx context.Context, received time.Time) (*normalizer, error) {
	s, err := g.s.current(ctx, g.o.Store, g.now())
	if err != nil {
		return nil, err
	}
	return &normalizer{s: s, c: g.c, outbox: NewOutbox(g.o.Store, g.s, g.now), gens: g.o.Generations, received: received}, nil
}

func digest(parts ...string) string { return tracker.Digest(parts...) }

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
		ID: domain.ID("bitbucket-" + digest(n.s.Namespace, delivery)[:40]), Type: typ, Source: n.s.Namespace, DeliveryID: delivery,
		OccurredAt: occurred, ReceivedAt: n.received, CorrelationKey: &k, Data: domain.Payload{Schema: schema, Data: data},
	}}, nil
}

// attachment is where a PR's news goes: the key it carries, the issue the PR
// is one of ("" for none), and its author's kind when they are outside the
// team.
type attachment struct {
	key         domain.CorrelationKey
	issue, kind string
}

// attach derives a PR's correlation: the generation at the PR's creation of
// the tracker issue it joins (Client.joins), else its own key.
func (n *normalizer) attach(ctx context.Context, p rawPR) (attachment, error) {
	own := attachment{key: domain.CorrelationKey{Source: n.s.Namespace, ExternalID: PullKey(p.ID)}}
	issue := n.s.IssueOf(p.Source.Branch.Name, p.Title, p.Description)
	if issue == "" {
		return own, nil
	}
	joins, kind, err := n.c.joins(ctx, n.s, p)
	if err != nil || !joins {
		return own, err
	}
	gen := ""
	if n.gens != nil {
		if !n.read {
			n.at, n.atErr = n.gens(ctx)
			n.read = true
		}
		if n.atErr != nil && !errors.Is(n.atErr, tracker.ErrNotFound) {
			return own, n.atErr
		}
		if n.at != nil {
			gen = n.at(issue, parseTime(p.CreatedOn))
		}
	}
	return attachment{key: domain.CorrelationKey{Source: n.s.TrackerNS, ExternalID: tracker.IssueKey(issue, gen)}, issue: issue, kind: kind}, nil
}

func pullState(p rawPR) (string, string) {
	switch p.State {
	case "MERGED":
		return "merged", TypePullMerged
	case "DECLINED", "SUPERSEDED":
		return strings.ToLower(p.State), TypePullClosed
	}
	return "open", TypePullOpen
}

func (n *normalizer) pull(ctx context.Context, p rawPR) (extension.Observation, domain.CorrelationKey, error) {
	at, err := n.attach(ctx, p)
	if err != nil {
		return extension.Observation{}, at.key, err
	}
	state, typ := pullState(p)
	created := parseTime(p.CreatedOn)
	payload := PullPayload{Repo: n.s.Repo, Number: p.ID, Title: p.Title, Body: p.Description, State: state, HeadRef: p.Source.Branch.Name,
		HeadSHA: p.Source.Commit.Hash, BaseRef: p.Destination.Branch.Name, Author: p.Author.name(), URL: p.Links.HTML.Href, CreatedAt: created, Issue: at.issue, AuthorKind: at.kind}
	o, err := n.observation(PullKey(p.ID), typ, at.key, created, SchemaPull, payload)
	return o, at.key, err
}

// errUndated is a comment that can't be observed, because it says nothing of
// when it was made.
var errUndated = errors.New("bitbucket comment without timestamps")

// commentItem is the ID a comment is observed under.
func commentItem(pr, comment int) string {
	return PullKey(pr) + "/comment/" + strconv.Itoa(comment)
}

// unmark is Unmark for a comment, by an author of the team or not: a mark can be
// copied, and in a comment by a person who isn't of the team it is no agent's
// of this team's.
func unmark(c rawComment, team bool) (string, *tracker.Agent) {
	body, agent := Unmark(c.Content.Raw)
	if !team && !c.User.app() {
		agent = nil
	}
	return body, agent
}

func (n *normalizer) comment(ctx context.Context, pr int, c rawComment, key domain.CorrelationKey) (extension.Observation, error) {
	kind, err := n.c.outsider(ctx, n.s, c.User)
	if err != nil {
		return extension.Observation{}, err
	}
	body, agent := unmark(c, kind == "")
	typ := TypeCommentHuman
	switch {
	case agent != nil:
		typ = TypeCommentAgent
	case c.User.app():
		typ = TypeCommentBot
	}
	created, updated := parseTime(c.CreatedOn), parseTime(c.UpdatedOn)
	if updated.Before(created) {
		updated = created
	}
	if created.IsZero() {
		return extension.Observation{}, errUndated
	}
	p := CommentPayload{Repo: n.s.Repo, Number: pr, ID: c.ID, Author: c.User.name(), AuthorKind: kind, Bot: c.User.app(), Body: body, URL: c.Links.HTML.Href,
		CreatedAt: created, UpdatedAt: updated, Edited: updated.Sub(created) > 2*time.Second, Agent: agent}
	if c.Inline != nil {
		p.Path = c.Inline.Path
		if c.Inline.To != nil {
			p.Line = *c.Inline.To
		} else if c.Inline.From != nil {
			p.Line = *c.Inline.From
		}
	}
	if c.Parent != nil {
		p.InReplyTo = c.Parent.ID
	}
	o, err := n.observation(commentItem(pr, c.ID), typ, key, updated, SchemaComment, p)
	// Without a route, nothing would hold the comment to admit.
	o.Event.RouteOnly = !n.s.Admits(kind)
	return o, err
}

// checks evaluates the head's statuses; ok is false when none reported.
func (n *normalizer) checks(p rawPR, statuses []rawStatus, key domain.CorrelationKey) (extension.Observation, bool, error) {
	if len(statuses) == 0 || p.Source.Commit.Hash == "" {
		return extension.Observation{}, false, nil
	}
	payload := ChecksPayload{Repo: n.s.Repo, Number: p.ID, SHA: p.Source.Commit.Hash, Runs: []CheckRun{}}
	pending := false
	var latest time.Time
	sort.SliceStable(statuses, func(i, j int) bool { return statuses[i].Key < statuses[j].Key })
	for _, s := range statuses {
		name := s.Name
		if name == "" {
			name = s.Key
		}
		run := CheckRun{Name: name, URL: s.URL}
		switch s.State {
		case "SUCCESSFUL":
			run.State = "success"
			if payload.Preview == "" && s.URL != "" && n.s.Preview != nil && (n.s.Preview.MatchString(s.Key) || n.s.Preview.MatchString(s.Name)) {
				payload.Preview = s.URL
			}
		case "FAILED", "STOPPED":
			run.State = "failure"
			payload.Failed = append(payload.Failed, name)
		default:
			run.State = "pending"
			pending = true
		}
		payload.Runs = append(payload.Runs, run)
		if t := parseTime(s.UpdatedOn); t.After(latest) {
			latest = t
		}
	}
	typ := TypeChecksPassed
	switch {
	case pending:
		payload.State, typ = "pending", TypeChecksPending
	case len(payload.Failed) > 0:
		payload.State, typ = "failed", TypeChecksFailed
	default:
		payload.State = "passed"
	}
	if latest.IsZero() {
		latest = parseTime(p.CreatedOn)
	}
	o, err := n.observation(PullKey(p.ID)+"/checks", typ, key, latest, SchemaChecks, payload)
	return o, err == nil, err
}

// Push normalizes one verified delivery by reading the PR, comment or
// statuses it reports back from the API, so push yields the same
// observations reconcile would, plus the one-shot raw delivery Event.
func (g *Ingress) Push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	out, err := g.push(ctx, src, d)
	return out, tracker.Authored(Type, err)
}

func (g *Ingress) push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	var out extension.PushResult
	if err := g.checkSource(src); err != nil {
		return out, err
	}
	if d.ContentType != DeliveryContentType {
		return out, extension.ErrInvalid
	}
	var env envelope
	if err := json.Unmarshal(d.Body, &env); err != nil || env.ID == "" || env.ID != d.ID {
		return out, extension.ErrInvalid
	}
	received := d.ReceivedAt.UTC()
	if received.IsZero() {
		received = g.now().UTC()
	}
	n, err := g.normalizer(ctx, received)
	if err != nil {
		return extension.PushResult{}, err
	}
	gone := func(err error) bool { return errors.Is(err, tracker.ErrNotFound) }
	switch {
	case env.PR > 0 && env.Comment > 0:
		p, err := g.c.Pull(ctx, g.s, env.PR)
		if err != nil && !gone(err) {
			return extension.PushResult{}, err
		}
		if err == nil {
			c, err := g.c.Comment(ctx, g.s, env.PR, env.Comment)
			if err != nil && !gone(err) {
				return extension.PushResult{}, err
			}
			if err == nil && !c.Deleted {
				if err := g.c.recognise(ctx, n.outbox, c); err != nil {
					return extension.PushResult{}, err
				}
				at, err := n.attach(ctx, p)
				if err != nil {
					return extension.PushResult{}, err
				}
				o, err := n.comment(ctx, env.PR, c, at.key)
				switch {
				case err == nil:
					out.Observations = append(out.Observations, o)
				case !errors.Is(err, errUnknownAuthor):
					return extension.PushResult{}, err
				}
			}
		}
	case env.PR > 0:
		p, err := g.c.Pull(ctx, g.s, env.PR)
		if err != nil && !gone(err) {
			return extension.PushResult{}, err
		}
		if err == nil {
			o, _, err := n.pull(ctx, p)
			if err != nil {
				return extension.PushResult{}, err
			}
			out.Observations = append(out.Observations, o)
		}
	case env.SHA != "":
		prs, err := g.c.OpenPullsAt(ctx, g.s, env.SHA)
		if err != nil {
			return extension.PushResult{}, err
		}
		sort.Slice(prs, func(i, j int) bool { return prs[i].ID < prs[j].ID })
		for _, p := range prs {
			at, err := n.attach(ctx, p)
			if err != nil {
				return extension.PushResult{}, err
			}
			statuses, err := g.c.Statuses(ctx, g.s, p.Source.Commit.Hash)
			if err != nil {
				return extension.PushResult{}, err
			}
			if o, ok, err := n.checks(p, statuses, at.key); err != nil {
				return extension.PushResult{}, err
			} else if ok {
				out.Observations = append(out.Observations, o)
			}
		}
	}
	data, _ := json.Marshal(DeliveryPayload{Event: env.Event, Delivery: env.ID, Number: env.PR})
	delivery := "delivery/" + env.ID
	out.Events = []domain.Event{{ID: domain.ID("bitbucket-" + digest(g.s.Namespace, delivery)[:40]), Type: TypeDelivery, Source: g.s.Namespace,
		DeliveryID: delivery, OccurredAt: received, ReceivedAt: received, Data: domain.Payload{Schema: SchemaDelivery, Data: data}}}
	return out, nil
}

// ---- reconcile ----------------------------------------------------------------

func scanStart(id string) (time.Time, bool) {
	v, ok := strings.CutPrefix(id, "gen-")
	if !ok {
		return time.Time{}, false
	}
	nanos, err := strconv.ParseInt(v, 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos).UTC(), true
}

// cursor is "<offset>|<next link>" within the PR listing.
func splitCursor(s string) (int, string, bool) {
	off, link, ok := strings.Cut(s, "|")
	if !ok {
		return 0, "", false
	}
	n, err := strconv.Atoi(off)
	if err != nil || n < 0 {
		return 0, "", false
	}
	return n, link, true
}

// Reconcile returns one bounded page of a generation: the repository's PRs
// in creation order (open ones and those updated within the horizon), each
// with its comments and its head's statuses. Complete certifies the listing
// was read to its end; failures return errors so no absence is inferred. While
// Bitbucket limits the connection, the page is put off until the limit lifts
// (tracker.FailedScan).
func (g *Ingress) Reconcile(ctx context.Context, scan extension.Scan) (extension.Snapshot, error) {
	if err := g.checkSource(scan.Source); err != nil {
		return extension.Snapshot{}, err
	}
	now := g.now().UTC()
	scanID := scan.ScanID
	start, ok := scanStart(scanID)
	if scanID == "" {
		start, scanID = now, "gen-"+strconv.FormatInt(now.UnixNano(), 10)
	} else if !ok {
		return extension.Snapshot{ScanID: scanID}, nil
	}
	offset, link := 0, ""
	if scan.Cursor != "" {
		if offset, link, ok = splitCursor(scan.Cursor); !ok {
			return extension.Snapshot{ScanID: scanID}, nil
		}
	}
	g.mu.Lock()
	if scan.ScanID == "" {
		for scanID == g.memoID {
			start = start.Add(time.Nanosecond)
			scanID = "gen-" + strconv.FormatInt(start.UnixNano(), 10)
		}
		g.memoID = ""
	}
	answerKey := scanID + "|" + scan.Cursor
	repeats := g.answered[answerKey]
	if g.memoID != scanID {
		g.memoID, g.answered = scanID, map[string]int{}
		repeats = 0
	}
	g.mu.Unlock()
	if scan.ScanID != "" && (now.Sub(start) > g.o.MaxScanAge || repeats >= g.o.MaxRepeats) {
		return extension.Snapshot{ScanID: scanID}, nil
	}
	snap, err := g.scanPage(ctx, now, start.Add(-g.s.ClosedHorizon), offset, link)
	if err != nil {
		return tracker.FailedScan(Type, scan, scanID, err)
	}
	snap.ScanID, snap.Checkpoint = scanID, scanID
	g.mu.Lock()
	if g.memoID == scanID {
		g.answered[answerKey]++
	}
	g.mu.Unlock()
	return snap, nil
}

// scanPage reads the PRs listed at link, from the one at offset, until the
// page is full.
func (g *Ingress) scanPage(ctx context.Context, now, since time.Time, offset int, link string) (extension.Snapshot, error) {
	prs, next, err := g.c.ListPulls(ctx, g.s, since, link)
	if err != nil {
		return extension.Snapshot{}, err
	}
	n, err := g.normalizer(ctx, now)
	if err != nil {
		return extension.Snapshot{}, err
	}
	var snap extension.Snapshot
	deadline := time.Now().Add(g.o.PageBudget)
	units := 0
	i := offset
	for ; i < len(prs); i++ {
		if units >= g.o.BatchUnits || (units > 0 && time.Now().After(deadline)) {
			break
		}
		p := prs[i]
		comments, err := g.c.Comments(ctx, g.s, p.ID)
		units++
		if err != nil {
			return extension.Snapshot{}, err
		}
		// Before the PR, whose author may be the account they give away.
		if err := g.c.recognise(ctx, n.outbox, comments...); err != nil {
			return extension.Snapshot{}, err
		}
		o, key, err := n.pull(ctx, p)
		if err != nil {
			return extension.Snapshot{}, err
		}
		snap.Observations = append(snap.Observations, o)
		for _, c := range comments {
			o, err := n.comment(ctx, p.ID, c, key)
			switch {
			case err == nil:
				snap.Observations = append(snap.Observations, o)
			case errors.Is(err, errUnknownAuthor):
				// Left for a later scan, and not gone.
				snap.Unread = append(snap.Unread, extension.UnreadItem{ID: commentItem(p.ID, c.ID), Code: codeMembersUnreadable, Message: membersUnreadable})
			case !errors.Is(err, errUndated):
				return extension.Snapshot{}, err
			}
		}
		if p.Source.Commit.Hash != "" {
			statuses, err := g.c.Statuses(ctx, g.s, p.Source.Commit.Hash)
			units++
			if err != nil && !errors.Is(err, tracker.ErrNotFound) {
				return extension.Snapshot{}, err
			}
			if o, ok, err := n.checks(p, statuses, key); err != nil {
				return extension.Snapshot{}, err
			} else if ok {
				snap.Observations = append(snap.Observations, o)
			}
		}
	}
	switch {
	case i < len(prs):
		snap.NextCursor = strconv.Itoa(i) + "|" + link
	case next != "":
		snap.NextCursor = "0|" + next
	default:
		snap.Complete = true
	}
	return snap, nil
}
