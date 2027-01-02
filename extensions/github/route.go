package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// WorkKind is the kind of Work claimed for an issue generation.
const WorkKind = "github.issue"

// WorkKindPull is the kind of Work claimed for a pull request: it owns the
// PR's own key (PullRequestKey), never its issue's key, so it runs alongside
// any Work that owns the issue the PR belongs to.
const WorkKindPull = "github.pull_request"

// WorkKindAck is the kind of Work that acknowledges an issue opened by an
// author admit.authors doesn't admit: it owns the copy of the issue's
// opening (IssueAckKey), never the issue's key, so the issue can still be
// claimed, and projection leaves the issue's labels and comments alone.
const WorkKindAck = "github.issue.ack"

// What a `github` route claims (RouteConfig.Claim).
const (
	ClaimIssues       = "issues"
	TrackPullRequests = "pull_requests"
	ClaimAcks         = "acknowledgements"
)

// RouteConfig is the opaque config of a `github` route. Claim is what it
// claims as Work: issues (the default); pull_requests, each open PR's
// own Work, from the copies an entry with track_pull_requests
// observes; or acknowledgements, Work for each new issue whose author
// admit.authors doesn't admit, from the copies an entry with
// acknowledge_issues observes. Drafts lets a pull_requests route claim draft PRs too; by
// default a draft is claimed once it is marked ready. Authors limits an issues
// or pull_requests route to what those logins opened (dependabot[bot],
// renovate[bot]), compared without case, and admits them by name in place
// of the entry's admit.authors (labels and admit.forks still hold); anyone
// else's falls through to the next route. Match narrows the same routes to what
// carries one of its labels, which admits nobody: the entry's labels and authors
// still decide.
type RouteConfig struct {
	Claim   string     `json:"claim,omitempty"`
	Drafts  bool       `json:"drafts,omitempty"`
	Authors []string   `json:"authors,omitempty"`
	Match   RouteMatch `json:"match,omitzero"`
}

// RouteMatch is what an issue or PR must have for a route to claim it. Labels
// are compared without case, and any one of them is enough.
type RouteMatch struct {
	Labels []string `json:"labels,omitempty"`
}

// ParseRoute decodes and defaults a `github` route's config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseRoute(data []byte) (RouteConfig, error) {
	var c RouteConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, fmt.Errorf("%w: %w", errRoute, err)
	}
	ce := &extension.ConfigError{}
	switch c.Claim {
	case "":
		c.Claim = ClaimIssues
	case ClaimIssues, TrackPullRequests, ClaimAcks:
	default:
		return c, extension.Invalid("/claim", "unknown_claim", "claim must be issues, pull_requests or acknowledgements").RefusedAs(errRoute)
	}
	if c.Drafts && c.Claim != TrackPullRequests {
		ce.Add("/drafts", "wrong_claim", "drafts applies only to claim pull_requests")
	}
	if len(c.Authors) > 0 && c.Claim == ClaimAcks {
		ce.Add("/authors", "wrong_claim", "authors applies only to claim issues or pull_requests")
	}
	if len(c.Match.Labels) > 0 && c.Claim == ClaimAcks {
		ce.Add("/match", "wrong_claim", "match applies only to claim issues or pull_requests")
	}
	for i, l := range c.Match.Labels {
		if strings.TrimSpace(l) == "" {
			ce.Add(extension.ConfigPointer("match", "labels", i), "required", "a label has a name")
		}
	}
	for i, a := range c.Authors {
		if !validLogin(a) {
			ce.Add(extension.ConfigPointer("authors", i), "invalid_login", "authors are GitHub logins, such as dependabot[bot]")
		}
	}
	return c, ce.RefusedAs(errRoute)
}

// authorSkip says why a route that names authors leaves what author opened
// to the next route ("" when it names them, or names no one). other is that
// the author isn't the account the config named by that login.
func (c RouteConfig) authorSkip(what, author string, other bool) string {
	named := namesLogin(c.Authors, author)
	if len(c.Authors) == 0 || named && !other {
		return ""
	}
	if named {
		return "the " + what + " is by " + author + ", " + notTheNamed
	}
	if author == "" {
		author = "(unknown)"
	}
	return "the " + what + " is by " + author + ", not one of this route's authors (" + strings.Join(c.Authors, ", ") + ")"
}

