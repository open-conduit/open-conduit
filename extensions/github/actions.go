package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// ActionClaim is the scope action that claims an issue or a PR by hand.
const ActionClaim = "claim"

// Actions is the extension.ActionProvider of a scope's GitHub entries. It
// offers "claim": the local operator names an issue or an open PR of one of
// their repositories and, unless Work that is still alive has it, the action
// produces TypeClaimRequested on its key, which Route turns into Work.
// Finished Work doesn't stand in the way: the new Work succeeds it. An issue is
// claimed whatever its labels. A PR is claimed only where a pull_requests
// route of the scope admits it, by that route's own rules, so its Work is the
// one the route would have started.
type Actions struct {
	Store storage.Store
	// Entries are the scope's entries. A claim goes to the one that tracks
	// what its number names, and reads GitHub as that entry's scan does.
	Entries []*Ingress
}

var _ extension.ActionProvider = Actions{}

// claimRef is what a claim takes: 12, #12 or owner/name#12.
var claimRef = regexp.MustCompile(`^(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?#)?([0-9]+)$`)

// maxActionText is the longest label or prompt the host lists.
const maxActionText = 200

// tracking are the entries on scope that a claim may go to: those that track
// issues, PRs or both.
func (a Actions) tracking(t extension.ActionTarget) (out []*Ingress) {
	if t.Work != nil {
		return nil
	}
	for _, g := range a.Entries {
		if g.s.get().Scope == string(t.Scope.ID) && (g.s.get().TrackIssues || g.s.get().TrackPulls) {
			out = append(out, g)
		}
	}
	return out
}

// repos are the repositories entries read, each once.
func repos(entries []*Ingress) (out []string) {
	for _, g := range entries {
		if !namesRepo(out, g.s.get().Repo) {
			out = append(out, g.s.get().Repo)
		}
	}
	return out
}

func (a Actions) Actions(_ context.Context, t extension.ActionTarget) ([]extension.Action, error) {
	entries := a.tracking(t)
	if len(entries) == 0 {
		return nil, nil
	}
	what, number := "a PR", "PR number"
	if slices.ContainsFunc(entries, func(g *Ingress) bool { return g.s.get().TrackIssues }) {
		what, number = "an issue", "issue number"
		if slices.ContainsFunc(entries, func(g *Ingress) bool { return g.s.get().TrackPulls }) {
			what, number = "an issue or PR", "issue or PR number"
		}
	}
	in := repos(entries)
	label := "Claim " + what + " in " + strings.Join(in, " or ") + " by hand"
	if len(label) > maxActionText {
		label = fmt.Sprintf("Claim %s in one of %d repositories by hand", what, len(in))
	}
	if len(in) > 1 {
		number += ", such as 12 or owner/name#12"
	}
	// Only the entries' own repositories match, so a claim that names one
	// reaches the scope that reads it.
	names := make([]string, len(in))
	for i, r := range in {
		names[i] = regexp.QuoteMeta(r)
	}
	pattern := "(?:(?i:" + strings.Join(names, "|") + ")?#)?[0-9]+"
	if len(pattern) > extension.MaxActionPattern {
		pattern = "(?:(?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?#)?[0-9]+"
	}
	return []extension.Action{{ID: ActionClaim, Label: label, Prompt: number, Pattern: pattern}}, nil
}

func (a Actions) Invoke(ctx context.Context, c extension.ActionCall) (extension.ActionPlan, error) {
	entries := a.tracking(c.Target)
	if c.Action != ActionClaim || len(entries) == 0 {
		return extension.ActionPlan{}, refuse("unknown_action", "GitHub offers no action %s here", c.Action)
	}
	if c.Caller.Kind != extension.CallerOperator {
		return extension.ActionPlan{}, refuse("not_allowed", "only an operator claims issues and PRs by hand")
	}
	ref := claimRef.FindStringSubmatch(strings.TrimSpace(c.Input))
	n, err := 0, error(nil)
	if ref != nil {
		n, err = strconv.Atoi(ref[2])
	}
	if err != nil || n <= 0 {
		return extension.ActionPlan{}, refuse("invalid_input", "give the number of an issue or PR, such as 12, #12 or %s#12", entries[0].s.get().Repo)
	}
	if repo := ref[1]; repo != "" {
		all := repos(entries)
		if entries = slices.DeleteFunc(entries, func(g *Ingress) bool { return !g.For(repo) }); len(entries) == 0 {
			return extension.ActionPlan{}, refuse("not_claimable", "scope %s tracks no issues or PRs of %s, only those of %s", c.Target.Scope.ID, repo, strings.Join(all, ", "))
		}
	}
	it, err := a.find(ctx, entries, n)
	if err != nil {
		return extension.ActionPlan{}, err
	}
	return a.claim(ctx, it)
}

