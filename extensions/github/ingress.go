package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// DeliveryContentType marks a Delivery body produced by VerifyDelivery.
const DeliveryContentType = "application/vnd.open-conduit.github-delivery+json"

// envelope is the verified delivery handed to Push: GitHub's event name and
// delivery GUID travel in headers, so the webhook boundary wraps them.
type envelope struct {
	Event    string          `json:"event"`
	Delivery string          `json:"delivery"`
	Payload  json.RawMessage `json:"payload"`
}

type webhookPayload struct {
	Action     string `json:"action"`
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Issue       *rawIssue   `json:"issue"`
	Comment     *rawComment `json:"comment"`
	Review      *rawComment `json:"review"`
	PullRequest *rawPull    `json:"pull_request"`
	CheckSuite  *checkHook  `json:"check_suite"`
	CheckRun    *checkHook  `json:"check_run"`
	SHA         string      `json:"sha"`
	State       string      `json:"state"`
	Context     string      `json:"context"`
	Ref         string      `json:"ref"`
	RefType     string      `json:"ref_type"`
	Before      string      `json:"before"`
	After       string      `json:"after"`
	Commits     []struct {
		Added    []string `json:"added"`
		Removed  []string `json:"removed"`
		Modified []string `json:"modified"`
	} `json:"commits"`
}

// markPushed notes on each item of the body where the API reads it, since
// the body doesn't say all the API does of an author (normalizer.association).
func (p webhookPayload) markPushed(event string) {
	if p.Issue != nil {
		p.Issue.pushed = fmt.Sprintf("/issues/%d", p.Issue.Number)
	}
	if p.PullRequest != nil {
		p.PullRequest.pushed = fmt.Sprintf("/pulls/%d", p.PullRequest.Number)
		if p.Review != nil {
			p.Review.pushed = fmt.Sprintf("/pulls/%d/reviews/%d", p.PullRequest.Number, p.Review.ID)
		}
	}
	if p.Comment != nil {
		p.Comment.pushed = fmt.Sprintf("/issues/comments/%d", p.Comment.ID)
		if event == "pull_request_review_comment" {
			p.Comment.pushed = fmt.Sprintf("/pulls/comments/%d", p.Comment.ID)
		}
	}
}

// checkHook is a check run or a check suite. A run's own suite names the
// run's branch.
type checkHook struct {
	rawCheckRun
	HeadSHA      string `json:"head_sha"`
	HeadBranch   string `json:"head_branch"`
	PullRequests []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
}

// IngressOptions tune scan pacing (zero values select defaults).
type IngressOptions struct {
	// BatchUnits bounds detail reads (events, PR details, parents) per page.
	BatchUnits int
	// PageBudget bounds wall time spent on one page before yielding a cursor.
	PageBudget time.Duration
	// MaxScanAge restarts a generation that has not completed in time.
	MaxScanAge time.Duration
	// MaxRepeats restarts a generation whose same page keeps being re-requested
	// after a successful answer (the runtime rejected it).
	MaxRepeats int
	// Observed, when set, sees each push's and scan page's observations
	// before the host accepts them (wait progress). It cannot fail them.
	Observed func(ctx context.Context, obs []extension.Observation)
	// Going, when set, sees how far a head's checks have got when a check
	// finished and others are still going, which isn't observed.
	Going func(ctx context.Context, checks []ChecksPayload)
	// Memo, when set, is the read memo a delivery shares with the other
	// entries it is delivered to (nil for its own): a connection's webhook
	// delivers one delivery to every entry of its repository, and their
	// read-backs are the same calls on the same connection.
	Memo func(delivery string) *memo
	// Store, when set, is where the entry's current config, what the host
	// has accepted and the Work a PR or its issue has are read.
	Store storage.Store
	// Accounts tells the accounts of this daemon's connections (nil: the
	// client's own is the only one).
	Accounts AccountsFunc
	// ApprovalsSince is the earliest an approval with no text is observed
	// from (approvalsSince), zero for any.
	ApprovalsSince time.Time
	// live, when set, is what the ingress reads its settings from: its
	// entry's, which an apply changes.
	live *liveSettings
}

// Ingress is one repository's (push, reconcile) pair.
type Ingress struct {
	s   *liveSettings
	c   *Client
	now func() time.Time
	o   IngressOptions

	mu       sync.Mutex
	scanMemo *memo
	memoID   string
	answered map[string]int
	// branches remembers whether a commit is on a branch (checkRef).
	branches map[string]bool
	refused  *refusals
	// queues is what scans last read of the merge queue, by page of the
	// open PRs' listing (leftQueue).
	queues map[int]queueRead
}

var _ extension.Ingress = (*Ingress)(nil)

// NewIngress binds an extension entry to a client.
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
	if o.live == nil {
		o.live = live(s)
	}
	return &Ingress{s: o.live, c: c, now: now, o: o, answered: map[string]int{}, branches: map[string]bool{}, refused: newRefusals(now), queues: map[int]queueRead{}}
}

