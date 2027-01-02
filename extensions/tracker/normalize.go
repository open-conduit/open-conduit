package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Event family suffixes. A tracker's families are its type plus a suffix
// ("linear.issue.open"). Types name observed state, not webhook actions,
// because reconcile sees state; author class is in the type so a Wait can
// filter agent and bot notes out without a payload predicate.
const (
	SuffixIssueOpen      = ".issue.open"
	SuffixIssueClosed    = ".issue.closed"
	SuffixCommentHuman   = ".comment.human"
	SuffixCommentBot     = ".comment.bot"
	SuffixCommentAgent   = ".comment.agent"
	SuffixDelivery       = ".delivery"
	SuffixClaimRequested = ".claim.requested"
)

// Schemas are versioned per tracker type ("linear.issue.v1").
const (
	schemaIssue    = ".issue.v1"
	schemaComment  = ".comment.v1"
	schemaDelivery = ".delivery.v1"
)

// Types are one tracker's event family names.
type Types struct {
	IssueOpen, IssueClosed, CommentHuman, CommentBot, CommentAgent, Delivery, ClaimRequested string
	SchemaIssue, SchemaComment, SchemaDelivery                                               string
}

// TypesOf returns the family names of a tracker type.
func TypesOf(typ string) Types {
	return Types{IssueOpen: typ + SuffixIssueOpen, IssueClosed: typ + SuffixIssueClosed, CommentHuman: typ + SuffixCommentHuman,
		CommentBot: typ + SuffixCommentBot, CommentAgent: typ + SuffixCommentAgent, Delivery: typ + SuffixDelivery,
		ClaimRequested: typ + SuffixClaimRequested, SchemaIssue: typ + schemaIssue, SchemaComment: typ + schemaComment,
		SchemaDelivery: typ + schemaDelivery}
}

// DeliveryLoss is the declared loss limitation of raw webhook deliveries.
const DeliveryLoss = "Raw webhook deliveries are not replayed by reconcile: the tracker keeps no readable per-delivery history. The issue and comment state they report is recovered by reconcile as canonical observations; a raw delivery missed while push is unavailable is lost."

// Families declares every family a tracker's ingress emits.
func Families(typ string) []extension.EventFamily {
	t := TypesOf(typ)
	var out []extension.EventFamily
	for _, name := range []string{t.IssueOpen, t.IssueClosed, t.CommentHuman, t.CommentBot, t.CommentAgent} {
		out = append(out, extension.EventFamily{Type: name, ReDerivable: true})
	}
	return append(out, extension.EventFamily{Type: t.Delivery, Loss: DeliveryLoss})
}