// labelSkip says why a route that matches labels leaves what carries these to
// the next route ("" when one matches, or it names none).
func (c RouteConfig) labelSkip(what string, labels []string) string {
	if len(c.Match.Labels) == 0 || slices.ContainsFunc(c.Match.Labels, func(want string) bool {
		return slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, strings.TrimSpace(want)) })
	}) {
		return ""
	}
	return "the " + what + " has none of this route's labels (" + strings.Join(c.Match.Labels, ", ") + ")"
}

// ValidateRoute is the config.Registry validator of a `github` route.
func ValidateRoute(data json.RawMessage) error {
	_, err := ParseRoute(data)
	return err
}

// TypeClaimRequested is an operator's claim by hand: the Event of the
// entry's "claim" action (Actions), accepted under extension.ActionSource,
// whose correlation key is the one the entry's news of the issue or PR
// carries: `issue/N`, its generation's once reopened, or `pull_request/N`. It
// creates Work for the issue whatever its labels (a manual claim overrides
// routes). A PR's carries the PR (SchemaPull), and creates Work where a
// pull_requests route admits it. Work that had the item and has finished is
// succeeded (claimed). The same Event posted any other way claims nothing.
const TypeClaimRequested = "github.claim.requested"

// claimSource is the entry a TypeClaimRequested Event names, or false for one
// that didn't come from the claim action.
func claimSource(e domain.Event) (string, bool) {
	if e.Source != extension.ActionSource || e.CorrelationKey == nil || newsKey(*e.CorrelationKey) != *e.CorrelationKey {
		return "", false
	}
	return e.CorrelationKey.Source, true
}

// issueClaim is the data of a TypeClaimRequested Event for an issue: its number
// and the labels it carried, without those the host keeps on it.
type issueClaim struct {
	Number int      `json:"number"`
	Labels []string `json:"labels,omitempty"`
}

// pullClaim is the context (SchemaClaim) of a PR's Work that a claim by hand
// started. State is the PR's state the claim gave it (pullDigest). A PR claimed
// before any scan or webhook brought it is observed for the first time only
// afterwards, which is no news to that Work unless the PR changed meanwhile.
type pullClaim struct {
	Number int    `json:"number"`
	State  string `json:"state"`
}

// pullDigest identifies everything an observation of a PR says of it.
func pullDigest(p PullPayload) string {
	data, _ := json.Marshal(p)
	return digest(string(data))
}

// claimedAs reports whether w was started by a claim of a PR in the state p.
func claimedAs(w domain.Work, p PullPayload) bool {
	var c pullClaim
	return w.Context.Schema == SchemaClaim && json.Unmarshal(w.Context.Data, &c) == nil && c.State == pullDigest(p)
}

// Route is the deterministic `github` route handler: the adapter's opt-in/skip
// claim policy and input selection. It reads only the detached Event, Scope
// and Work snapshot. Labels inform the claim decision for an unowned issue and
// nothing else; Work lifecycle never depends on them.
type Route struct{}

var _ extension.RouteHandler = Route{}

// scopeExtensions decodes the extension list from the effective scope
// metadata (core.config.scope.v1), ignoring everything else in it.
func scopeExtensions(scope domain.Scope) []struct {
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
} {
	var meta struct {
		Extensions []struct {
			Type   string          `json:"type"`
			Config json.RawMessage `json:"config"`
		} `json:"extensions"`
	}
	if len(scope.Config.Data) == 0 || json.Unmarshal(scope.Config.Data, &meta) != nil {
		return nil
	}
	return meta.Extensions
}

