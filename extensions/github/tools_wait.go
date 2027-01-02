package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Wait translation. `pr:N:merged`, `pr:N:commented`, `pr:N:pushed`,
// `pr:N:<state>`, `issue:N:closed`, `issue:N:<state>` and
// `--until` become a generic plan: a Wait on the Work's own keys (types plus
// a timeout) and B04 dependency subscriptions on the named item's
// correlation key, with an opaque filter selecting the item. Already-met
// state is aliased from accepted history at registration, so a hold whose
// condition already happened wakes through the same core path.

// waitInputTypes are the own-key families that still reach an agent while
// it waits (comments, check results and merges arrive meanwhile). A comment
// by someone the agent doesn't hear wakes nothing, since the route makes it
// no input. Agent comments are excluded: the wait's own reason comment is
// one. Another agent's comment wakes it through peerComments instead.
var waitInputTypes = []string{TypeDependencyMet, TypeCommentHuman, TypeIssueClosed, TypePullMerged, TypePullClosed, TypePullConflicts, TypePullDequeued, TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing}

// dependencyFilter is the opaque filter of a translated dependency.
type dependencyFilter struct {
	Kind   string `json:"kind"` // pr, pr_comment, pr_push, pr_checks, pr_queue, issue, turn, job, event, peer or unscheduled
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	State  string `json:"state,omitempty"`
	// Work is the waiting Work: a peer or pr_comment wait never meets its
	// own comments, nor a turn wait its own turns. Head is the PR's head
	// commit when a pr_push or pr_checks wait began, or its hold was set.
	Work string `json:"work,omitempty"`
	Head string `json:"head,omitempty"`
	// Named are the logins the waiting Work's route names, whose comments
	// it hears as well (Tools.named).
	Named []string `json:"named,omitempty"`
	// Label is the scheduled label an unscheduled filter waits to see gone.
	Label string `json:"label,omitempty"`
	// Since bounds what counts by when it happened: a turn wait that counts
	// history is met only by turns ending at or after it (when a work_active
	// refusal saw the agent busy), a PR's merge or close counts only from
	// it on (when the PR was last opened, normalizer.endsFrom), and so does its
	// leaving the merge queue (when it joined).
	Since *time.Time `json:"since,omitempty"`
	// Past marks a hold's count of what is already recorded, from Since (when
	// the hold was set) on: resolvedCond.countFrom. A PR's recorded versions
	// don't say when they were pushed, so of those only Pushed counts, the
	// head a push since then has given the PR ("" for none). A head's checks may
	// have finished more than once, so of their results only Result counts, the
	// delivery of the last ("" for none).
	Past   bool   `json:"past,omitempty"`
	Pushed string `json:"pushed,omitempty"`
	Result string `json:"result,omitempty"`
	// Item is the busy agent (busyItem) such a turn wait is on.
	Item string `json:"item,omitempty"`
	// Event is the one Event an event filter selects: what met a kept condition
	// before the wait that keeps it was asked for (keepCond).
	Event string `json:"event,omitempty"`
}

// unscheduledLabel labels the dependency that wakes a held issue when it is
// seen without its scheduled label, which releases it if the owner has taken
// the label off (unscheduledWake).
const unscheduledLabel = "label:unscheduled"

// peerLabel labels the dependency that wakes a parked agent when another
// agent comments on its issue or PR.
const peerLabel = "comment:peer"

// peerComments is the agent comments on the Work's issue or PR that don't come
// from the Work itself. Agent comments can't join waitInputTypes: the
// agent's own, its wait's reason comment among them, would wake it too. One
// that reached the Work too late for its turn counts, though it came before
// the wait (extension.Dependency.FromNow).
func peerComments(b *bound) extension.Dependency {
	return peerCommentsOn(b, peerLabel, newsKey(b.key), b.number)
}

// ownedPeerComments is peerComments for the PRs the Work was given when it
// opened them (heldPulls).
func ownedPeerComments(b *bound, owned []ownedPull) []extension.Dependency {
	out := make([]extension.Dependency, 0, len(owned))
	for _, p := range owned {
		key := domain.CorrelationKey{Source: p.src.Settings.Namespace, ExternalID: PullKey(p.number)}
		out = append(out, peerCommentsOn(b, peerLabel+":"+key.Source+"/"+key.ExternalID, key, p.number))
	}
	return out
}

func peerCommentsOn(b *bound, id string, key domain.CorrelationKey, number int) extension.Dependency {
	return extension.Dependency{ID: id, Label: peerLabel, SourceKey: key, Types: []string{TypeCommentAgent}, AliasType: TypeDependencyMet, FromNow: true,
		Filter: filterPayload(dependencyFilter{Kind: "peer", Number: number, Work: string(b.work.ID), Named: b.named})}
}

// stale reports whether e happened before what the filter counts from.
func (f dependencyFilter) stale(e domain.Event) bool {
	return f.Since != nil && e.OccurredAt.Before(*f.Since)
}

// notBefore has the filter count only from at on, when it counts from earlier.
func (f *dependencyFilter) notBefore(at time.Time) {
	if f.Since == nil || f.Since.Before(at) {
		f.Since = &at
	}
}

// pull is the PR e is about, when that is the one the filter names.
func (f dependencyFilter) pull(e domain.Event) (p PullPayload, ok bool) {
	ok = e.Data.Schema == SchemaPull && json.Unmarshal(e.Data.Data, &p) == nil && p.Number == f.Number && strings.EqualFold(p.Repo, f.Repo)
	return p, ok
}

// result reports whether e is how the checks on the head the filter names
// finished.
func (f dependencyFilter) result(e domain.Event) bool {
	var p ChecksPayload
	return e.Type != TypeChecksPending && e.Data.Schema == SchemaChecks && json.Unmarshal(e.Data.Data, &p) == nil &&
		p.Number == f.Number && strings.EqualFold(p.Repo, f.Repo) && p.SHA == f.Head
}

// overtakes reports whether e, which is about the PR p, ends a wait for its
// head's checks or its next push: the PR merged or closed, or has another head.
func (f dependencyFilter) overtakes(e domain.Event, p PullPayload) bool {
	if e.Type == TypePullMerged || e.Type == TypePullClosed {
		return !f.stale(e)
	}
	if f.Past {
		return f.Pushed != "" && p.HeadSHA == f.Pushed
	}
	return p.HeadSHA != "" && p.HeadSHA != f.Head
}