// IssuePayload is the canonical observed issue state. It omits the update
// time, comment counts, projected status labels and a status the projector
// manages, so neither comments nor projection create issue observations.
// Lifecycle recurrences stay distinct through the reopen generation.
type IssuePayload struct {
	Key     string `json:"key"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	State   string `json:"state"`
	Waiting bool   `json:"waiting,omitempty"`
	// LeftOut is the entry's own setting that doesn't select the issue
	// (Jira's jql), so it isn't claimed. Only a delivery about one says so,
	// for the route trace, since a scan doesn't list it. It is never set for
	// an issue live Work has, which is followed whether or not it is selected.
	LeftOut string `json:"left_out,omitempty"`
	// Status is the workflow status, empty when it is one the entry's
	// transitions name (a projection).
	Status string              `json:"status,omitempty"`
	Labels []string            `json:"labels"`
	Attrs  map[string][]string `json:"attrs,omitempty"`
	Author string              `json:"author,omitempty"`
	// AuthorKind is what an author outside the team is to it
	// (Issue.AuthorKind). It is left out for everyone else, so an ordinary
	// issue is the observation it was before entries had admit.
	AuthorKind string `json:"author_kind,omitempty"`
	// AuthorAdmitted says that the entry admits an open issue's outside author.
	// The routes judge an observation once, so this is what has them judge the
	// issue again when admit.authors comes to name the author's kind: it makes
	// one more version of it, which starts Work only if nothing else refuses
	// the issue and no Work has it. They still go by the config as it is when
	// they are asked, not by this. A closed issue never says it, or a change of
	// config would tell its Work of the close again.
	AuthorAdmitted bool `json:"author_admitted,omitempty"`
	// PersonID is Issue.PersonID, whom the issue's Work is asked for by. It is
	// no part of what the observation is a version of, or every open issue
	// would be news to its Work on an upgrade.
	PersonID  string    `json:"person_id,omitempty"`
	URL       string    `json:"url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// Generation is the reopen generation ("" before any reopening);
	// Predecessor is the previous generation's external ID.
	Generation  string `json:"generation,omitempty"`
	Predecessor string `json:"predecessor,omitempty"`
	// ReopenedAt is set only on a close found in the issue's history once it
	// was open again (endedObservation), and is when that was. Such a close
	// has no title, body, labels or author.
	ReopenedAt *time.Time `json:"reopened_at,omitempty"`
	// ClosedFor is set only when the entry's transitions closed the issue, and
	// is the Work whose state they closed it for.
	ClosedFor *ClosedFor `json:"closed_for,omitempty"`
}

// ClosedFor is the Work, and the state it was in, that the entry's transitions
// closed an issue for.
type ClosedFor struct {
	Work  domain.ID `json:"work"`
	State string    `json:"state,omitempty"`
}

// expected reports whether the close is no news to w: its own state closed the
// issue, and it goes on hearing the issue there. In the state done a close is
// all that w had left to hear of, so it is told of that one, and can finish.
func (p IssuePayload) expected(w domain.ID) bool {
	return p.ClosedFor != nil && p.ClosedFor.Work == w && p.ClosedFor.State != "done"
}

// CommentPayload is one comment on an issue.
type CommentPayload struct {
	Issue  string `json:"issue"`
	ID     string `json:"id"`
	Author string `json:"author,omitempty"`
	// AuthorKind is as on IssuePayload.
	AuthorKind string    `json:"author_kind,omitempty"`
	Bot        bool      `json:"bot,omitempty"`
	Body       string    `json:"body"`
	URL        string    `json:"url,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	Edited     bool      `json:"edited,omitempty"`
	Agent      *Agent    `json:"agent,omitempty"`
}

// DeliveryPayload is a raw webhook delivery (one-shot).
type DeliveryPayload struct {
	Event    string   `json:"event"`
	Delivery string   `json:"delivery"`
	Issues   []string `json:"issues,omitempty"`
	Comments []string `json:"comments,omitempty"`
}

var keyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*-[0-9]{1,12}$`)

// ValidKey reports whether s looks like a tracker issue key.
func ValidKey(s string) bool { return keyPattern.MatchString(s) }

// IssueKey is the correlation external ID of an issue generation.
func IssueKey(key, generation string) string {
	if generation == "" {
		return "issue/" + key
	}
	return "issue/" + key + "/generation/" + generation
}

var issueKeyPattern = regexp.MustCompile(`^issue/([A-Za-z][A-Za-z0-9_]*-[0-9]{1,12})(?:/generation/(reopen-[0-9]+))?(?:/claim/[0-9]+)?$`)

// ParseIssueKey extracts the issue key and generation from an external ID: an
// IssueKey, or the key of a later claim of the issue (claimKey).
func ParseIssueKey(id string) (string, string, bool) {
	m := issueKeyPattern.FindStringSubmatch(id)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

func generationOf(t time.Time) string { return "reopen-" + strconv.FormatInt(t.UTC().Unix(), 10) }

// generation is the reopen generation current at time at: the latest reopen
// at or before it. It depends only on immutable history, so push and
// reconcile agree. prev is the generation before it, when gen isn't the first.
func generation(reopens []time.Time, at time.Time) (gen, prev string, since time.Time) {
	sorted := append([]time.Time(nil), reopens...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Before(sorted[j]) })
	for _, r := range sorted {
		if r.After(at) {
			break
		}
		prev, gen, since = gen, generationOf(r), r.UTC()
	}
	return gen, prev, since
}