// settingsFor finds the github entry whose namespace produced the event.
func settingsFor(scope domain.Scope, source string) (Settings, bool) {
	for _, x := range scopeExtensions(scope) {
		if x.Type != Type {
			continue
		}
		s, err := parseSettings(x.Config, nil, false)
		if err == nil && s.Namespace == source && s.Scope == string(scope.ID) {
			return s, true
		}
	}
	return Settings{}, false
}

func has(labels []string, name string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, name) {
			return true
		}
	}
	return false
}

// Admits is the claim admission rule: no skip label,
// one of the required labels when any are configured, and not carrying the
// claimed label unless this is a reopened generation (a claimed, unowned issue
// belongs to another owner). Scheduled issues are claimed by HoldRoute.
func (l Labels) Admits(p IssuePayload) bool {
	if p.State != "open" || has(p.Labels, l.Scheduled) {
		return false
	}
	for _, s := range l.Skip {
		if has(p.Labels, s) {
			return false
		}
	}
	if has(p.Labels, l.Claimed) && p.Generation == "" {
		return false
	}
	if len(l.Require) == 0 {
		return true
	}
	for _, r := range l.Require {
		if has(p.Labels, r) {
			return true
		}
	}
	return false
}

// refusal says why Admits refuses p ("" when it admits it).
func (l Labels) refusal(p IssuePayload) string {
	switch {
	case p.State != "open":
		return "the issue is " + p.State
	case has(p.Labels, l.Scheduled):
		return "the issue carries " + l.Scheduled + "; a hold route claims it"
	}
	for _, s := range l.Skip {
		if has(p.Labels, s) {
			return "the issue carries the skip label " + s
		}
	}
	if has(p.Labels, l.Claimed) && p.Generation == "" {
		return "the issue already carries " + l.Claimed
	}
	if !l.Admits(p) {
		return "the issue carries none of " + strings.Join(l.Require, ", ")
	}
	return ""
}

// authorRefusal says why an issue's or PR's author may not start Work ("" when
// they may): their association with the repository is not one admit.authors
// names. Write or admin permission on the repository counts as COLLABORATOR,
// whatever the association says, since GitHub reports a member whose org
// membership is private as a CONTRIBUTOR. This connection's own App bot
// (byConnection: the normalizer matched the author against the identity its
// writes go out as) is admitted, so the follow-up issues its agents file
// start; no other bot is, whatever its body, since a dependency bot's release
// notes or a workflow's output carry outside text.
func (s Settings) authorRefusal(what, author, association, permission string, byConnection bool) string {
	if slices.Contains(s.Authors, AnyAuthor) || byConnection {
		return ""
	}
	association = strings.ToUpper(association)
	if association != "" && slices.Contains(s.Authors, association) {
		return ""
	}
	if writesRepository(permission) && slices.Contains(s.Authors, CollaboratorAssociation) {
		return ""
	}
	if association == "" {
		association = "of unknown association"
	}
	if author == "" {
		author = "(unknown)"
	}
	return fmt.Sprintf("the %s's author %s is %s on the repository; admit.authors admits %s", what, author, association, strings.Join(s.Authors, ", "))
}

// writesRepository reports whether a repository permission can push to it
// (admin, or write, which is maintain's too).
func writesRepository(permission string) bool {
	switch strings.ToLower(permission) {
	case "admin", "maintain", "write":
		return true
	}
	return false
}

// issueRefusal says why an unowned issue may not start Work ("" when it
// may): its labels, then its author.
func (s Settings) issueRefusal(l Labels, p IssuePayload) string {
	if reason := l.refusal(p); reason != "" {
		return reason
	}
	return s.authorRefusal("issue", p.Author, p.AuthorAssociation, p.AuthorPermission, p.ByConnection)
}

// pullRefusal says why an open PR may not start Work ("" when it may): a
// fork, unless admit.forks, then its author.
func (s Settings) pullRefusal(p PullPayload) string {
	if p.Fork && !s.Forks {
		return "the PR comes from a fork, and admit.forks is off"
	}
	return s.authorRefusal("PR", p.Author, p.AuthorAssociation, p.AuthorPermission, p.ByConnection)
}

