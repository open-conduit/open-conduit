package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// ActionClaim is the scope action that claims an issue by hand.
const ActionClaim = "claim"

// Actions is a tracker's extension.ActionProvider on a scope. It offers
// "claim": the local operator names an issue of the scope's entries and, unless
// Work that is still alive has it, the action produces the tracker's
// claim.requested Event on the key the issue's news carries, which Route turns
// into Work. Finished Work doesn't stand in the way: the new Work succeeds it.
// An issue is claimed whatever its labels, status and author.
//
// It looks here for Work from every generation of the issue, and under every
// key the issue has had, because the route sees only the Work on the key a
// claim names.
type Actions struct {
	Store storage.Store
	// Entries are the scope's entries of the tracker's type, at least one. A
	// claim goes to the one whose teams or projects the issue is in.
	Entries []*Ingress
}

var _ extension.ActionProvider = Actions{}

// keys are the team or project keys the entries read.
func (a Actions) keys() (out []string) {
	for _, g := range a.Entries {
		for _, k := range g.s.Keys {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	return out
}

// owner is the entry whose teams or projects key is in, nil for none.
func (a Actions) owner(key string) *Ingress {
	for _, g := range a.Entries {
		if g.svc.Owns(key) {
			return g
		}
	}
	return nil
}

func (a Actions) on(t extension.ActionTarget) bool {
	return t.Work == nil && len(a.Entries) > 0 && string(t.Scope.ID) == a.Entries[0].s.Scope
}

func (a Actions) Actions(_ context.Context, t extension.ActionTarget) ([]extension.Action, error) {
	if !a.on(t) {
		return nil, nil
	}
	return []extension.Action{{ID: ActionClaim, Label: "Claim a " + serviceName(a.Entries[0].s.Type) + " issue by hand", Prompt: "issue key",
		Pattern: "(?i:" + strings.Join(a.keys(), "|") + ")-[0-9]+"}}, nil
}

func (a Actions) Invoke(ctx context.Context, c extension.ActionCall) (extension.ActionPlan, error) {
	if c.Action != ActionClaim || !a.on(c.Target) {
		return extension.ActionPlan{}, refuse("unknown_action", "there is no action %s here", c.Action)
	}
	if c.Caller.Kind != extension.CallerOperator {
		return extension.ActionPlan{}, refuse("not_allowed", "only an operator claims issues by hand")
	}
	typ := a.Entries[0].s.Type
	key := strings.ToUpper(strings.TrimSpace(c.Input))
	if !ValidKey(key) {
		return extension.ActionPlan{}, refuse("invalid_input", "give the key of a %s issue, such as %s-12", serviceName(typ), a.keys()[0])
	}
	g := a.owner(key)
	if g == nil {
		return extension.ActionPlan{}, a.outside(key)
	}
	i, err := g.svc.Issue(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return extension.ActionPlan{}, refuse("not_found", "%s has no issue %s that this connection can see", serviceName(typ), key)
	}
	if err != nil {
		return extension.ActionPlan{}, refusal(typ, err)
	}
	// The issue may have moved since it had that key.
	now := a.owner(i.Key)
	if now != nil {
		g = now
	}
	n, err := g.normalizer(ctx, g.now().UTC())
	if err != nil {
		return extension.ActionPlan{}, refusal(typ, err)
	}
	h, err := n.history(ctx, i.Key)
	if err != nil {
		return extension.ActionPlan{}, refusal(typ, err)
	}
	if err := a.unworked(ctx, i.Key, h.previousKeys); err != nil {
		return extension.ActionPlan{}, err
	}
	if now == nil {
		return extension.ActionPlan{}, a.outside(i.Key)
	}
	o, err := n.issueObservation(ctx, i)
	if err != nil {
		return extension.ActionPlan{}, refusal(typ, err)
	}
	item := *o.Event.CorrelationKey
	if err := a.here(ctx, item, i.Key); err != nil {
		return extension.ActionPlan{}, err
	}
	return extension.ActionPlan{Event: domain.Event{Type: TypesOf(typ).ClaimRequested, CorrelationKey: &item, Data: o.Event.Data},
		Message: "claimed " + i.Key}, nil
}

func (a Actions) outside(key string) error {
	return refuse("not_claimable", "%s isn't in %s, which is what scope %s reads", key, strings.Join(a.keys(), ", "), a.Entries[0].s.Scope)
}

// unworked refuses a claim of the issue key, which had the keys previous before
// it moved, while Work that is still alive has it, and says which: Work on any
// generation, since reopening an issue doesn't end the Work that had it before.
func (a Actions) unworked(ctx context.Context, key string, previous []string) error {
	var works []domain.Work
	if err := storage.View(ctx, a.Store, a.Entries[0].now(), func(tx storage.Tx) error {
		var err error
		works, err = tx.LiveWorks()
		return err
	}); err != nil {
		return err
	}
	had := func(k domain.CorrelationKey) bool {
		of, _, ok := ParseIssueKey(k.ExternalID)
		return ok && slices.ContainsFunc(a.Entries, func(g *Ingress) bool { return g.s.Namespace == k.Source }) &&
			(of == key || slices.ContainsFunc(previous, func(p string) bool { return strings.EqualFold(p, of) }))
	}
	for _, w := range works {
		if slices.ContainsFunc(w.CorrelationKeys, had) {
			return refuse("already_claimed", "%s already has Work %s (%s): `open-conduit work get %s` shows it, and once `open-conduit work cancel %s` has ended it you can claim %s again",
				key, w.ID, w.State, w.ID, w.ID, key)
		}
	}
	return nil
}

// here refuses a claim of the issue key, whose news carries item, when the last
// Work on it was in another scope. That Work goes on owning the key though it
// has finished, so the news stays in its scope and would never reach Work here.
func (a Actions) here(ctx context.Context, item domain.CorrelationKey, key string) error {
	var last domain.Work
	if err := storage.View(ctx, a.Store, a.Entries[0].now(), func(tx storage.Tx) error {
		var err error
		if last, err = holderInTx(tx, item); errors.Is(err, storage.ErrNotFound) {
			last, err = domain.Work{}, nil
		}
		return err
	}); err != nil {
		return err
	}
	scope := a.Entries[0].s.Scope
	if last.ID != "" && string(last.ScopeID) != scope {
		return refuse("other_scope", "%s belongs to scope %s, where Work %s on it is %s, so its news doesn't come to scope %s; close and reopen it to start Work here",
			key, last.ScopeID, last.ID, last.State, scope)
	}
	return nil
}