// endedGeneration is a reopen generation that is over: the issue closed, and
// was reopened as the next one at reopened.
type endedGeneration struct {
	gen, prev string
	reopened  time.Time
}

// endedGenerations are an issue's generations before the current one, oldest
// first. Reopenings within one second make one generation, as they do in
// generation.
func endedGenerations(reopens []time.Time) []endedGeneration {
	sorted := append([]time.Time(nil), reopens...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Before(sorted[j]) })
	var out []endedGeneration
	gen, prev := "", ""
	for _, r := range sorted {
		next := generationOf(r)
		if next == gen {
			continue
		}
		out = append(out, endedGeneration{gen: gen, prev: prev, reopened: r.UTC()})
		gen, prev = next, gen
	}
	return out
}

// errUnidentified is a comment without the identity or timestamps an
// observation needs.
var errUnidentified = errors.New("tracker comment without identity or timestamps")

// normalizer turns Service reads into canonical observations. It is shared
// by push and reconcile so equal state has equal identity from either.
type normalizer struct {
	s        Settings
	svc      Service
	t        Types
	received time.Time
	read     map[string]lifecycle // by current key
	// owned says which of an issue's external IDs a Work owns ("" for none).
	owned func(ctx context.Context, ids []string) (string, error)
	// projections are the projector's records of the issue with these keys.
	projections func(ctx context.Context, keys []string) ([]projectionState, error)
	names       map[string]string
}

func newNormalizer(s Settings, svc Service, received time.Time, owned func(context.Context, []string) (string, error)) *normalizer {
	return &normalizer{s: s, svc: svc, t: TypesOf(s.Type), received: received, read: map[string]lifecycle{}, owned: owned, names: map[string]string{}}
}

func (n *normalizer) history(ctx context.Context, key string) (lifecycle, error) {
	if l, ok := n.read[key]; ok {
		return l, nil
	}
	h, err := n.svc.History(ctx, key)
	if err != nil {
		return lifecycle{}, err
	}
	// Read after the history: the projector records a reopening before it
	// makes it, so any that the history shows is on record by now.
	var records []projectionState
	if n.projections != nil {
		if records, err = n.projections(ctx, append([]string{key}, h.PreviousKeys...)); err != nil {
			return lifecycle{}, err
		}
	}
	l := newLifecycle(h, records)
	n.read[key] = l
	return l, nil
}

// closedFor is the Work the projector closed an issue for, nil when it is open
// or someone else closed it. The records are read again, since a Work's state
// can change while its issue doesn't, and h may be from before.
func (n *normalizer) closedFor(ctx context.Context, i Issue, h lifecycle) (*ClosedFor, error) {
	if i.Open || !h.projected || n.projections == nil {
		return nil, nil
	}
	records, err := n.projections(ctx, append([]string{i.Key}, h.previousKeys...))
	if err != nil {
		return nil, err
	}
	for _, st := range records {
		if m := st.closedFor(i, h.all); m != nil {
			return &ClosedFor{Work: m.Work, State: m.State}, nil
		}
	}
	return nil, nil
}