// DependencyFilter selects the named item among Events on a shared
// correlation key (for example one of several PRs keyed to the same issue).
// A comment meets a wait only when the waiting Work hears its author, which
// the comment and the filter say between them, as for the route.
func DependencyFilter(filter domain.Payload, e domain.Event) bool {
	var f dependencyFilter
	if filter.Schema != SchemaFilter || json.Unmarshal(filter.Data, &f) != nil {
		return false
	}
	switch f.Kind {
	case "pr":
		_, ok := f.pull(e)
		return ok && !f.stale(e)
	case "pr_push":
		p, ok := f.pull(e)
		return ok && f.overtakes(e, p)
	case "pr_checks":
		// A result for the waited head, or what overtakes it.
		if e.Data.Schema == SchemaChecks {
			return f.result(e) && (!f.Past || e.DeliveryID == f.Result)
		}
		p, ok := f.pull(e)
		return ok && f.overtakes(e, p)
	case "pr_queue":
		_, ok := f.dequeued(e)
		return ok
	case "pr_comment":
		// A new comment, review or thread reply on the PR (not another
		// version of one already seen), from anyone heard but the waiting
		// Work itself.
		var p CommentPayload
		if e.Data.Schema != SchemaComment || e.Revises || json.Unmarshal(e.Data.Data, &p) != nil || p.Kind == KindIssue || p.Number != f.Number || !strings.EqualFold(p.Repo, f.Repo) {
			return false
		}
		return p.heard(e.Type, f.Named) && (p.Agent == nil || p.Agent.Work == "" || !p.wroteBy(domain.ID(f.Work))) && !f.stale(e)
	case "issue":
		var p IssuePayload
		return e.Data.Schema == SchemaIssue && json.Unmarshal(e.Data.Data, &p) == nil && p.Number == f.Number && strings.EqualFold(p.Repo, f.Repo)
	case "turn":
		// The host's turn-ended Event on the issue's or the PR's key (the
		// dependency's source key) names the state; the waiting Work's own
		// turns never meet it (a merge bot keyed to the PR it waits on).
		var p domain.TurnEnded
		return e.Type == domain.TypeTurnEnded && e.Data.Schema == domain.SchemaTurnEnded && json.Unmarshal(e.Data.Data, &p) == nil && p.Status == f.State &&
			(f.Work == "" || p.Work != f.Work) && !f.stale(e)
	case "job":
		// The dependency's key and types already say which job's runs.
		return !f.stale(e)
	case "event":
		return string(e.ID) == f.Event
	case "peer":
		// A new comment by an agent on another Work.
		var p CommentPayload
		if e.Data.Schema != SchemaComment || e.Revises || json.Unmarshal(e.Data.Data, &p) != nil || p.Agent == nil || p.bareReview() {
			return false
		}
		return p.heard(e.Type, f.Named) && !p.wroteBy(domain.ID(f.Work))
	case "unscheduled":
		// The open issue seen without its scheduled label.
		var p IssuePayload
		return e.Type == TypeIssueOpen && e.Data.Schema == SchemaIssue && json.Unmarshal(e.Data.Data, &p) == nil && p.Number == f.Number &&
			strings.EqualFold(p.Repo, f.Repo) && p.State == "open" && f.Label != "" && !has(p.Labels, f.Label)
	}
	return false
}

func filterPayload(f dependencyFilter) domain.Payload {
	data, _ := json.Marshal(f)
	return domain.Payload{Schema: SchemaFilter, Data: data}
}

// resolvedCond is a condition with its translated dependency, and any more
// it takes (a PR's own agent may hold either of two keys). met is set when
// the condition has already happened (the reason, in words).
type resolvedCond struct {
	cond Cond
	dep  extension.Dependency
	more []extension.Dependency
	met  string
}

// deps are every dependency the condition registers.
func (r resolvedCond) deps() []extension.Dependency {
	return append([]extension.Dependency{r.dep}, r.more...)
}

// countFrom has a condition that waits for the next time something happens
// also count what is recorded of it from set on, when its hold was set. The
// hold may register long after that: GitHub couldn't be read, or an older
// version of its issue woke it (#1557). pushed and result are as Pushed and
// Result on dependencyFilter.
//
// It adds to what counts from now on rather than replacing it, since set is
// GitHub's time and a turn or a job's run is timed by this host's clock: one
// that ends once the hold has registered counts whatever the two clocks say.
func (r *resolvedCond) countFrom(set time.Time, pushed, result string) {
	for _, d := range r.deps() {
		if !d.FromNow {
			continue
		}
		f := dependencyFilter{Kind: "job"} // the one kind that needs no filter from now on
		if d.Filter.Schema != "" {
			_ = json.Unmarshal(d.Filter.Data, &f)
		}
		f.notBefore(set)
		f.Past, f.Pushed, f.Result = true, pushed, result
		d.ID, d.FromNow, d.Filter = d.ID+"/since", false, filterPayload(f)
		r.more = append(r.more, d)
	}
}

// target finds the sources of the scope a condition names: its own when
// Project is empty, else a scope by ID or name. The repository the condition is
// on must be in the binding's access, when it has one.
func (t *Tools) target(ctx context.Context, b *bound, c Cond) (issue, code Source, scope domain.ID, err error) {
	if issue, code, scope, err = t.targetIn(ctx, b, c); err == nil {
		on := issue
		if c.Kind == CondPR {
			on = code
		}
		err = b.allow(on)
	}
	return issue, code, scope, err
}

func (t *Tools) targetIn(ctx context.Context, b *bound, c Cond) (issue, code Source, scope domain.ID, err error) {
	if c.Project == "" || c.Project == string(b.work.ScopeID) {
		if c.Kind == CondPR && b.number == 0 && b.code.Settings.Repo != "" {
			// A PR is in the repository the call acts on (agentWaitPlan), which
			// needs no issue tracker beside it: a Linear or Jira project's.
			issue, code = b.issue, b.code
		} else {
			issue, code, err = t.ownTracker(b)
		}
		if err == nil && (issue.grantedOnly() || code.grantedOnly()) {
			// Only the binding grants the repository (granted.go): no
			// entry here brings its events, so nothing could wake the wait.
			err = refuse("not_registered", "%s: %s is a repository this Work's binding grants, but no entry in this project takes its events, so its news can't wake you; name another project with <project>/, or wait until a time", c, code.Settings.Repo)
		}
		return issue, code, b.work.ScopeID, err
	}
	if scope, err = t.scopeNamed(ctx, c.Project); err != nil {
		return
	}
	if scope == "" {
		err = refuse("no_project", "%s: no project here is called %s", c, c.Project)
		return
	}
	if err = t.mayRead(b, c, scope); err != nil {
		return
	}
	var found bool
	if issue, code, found = t.trackerIn(scope); found {
		return issue, code, scope, nil
	}
	// A project that tracks no issues (one that reviews or merges PRs) is
	// still waited on for its PRs: in the waiting Work's repository when it
	// registers that, else in its only one.
	if c.Kind == CondPR {
		if code, found = t.pullsIn(scope, b.code.Settings.Repo); found {
			return t.trackerOf(code), code, scope, nil
		}
	}
	err = refuse("no_project", "%s: project %s has no GitHub repository registered", c, c.Project)
	return
}

// pullsIn is the source of a scope registering repo, else the scope's only
// source.
func (t *Tools) pullsIn(scope domain.ID, repo string) (Source, bool) {
	var in []Source
	for _, s := range t.o.Sources() {
		if s.Settings.Scope != string(scope) {
			continue
		}
		if repo != "" && strings.EqualFold(s.Settings.Repo, repo) {
			return s, true
		}
		in = append(in, s)
	}
	if len(in) == 1 {
		return in[0], true
	}
	return Source{}, false
}