// Match selects input for existing Work and creates Work for admitted
// issues, saying what the Work is when the input tells (display).
func (r Route) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := r.match(ctx, in)
	switch {
	case err != nil || !d.Match || d.Deliver == extension.DeliverNone:
	case d.Successor:
		d.Display = displayAgain(*in.Work, in.Event.Event)
	default:
		d.Display = display(in.Work, in.Event.Event)
	}
	return d, err
}

func (r Route) match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if !strings.HasPrefix(e.Type, "github.") || e.Type == TypeDelivery {
		return extension.Skip("not a GitHub event"), nil
	}
	rc, err := ParseRoute(in.Route.Config.Data)
	if err != nil {
		return extension.Skip("the route's config is invalid"), nil
	}
	// A PR given to the Work that opened it is that Work's, whatever the
	// route claims: every github route attaches it and passes on its news.
	if e.Type == TypePullOwned {
		return owned(in), nil
	}
	if ownedWork(in) {
		return r.ownedNews(in), nil
	}
	var d extension.RouteDecision
	switch rc.Claim {
	case TrackPullRequests:
		d = r.matchPull(in, rc)
	case ClaimAcks:
		d = matchAck(in)
	default:
		d = r.matchIssue(in, rc)
	}
	if in.Work != nil && in.Work.Kind != WorkKindHeld && d.Match && !d.Successor && d.Deliver == extension.DeliverRoute {
		// News of existing Work doesn't say who opened the issue or PR, so
		// the first route to hear it may not be the one that claimed the
		// Work, which stays with the agent it has. A held issue's Work runs
		// on the hold's binding, so the route's own takes its input,
		// comments that arrive during the hold included.
		d.Deliver = extension.DeliverCurrent
	}
	return d, nil
}

// askedBy is who asked for the Work of an issue or PR (RouteDecision.RequestedBy):
// its author, and nobody when a bot opened it, the connection's own included,
// which is how an agent files one.
func askedBy(author, authorType string, byConnection bool) string {
	if authorType == "Bot" || byConnection {
		return ""
	}
	return extension.Person(Type, author)
}