// Settings returns the entry's settings as they are now.
func (g *Ingress) Settings() Settings { return g.s.get() }

// Spec declares every family; only raw deliveries are non-re-derivable.
func (g *Ingress) Spec() extension.IngressSpec { return extension.IngressSpec{Families: Families()} }

func (g *Ingress) checkSource(src extension.Source) error {
	if src.Namespace != g.s.get().Namespace || string(src.ScopeID) != g.s.get().Scope {
		return extension.ErrInvalid
	}
	return nil
}

// For reports whether a delivery for repository (owner/name) is this
// entry's.
func (g *Ingress) For(repository string) bool { return strings.EqualFold(repository, g.s.get().Repo) }

// Target is who a verified delivery (VerifyDelivery's) is for: GitHub's
// event name and the repository (owner/name) it is about, "" for an
// App-level event such as installation, or a ping of an App's webhook.
func Target(d extension.Delivery) (event, repository string, err error) {
	var env envelope
	if d.ContentType != DeliveryContentType || json.Unmarshal(d.Body, &env) != nil || env.Event == "" {
		return "", "", extension.ErrInvalid
	}
	var p struct {
		Repository *struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if json.Unmarshal(env.Payload, &p) != nil {
		return "", "", extension.ErrInvalid
	}
	if p.Repository != nil {
		repository = p.Repository.FullName
	}
	return env.Event, repository, nil
}

// Push normalizes one verified delivery. It performs read-only service calls
// (generation history, PR details, check state) and no coordination writes.
// The caller must have verified the signature (VerifyDelivery).
//
// A delivery that was sent while an issue was closed and comes once it is open
// again, as one GitHub sends again after an outage does, observes nothing. The
// scan tells the Work that missed the close (closes), and is the only one that
// does: were a delivery to as well, while a scan that had found the Work untold
// was under way, the Work would hear it twice.
func (g *Ingress) Push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	ctx = spendFor(ctx, forWebhooks)
	var out extension.PushResult
	if err := g.checkSource(src); err != nil {
		return out, err
	}
	if d.ContentType != DeliveryContentType {
		return out, extension.ErrInvalid
	}
	var env envelope
	if err := json.Unmarshal(d.Body, &env); err != nil || env.Event == "" || env.Delivery == "" || env.Delivery != d.ID {
		return out, extension.ErrInvalid
	}
	var p webhookPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return out, extension.ErrInvalid
	}
	if p.Repository == nil || !g.For(p.Repository.FullName) || env.Event == "ping" {
		return out, nil
	}
	received := d.ReceivedAt.UTC()
	if received.IsZero() {
		received = g.now().UTC()
	}
	m := newMemo()
	if g.o.Memo != nil {
		if shared := g.o.Memo(d.ID); shared != nil {
			m = shared
		}
	}
	n, err := g.normalizer(ctx, m, received)
	if err != nil {
		return out, err
	}
	obs, err := g.pushObservations(ctx, n, env.Event, p)
	if err == nil {
		obs, err = g.settleReviews(ctx, n, obs)
	}
	if err == nil {
		obs, err = n.withCopies(obs)
	}
	if err != nil {
		return extension.PushResult{}, err
	}
	if g.o.Observed != nil {
		g.o.Observed(ctx, obs)
	}
	out.Observations = obs
	out.Events = []domain.Event{g.deliveryEvent(env, p, g.checkRef(ctx, env.Event, p), received)}
	return out, nil
}

// normalizer is one for a delivery or a page. What an entry follows of its
// config it reads from the store, as the routes do: what it observes for a
// route, such as a PR's own copy, is there as soon as the route asks for it.
func (g *Ingress) normalizer(ctx context.Context, m *memo, received time.Time) (*normalizer, error) {
	s := g.s.get()
	n := &normalizer{s: s, c: g.c, m: m, received: received, accounts: g.o.Accounts, approvalsSince: g.o.ApprovalsSince}
	if g.o.Store == nil {
		return n, nil
	}
	current, ok, err := currentSettings(ctx, g.o.Store, g.now(), s)
	if err != nil {
		return nil, err
	}
	if ok {
		n.s = s.following(current)
	}
	if n.names, err = namedOn(ctx, g.o.Store, g.now(), s.Namespace, g.c.Host()); err != nil {
		return nil, err
	}
	n.named = func(ctx context.Context, key domain.CorrelationKey) ([]string, error) {
		return authorsNamedFor(ctx, g.o.Store, g.now(), key)
	}
	n.held = func(ctx context.Context, key domain.CorrelationKey) (bool, error) {
		return keyHeld(ctx, g.o.Store, g.now(), key)
	}
	n.closes = func(ctx context.Context, item string) ([]int64, bool, error) {
		return reviewCloses(ctx, g.o.Store, g.now(), g.s.get().Namespace, item)
	}
	n.accepted = func(ctx context.Context, deliveries []string) (found string, err error) {
		err = storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
			found = ""
			for _, d := range deliveries {
				_, err := tx.EventByDelivery(n.s.Namespace, d)
				if err == nil {
					found = d
					return nil
				}
				if !errors.Is(err, storage.ErrNotFound) {
					return err
				}
			}
			return nil
		})
		return found, err
	}
	return n, nil
}

