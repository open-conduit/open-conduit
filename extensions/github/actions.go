package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// ActionClaim is the entry's scope action that claims an issue or a PR by
// hand.
const ActionClaim = "claim"

// Actions is a GitHub entry's extension.ActionProvider. On the entry's
// scope it offers "claim": the local operator names an issue or an open PR of
// the entry's repository and, unless Work that is still alive has it, the
// action produces TypeClaimRequested on its key, which Route turns into Work.
// Finished Work doesn't stand in the way: the new Work succeeds it. An issue is
// claimed whatever its labels. A PR is claimed only where a pull_requests
// route of the scope admits it, by that route's own rules, so its Work is the
// one the route would have started.
type Actions struct {
	Store storage.Store
	// Ingress is the entry's: a claim reads GitHub as a scan does, to tell
	// an issue from a PR.
	Ingress *Ingress
}

var _ extension.ActionProvider = Actions{}

func (a Actions) Actions(_ context.Context, t extension.ActionTarget) ([]extension.Action, error) {
	s := a.Ingress.Settings()
	if t.Work != nil || string(t.Scope.ID) != s.Scope {
		return nil, nil
	}
	what, number := "an issue", "issue number"
	switch {
	case s.TrackPulls && s.TrackIssues:
		what, number = "an issue or PR", "issue or PR number"
	case s.TrackPulls:
		what, number = "a PR", "PR number"
	}
	return []extension.Action{{ID: ActionClaim, Label: "Claim " + what + " in " + s.Repo + " by hand", Prompt: number, Pattern: "#?[0-9]+"}}, nil
}

func (a Actions) Invoke(ctx context.Context, c extension.ActionCall) (extension.ActionPlan, error) {
	s := a.Ingress.Settings()
	if c.Action != ActionClaim || c.Target.Work != nil || string(c.Target.Scope.ID) != s.Scope {
		return extension.ActionPlan{}, refuse("unknown_action", "GitHub offers no action %s here", c.Action)
	}
	if c.Caller.Kind != extension.CallerOperator {
		return extension.ActionPlan{}, refuse("not_allowed", "only an operator claims issues and PRs by hand")
	}
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(c.Input), "#"))
	if err != nil || n <= 0 {
		return extension.ActionPlan{}, refuse("invalid_input", "give the number of an issue or PR, such as 12 or #12")
	}
	key, pull, err := a.Ingress.toClaim(ctx, n)
	if errors.Is(err, errGone) {
		return extension.ActionPlan{}, refuse("not_found", "%s has no issue or PR #%d that this connection can see", s.Repo, n)
	}
	if err != nil {
		return extension.ActionPlan{}, refusal(err)
	}
	if pull != nil {
		claim := domain.Event{Type: TypeClaimRequested, CorrelationKey: &key, Data: *pull}
		if err := a.free(ctx, key, n); err != nil {
			return extension.ActionPlan{}, err
		}
		if err := a.pullAdmitted(ctx, claim, n); err != nil {
			return extension.ActionPlan{}, err
		}
		return extension.ActionPlan{Event: claim, Message: fmt.Sprintf("claimed PR %s#%d", s.Repo, n)}, nil
	}
	if !s.TrackIssues {
		return extension.ActionPlan{}, refuse("not_claimable", "%s#%d is an issue, and this entry doesn't track issues (track_issues is off)", s.Repo, n)
	}
	if err := a.free(ctx, key, n); err != nil {
		return extension.ActionPlan{}, err
	}
	data, _ := json.Marshal(map[string]int{"number": n})
	return extension.ActionPlan{
		Event:   domain.Event{Type: TypeClaimRequested, CorrelationKey: &key, Data: domain.Payload{Schema: SchemaClaim, Data: data}},
		Message: fmt.Sprintf("claimed %s#%d", s.Repo, n),
	}, nil
}

// free refuses a claim of the issue or PR whose key is item while Work that is
// still alive has it, and says which. Finished Work leaves the item free,
// unless it was in another scope: it goes on owning the item's key, so the
// item's news stays in that scope and would never reach Work here.
func (a Actions) free(ctx context.Context, item domain.CorrelationKey, n int) error {
	if a.Store == nil {
		return nil
	}
	s := a.Ingress.Settings()
	var live, last domain.Work
	if err := storage.View(ctx, a.Store, a.Ingress.now(), func(tx storage.Tx) error {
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

// pullAdmitted refuses a claim of a PR that none of the scope's pull_requests
// routes takes, with the reasons those routes give. It asks the routes
// themselves, as the config has them now, so a claim is refused here exactly
// when routing it would start nothing.
func (a Actions) pullAdmitted(ctx context.Context, claim domain.Event, n int) error {
	s := a.Ingress.Settings()
	scope, err := effectiveScope(ctx, a.Store, a.Ingress.now(), domain.ID(s.Scope))
	if err != nil {
		return err
	}
	claim.Source = extension.ActionSource // as the host accepts it
	var routes, reasons []string
	for _, r := range scope.Routes {
		if rc, err := ParseRoute(r.Config.Data); r.Handler != Type || err != nil || rc.Claim != TrackPullRequests {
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

// toClaim is the key that news of the issue or PR number in the entry's
// repository carries: for an issue, its current generation's. With a PR it
// gives the PR as a scan would observe it now, nil for an issue. It is errGone
// when number is neither.
func (g *Ingress) toClaim(ctx context.Context, number int) (key domain.CorrelationKey, pull *domain.Payload, err error) {
	key.Source = g.s.Namespace
	n, err := g.normalizer(ctx, newMemo(), g.now().UTC())
	if err != nil {
		return key, nil, err
	}
	i, err := n.issue(ctx, g.s.Repo, number)
	if err != nil {
		return key, nil, err
	}
	if i.PullRequest == nil {
		var generation string
		if g.s.TrackIssues {
			generation, _, _, err = n.generation(ctx, g.s.Repo, i, time.Time{})
		}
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