// matchIssue is an issues route: it creates Work for an admitted issue, or
// one claimed by hand, and selects that Work's input. With authors it leaves
// what no author can be read from, a claim by hand and a held issue's Work
// (which HoldRoute claims under admit.authors), to a route without. With match it
// leaves a held issue's Work, whose labels the hold's news doesn't say.
func (r Route) matchIssue(in extension.RouteInput, rc RouteConfig) extension.RouteDecision {
	e := in.Event.Event
	if in.Work != nil && in.Work.Kind == WorkKindPull {
		return extension.Skip("a PR's own Work takes input from a pull_requests route")
	}
	if in.Work != nil && in.Work.Kind == WorkKindAck {
		return extension.Skip("an acknowledgement takes input from an acknowledgements route")
	}
	if in.Work != nil && in.Work.Kind == WorkKindHeld && len(rc.Authors) > 0 {
		return extension.Skip("a held issue's Work takes input from an issues route without authors")
	}
	if in.Work != nil && in.Work.Kind == WorkKindHeld && len(rc.Match.Labels) > 0 {
		return extension.Skip("a held issue's Work takes input from an issues route without match")
	}
	if k := e.CorrelationKey; k != nil {
		if _, ok := ParseIssueAckKey(k.ExternalID); ok {
			return extension.Skip("a copy of an issue's opening, for an acknowledgements route")
		}
	}
	source := e.Source
	if e.Type == TypeHoldReleased && e.CorrelationKey != nil {
		// Emitted by the hold executor: its source is the execution.
		source = e.CorrelationKey.Source
	}
	if e.Type == TypeClaimRequested {
		// Only the claim action claims by hand; the key names the entry's issue.
		var ok bool
		if source, ok = claimSource(e); !ok {
			return extension.Skip("a claim comes only from the claim action")
		}
		if _, ok := ParsePullRequestKey(e.CorrelationKey.ExternalID); ok {
			return extension.Skip("a claim of a PR, for a pull_requests route")
		}
		if _, _, ok := ParseIssueKey(e.CorrelationKey.ExternalID); !ok {
			return extension.Skip("a claim names an issue")
		}
	}
	s, ok := settingsFor(in.Scope, source)
	if !ok {
		return extension.Skip("no github entry in this scope reads " + source)
	}
	if e.CorrelationKey == nil {
		return extension.Skip("the event names no issue or pull request")
	}
	if e.Type == TypeClaimRequested {
		// A manual claim overrides the admission labels.
		// It never feeds Work that is still alive, which has the issue.
		if in.Work != nil && !in.Work.State.Terminal() {
			return extension.Skip("the issue already has Work")
		}
		if len(rc.Authors) > 0 {
			return extension.Skip("a claim by hand doesn't say who opened the issue; an issues route without authors takes it")
		}
		var c issueClaim
		if len(rc.Match.Labels) > 0 && json.Unmarshal(e.Data.Data, &c) != nil {
			return extension.Skip("the claim's data is unreadable")
		}
		if reason := rc.labelSkip("issue", c.Labels); reason != "" {
			return extension.Skip(reason)
		}
		return claimed(in, extension.RouteDecision{Match: true, Kind: WorkKind, RequestedBy: e.Actor, Reason: "claimed by hand"})
	}
	if in.Work == nil {
		if e.Type != TypeIssueOpen || e.Data.Schema != SchemaIssue {
			return extension.Skip("only an opened issue starts Work")
		}
		var p IssuePayload
		if json.Unmarshal(e.Data.Data, &p) != nil {
			return extension.Skip("the issue data is unreadable")
		}
		if reason := rc.authorSkip("issue", p.Author, p.OtherAccount); reason != "" {
			return extension.Skip(reason)
		}
		if reason := rc.labelSkip("issue", p.Labels); reason != "" {
			return extension.Skip(reason)
		}
		by := askedBy(p.Author, p.AuthorType, p.ByConnection)
		if len(rc.Authors) > 0 {
			// Admitted by name, whatever their association (a bot's is
			// NONE); the labels still decide.
			p.ByConnection = true
		}
		if reason := s.issueRefusal(s.Labels, p); reason != "" {
			return extension.Skip(reason)
		}
		return extension.RouteDecision{Match: true, Kind: WorkKind, RequestedBy: by, Reason: "an open issue the labels and its author admit"}
	}
	switch e.Type {
	case TypeIssueClosed, TypePullMerged, TypePullClosed, TypePullConflicts, TypePullDequeued, TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing:
		return extension.RouteDecision{Match: true, Finishing: e.Type == TypeChecksPassed, Reason: "news for the issue's agent"}
	case TypeHoldReleased:
		if in.Event.Event.WorkID != in.Work.ID {
			return extension.Skip("released for other Work")
		}
		return extension.RouteDecision{Match: true, Reason: "the hold ended; the agent starts"}
	case TypeCommentHuman, TypeCommentAgent, TypeCommentBot:
		return r.commentNews(in, s)
	case TypePullOpen:
		var p PullPayload
		if e.Data.Schema == SchemaPull && json.Unmarshal(e.Data.Data, &p) == nil && openedBy(p, in.Work.ID) {
			return ownHistory("a PR this Work opened", true)
		}
	}
	return extension.Skip(e.Type + " is not passed to the agent")
}

// ownedWork reports whether the Event is news of a PR the Work was given when
// it opened it: news on the PR's own key (PullKey), which only that Work owns.
// The PRs from an issue's branch have theirs on the issue's.
func ownedWork(in extension.RouteInput) bool {
	return in.Work != nil && in.Work.Kind != WorkKindAck && onPull(in.Event.Event)
}

// onPull reports whether e is news on a PR's own key.
func onPull(e domain.Event) bool {
	if e.CorrelationKey == nil {
		return false
	}
	_, rest, ok := pullItem(e.CorrelationKey.ExternalID)
	return ok && rest == ""
}