func (g *Ingress) pushObservations(ctx context.Context, n *normalizer, event string, p webhookPayload) ([]extension.Observation, error) {
	one := func(o extension.Observation, err error) ([]extension.Observation, error) {
		if errors.Is(err, errGone) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []extension.Observation{o}, nil
	}
	p.markPushed(event)
	switch event {
	case "issues":
		if p.Issue == nil || p.Issue.PullRequest != nil || !g.s.get().TrackIssues || p.Action == "deleted" || p.Action == "transferred" {
			return nil, nil
		}
		if over, err := n.reopenedSince(ctx, *p.Issue); over || errors.Is(err, errGone) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		return one(n.issueObservation(ctx, *p.Issue))
	case "issue_comment":
		if p.Issue == nil || p.Comment == nil || p.Action == "deleted" {
			return nil, nil
		}
		if p.Issue.PullRequest == nil && !g.s.get().TrackIssues {
			return nil, nil
		}
		return one(n.conversationComment(ctx, *p.Issue, *p.Comment))
	case "pull_request":
		if p.PullRequest == nil {
			return nil, nil
		}
		n.remember(*p.PullRequest)
		obs, err := one(n.pullObservation(ctx, *p.PullRequest))
		if err != nil {
			return nil, err
		}
		// The delivery carries mergeable when GitHub had already worked it
		// out; reconcile reads it otherwise.
		c, ok, err := n.conflictsObservation(ctx, *p.PullRequest)
		if err != nil {
			return nil, err
		}
		if ok {
			obs = append(obs, c)
		}
		if p.Action == "dequeued" {
			d, ok, err := n.dequeued(ctx, *p.PullRequest)
			if err != nil {
				return nil, err
			}
			if ok {
				obs = append(obs, d)
			}
		}
		return obs, nil
	case "pull_request_review":
		if p.PullRequest == nil || p.Review == nil || !n.observedReview(*p.Review) {
			return nil, nil
		}
		n.remember(*p.PullRequest)
		key, _, err := n.pullKey(ctx, *p.PullRequest)
		if err != nil {
			return nil, err
		}
		review := *p.Review
		review.State = strings.ToUpper(review.State)
		return one(n.commentObservation(ctx, KindReview, p.PullRequest.Number, review, key))
	case "pull_request_review_comment":
		if p.PullRequest == nil || p.Comment == nil || p.Action == "deleted" {
			return nil, nil
		}
		n.remember(*p.PullRequest)
		return one(n.pullComment(ctx, KindReviewComment, p.PullRequest.Number, *p.Comment))
	case "check_run", "check_suite", "status":
		return g.pushChecks(ctx, n, event, p)
	}
	return nil, nil
}

// pushChecks observes the checks of every open PR whose head is the
// delivery's commit, exactly as reconcile evaluates them, once no other check
// is known to be going (checksAt). Until then they are pending, which only
// the progress of a wait on them has a use for.
func (g *Ingress) pushChecks(ctx context.Context, n *normalizer, event string, p webhookPayload) ([]extension.Observation, error) {
	var sha string
	var numbers []int
	switch event {
	case "check_run", "check_suite":
		hook := p.CheckRun
		if event == "check_suite" {
			hook = p.CheckSuite
		}
		if hook == nil || p.Action != "completed" || hook.HeadSHA == "" {
			return nil, nil
		}
		sha = hook.HeadSHA
		for _, pr := range hook.PullRequests {
			numbers = append(numbers, pr.Number)
		}
	case "status":
		if p.SHA == "" || p.State == "pending" {
			return nil, nil
		}
		sha = p.SHA
	}
	slices.Sort(numbers)
	found, settled, err := n.checksAt(ctx, sha, slices.Compact(numbers), toldFinished(event, p))
	if err != nil {
		return nil, err
	}
	if !settled {
		if g.o.Going != nil && len(found.pulls) > 0 {
			var going []ChecksPayload
			for _, pr := range found.pulls {
				so, _ := n.checksPayload(pr, found)
				going = append(going, so)
			}
			g.o.Going(ctx, going)
		}
		return nil, nil
	}
	var out []extension.Observation
	for _, pr := range found.pulls {
		o, ok, err := n.checksObserved(ctx, pr, found)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, o)
		}
	}
	return out, nil
}

// checkHead is a finished check suite's or run's hook and the head branch
// GitHub names for it; nil for other events.
func checkHead(event string, p webhookPayload) (*checkHook, string) {
	hook := p.CheckRun
	if event == "check_suite" {
		hook = p.CheckSuite
	} else if event != "check_run" {
		return nil, ""
	}
	if hook == nil {
		return nil, ""
	}
	branch := hook.HeadBranch
	if branch == "" {
		branch = hook.Suite.HeadBranch
	}
	return hook, branch
}