// scopeNamed is the scope a project names by ID or name, or "" when none
// is called that.
func (t *Tools) scopeNamed(ctx context.Context, project string) (domain.ID, error) {
	var scopes []domain.Scope
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		var er error
		scopes, er = tx.ListScopes()
		return er
	}); err != nil {
		return "", err
	}
	var scope domain.ID
	for _, s := range scopes {
		if string(s.ID) == project || strings.EqualFold(s.Name, project) {
			scope = s.ID
		}
	}
	return scope, nil
}

// trackerIn is a scope's first registered issue tracker and the code
// repository that names it as its shared tracker (the tracker itself
// without one).
func (t *Tools) trackerIn(scope domain.ID) (issue, code Source, found bool) {
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == string(scope) && s.Settings.TrackIssues && !found {
			issue, code, found = s, s, true
		}
	}
	if !found {
		return
	}
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == string(scope) && s.Settings.SharedTracker && s.Settings.TrackerNS == issue.Settings.Namespace {
			code = s
		}
	}
	return issue, code, true
}

// trackerOf is the registered source holding a code repository's issues:
// its shared tracker when it has one, else itself.
func (t *Tools) trackerOf(code Source) Source {
	if !code.Settings.SharedTracker {
		return code
	}
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == code.Settings.Scope && s.Settings.TrackIssues && s.Settings.Namespace == code.Settings.TrackerNS {
			return s
		}
	}
	return code
}

// jobScope is the scope a job condition names: its own when Project is
// empty, else a scope by ID or name (a job's scope needs no repository).
func (t *Tools) jobScope(ctx context.Context, b *bound, c Cond) (domain.ID, error) {
	if c.Project == "" || c.Project == string(b.work.ScopeID) {
		return b.work.ScopeID, nil
	}
	var scopes []domain.Scope
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		var er error
		scopes, er = tx.ListScopes()
		return er
	}); err != nil {
		return "", err
	}
	for _, s := range scopes {
		if string(s.ID) == c.Project || strings.EqualFold(s.Name, c.Project) {
			return s.ID, t.mayRead(b, c, s.ID)
		}
	}
	return "", refuse("no_project", "%s: no project here is called %s", c, c.Project)
}

// mayRead refuses a condition on another scope this Work's scope is not
// authorized to read: such a wait can never register until the config
// changes, so the refusal says what to change.
func (t *Tools) mayRead(b *bound, c Cond, target domain.ID) error {
	if t.o.MayRead == nil || t.o.MayRead(b.work.ScopeID, target) == nil {
		return nil
	}
	return refuse("not_allowed", "%s: project %s may not wait on %s; to allow it, add %q to %s's authorization.read_scopes", c, b.work.ScopeID, target, string(target), b.work.ScopeID)
}

// resolveJob translates `job:<name>`: the next run of the job ending, in any
// way, is a dependency on the job's own key (the next run, not an
// earlier one).
func (t *Tools) resolveJob(ctx context.Context, b *bound, c Cond, set *time.Time) (resolvedCond, error) {
	r := resolvedCond{cond: c}
	if t.o.Jobs == nil {
		return r, refuse("jobs_unavailable", "%s: no scheduled jobs are configured here; wait until a time instead", c)
	}
	scope, err := t.jobScope(ctx, b, c)
	if err != nil {
		return r, err
	}
	key, types, ok := t.o.Jobs(ctx, scope, c.Ref)
	if !ok {
		return r, refuse("no_job", "%s: there is no job called %s", c, c.Ref)
	}
	if scope != b.work.ScopeID {
		r.dep.SourceScopeID = scope
	}
	r.dep.ID, r.dep.Label, r.dep.AliasType = c.String(), c.String(), TypeDependencyMet
	r.dep.SourceKey, r.dep.Types, r.dep.FromNow = key, types, true
	if set != nil {
		r.countFrom(*set, "", "")
	}
	return r, nil
}

// codeInvalidCondition refuses a condition that can't be met, or no longer.
const codeInvalidCondition = "invalid_condition"