// name is the key an issue generation is identified by. That is its current
// key, unless the issue was moved while a Work owned it under an earlier
// one: the generation then keeps that key, so what happens to the issue
// still reaches its Work, and nothing already observed is observed again
// under a new name.
func (n *normalizer) name(ctx context.Context, key string, h lifecycle, gen string) (string, error) {
	if len(h.previousKeys) == 0 || n.owned == nil {
		return key, nil
	}
	memo := IssueKey(key, gen)
	if name, ok := n.names[memo]; ok {
		return name, nil
	}
	ids := []string{memo}
	for _, k := range h.previousKeys {
		if ValidKey(k) {
			ids = append(ids, IssueKey(strings.ToUpper(k), gen))
		}
	}
	id, err := n.owned(ctx, ids)
	if err != nil {
		return "", err
	}
	name := key
	if k, _, ok := ParseIssueKey(id); ok {
		name = k
	}
	n.names[memo] = name
	return name, nil
}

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
		ID: domain.ID(n.s.Type + "-" + digest(n.s.Namespace, delivery)[:40]), Type: typ, Source: n.s.Namespace, DeliveryID: delivery,
		OccurredAt: occurred, ReceivedAt: n.received, CorrelationKey: &k, Data: domain.Payload{Schema: schema, Data: data},
	}}, nil
}

func (n *normalizer) managedStatus(status string) bool {
	for _, s := range n.s.Transitions {
		if sameStatus(s, status) {
			return true
		}
	}
	return false
}