// maxBranchChecks bounds the remembered answers of checkRef.
const maxBranchChecks = 512

// checkRef is the ref a check suite or run delivery names: its head branch,
// but only when the commit is in that branch's history in this repository.
// GitHub names the head repository's branch, so a fork PR from the fork's
// own main reports head_branch main for a commit main doesn't have. When
// GitHub can't be asked, it names no ref (fail closed), so no branch-filtered
// job runs on it. Answers are remembered per branch and commit, since one
// commit's suites and runs arrive together.
func (g *Ingress) checkRef(ctx context.Context, event string, p webhookPayload) string {
	hook, branch := checkHead(event, p)
	if hook == nil || branch == "" || hook.HeadSHA == "" {
		return ""
	}
	key := branch + "\x00" + hook.HeadSHA
	g.mu.Lock()
	on, known := g.branches[key]
	g.mu.Unlock()
	if !known {
		var err error
		if on, err = g.c.onBranch(ctx, g.s.get().Repo, branch, hook.HeadSHA); err != nil {
			return ""
		}
		g.mu.Lock()
		if len(g.branches) >= maxBranchChecks {
			g.branches = map[string]bool{}
		}
		g.branches[key] = on
		g.mu.Unlock()
	}
	if !on {
		return ""
	}
	return "refs/heads/" + branch
}

func (g *Ingress) deliveryEvent(env envelope, p webhookPayload, checkRef string, received time.Time) domain.Event {
	ref := p.Ref
	if ref != "" && !strings.HasPrefix(ref, "refs/") {
		if p.RefType == "tag" {
			ref = "refs/tags/" + ref
		} else {
			ref = "refs/heads/" + ref
		}
	}
	files := []string{}
	seen := map[string]bool{}
	for _, c := range p.Commits {
		for _, list := range [][]string{c.Added, c.Removed, c.Modified} {
			for _, f := range list {
				if !seen[f] && len(files) < MaxDeliveryFiles {
					seen[f] = true
					files = append(files, f)
				}
			}
		}
	}
	after, conclusion := p.After, ""
	// A finished check suite or run names its commit, branch and
	// conclusion, so a job can run when a branch's checks fail.
	if hook, _ := checkHead(env.Event, p); hook != nil {
		ref, after, conclusion = checkRef, hook.HeadSHA, hook.Conclusion
	}
	data, _ := json.Marshal(DeliveryPayload{Event: env.Event, Action: p.Action, Delivery: env.Delivery, Repo: g.s.get().Repo, Ref: ref, Before: p.Before, After: after, Conclusion: conclusion, Files: files, Commits: len(p.Commits)})
	delivery := "delivery/" + env.Delivery
	return domain.Event{ID: domain.ID("github-" + digest(g.s.get().Namespace, delivery)[:40]), Type: TypeDelivery, Source: g.s.get().Namespace,
		DeliveryID: delivery, OccurredAt: received, ReceivedAt: received, Data: domain.Payload{Schema: SchemaDelivery, Data: data}}
}

// ---- reconcile ------------------------------------------------------------

const (
	phaseOpenIssues     = "open_issues"
	phaseClosedIssues   = "closed_issues"
	phaseOpenPulls      = "open_pulls"
	phaseClosedPulls    = "closed_pulls"
	phaseComments       = "comments"
	phaseReviewComments = "review_comments"
	perPage             = 100
	// maxLookback bounds how far back a generation looks after a long
	// stretch without a completed one.
	maxLookback = 168 * time.Hour
)

type cursor struct {
	phase        string
	page, offset int
}

func (c cursor) String() string { return fmt.Sprintf("%s:%d:%d", c.phase, c.page, c.offset) }

func (g *Ingress) parseCursor(s string) (cursor, bool) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 || !slices.Contains(g.phases(), parts[0]) {
		return cursor{}, false
	}
	page, err1 := strconv.Atoi(parts[1])
	offset, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || page < 1 || offset < 0 || offset >= perPage {
		return cursor{}, false
	}
	return cursor{parts[0], page, offset}, true
}

func (g *Ingress) phases() []string {
	if g.s.get().TrackIssues {
		return []string{phaseOpenIssues, phaseClosedIssues, phaseOpenPulls, phaseClosedPulls, phaseComments, phaseReviewComments}
	}
	return []string{phaseOpenPulls, phaseClosedPulls, phaseComments, phaseReviewComments}
}

// A generation's ID is gen-<start> or gen-<start>-<horizon> (Unix
// nanoseconds), so every page of it, in any process, reads the same window.
// An ID without a horizon is an earlier version's generation.
func scanID(start, horizon time.Time) string {
	return "gen-" + strconv.FormatInt(start.UnixNano(), 10) + "-" + strconv.FormatInt(horizon.UnixNano(), 10)
}