// numbered is what a number names in an entry's repository.
type numbered struct {
	g      *Ingress
	n      *normalizer
	number int
	issue  rawIssue
}

// tracked reports whether the entry tracks what the number names.
func (it numbered) tracked() bool {
	if it.issue.PullRequest != nil {
		return it.g.s.get().TrackPulls
	}
	return it.g.s.get().TrackIssues
}

// find is what number n names in the only repository of entries whose entry
// tracks it. It refuses a number that names something tracked in several, and
// one it can't look up in all of them, which might.
func (a Actions) find(ctx context.Context, entries []*Ingress, n int) (numbered, error) {
	var found, tracked []numbered
	for _, g := range entries {
		norm, err := g.normalizer(ctx, newMemo(), g.now().UTC())
		var i rawIssue
		if err == nil {
			i, err = norm.issue(ctx, g.s.get().Repo, n)
		}
		if errors.Is(err, errGone) {
			continue
		}
		if err != nil {
			err = refusal(err)
			var op *extension.OperationError
			if len(repos(entries)) > 1 && errors.As(err, &op) {
				err = refuse(op.Code, "can't tell whether %s has #%d too: %s; to claim one all the same, name its repository, such as %s#%d", g.s.get().Repo, n, op.Message, other(entries, g), n)
			}
			return numbered{}, err
		}
		it := numbered{g, norm, n, i}
		found = append(found, it)
		// Two entries may read one repository, where the number is one item.
		if it.tracked() && !slices.ContainsFunc(tracked, func(t numbered) bool { return t.g.For(g.s.get().Repo) }) {
			tracked = append(tracked, it)
		}
	}
	switch {
	case len(tracked) == 1:
		return tracked[0], nil
	case len(tracked) > 1:
		var refs []string
		for _, it := range tracked {
			refs = append(refs, fmt.Sprintf("%s#%d", it.g.s.get().Repo, n))
		}
		return numbered{}, refuse("ambiguous", "#%d could be %s; say which, such as %s", n, strings.Join(refs, " or "), refs[0])
	case len(found) == 0:
		return numbered{}, refuse("not_found", "%s has no issue or PR #%d that this connection can see", strings.Join(repos(entries), " or "), n)
	}
	return found[0], nil // whose claim is refused, saying why
}

// other is the repository of an entry that reads another than g does.
func other(entries []*Ingress, g *Ingress) string {
	for _, e := range entries {
		if !e.For(g.s.get().Repo) {
			return e.s.get().Repo
		}
	}
	return g.s.get().Repo
}

// claim plans the claim of an item for the entry it was found for.
func (a Actions) claim(ctx context.Context, it numbered) (extension.ActionPlan, error) {
	s, n := it.g.s.get(), it.number
	if it.issue.PullRequest == nil && !s.TrackIssues {
		return extension.ActionPlan{}, refuse("not_claimable", "%s#%d is an issue, and this entry doesn't track issues (track_issues is off)", s.Repo, n)
	}
	key, pull, err := it.toClaim(ctx)
	if err != nil {
		return extension.ActionPlan{}, refusal(err)
	}
	if err := a.free(ctx, s, key, n); err != nil {
		return extension.ActionPlan{}, err
	}
	if pull != nil {
		claim := domain.Event{Type: TypeClaimRequested, CorrelationKey: &key, Data: *pull}
		if err := a.admitted(ctx, s, claim, n, TrackPullRequests); err != nil {
			return extension.ActionPlan{}, err
		}
		return extension.ActionPlan{Event: claim, Message: fmt.Sprintf("claimed PR %s#%d", s.Repo, n)}, nil
	}
	data, _ := json.Marshal(issueClaim{Number: n, Labels: it.n.labels(it.issue.Labels)})
	claim := domain.Event{Type: TypeClaimRequested, CorrelationKey: &key, Data: domain.Payload{Schema: SchemaClaim, Data: data}}
	if err := a.admitted(ctx, s, claim, n, ClaimIssues); err != nil {
		return extension.ActionPlan{}, err
	}
	return extension.ActionPlan{Event: claim, Message: fmt.Sprintf("claimed %s#%d", s.Repo, n)}, nil
}