// owned attaches a PR to the Work that opened it. Only the
// tools accept TypePullOwned, from the entry's own source, once
// github.pr.create opened the PR for that Work; the family is sealed, so no
// executor can emit it, and the source is checked again here. The
// attachment is not input: the Work's own turn opened the PR and may still
// be running.
func owned(in extension.RouteInput) extension.RouteDecision {
	e := in.Event.Event
	if in.Work == nil || e.WorkID != in.Work.ID {
		return extension.Skip("a PR is given only to the Work that opened it")
	}
	if in.Work.Kind == WorkKindAck {
		return extension.Skip("an acknowledgement opens no PR")
	}
	var p PullOwned
	if e.Data.Schema != SchemaPullOwned || json.Unmarshal(e.Data.Data, &p) != nil || p.Number <= 0 {
		return extension.Skip("not an owned PR payload")
	}
	if e.Source != p.Namespace {
		return extension.Skip("an owned PR comes only from its entry's own source")
	}
	if _, ok := settingsFor(in.Scope, p.Namespace); !ok {
		return extension.Skip("no github entry in this scope reads " + p.Namespace)
	}
	key := domain.CorrelationKey{Source: p.Namespace, ExternalID: PullKey(p.Number)}
	return extension.RouteDecision{Match: true, AttachKeys: []domain.CorrelationKey{key}, Deliver: extension.DeliverNone, Reason: "a PR this Work opened"}
}

// ownedNews selects the news of a PR the Work was given when it opened it,
// as an issue's Work hears of those from its branch: merges, closes, conflicts, leaving the
// merge queue, check results and comments. It is queued on the binding that
// Work runs on, not the route's, so the agent that opened the PR answers.
func (r Route) ownedNews(in extension.RouteInput) extension.RouteDecision {
	e := in.Event.Event
	s, ok := settingsFor(in.Scope, e.Source)
	if !ok {
		return extension.Skip("no github entry in this scope reads " + e.Source)
	}
	var d extension.RouteDecision
	switch e.Type {
	case TypePullMerged, TypePullClosed, TypePullConflicts, TypePullDequeued, TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing:
		d = extension.RouteDecision{Match: true, Finishing: e.Type == TypeChecksPassed, Reason: "news of a PR this Work opened"}
	case TypeCommentHuman, TypeCommentAgent, TypeCommentBot:
		d = r.commentNews(in, s)
	case TypePullOpen:
		if in.Work.Kind == WorkKindPull {
			// Its wait is for versions of the PR it is for (pullWaitTypes), and
			// would take a skipped one of this PR's for that.
			return ownHistory("a PR this Work opened", true)
		}
		return extension.Skip(e.Type + " is not passed to the agent")
	default:
		return extension.Skip(e.Type + " is not passed to the agent")
	}
	if d.Match && d.Deliver != extension.DeliverNone {
		d.Deliver = extension.DeliverCurrent
	}
	return d
}

// commentNews selects a comment for existing Work: new, with text, not the
// Work's own and by someone it hears (CommentPayload.heard). On a public repository
// anyone may comment, so anyone else's stays in the Work's history without
// being input. A comment is news once, in the first version the host accepts,
// edited or not: any other version (domain.Event.Revises) is not, whichever
// order they arrive in. A person's comment renews spent retries
// (RouteDecision.Renew) when admit.authors admits them, the authority that
// starts Work. An agent's never does. An approval asks for no change, so it
// is finishing news (RouteDecision.Finishing), with or without text. The
// inline comments that came with it are Events of their own, which aren't,
// but it settles the replies its author had closed points of their own with
// (CommentPayload.Closes).
func (r Route) commentNews(in extension.RouteInput, s Settings) extension.RouteDecision {
	e := in.Event.Event
	var p CommentPayload
	if json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("the comment data is unreadable")
	}
	// What isn't news is history: no turn starts for it and no merge waits on
	// one. A skip wouldn't do, since the Wait of Work that is parked would
	// take it (extension.Skip).
	if e.Revises {
		return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: "another version of a comment already seen is not news"}
	}
	if p.bareReview() {
		// An approval (observedReview), which asks nothing of the Work.
		return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Settles: p.closed(), Reason: "an approval with no text"}
	}
	if p.wroteBy(in.Work.ID) {
		return ownHistory("the agent's own comment", p.Agent.Work != "")
	}
	if !p.heard(e.Type, routeAuthors(in.Scope.Routes, *in.Work)) {
		return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: unheard(s, e.Type, p)}
	}
	return extension.RouteDecision{Match: true, Renew: e.Type == TypeCommentHuman && p.Standing == StandingAuthor,
		// A bot is heard only because the operator named it, so no wait
		// needs to list its comments.
		Wake: e.Type == TypeCommentBot, Finishing: p.approves(), Topic: p.topic(), Settles: p.closed(), Reason: "a comment for the agent"}
}