func parseScanID(id string) (start, horizon time.Time, ok bool) {
	v, ok := strings.CutPrefix(id, "gen-")
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	startPart, horizonPart, both := strings.Cut(v, "-")
	nanos, err := strconv.ParseInt(startPart, 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, time.Time{}, false
	}
	start = time.Unix(0, nanos).UTC()
	if !both {
		return start, time.Time{}, true
	}
	h, err := strconv.ParseInt(horizonPart, 10, 64)
	if err != nil || h <= 0 || h > nanos {
		return time.Time{}, time.Time{}, false
	}
	return start, time.Unix(0, h).UTC(), true
}

// horizon is how far back a generation starting at start looks for closed
// items and comments: ClosedHorizon before it, or, when the last completed
// generation (checkpoint) began before that, back to that generation's
// start, so a stretch of failed scans loses nothing that closed meanwhile.
// It never reaches back further than maxLookback, or two of the entry's own
// intervals when those are longer, so a slow entry's ordinary pass still
// covers everything since the one before.
func (g *Ingress) horizon(start time.Time, checkpoint string) time.Time {
	h := start.Add(-g.s.get().ClosedHorizon)
	if last, _, ok := parseScanID(checkpoint); ok && last.Before(h) {
		h = last
	}
	if floor := start.Add(-max(maxLookback, 2*g.s.get().Reconcile)); h.Before(floor) {
		h = floor
	}
	return h
}

// Reconcile returns one bounded page of a generation. A generation lists the
// open issues and PRs in creation order, then the closed ones most recently
// updated first, stopping at the first updated before the horizon and
// observing those that closed within it, then repository conversation and
// inline comments updated within the horizon. With an issue it gives the closes
// that the issue's Work, or a wait on it, missed (closes). So its cost follows
// the repository's open items and recent activity, not its history. Older
// closed items and comments age out as generic absence, which carries no
// meaning.
// GitHub has no snapshot token: Complete certifies that every listing was
// read to its end within this generation; failed reads return errors so no
// false absence is inferred. One item that can't be read is named in the
// page's Unread instead, and the rest are observed. While GitHub limits the
// connection, or little of its allowance is left (allowance.spare), the page
// is put off until there is more.
func (g *Ingress) Reconcile(ctx context.Context, scan extension.Scan) (extension.Snapshot, error) {
	ctx = spendFor(ctx, forScans)
	if err := g.checkSource(scan.Source); err != nil {
		return extension.Snapshot{}, err
	}
	now := g.now().UTC()
	id := scan.ScanID
	start, horizon, ok := parseScanID(id)
	if id == "" {
		start = now
		horizon = g.horizon(start, scan.Checkpoint)
		id = scanID(start, horizon)
	} else if !ok || horizon.IsZero() {
		return extension.Snapshot{ScanID: id}, nil // foreign or earlier generation: restart
	}
	c := cursor{phase: g.phases()[0], page: 1}
	if scan.Cursor != "" {
		if c, ok = g.parseCursor(scan.Cursor); !ok {
			return extension.Snapshot{ScanID: id}, nil
		}
	}
	later := func(at time.Time) (extension.Snapshot, error) {
		return extension.Snapshot{ScanID: id, NextCursor: scan.Cursor, NotBefore: at.UTC()}, nil
	}
	if at := g.c.spareFrom(ctx, g.s.get().Repo); !at.IsZero() {
		return later(at)
	}
	g.mu.Lock()
	if scan.ScanID == "" {
		// A new generation never reuses an earlier one's identity or reads.
		for id == g.memoID {
			start = start.Add(time.Nanosecond)
			id = scanID(start, horizon)
		}
		g.memoID = ""
	}
	answerKey := id + "|" + c.String()
	repeats := g.answered[answerKey]
	if g.memoID != id {
		g.memoID, g.scanMemo, g.answered = id, newMemo(), map[string]int{}
		repeats = 0
	}
	m := g.scanMemo
	g.mu.Unlock()
	if scan.ScanID != "" && (now.Sub(start) > g.o.MaxScanAge || repeats >= g.o.MaxRepeats) {
		// An exhausted partial page discards staging; the next scan starts afresh.
		return extension.Snapshot{ScanID: id}, nil
	}
	n, err := g.normalizer(ctx, m, now)
	if err != nil {
		return extension.Snapshot{}, err
	}
	n.refused = g.refused
	snap, err := g.scanPage(ctx, n, c, horizon)
	var limit *RateLimitError
	if errors.As(err, &limit) {
		return later(limit.Until)
	}
	if err != nil {
		return extension.Snapshot{}, scanFailure(err)
	}
	snap.ScanID, snap.Checkpoint = id, id
	if g.o.Observed != nil {
		g.o.Observed(ctx, snap.Observations)
	}
	g.mu.Lock()
	if g.memoID == id {
		g.answered[answerKey]++
	}
	g.mu.Unlock()
	return snap, nil
}