// resolveCond translates one condition. set is when the hold it is in was set
// (heldSince), from when what it waits for counts. It is nil for a condition an
// agent's wait names, which counts from the call that asks for it; one it keeps
// from an earlier wait is keepCond's.
func (t *Tools) resolveCond(ctx context.Context, b *bound, c Cond, set *time.Time) (resolvedCond, error) {
	if c.Kind == CondJob {
		return t.resolveJob(ctx, b, c, set)
	}
	pushed, result := "", ""
	r := resolvedCond{cond: c}
	issueSrc, codeSrc, scope, err := t.target(ctx, b, c)
	if err != nil {
		return r, err
	}
	if scope != b.work.ScopeID {
		r.dep.SourceScopeID = scope
	}
	r.dep.ID, r.dep.Label, r.dep.AliasType = c.String(), c.String(), TypeDependencyMet
	switch c.Kind {
	case CondPR:
		repo := codeSrc.Settings.Repo
		p, err := codeSrc.Client.Pull(ctx, repo, c.Number())
		if err != nil {
			if missing(err) {
				return r, refuse("not_found", "%s: PR #%d doesn't exist", c, c.Number())
			}
			return r, err
		}
		n, err := t.normalizer(ctx, codeSrc, newMemo())
		if err != nil {
			return r, err
		}
		key, _, err := n.pullKey(ctx, p)
		if err != nil {
			return r, err
		}
		// Its news comes on its issue's key, with that of the issue and of its
		// other PRs.
		r.dep.SourceKey, r.dep.ItemKey = key, domain.CorrelationKey{Source: codeSrc.Settings.Namespace, ExternalID: PullRequestKey(c.Number())}
		var since *time.Time
		if c.On != "commented" && !c.TurnState() {
			if since, err = n.endsFrom(ctx, p); err != nil {
				return r, err
			}
		}
		// A hold is on the head the PR had when it was set, and on the PR being
		// open then: it may have been pushed to, merged or closed since.
		head, ended := p.Head.SHA, p.State != "open"
		if set != nil && (c.On == "pushed" || c.On == "checks") {
			at := firstTime(p.MergedAt, p.ClosedAt)
			ended = ended && at.Before(*set)
			if head, err = codeSrc.Client.headAt(ctx, repo, p, *set); err != nil {
				return r, err
			}
			if head != p.Head.SHA {
				pushed = p.Head.SHA
			}
		}
		switch c.On {
		case "merged", "closed":
			if p.State != "open" {
				r.met = "PR #" + c.Ref + " is already " + pullState(p)
			}
			r.dep.Types = []string{TypePullMerged, TypePullClosed}
			r.dep.Filter = filterPayload(dependencyFilter{Kind: "pr", Repo: repo, Number: c.Number(), Since: since})
		case "commented":
			// The next comment from now on, not an earlier one.
			r.dep.Types, r.dep.FromNow = []string{TypeCommentHuman, TypeCommentAgent, TypeCommentBot}, true
			r.dep.Filter = filterPayload(dependencyFilter{Kind: "pr_comment", Repo: repo, Number: c.Number(), Work: string(b.work.ID), Named: b.named})
		case "pushed":
			if ended {
				return r, refuse(codeInvalidCondition, "%s: PR #%d is already %s, so it won't get new pushes", c, c.Number(), pullState(p))
			}
			// The PR merging or closing ends the wait too, so it never
			// outlives what it waits for.
			r.dep.Types, r.dep.FromNow = []string{TypePullOpen, TypePullMerged, TypePullClosed}, true
			r.dep.Filter = filterPayload(dependencyFilter{Kind: "pr_push", Repo: repo, Number: c.Number(), Head: head, Since: since})
		case "checks":
			// The checks on the head as the wait begins finishing; a new push
			// or the PR merging or closing first ends the wait too, so it
			// never outlives what it waits for.
			if ended {
				return r, refuse(codeInvalidCondition, "%s: PR #%d is already %s, so its checks won't run", c, c.Number(), pullState(p))
			}
			n.exact = true
			o, finished, err := n.checksForPull(ctx, p)
			if err != nil {
				return r, err
			}
			switch o.Event.Type {
			case TypeChecksPending:
				finished = false
			case TypeChecksNone, TypeChecksMissing:
				// That checks never ran goes by the age of the head's commit,
				// so one committed a while before its push looks like that
				// until CI starts. It has happened once the ingress records
				// it; before then its next scan does, which wakes the wait.
				if finished, err = t.recorded(ctx, o.Event); err != nil {
					return r, err
				}
			}
			// Only results from now count, never an earlier run's on the same
			// head. An agent's wait on a head whose checks have finished is
			// refused as met. A hold on one also counts the result the head has
			// now, which is the next to be recorded if it isn't yet, and else
			// the last one recorded since it was set.
			f := dependencyFilter{Kind: "pr_checks", Repo: repo, Number: c.Number(), Head: head, Since: since}
			r.dep.Types = []string{TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing, TypePullOpen, TypePullMerged, TypePullClosed}
			r.dep.FromNow, r.dep.Filter = true, filterPayload(f)
			if finished && pushed == "" {
				r.met = fmt.Sprintf("the checks on PR #%d have already finished (%s)", c.Number(), checksResult(o.Event.Type))
				result = o.Event.DeliveryID
			} else if set != nil {
				f.notBefore(*set)
				if result, err = t.lastResult(ctx, key, f); err != nil {
					return r, err
				}
			}
		default:
			// The next turn of the PR's own agent ending in that state, not
			// an earlier one (or since a work_active refusal this turn saw it
			// busy): the host publishes it on each of that Work's
			// keys, `pull_request/N` for the PR's own Work (a reviewer) and
			// `pr/N` for Work that opened it without an issue. The issue's
			// agent is issue:<n>:<state>.
			item := busyItem(CondPR, scope, c.Number())
			since, err := t.busySince(ctx, b, item)
			if err != nil {
				return r, err
			}
			filter := filterPayload(dependencyFilter{Kind: "turn", Repo: repo, Number: c.Number(), State: c.On, Work: string(b.work.ID), Since: since, Item: item})
			r.dep.Types, r.dep.FromNow, r.dep.Filter = []string{domain.TypeTurnEnded}, since == nil, filter
			if err = t.fromAgent(ctx, &r, domain.CorrelationKey{Source: codeSrc.Settings.Namespace, ExternalID: PullRequestKey(c.Number())}); err != nil {
				return r, err
			}
			opener := r.dep
			opener.ID = c.String() + "/opener"
			opener.SourceKey = domain.CorrelationKey{Source: codeSrc.Settings.Namespace, ExternalID: PullKey(c.Number())}
			r.more = append(r.more, opener)
			if err = t.fromHeirs(ctx, &r, opener); err != nil {
				return r, err
			}
		}
	case CondIssue:
		repo := issueSrc.Settings.TrackerRepo
		i, err := issueSrc.Client.Issue(ctx, repo, c.Number())
		if err != nil {
			if missing(err) {
				return r, refuse("not_found", "%s: issue #%d doesn't exist, or has moved to another repository", c, c.Number())
			}
			return r, err
		}
		if i.PullRequest != nil {
			return r, refuse(codeInvalidCondition, "%s: #%d is a PR; write pr:%d", c, c.Number(), c.Number())
		}
		n := &normalizer{s: issueSrc.Settings, c: issueSrc.Client, m: newMemo()}
		gen, _, _, err := n.generation(ctx, repo, i, time.Time{})
		if err != nil {
			return r, err
		}
		r.dep.SourceKey = domain.CorrelationKey{Source: issueSrc.Settings.TrackerNS, ExternalID: IssueKey(c.Number(), gen)}
		if c.On == "closed" {
			if i.State == "closed" {
				r.met = "issue #" + c.Ref + " is already closed"
			}
			r.dep.Types = []string{TypeIssueClosed}
			r.dep.Filter = filterPayload(dependencyFilter{Kind: "issue", Repo: repo, Number: c.Number()})
			if set != nil {
				// The issue may have closed and been reopened since the hold was
				// set, which ended the generation it had then.
				was, _, _, err := n.generation(ctx, repo, i, *set)
				if err != nil {
					return r, err
				}
				if was != gen {
					earlier := r.dep
					earlier.ID += "/earlier"
					earlier.SourceKey.ExternalID = IssueKey(c.Number(), was)
					r.more = append(r.more, earlier)
				}
			}
		} else {
			// The next turn ending in that state, not an earlier one, or
			// since a work_active refusal this turn saw the agent busy.
			item := busyItem(CondIssue, scope, c.Number())
			since, err := t.busySince(ctx, b, item)
			if err != nil {
				return r, err
			}
			r.dep.Types, r.dep.FromNow = []string{domain.TypeTurnEnded}, since == nil
			r.dep.Filter = filterPayload(dependencyFilter{Kind: "turn", Repo: repo, Number: c.Number(), State: c.On, Work: string(b.work.ID), Since: since, Item: item})
			if err = t.fromAgent(ctx, &r, r.dep.SourceKey); err != nil {
				return r, err
			}
		}
	}
	if set != nil {
		r.countFrom(*set, pushed, result)
	}
	return r, nil
}

// lastResult is the delivery of the last result recorded on a PR's key for the
// head f names, from f.Since on, "" for none.
func (t *Tools) lastResult(ctx context.Context, key domain.CorrelationKey, f dependencyFilter) (delivery string, err error) {
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		delivery = ""
		events, err := tx.CorrelationEvents(key, 0, 0)
		for _, a := range slices.Backward(events) {
			if f.result(a.Event) && !f.stale(a.Event) {
				delivery = a.Event.DeliveryID
				break
			}
		}
		return err
	})
	return delivery, err
}

// recorded reports whether the host has accepted an observation's Event, whose
// delivery is the same whoever makes the observation.
func (t *Tools) recorded(ctx context.Context, e domain.Event) (found bool, err error) {
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		_, err := tx.EventByDelivery(e.Source, e.DeliveryID)
		found = err == nil
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	})
	return found, err
}

// fromAgent points r, a wait for a turn of the agent on item, at the keys
// that agent's turns come on. The host publishes a turn on the keys its Work
// owns, which for a later claim of the item isn't the item's own (claimKey).
// The next claim's key counts too, so that the wait still ends when the item
// is claimed again while it lasts.
func (t *Tools) fromAgent(ctx context.Context, r *resolvedCond, item domain.CorrelationKey) error {
	var nth int
	if err := storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		nth = 1
		w, err := holderInTx(tx, item)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		nth = max(claimOf(w, item), 1)
		return err
	}); err != nil {
		return err
	}
	r.dep.SourceKey = claimKey(item, nth)
	next := r.dep
	next.ID += "/next"
	next.SourceKey = claimKey(item, nth+1)
	r.more = append(r.more, next)
	return nil
}