// unheard says why a comment is not input, and the setting that would make
// later ones so.
func unheard(s Settings, typ string, p CommentPayload) string {
	author := p.Author
	if author == "" {
		author = "(unknown)"
	}
	if p.Standing == StandingOther {
		return "the comment is by " + author + ", " + notTheNamed + ". It starts no turn and ends no wait; it stays in the Work's history"
	}
	why := "admit.authors (" + strings.Join(s.Authors, ", ") + ") doesn't admit " + author
	more := " to hear them, or \"*\" to hear anyone"
	if typ == TypeCommentBot {
		why, more = author+" is a bot, and its comment carries no agent's mark", " to hear it"
	}
	return why + ", so the comment starts no turn and ends no wait; it stays in the Work's history. Add " + author + " to the entry's admit.commenters" + more
}

// notTheNamed is why a login the config names doesn't admit who has it.
const notTheNamed = "which isn't the GitHub account that had the login when the config first named it; to accept this one, take the login out of the config, apply, and put it back"

// ownHistory keeps what the Work itself did in its history without making it
// input, so a person can see what came of the Work and its agent isn't told
// what it already knows. sure is that the Event is marked as this Work's.
func ownHistory(reason string, sure bool) extension.RouteDecision {
	if !sure {
		return extension.Skip(reason)
	}
	return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: reason}
}