func (g *Ingress) nextPhase(c cursor) (cursor, bool) {
	phases := g.phases()
	for i, p := range phases {
		if p == c.phase && i+1 < len(phases) {
			return cursor{phase: phases[i+1], page: 1}, true
		}
	}
	return cursor{}, false
}

type budget struct {
	started time.Time
	limit   time.Duration
	units   int
	max     int
}

func (b *budget) spent() bool { return b.units >= b.max || time.Since(b.started) >= b.limit }

func (g *Ingress) scanPage(ctx context.Context, n *normalizer, c cursor, horizon time.Time) (extension.Snapshot, error) {
	b := &budget{started: time.Now(), limit: g.o.PageBudget, max: g.o.BatchUnits}
	var obs []extension.Observation
	var count int
	var more bool
	var next int
	var err error
	switch c.phase {
	case phaseOpenIssues, phaseClosedIssues:
		obs, count, more, next, err = g.issuesPage(ctx, n, c, horizon, b)
	case phaseOpenPulls, phaseClosedPulls:
		obs, count, more, next, err = g.pullsPage(ctx, n, c, horizon, b)
	case phaseComments, phaseReviewComments:
		obs, count, more, next, err = g.commentsPage(ctx, n, c, horizon, b)
	default:
		return extension.Snapshot{}, extension.ErrInvalid
	}
	if err == nil {
		obs, err = g.settleReviews(ctx, n, obs)
	}
	if err == nil {
		obs, err = n.withCopies(obs)
	}
	if err != nil {
		return extension.Snapshot{}, err
	}
	snap := extension.Snapshot{Observations: dedupe(obs), Unread: n.unread}
	switch {
	case next < count:
		snap.NextCursor = cursor{c.phase, c.page, next}.String()
	case more:
		snap.NextCursor = cursor{c.phase, c.page + 1, 0}.String()
	default:
		if nc, ok := g.nextPhase(c); ok {
			snap.NextCursor = nc.String()
		} else {
			snap.Complete = true
		}
	}
	return snap, nil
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

// sinceStep is how often the time a listing asks for changes since moves on.
// GitHub answers a conditional read 304, which costs none of the hourly
// allowance, only when the URL is one it was asked before, so a since that
// followed each pass's horizon to the second would make every pass pay. The
// listing goes back up to a step further than the horizon instead, and the
// pass leaves out what is older (wanted, commentsPage).
const sinceStep = time.Hour

func sinceQuery(horizon time.Time) string {
	return "&since=" + url.QueryEscape(horizon.Truncate(sinceStep).Format(time.RFC3339))
}

// listing is the query a phase lists issues or PRs with. Open items are
// listed oldest first, so an item opened during the scan lands after the
// cursor and one closed during it is observed by the closed listing that
// follows. Closed items are listed most recently updated first, so the
// listing can stop at the horizon; GitHub filters issues by it too.
func listing(phase string, horizon time.Time) string {
	switch phase {
	case phaseOpenIssues, phaseOpenPulls:
		return "?state=open&sort=created&direction=asc"
	case phaseClosedIssues:
		return "?state=closed&sort=updated&direction=desc" + sinceQuery(horizon)
	}
	return "?state=closed&sort=updated&direction=desc"
}

// wanted reports whether a listed item is observed in this phase, and stop
// that the listing has passed the horizon, so no later item is (an item
// closes no later than its last update). A closed item the open listing
// already observed, because it closed during the generation, is left to
// the next one: observing it again, closed, would give one item two
// versions in one generation.
func wanted(m *memo, phase string, number int, state string, closedAt *time.Time, updated, horizon time.Time) (want, stop bool) {
	if phase == phaseOpenIssues || phase == phaseOpenPulls {
		return state == "open", false
	}
	if updated.Before(horizon) {
		return false, true
	}
	return state == "closed" && closedAt != nil && !closedAt.Before(horizon) && !m.listed(number, false), false
}

func (g *Ingress) issuesPage(ctx context.Context, n *normalizer, c cursor, horizon time.Time, b *budget) ([]extension.Observation, int, bool, int, error) {
	items, more, err := page[rawIssue](ctx, g.c, g.s.get().Repo, repoPath(g.s.get().Repo, "/issues")+listing(c.phase, horizon), c.page, perPage)
	if err != nil {
		return nil, 0, false, 0, err
	}
	var out []extension.Observation
	i := c.offset
	for ; i < len(items); i++ {
		if i > c.offset && b.spent() {
			break
		}
		it := items[i]
		want, stop := wanted(n.m, c.phase, it.Number, it.State, it.ClosedAt, it.UpdatedAt, horizon)
		if stop {
			return out, len(items), false, len(items), nil
		}
		if it.PullRequest != nil || !want {
			continue
		}
		if it.State == "open" {
			n.m.listed(it.Number, true)
		}
		if it.State == "closed" || strings.EqualFold(it.StateReason, "reopened") {
			b.units++
		}
		reads := n.permissionReads()
		o, err := n.issueObservation(ctx, it)
		if errors.Is(err, errGone) || err != nil && n.skip("issue/"+strconv.Itoa(it.Number), err) {
			continue
		}
		if err != nil {
			return nil, 0, false, 0, err
		}
		b.units += n.permissionReads() - reads
		out = append(out, o)
		missed, err := g.closes(ctx, n, it, o)
		if err != nil {
			return nil, 0, false, 0, err
		}
		out = append(out, missed...)
	}
	return out, len(items), more, i, nil
}

// closes observes the close of each generation of an issue before the one o
// observes that its Work, or a wait on it, missed: the issue was closed and
// reopened since the last scan, and no delivery told of the close in between.
// It reads nothing from GitHub that observing the issue didn't.
func (g *Ingress) closes(ctx context.Context, n *normalizer, i rawIssue, o extension.Observation) ([]extension.Observation, error) {
	_, current, ok := ParseIssueKey(o.Event.CorrelationKey.ExternalID)
	if g.o.Store == nil || !ok || current == "" {
		return nil, nil
	}
	reopened, err := n.reopenings(ctx, g.s.get().Repo, i.Number)
	if err != nil {
		return nil, err
	}
	var out []extension.Observation
	gen, predecessor := "", ""
	for _, e := range reopened {
		if gen == current {
			break
		}
		ended, err := n.endedObservation(i, gen, predecessor, e.CreatedAt)
		if err != nil {
			return nil, err
		}
		missed, err := g.missedClose(ctx, ended.Event, e.CreatedAt)
		if err != nil {
			return nil, err
		}
		if missed {
			out = append(out, ended)
		}
		gen, predecessor = generationOf(e), IssueKey(i.Number, gen)
	}
	return out, nil
}

// missedClose reports whether unfinished Work has the issue generation that
// closed ends and nothing else has told it so. It is still true once closed
// itself has, so a scan goes on listing it until the Work finishes and it never
// reads as gone.
//
// Without such Work, it reports whether a wait is on that close
// (closeAwaitedInTx), until the wait ends. With it, what has told the Work has
// met the wait too, and telling the wait again would tell the Work twice.
//
// Work claimed by hand after the issue was reopened didn't miss a close. A
// claim is of the current generation (toClaim), but those of earlier versions
// were all of the first. Any other Work made since then did miss it: a delivery
// or a scan from before the close started it late.
func (g *Ingress) missedClose(ctx context.Context, closed domain.Event, reopened time.Time) (bool, error) {
	missed := false
	err := storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
		missed = false
		w, err := holderInTx(tx, *closed.CorrelationKey)
		if errors.Is(err, storage.ErrNotFound) || err == nil && w.State.Terminal() {
			missed, err = closeAwaitedInTx(tx, *closed.CorrelationKey)
			return err
		}
		if err != nil {
			return err
		}
		// Indexed by Work in the store and over the protocol. A read by key is
		// not: from an extension's own process it is one of the whole log.
		events, err := tx.WorkEvents(w.ID, 0, 0)
		if err != nil {
			return err
		}
		missed = !slices.ContainsFunc(events, func(a domain.AcceptedEvent) bool {
			e := a.Event
			if e.Type == TypeClaimRequested {
				return w.CreatedAt.After(reopened)
			}
			return e.Type == TypeIssueClosed && e.CorrelationKey != nil && *e.CorrelationKey == *closed.CorrelationKey && e.DeliveryID != closed.DeliveryID
		})
		return nil
	})
	return missed, err
}