// free refuses a claim of the issue or PR whose key is item while Work that is
// still alive has it, and says which. Finished Work leaves the item free,
// unless it was in another scope: it goes on owning the item's key, so the
// item's news stays in that scope and would never reach Work here.
func (a Actions) free(ctx context.Context, s Settings, item domain.CorrelationKey, n int) error {
	if a.Store == nil {
		return nil
	}
	var live, last domain.Work
	if err := storage.View(ctx, a.Store, a.now(), func(tx storage.Tx) error {
		live, last = domain.Work{}, domain.Work{}
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(works, func(w domain.Work) bool { return sameItem(w, item) }); i >= 0 {
			live = works[i]
			return nil
		}
		last, err = holderInTx(tx, item)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	switch {
	case live.ID != "":
		return refuse("already_claimed", "%s#%d already has Work %s (%s): `open-conduit work get %s` shows it, and once `open-conduit work cancel %s` has ended it you can claim %s#%d again",
			s.Repo, n, live.ID, live.State, live.ID, live.ID, s.Repo, n)
	case last.ID != "" && string(last.ScopeID) != s.Scope:
		return refuse("other_scope", "%s#%d belongs to scope %s, where Work %s on it is %s, so its news doesn't come to scope %s; close and reopen it to start Work here",
			s.Repo, n, last.ScopeID, last.ID, last.State, s.Scope)
	}
	return nil
}

// admitted refuses a claim that none of the scope's routes claiming what
// (TrackPullRequests or ClaimIssues) takes, with the reasons those routes give.
// It asks the routes themselves, as the config has them now, so a claim is
// refused here exactly when routing it would start nothing. A scope without an
// issues route may have another handler take the claim, so it isn't refused.
func (a Actions) admitted(ctx context.Context, s Settings, claim domain.Event, n int, what string) error {
	if a.Store == nil {
		return nil
	}
	scope, err := effectiveScope(ctx, a.Store, a.now(), domain.ID(s.Scope))
	if err != nil {
		return err
	}
	claim.Source = extension.ActionSource // as the host accepts it
	var routes, reasons []string
	for _, r := range scope.Routes {
		if rc, err := ParseRoute(r.Config.Data); r.Handler != Type || err != nil || rc.Claim != what {
			continue
		}
		d, err := (Route{}).Match(ctx, extension.RouteInput{Event: domain.AcceptedEvent{Event: claim}, Scope: scope, Route: r})
		if err != nil {
			return err
		}
		if d.Match {
			return nil
		}
		routes, reasons = append(routes, r.Name), append(reasons, d.Reason)
	}
	why := ""
	switch {
	case len(reasons) == 0 && what == ClaimIssues:
		return nil
	case len(reasons) == 0:
		return refuse("no_route", "%s#%d is a PR, and no route of scope %s takes PRs; add a github route with \"claim\": \"pull_requests\"", s.Repo, n, s.Scope)
	case len(slices.Compact(slices.Clone(reasons))) == 1:
		why = reasons[0]
	default:
		for i := range reasons {
			reasons[i] = "route " + routes[i] + ": " + reasons[i]
		}
		why = strings.Join(reasons, "; ")
	}
	return refuse("not_claimable", "PR %s#%d can't be claimed: %s", s.Repo, n, why)
}

// effectiveScope is a scope as routing sees it: with the routes it inherits as
// well as its own.
func effectiveScope(ctx context.Context, store storage.Store, now time.Time, id domain.ID) (scope domain.Scope, err error) {
	err = storage.View(ctx, store, now, func(tx storage.Tx) error {
		if scope, err = tx.Scope(id); err != nil {
			return err
		}
		scope.Routes, err = scopeRoutesInTx(tx, id)
		return err
	})
	return scope, err
}

// now is the entries' clock.
func (a Actions) now() time.Time { return a.Entries[0].now() }

// toClaim is the key that news of the item carries in its entry: for an issue,
// its current generation's. With a PR it gives the PR as a scan would observe
// it now, nil for an issue.
func (it numbered) toClaim(ctx context.Context) (key domain.CorrelationKey, pull *domain.Payload, err error) {
	n, number := it.n, it.number
	key.Source = it.g.s.get().Namespace
	if it.issue.PullRequest == nil {
		generation, _, _, err := n.generation(ctx, it.g.s.get().Repo, it.issue, time.Time{})
		key.ExternalID = IssueKey(number, generation)
		return key, nil, err
	}
	key.ExternalID = PullRequestKey(number)
	p, err := n.pull(ctx, number)
	if err != nil {
		return key, nil, err
	}
	o, err := n.pullObservation(ctx, p)
	if err != nil {
		return key, nil, err
	}
	// A scan that can't read who the author is leaves them unadmitted until
	// the next one reads it. Nothing asks again here, so say so instead.
	if n.needsPermission(p.User.Type, p.User.Login, p.Association, p.State) {
		if _, err := n.readPermission(ctx, p.User.Login); err != nil {
			return key, nil, err
		}
	}
	return key, &o.Event.Data, nil
}