func (n *normalizer) labels(ls []string) []string {
	skip := map[string]bool{}
	for _, s := range n.s.Labels.Statuses() {
		skip[strings.ToLower(s)] = true
	}
	out := []string{}
	for _, l := range ls {
		if !skip[strings.ToLower(l)] {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

func attrs(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := map[string][]string{}
	for k, vs := range in {
		var keep []string
		for _, v := range vs {
			if v = strings.TrimSpace(v); v != "" {
				keep = append(keep, v)
			}
		}
		if len(keep) > 0 {
			sort.Strings(keep)
			out[strings.ToLower(k)] = keep
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// issueObservation normalizes an issue in its current generation.
func (n *normalizer) issueObservation(ctx context.Context, i Issue) (extension.Observation, error) {
	if !ValidKey(i.Key) {
		return extension.Observation{}, errors.New("tracker issue without a valid key")
	}
	h, err := n.history(ctx, i.Key)
	if err != nil {
		return extension.Observation{}, err
	}
	forever := time.Unix(1<<40, 0)
	gen, prevGen, since := generation(h.reopens, forever)
	name, err := n.name(ctx, i.Key, h, gen)
	if err != nil {
		return extension.Observation{}, err
	}
	prev := ""
	if gen != "" {
		was, err := n.name(ctx, i.Key, h, prevGen)
		if err != nil {
			return extension.Observation{}, err
		}
		prev = IssueKey(was, prevGen)
	}
	kind, err := outsider(ctx, n.svc, i.AuthorID, i.AuthorKind)
	if err != nil {
		return extension.Observation{}, err
	}
	state, typ := "open", n.t.IssueOpen
	if !i.Open {
		state, typ = "closed", n.t.IssueClosed
	}
	status := i.Status
	if n.managedStatus(status) {
		status = ""
	}
	by, err := n.closedFor(ctx, i, h)
	if err != nil {
		return extension.Observation{}, err
	}
	p := IssuePayload{Key: i.Key, Title: i.Title, Body: i.Body, State: state, Waiting: i.Open && i.Waiting, LeftOut: i.LeftOut, Status: status,
		Labels: n.labels(i.Labels), Attrs: attrs(i.Attrs), Author: i.Author, AuthorKind: kind, AuthorAdmitted: i.Open && kind != "" && n.s.Admits(kind), URL: i.URL, CreatedAt: i.CreatedAt.UTC(),
		Generation: gen, Predecessor: prev, ClosedFor: by}
	occurred := i.CreatedAt
	if since.After(occurred) {
		occurred = since
	}
	// A reopening of the projector's own starts no generation, but the close
	// after it is another one, which the issue's Work has yet to hear of.
	if own := h.lastOwn(forever); own.After(occurred) {
		occurred = own
	}
	key := domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueKey(name, gen)}
	o, err := n.observation("issue/"+name, typ, key, occurred, n.t.SchemaIssue, p)
	if err != nil || i.PersonID == "" {
		return o, err
	}
	p.PersonID = i.PersonID
	o.Event.Data.Data, err = json.Marshal(p)
	return o, err
}

// endedObservation is the close of an issue's earlier generation, for one that
// nobody saw while the issue was closed. It says only what the issue's history
// does. What the issue said when it closed isn't known, and what it says now is
// the reopened issue's. So every reading of it is the same observation too,
// however the issue changes. It is an item of its own, beside the issue's
// current state.
func (n *normalizer) endedObservation(ctx context.Context, i Issue, h lifecycle, e endedGeneration) (extension.Observation, error) {
	name, err := n.name(ctx, i.Key, h, e.gen)
	if err != nil {
		return extension.Observation{}, err
	}
	prev := ""
	if e.gen != "" {
		was, err := n.name(ctx, i.Key, h, e.prev)
		if err != nil {
			return extension.Observation{}, err
		}
		prev = IssueKey(was, e.prev)
	}
	p := IssuePayload{Key: name, State: "closed", Labels: []string{}, URL: n.svc.IssueURL(name), CreatedAt: i.CreatedAt.UTC(),
		Generation: e.gen, Predecessor: prev, ReopenedAt: &e.reopened}
	key := domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueKey(name, e.gen)}
	return n.observation(key.ExternalID+"/closed", n.t.IssueClosed, key, e.reopened, n.t.SchemaIssue, p)
}

// commentObservation normalizes a comment, keyed to the issue generation
// current when it was written.
func (n *normalizer) commentObservation(ctx context.Context, issue string, c Comment) (extension.Observation, error) {
	if !ValidKey(issue) || c.ID == "" || strings.ContainsAny(c.ID, "/ \t\r\n") {
		return extension.Observation{}, errUnidentified
	}
	created, updated := c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	if created.IsZero() {
		created = updated
	}
	if updated.Before(created) {
		updated = created
	}
	if created.IsZero() {
		return extension.Observation{}, errUnidentified
	}
	h, err := n.history(ctx, issue)
	if err != nil {
		return extension.Observation{}, err
	}
	gen, _, _ := generation(h.reopens, created)
	name, err := n.name(ctx, issue, h, gen)
	if err != nil {
		return extension.Observation{}, err
	}
	// A comment's payload is what it was before the issue moved, link
	// included (the service redirects the old one), or every comment
	// already handed over would look new.
	url := c.URL
	if name != issue {
		url = strings.Replace(url, "/"+issue, "/"+name, 1)
	}
	kind, err := outsider(ctx, n.svc, c.AuthorID, c.AuthorKind)
	if err != nil {
		return extension.Observation{}, err
	}
	c.Agent = c.marked(kind)
	typ := n.t.CommentHuman
	switch {
	case c.Agent != nil:
		typ = n.t.CommentAgent
	case c.Bot:
		typ = n.t.CommentBot
	}
	p := CommentPayload{Issue: name, ID: c.ID, Author: c.Author, AuthorKind: kind, Bot: c.Bot, Body: c.Body, URL: url, CreatedAt: created,
		UpdatedAt: updated, Edited: updated.Sub(created) > 2*time.Second, Agent: c.Agent}
	key := domain.CorrelationKey{Source: n.s.Namespace, ExternalID: IssueKey(name, gen)}
	o, err := n.observation("issue/"+name+"/comment/"+c.ID, typ, key, updated, n.t.SchemaComment, p)
	o.Event.RouteOnly = !n.s.Admits(kind)
	return o, err
}

// GenerationAt is the reopen generation current at time at, given an issue's
// reopen history ("" before any reopening). A code host uses it to key a
// pull request to the issue generation current when the PR was created.
func GenerationAt(reopens []time.Time, at time.Time) string {
	gen, _, _ := generation(reopens, at)
	return gen
}