func (g *Ingress) pullsPage(ctx context.Context, n *normalizer, c cursor, horizon time.Time, b *budget) ([]extension.Observation, int, bool, int, error) {
	items, more, err := page[rawPull](ctx, g.c, g.s.get().Repo, repoPath(g.s.get().Repo, "/pulls")+listing(c.phase, horizon), c.page, perPage)
	if err != nil {
		return nil, 0, false, 0, err
	}
	var left map[int]queueRemoval
	if c.phase == phaseOpenPulls {
		if left, err = g.leftQueue(ctx, n, c.page, items); err != nil && !n.skip("pulls/queue", err) {
			return nil, 0, false, 0, err
		}
	}
	var out []extension.Observation
	i := c.offset
	for ; i < len(items); i++ {
		if i > c.offset && b.spent() {
			break
		}
		p := items[i]
		want, stop := wanted(n.m, c.phase, p.Number, p.State, p.ClosedAt, p.UpdatedAt, horizon)
		if stop {
			return out, len(items), false, len(items), nil
		}
		if !want {
			continue
		}
		if p.State == "open" {
			n.m.listed(p.Number, true)
		}
		b.units += 4
		n.remember(p)
		reads := n.permissionReads()
		item := "pr/" + strconv.Itoa(p.Number)
		o, err := n.pullObservation(ctx, p)
		if err != nil && n.skip(item, err) {
			continue // what is on the PR correlates as the PR does
		}
		if err != nil {
			return nil, 0, false, 0, err
		}
		out = append(out, o)
		reviews, err := n.reviewObservations(ctx, p)
		if err != nil && !n.skip(item+"/review", err) {
			return nil, 0, false, 0, err
		}
		b.units += n.permissionReads() - reads
		out = append(out, reviews...)
		checks, ok, err := n.checksForPull(ctx, p)
		if err != nil && !n.skip(item+"/checks", err) {
			return nil, 0, false, 0, err
		}
		if ok {
			out = append(out, checks)
		}
		conflicts, err := g.conflicts(ctx, n, p)
		if err != nil && !n.skip(item+"/conflicts", err) {
			return nil, 0, false, 0, err
		}
		out = append(out, conflicts...)
		// One from before the horizon was news then, or was before anyone
		// here was told of the queue.
		if l, ok := left[p.Number]; ok && !l.At.Before(horizon) {
			o, err := n.dequeuedObservation(ctx, p, l)
			if err != nil && !n.skip(item+"/queue", err) {
				return nil, 0, false, 0, err
			}
			if err == nil {
				out = append(out, o)
			}
		}
	}
	return out, len(items), more, i, nil
}