// fromHeirs adds to r, a wait for a turn of the agent that opened a PR, the
// keys the turns of the Work that succeeds it come on (heirsInTx). opener is
// the dependency on the PR's own key. Work that succeeds it later isn't heard
// (#1567), except by a refused merge, which WakeRefused judges again.
func (t *Tools) fromHeirs(ctx context.Context, r *resolvedCond, opener extension.Dependency) error {
	var heirs []domain.Work
	if err := storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) (err error) {
		heirs, err = heirsInTx(tx, opener.SourceKey)
		return err
	}); err != nil {
		return err
	}
	for i, w := range heirs {
		// A turn is published on each key its Work owns but the lineage key,
		// so one of them hears it.
		k := slices.IndexFunc(w.CorrelationKeys, func(k domain.CorrelationKey) bool { return k.Source != domain.LineageSource })
		if k < 0 {
			continue
		}
		heir := opener
		heir.ID = r.cond.String() + "/heir/" + strconv.Itoa(i)
		heir.SourceKey = w.CorrelationKeys[k]
		r.more = append(r.more, heir)
	}
	return nil
}

// waitPlan translates github.wait (an agent parking its turn) or
// github.hold (a held issue's first attempt).
func (t *Tools) waitPlan(hold bool) func(context.Context, extension.Authority, domain.Payload) (extension.WaitPlan, error) {
	return func(ctx context.Context, a extension.Authority, in domain.Payload) (extension.WaitPlan, error) {
		ctx = spendFor(ctx, forAgents)
		// A hold is its issue's; an agent's wait binds any Work, with or
		// without a GitHub issue of its own (a Slack request reviewing a PR).
		bind := t.bindWork
		if hold {
			bind = t.bind
		}
		b, err := bind(ctx, a)
		if err != nil {
			return extension.WaitPlan{}, err
		}
		if b.named, err = t.named(ctx, b); err != nil {
			return extension.WaitPlan{}, err
		}
		// Read first, so that nothing that happens while the plan is made falls
		// between this wait and one that keeps its conditions. Only an issue's
		// Work keeps any.
		var after uint64
		if b.number > 0 {
			if after, err = t.latestSequence(ctx); err != nil {
				return extension.WaitPlan{}, err
			}
		}
		var plan extension.WaitPlan
		if hold {
			plan, err = t.holdPlan(ctx, b, in.Data)
		} else {
			plan, err = t.agentWaitPlan(ctx, b, in.Data)
		}
		if err != nil {
			return extension.WaitPlan{}, refusal(err)
		}
		if plan.Answered {
			return plan, nil
		}
		if err = t.watchChecks(ctx, b.work.ID, plan); err != nil {
			return extension.WaitPlan{}, err
		}
		if err = t.awaitCloses(ctx, b.work.ID, plan); err != nil {
			return extension.WaitPlan{}, err
		}
		if err = t.recordWait(ctx, b, plan, after); err != nil {
			return extension.WaitPlan{}, err
		}
		if err = t.parkedOn(ctx, b, plan); err != nil {
			return extension.WaitPlan{}, err
		}
		return plan, nil
	}
}

// pullWaitTypes are the PR key's families that wake a PR's own Work while
// it waits: what wakes an issue's agent (waitInputTypes), and new versions
// of the open PR (a push) too. Another agent's comment wakes it through
// peerComments; its own never does.
var pullWaitTypes = append([]string{TypePullOpen}, waitInputTypes...)

// pullWaitPlan parks a PR's own Work. The PR's news wakes it with no
// condition named, so its agent can simply wait for changes; conditions and
// until add to that. It posts nothing: the reason goes in the Wait's
// description, not on the PR.
func (t *Tools) pullWaitPlan(ctx context.Context, b *bound, conds []string, until, reason string, ignore []string) (extension.WaitPlan, error) {
	types, err := withoutIgnored(pullWaitTypes, ignore)
	if err != nil {
		return extension.WaitPlan{}, err
	}
	var h Hold
	var resolved []resolvedCond
	if len(conds) > 0 || until != "" {
		var err error
		if h, resolved, err = t.waitFor(ctx, b, conds, until); err != nil {
			return extension.WaitPlan{}, err
		}
	}
	checks := ", its checks,"
	if !slices.Contains(types, TypeChecksPassed) {
		checks = ","
	}
	waiting := fmt.Sprintf("news of PR #%d: a push, a comment or review%s or its merge or close", b.pull, checks)
	if d := h.Describe(); d != "" {
		waiting += ", or " + d
	}
	plan := extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: types}, Timeout: h.Until,
		Description: extension.Clip(waiting, extension.MaxWaitDescription)}}
	for _, r := range resolved {
		plan.Dependencies = append(plan.Dependencies, r.deps()...)
	}
	if err := t.inherit(ctx, b); err != nil {
		return extension.WaitPlan{}, err
	}
	plan.Dependencies = append(plan.Dependencies, peerComments(b))
	plan.Dependencies = append(plan.Dependencies, ownedPeerComments(b, t.heldPulls(b))...)
	out, _ := json.Marshal(map[string]any{"waiting_for": waiting, "reason": strings.TrimSpace(reason),
		"next": "end your turn now; any other call is refused until you are resumed with what happened"})
	plan.Output = domain.Payload{Schema: SchemaTool, Data: out}
	return plan, nil
}

type waitInput struct {
	Conditions []string `json:"conditions,omitempty" doc:"what to wait for, any one of which wakes you: pr:<n>[:merged|closed|commented|pushed|checks|<state>], issue:<n>[:closed|<state>] or job:<name>, with <project>/<n> or <project>/<name> for another project's; give conditions, until or both (a PR's own Work may give neither)"`
	Until      string   `json:"until,omitempty" doc:"a future ISO time (e.g. 2026-10-25T09:00Z) to wake at if nothing else has"`
	Reason     string   `json:"reason" doc:"what you're waiting for and why; posted on this Work's issue when it has one"`
	Repo       string   `json:"repo,omitempty" doc:"the repository (owner/name) conditions in this project refer to; defaults to this Work's own, else this project's only one"`
	Ignore     []string `json:"ignore,omitempty" doc:"news of this Work's own issue or PR that shouldn't wake you, for news your role doesn't act on: conflicts (the PR no longer merges with its base) or checks (check results); it is handed to you with whatever does wake you"`
}

// ignorable is the own-key news a wait may decline to be woken by
// (waitInput.Ignore), so a role subscribes only to what it acts on: a PR's
// reviewer leaves conflicts to the PR's author and re-reviews on the push
// that resolves them. A merge, a close, leaving the merge queue, a comment and
// a push always wake.
var ignorable = map[string][]string{
	"conflicts": {TypePullConflicts},
	"checks":    {TypeChecksPassed, TypeChecksFailed, TypeChecksNone, TypeChecksMissing},
}