// matchPull is a pull_requests route: it creates Work for an open PR's
// copy, or for one claimed by hand that it would admit just the same, and
// selects that Work's input. It never touches an issue's Work, so
// the issue's Work and the PR's each hear their own copy of the PR's news.
func (r Route) matchPull(in extension.RouteInput, rc RouteConfig) extension.RouteDecision {
	e := in.Event.Event
	if e.CorrelationKey == nil {
		return extension.Skip("the event names no pull request")
	}
	number, ok := ParsePullRequestKey(e.CorrelationKey.ExternalID)
	if !ok {
		return extension.Skip("not a pull request's own copy")
	}
	source, starts, reason := e.Source, e.Type == TypePullOpen, "an open PR its author and head admit"
	if e.Type == TypeClaimRequested {
		if source, starts = claimSource(e); !starts {
			return extension.Skip("a claim comes only from the claim action")
		}
		reason = "claimed by hand"
	}
	var p PullPayload
	readable := e.Data.Schema == SchemaPull && json.Unmarshal(e.Data.Data, &p) == nil
	s, ok := settingsFor(in.Scope, source)
	if !ok || !s.TrackPulls {
		return extension.Skip("no github entry in this scope tracks the pull requests of " + source + " (track_pull_requests)")
	}
	if in.Work == nil || e.Type == TypeClaimRequested && in.Work.State.Terminal() {
		if !starts {
			return extension.Skip("only an open PR starts Work")
		}
		if !readable || p.Number != number {
			return extension.Skip("the PR data is unreadable")
		}
		if p.Merged {
			return extension.Skip("the PR is merged")
		}
		if p.State != "open" {
			return extension.Skip("the PR is " + p.State)
		}
		if p.Draft && !rc.Drafts {
			return extension.Skip("the PR is a draft; it is claimed once it is marked ready")
		}
		if reason := rc.authorSkip("PR", p.Author, p.OtherAccount); reason != "" {
			return extension.Skip(reason)
		}
		if reason := rc.labelSkip("PR", p.Labels); reason != "" {
			return extension.Skip(reason)
		}
		author := p
		if len(rc.Authors) > 0 {
			// A login the route names is admitted by name, whatever its
			// association (a bot's is NONE); a fork is still refused.
			author.ByConnection = true
		}
		if reason := s.pullRefusal(author); reason != "" {
			return extension.Skip(reason)
		}
		d := extension.RouteDecision{Match: true, Kind: WorkKindPull, RequestedBy: askedBy(p.Author, p.AuthorType, p.ByConnection), Reason: reason}
		if e.Type == TypeClaimRequested {
			d.RequestedBy = e.Actor
			data, _ := json.Marshal(pullClaim{Number: number, State: pullDigest(p)})
			d.Context = domain.Payload{Schema: SchemaClaim, Data: data}
			d = claimed(in, d)
		}
		return d
	}
	if in.Work.Kind != WorkKindPull {
		return extension.Skip("not a PR's own Work")
	}
	// The same news an issue's Work hears about its PRs, and new versions
	// of the open PR (a push, a retitle, a draft change) as well. Passing
	// checks finish nothing here: a reviewer may be waiting for them to begin.
	switch e.Type {
	case TypeClaimRequested:
		return extension.Skip("the PR already has Work")
	case TypePullOpen:
		if readable && claimedAs(*in.Work, p) {
			return ownHistory("the PR as it was when it was claimed by hand", true)
		}
		return extension.RouteDecision{Match: true, Reason: "the PR changed (a push, or its title, body or draft state)"}
	case TypePullMerged, TypePullClosed, TypePullConflicts, TypePullDequeued, TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing:
		return extension.RouteDecision{Match: true, Reason: "news for the PR's agent"}
	case TypeCommentHuman, TypeCommentAgent, TypeCommentBot:
		return r.commentNews(in, s)
	}
	return extension.Skip(e.Type + " is not passed to the agent")
}

// matchAck is an acknowledgements route: it creates Work for the copy of a
// new issue's opening when admit.authors does not admit its author, the
// inverse of what an issues route claims. The Work owns only the copy's key
// and takes no input after it starts: an acknowledgement is one comment,
// made once, so a re-observation of the copy, or the issue's later news,
// never reaches it.
func matchAck(in extension.RouteInput) extension.RouteDecision {
	e := in.Event.Event
	if e.CorrelationKey == nil {
		return extension.Skip("the event names no issue")
	}
	number, ok := ParseIssueAckKey(e.CorrelationKey.ExternalID)
	if !ok {
		return extension.Skip("not the copy of an issue's opening")
	}
	s, ok := settingsFor(in.Scope, e.Source)
	if !ok || !s.AckIssues {
		return extension.Skip("no github entry in this scope acknowledges the issues of " + e.Source + " (acknowledge_issues)")
	}
	if in.Work != nil {
		return extension.Skip("the issue was already acknowledged")
	}
	if e.Type != TypeIssueOpen || e.Data.Schema != SchemaIssue {
		return extension.Skip("only an opened issue is acknowledged")
	}
	var p IssuePayload
	if json.Unmarshal(e.Data.Data, &p) != nil || p.Number != number {
		return extension.Skip("the issue data is unreadable")
	}
	if p.AuthorType == "Bot" || p.ByConnection {
		return extension.Skip("the issue's author " + p.Author + " is a bot")
	}
	if s.authorRefusal("issue", p.Author, p.AuthorAssociation, p.AuthorPermission, false) == "" {
		return extension.Skip("admit.authors admits the issue's author " + p.Author + "; an issues route claims it instead")
	}
	return extension.RouteDecision{Match: true, Kind: WorkKindAck, RequestedBy: askedBy(p.Author, p.AuthorType, p.ByConnection), Reason: "a new issue by " + p.Author + ", whom admit.authors doesn't admit"}
}