// conflicts reads an open PR whose conflicts someone is told of
// (conflictsKey) on its own, since only that read carries mergeable, and
// observes it if it has conflicts. GitHub
// sends no webhook when a PR's mergeability changes (the base branch moving
// under it), so each generation asks.
func (g *Ingress) conflicts(ctx context.Context, n *normalizer, p rawPull) ([]extension.Observation, error) {
	if p.State != "open" {
		return nil, nil
	}
	if _, told, err := n.conflictsKey(ctx, p); err != nil || !told {
		return nil, err
	}
	full, err := g.c.Pull(ctx, g.s.get().Repo, p.Number)
	if IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusGone) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o, ok, err := n.conflictsObservation(ctx, full)
	if err != nil || !ok {
		return nil, err
	}
	return []extension.Observation{o}, nil
}

func (g *Ingress) commentsPage(ctx context.Context, n *normalizer, c cursor, horizon time.Time, b *budget) ([]extension.Observation, int, bool, int, error) {
	path := "/issues/comments"
	if c.phase == phaseReviewComments {
		path = "/pulls/comments"
	}
	items, more, err := page[rawComment](ctx, g.c, g.s.get().Repo, repoPath(g.s.get().Repo, "%s?sort=created&direction=asc%s", path, sinceQuery(horizon)), c.page, perPage)
	if err != nil {
		return nil, 0, false, 0, err
	}
	var out []extension.Observation
	i := c.offset
	for ; i < len(items); i++ {
		if i > c.offset && b.spent() {
			break
		}
		cm := items[i]
		if cm.UpdatedAt != nil && cm.UpdatedAt.Before(horizon.Truncate(time.Second)) {
			continue
		}
		reads := n.permissionReads()
		var o extension.Observation
		var item string
		if c.phase == phaseReviewComments {
			number, ok := numberFromURL(cm.PullRequestURL)
			if !ok {
				continue
			}
			b.units++
			item = commentItem(KindReviewComment, number, cm.ID)
			o, err = n.pullComment(ctx, KindReviewComment, number, cm)
		} else {
			number, ok := numberFromURL(cm.IssueURL)
			if !ok {
				continue
			}
			b.units++
			item = commentItem(KindIssue, number, cm.ID)
			var parent rawIssue
			parent, err = n.issue(ctx, g.s.get().Repo, number)
			if err == nil {
				if parent.PullRequest != nil {
					item = commentItem(KindPullRequest, number, cm.ID)
				}
				if parent.PullRequest == nil && !g.s.get().TrackIssues {
					continue
				}
				o, err = n.conversationComment(ctx, parent, cm)
			}
		}
		b.units += n.permissionReads() - reads
		if errors.Is(err, errGone) || err != nil && n.skip(item, err) {
			continue
		}
		if err != nil {
			return nil, 0, false, 0, err
		}
		out = append(out, o)
	}
	return out, len(items), more, i, nil
}

// scanFailure authors a failed page's cause, so the host records what GitHub
// said (an HTTP status and GitHub's message) rather than an unauthored
// failure. It carries only GitHub's own message field, never the request or
// credentials. The cause stays reachable with errors.As; other errors stay
// unauthored and reach the extension's log.
func scanFailure(err error) error {
	var status *StatusError
	if errors.As(err, &status) {
		return authoredScanError{&extension.OperationError{Code: "http_" + strconv.Itoa(status.Status), Message: status.Error()}, err}
	}
	return err
}

// authoredScanError is a scan failure's authored form and its cause.
type authoredScanError struct {
	op    *extension.OperationError
	cause error
}

func (e authoredScanError) Error() string   { return e.op.Error() }
func (e authoredScanError) Unwrap() []error { return []error{e.op, e.cause} }