// withoutIgnored is a copy of types less the families ignore names.
func withoutIgnored(types, ignore []string) ([]string, error) {
	drop := map[string]bool{}
	for _, name := range ignore {
		families, ok := ignorable[strings.ToLower(strings.TrimSpace(name))]
		if !ok {
			return nil, refuse("invalid_ignore", "ignore takes conflicts or checks, not %q", name)
		}
		for _, f := range families {
			drop[f] = true
		}
	}
	out := make([]string, 0, len(types))
	for _, typ := range types {
		if !drop[typ] {
			out = append(out, typ)
		}
	}
	return out, nil
}

func (t *Tools) agentWaitPlan(ctx context.Context, b *bound, data json.RawMessage) (extension.WaitPlan, error) {
	var in waitInput
	if err := decode(data, &in); err != nil {
		return extension.WaitPlan{}, err
	}
	if strings.TrimSpace(in.Reason) == "" {
		return extension.WaitPlan{}, refuse("missing_field", "reason (what you're waiting for and why) is required")
	}
	// Conditions in this project name the repository the call names, else
	// the Work's own, else the scope's only one (as the PR operations do).
	// A Work in a scope with no repository of its own (a Slack thread) can
	// still wait on other projects' PRs and issues: its own-project
	// conditions are refused as they resolve.
	rb := b
	if b.number > 0 {
		// The reason is posted there.
		if err := b.allow(b.issue); err != nil {
			return extension.WaitPlan{}, err
		}
	}
	if b.number == 0 || strings.TrimSpace(in.Repo) != "" {
		src, err := t.pullSource(b, in.Repo)
		var op *extension.OperationError
		switch {
		case err == nil:
			c := *b
			c.code, c.issue = src, t.trackerOf(src)
			rb = &c
		case strings.TrimSpace(in.Repo) == "" && errors.As(err, &op) && op.Code == "no_repository":
		case strings.TrimSpace(in.Repo) == "" && b.access != nil && (b.pull > 0 || len(in.Conditions) == 0):
			// Its own PR's news needs no access, nor does a time, and target refuses a
			// condition on a repository that doesn't allow the wait.
		default:
			return extension.WaitPlan{}, err
		}
	}
	if b.pull > 0 {
		return t.pullWaitPlan(ctx, rb, in.Conditions, in.Until, in.Reason, in.Ignore)
	}
	types, err := withoutIgnored(waitInputTypes, in.Ignore)
	if err != nil {
		return extension.WaitPlan{}, err
	}
	h, resolved, err := t.waitFor(ctx, rb, in.Conditions, in.Until)
	if err != nil {
		return extension.WaitPlan{}, err
	}
	if b.number == 0 {
		// No issue to carry the reason: the Work's own conversation (a Slack
		// thread) is where people hear it, from the agent, before it waits:
		// the plan releases its authority at once. Only what it
		// waits for (or its time) wakes it, never its own posts. Work
		// that owns no key is given its own when the host declares the
		// wait. The news of the PRs it opened (their keys are its own) wakes it as
		// an issue's PRs wake the issue's Work.
		match := []string{TypeDependencyMet}
		if err := t.inherit(ctx, b); err != nil {
			return extension.WaitPlan{}, err
		}
		owned := t.heldPulls(b)
		if len(owned) > 0 {
			match = types
		}
		plan := extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: match}, Timeout: h.Until, Description: h.WaitDescription()}}
		for _, r := range resolved {
			plan.Dependencies = append(plan.Dependencies, r.deps()...)
		}
		plan.Dependencies = append(plan.Dependencies, ownedPeerComments(b, owned)...)
		out, _ := json.Marshal(map[string]any{"waiting_for": h.Describe(), "reason": strings.TrimSpace(in.Reason),
			"next": "end your turn now; any other call is refused until you are resumed with what happened"})
		plan.Output = domain.Payload{Schema: SchemaTool, Data: out}
		return plan, nil
	}
	resolved, kept, err := t.keepHeld(ctx, b, &h, resolved)
	if err != nil {
		return extension.WaitPlan{}, err
	}
	// The reason goes on the issue with the hold marker, so people see what
	// the agent waits for.
	posted, err := t.post(ctx, b, b.issue, Intent{ID: intentID(ctx, b, OpWait, data), Work: b.work.ID, Number: b.number, Body: strings.TrimSpace(in.Reason) + "\n\n" + h.Marker(), Durable: true})
	if err != nil {
		return extension.WaitPlan{}, err
	}
	plan := extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: types}, Timeout: h.Until, Description: h.WaitDescription()}}
	for _, r := range resolved {
		plan.Dependencies = append(plan.Dependencies, r.deps()...)
	}
	if err := t.inherit(ctx, b); err != nil {
		return extension.WaitPlan{}, err
	}
	plan.Dependencies = append(plan.Dependencies, peerComments(b))
	plan.Dependencies = append(plan.Dependencies, ownedPeerComments(b, t.heldPulls(b))...)
	also := "comments and check results also resume you"
	if !slices.Contains(types, TypeChecksPassed) {
		also = "comments also resume you"
	}
	result := map[string]any{"waiting_for": h.Describe(), "comment": posted,
		"next": "end your turn now; any other call is refused until you are resumed with what happened (" + also + ")"}
	if len(kept) > 0 {
		result["kept"] = kept
		result["note"] = "the issue was already waiting for " + strings.Join(kept, ", ") + "; that still wakes you too"
	}
	out, _ := json.Marshal(result)
	plan.Output = domain.Payload{Schema: SchemaTool, Data: out}
	return plan, nil
}

// keepHeld carries the issue's last hold's unmet conditions into a new
// wait, so parking again (say until a time) never drops what the Work was
// held for. Conditions are alternatives: a kept one can only wake the agent
// sooner. The earlier time is not kept; the new wait's replaces it. What has
// happened of them since counts, unless the Work has been told of it (keepCond).
func (t *Tools) keepHeld(ctx context.Context, b *bound, h *Hold, resolved []resolvedCond) ([]resolvedCond, []string, error) {
	prev, _, _, err := t.latestHold(ctx, b)
	if err != nil || prev == nil {
		return resolved, nil, err
	}
	last, err := t.lastWait(ctx, b.work.ID)
	if err != nil {
		return nil, nil, err
	}
	set := sync.OnceValues(func() (time.Time, error) { return t.heldSince(ctx, b, prev) })
	have := map[string]bool{}
	for _, c := range h.Conds {
		have[c.String()] = true
	}
	var kept []string
	for _, c := range prev.Conds {
		if have[c.String()] {
			continue
		}
		have[c.String()] = true
		r, err := t.keepCond(ctx, b, c, last, set)
		if err != nil {
			return nil, nil, err
		}
		if r == nil {
			continue
		}
		h.Conds = append(h.Conds, r.cond)
		resolved = append(resolved, *r)
		kept = append(kept, c.String())
	}
	return resolved, kept, nil
}

// latestHold is the latest hold marker on an issue: its body, then the
// comments of those who may set one (setsHold), in order. A cancel marker
// drops the hold. On an issue claimed again by hand, only what was said since
// counts (bound.predates): the person who claimed it started afresh.
// unscheduled reports that the issue no longer carries the scheduled label.
// It leaves b.issue with the labels and authors the hold route goes by now
// (asRouted), so the rest of the call reads the same ones.
func (t *Tools) latestHold(ctx context.Context, b *bound) (h *Hold, cancelled, unscheduled bool, err error) {
	if b.issue, err = t.asRouted(ctx, b.issue); err != nil {
		return nil, false, false, err
	}
	repo := b.issue.Settings.TrackerRepo
	i, err := b.issue.Client.Issue(ctx, repo, b.number)
	if err != nil {
		return nil, false, false, err
	}
	if l := b.issue.Settings.Labels.Scheduled; l != "" {
		unscheduled = true
		for _, x := range i.Labels {
			unscheduled = unscheduled && !strings.EqualFold(x.Name, l)
		}
	}
	var found *Hold
	_, nth := splitClaim(b.key)
	again := nth > 1
	if h, ok := HoldIn(i.Body); ok && !again {
		h.edited = i.UpdatedAt
		found = &h
	}
	comments, err := b.issue.Client.IssueComments(ctx, repo, b.number, time.Time{})
	if err != nil {
		return nil, false, false, err
	}
	setters := map[string]bool{}
	for _, c := range comments {
		h, ok := HoldIn(c.Body)
		if !ok || again && b.predates(c) {
			continue
		}
		who := strings.ToLower(c.User.Login) + "\x00" + c.Association
		may, known := setters[who]
		if !known {
			if may, err = t.setsHold(ctx, b, c); err != nil {
				return nil, false, false, err
			}
			setters[who] = may
		}
		if may {
			h.comment, h.edited = c.ID, firstTime(c.UpdatedAt, c.CreatedAt)
			found = &h
		}
	}
	if found != nil && found.Cancel {
		return nil, true, unscheduled, nil
	}
	return found, false, unscheduled, nil
}

// heldSince is when the hold latestHold read was set: when its issue was
// opened, or its marker last changed. GitHub says only when an issue or a
// comment was last edited, whatever the edit was, so the versions recorded here
// say when the marker changed. An issue's versions all carry the time it was
// opened, so a marker edited into its body is timed by when that version was
// received.
func (t *Tools) heldSince(ctx context.Context, b *bound, h *Hold) (set time.Time, err error) {
	var opened time.Time
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		opened, set = time.Time{}, time.Time{}
		events, err := tx.CorrelationEvents(newsKey(b.key), 0, 0)
		if err != nil {
			return err
		}
		held := false
		for _, a := range events {
			e, at, body := a.Event, a.Event.OccurredAt, ""
			switch {
			case e.Type == TypeIssueOpen && e.Data.Schema == SchemaIssue:
				var p IssuePayload
				if json.Unmarshal(e.Data.Data, &p) != nil {
					continue
				}
				if opened.IsZero() {
					opened = at
				} else {
					at = e.ReceivedAt
				}
				if h.comment != 0 {
					continue
				}
				body = p.Body
			case h.comment != 0 && e.Data.Schema == SchemaComment:
				var p CommentPayload
				if json.Unmarshal(e.Data.Data, &p) != nil || p.Kind != KindIssue || p.ID != h.comment {
					continue
				}
				body = p.Body
			default:
				continue
			}
			marker, ok := HoldIn(body)
			ok = ok && marker.Spec() == h.Spec()
			if ok && !held {
				set = at
			}
			held = ok
		}
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	// The marker can't have changed after the last edit, which is all there is
	// to go by when the version it is in hasn't been recorded yet.
	if set.IsZero() || h.edited.Before(set) {
		set = h.edited
	}
	if set.Before(opened) {
		set = opened
	}
	return set, nil
}

// predates reports whether a comment is from before the Work: another Work
// wrote it, whenever it was posted, or a person did before the Work was made.
func (b *bound) predates(c rawComment) bool {
	if a := ParseAgent(c.Body); a != nil && a.Work != "" {
		return a.Work != string(b.work.ID)
	}
	return c.CreatedAt != nil && c.CreatedAt.Before(b.work.CreatedAt)
}

// setsHold reports whether a comment's marker counts: its author is one
// admit.authors admits, or the comment is this connection's own (the
// entry's, or the calling binding's). Anyone who can comment can write a
// marker, and it mustn't let them release or move a hold. A read that fails
// for now is an error, so an outage never drops a hold.
func (t *Tools) setsHold(ctx context.Context, b *bound, c rawComment) (bool, error) {
	s, login := b.issue.Settings, c.User.Login
	if s.authorRefusal("comment", login, c.Association, "", false) == "" {
		return true, nil
	}
	if login == "" {
		return false, nil
	}
	_, binding, err := t.bindingClient(b, b.issue)
	if err != nil {
		return false, err
	}
	for i, client := range []*Client{b.issue.Client, binding} {
		if i > 0 && client == b.issue.Client {
			continue
		}
		own, err := client.WriterBot(ctx, s.TrackerRepo)
		if errors.Is(err, ErrStaticToken) {
			own, err = client.Identity(ctx)
		}
		if err != nil && !refused(err) {
			return false, err
		}
		if err == nil && own != "" && strings.EqualFold(own, login) {
			return true, nil
		}
	}
	n := &normalizer{s: s, c: b.issue.Client}
	if !n.needsPermission(c.User.Type, login, c.Association, "open") {
		return false, nil
	}
	permission, err := b.issue.Client.CollaboratorPermission(ctx, s.TrackerRepo, login)
	if err != nil && !refused(err) {
		return false, err
	}
	return err == nil && s.authorRefusal("comment", login, c.Association, permission, false) == "", nil
}

// HoldStatus reports whether a held issue still has something to wait for.
type HoldStatus struct {
	Held      bool       `json:"held"`
	Spec      string     `json:"spec,omitempty"`
	Describe  string     `json:"describe,omitempty"`
	Reason    string     `json:"reason,omitempty"` // when not held: scheduled_now, cancelled, unscheduled, time_came or unmeetable
	Until     *time.Time `json:"until,omitempty"`
	Waits     []string   `json:"waits,omitempty"`
	Unmatched []string   `json:"unmatched,omitempty"` // conditions nothing here can meet (unknown jobs or projects)
	// Refused says why each unmatched condition can't be met, as its
	// refusal reads (say, a project this one may not wait on, and how to
	// allow it).
	Refused []string `json:"refused,omitempty"`
	// Unanswered says why GitHub couldn't be asked about part of the hold
	// for now, or why its answer is checked, and RetryAt when it is asked
	// again.
	Unanswered string     `json:"unanswered,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
}

// How long a hold waits to ask GitHub again: until a rate limit's own time,
// else holdRetry. holdRetryMin is the least, so a limit whose time is past by
// one clock and not by the other isn't asked about in a tight loop.
const (
	holdRetry    = 5 * time.Minute
	holdRetryMin = time.Minute
)

// unanswered is a read GitHub couldn't answer for now, or whose answer is to be
// checked: why, and when to ask again.
type unanswered struct {
	why string
	at  time.Time
}

// unansweredBy is the failed read err as one to make again later, or nil when
// GitHub did answer (nothing is there, or the connection may not read it), or
// the read was never made.
func (t *Tools) unansweredBy(err error) *unanswered {
	if err == nil {
		return nil
	}
	var op *extension.OperationError
	if !errors.As(refusal(err), &op) {
		return nil
	}
	now := t.o.Now()
	switch op.Code {
	case codeRateLimited:
		u := &unanswered{why: "GitHub's rate limit is in force", at: now.Add(holdRetryMin)}
		var limit *RateLimitError
		if errors.As(err, &limit) && limit.Until.After(u.at) {
			u.at = limit.Until
		}
		return u
	case codeUnavailable:
		return &unanswered{why: "GitHub couldn't be read", at: now.Add(holdRetry)}
	}
	return nil
}

func (t *Tools) status(ctx context.Context, b *bound) (HoldStatus, *Hold, error) {
	h, cancelled, unscheduled, err := t.latestHold(ctx, b)
	if err != nil {
		return HoldStatus{}, nil, err
	}
	switch {
	case unscheduled && h != nil:
		// The owner took the scheduled label off: the issue starts now,
		// whatever its marker still says.
		return HoldStatus{Reason: "unscheduled"}, nil, nil
	case cancelled:
		return HoldStatus{Reason: "cancelled"}, nil, nil
	case h == nil:
		return HoldStatus{Reason: "scheduled_now"}, nil, nil
	}
	s := HoldStatus{Spec: h.Spec(), Describe: h.Describe(), Until: h.Until}
	for _, c := range h.Conds {
		s.Waits = append(s.Waits, c.String())
	}
	if h.Until == nil && len(h.Conds) == 0 || h.Until != nil && !h.Until.After(t.o.Now()) {
		// Its time ends a hold whatever else it waited for, so one that
		// couldn't be registered before then isn't held past it.
		s.Reason = "time_came"
		return s, h, nil
	}
	s.Held = true
	return s, h, nil
}

func (t *Tools) holdStatus(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in noInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	s, _, err := t.status(ctx, b)
	if err != nil {
		return nil, err
	}
	return holdPayload(s), nil
}

// holdPlan keeps a held issue waiting for what it was opened to wait for. A
// hold with nothing left to wait for is answered instead, with why.
//
// GitHub failing for now never ends a hold or costs it a condition: the plan
// waits for the rest, and until GitHub is to be asked again. That is a wait and
// not a failed attempt, so an outage of any length spends no retry. Nor does it
// lose what happens meanwhile: what a hold waits for counts from when it was
// set (heldSince), however late it registers.
//
// When the issue was just seen without its scheduled label and GitHub shows the
// label on, what was seen is out of date, or GitHub's answer is: its API can be
// a moment behind its webhooks. The hold goes on, and GitHub is asked once more
// shortly, since that version of the issue is recorded only once and nothing
// else would bring back an owner's release.
func (t *Tools) holdPlan(ctx context.Context, b *bound, data json.RawMessage) (extension.WaitPlan, error) {
	var in noInput
	if err := decode(data, &in); err != nil {
		return extension.WaitPlan{}, err
	}
	s, h, err := t.status(ctx, b)
	later := t.unansweredBy(err)
	switch {
	case later != nil:
		s, h = HoldStatus{Held: true, Describe: "what it was opened to wait for"}, &Hold{}
	case err != nil:
		return extension.WaitPlan{}, err
	case !s.Held:
		return holdOver(s), nil
	default:
		woken, err := t.wokenUnscheduled(ctx, b)
		if err != nil {
			return extension.WaitPlan{}, err
		}
		if woken {
			later = &unanswered{why: "the scheduled label was seen off, but GitHub shows it on", at: t.o.Now().Add(holdRetryMin)}
		}
	}
	plan := extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: []string{TypeDependencyMet}}, Timeout: h.Until, Description: h.WaitDescription()}}
	var set time.Time
	if len(h.Conds) > 0 {
		if set, err = t.heldSince(ctx, b, h); err != nil {
			return extension.WaitPlan{}, err
		}
	}
	for _, c := range h.Conds {
		r, err := t.resolveCond(ctx, b, c, &set)
		if err == nil {
			plan.Dependencies = append(plan.Dependencies, r.deps()...)
			continue
		}
		if u := t.unansweredBy(err); u != nil {
			if later == nil || u.at.Before(later.at) {
				later = u
			}
			continue
		}
		var op *extension.OperationError
		if !errors.As(err, &op) {
			return extension.WaitPlan{}, err
		}
		// A condition nothing here can meet (an unknown job or project, a
		// PR that doesn't exist) is left out, and the rest still count.
		s.Unmatched, s.Refused = append(s.Unmatched, c.String()), append(s.Refused, op.Message)
	}
	if later != nil {
		if plan.Wait.Timeout == nil || later.at.Before(*plan.Wait.Timeout) {
			plan.Wait.Timeout = &later.at
		}
		s.Unanswered, s.RetryAt = later.why, plan.Wait.Timeout
		note := fmt.Sprintf(" (%s; asking again at %s)", later.why, s.RetryAt.UTC().Format(extension.DueLayout))
		plan.Wait.Description = extension.Clip(s.Describe, extension.MaxWaitDescription-len(note)) + note
	}
	if len(plan.Dependencies) == 0 && plan.Wait.Timeout == nil {
		s.Held, s.Reason = false, "unmeetable"
		return holdOver(s), nil
	}
	if l := b.issue.Settings.Labels.Scheduled; l != "" {
		// The owner taking the scheduled label off starts the issue now. What
		// is seen without it may be an older version, so the hold it wakes
		// asks GitHub (HoldExecutorImpl.decide).
		plan.Dependencies = append(plan.Dependencies, extension.Dependency{ID: unscheduledLabel, Label: unscheduledLabel, SourceKey: b.key,
			Types: []string{TypeIssueOpen}, AliasType: TypeDependencyMet, FromNow: true,
			Filter: filterPayload(dependencyFilter{Kind: "unscheduled", Repo: b.issue.Settings.TrackerRepo, Number: b.number, Label: l})})
	}
	plan.Output = holdPayload(s)
	return plan, nil
}

// wokenUnscheduled reports whether the calling attempt was woken by its issue
// being seen without the scheduled label.
func (t *Tools) wokenUnscheduled(ctx context.Context, b *bound) (woken bool, err error) {
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		woken = false
		trigger, err := tx.Event(b.a.TriggerID)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		woken = err == nil && unscheduledWake(trigger.Event)
		return err
	})
	return woken, err
}

// holdOver answers github.hold for an issue with nothing left to wait for.
func holdOver(s HoldStatus) extension.WaitPlan {
	return extension.WaitPlan{Answered: true, Output: holdPayload(s)}
}

func holdPayload(s HoldStatus) domain.Payload {
	raw, _ := json.Marshal(s)
	return domain.Payload{Schema: SchemaHold, Data: raw}
}

// checksResult is how a finished checks Event type reads.
func checksResult(typ string) string {
	switch typ {
	case TypeChecksPassed:
		return "passed"
	case TypeChecksFailed:
		return "failed"
	case TypeChecksNone:
		return "no checks ran"
	case TypeChecksMissing:
		return "required checks never reported"
	}
	return "finished"
}
