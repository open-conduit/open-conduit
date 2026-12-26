package bootstrap

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Removing a container may destroy its machine, with the workspace on it. So
// before the container pass removes any, the resource providers settle what
// they have at those sites, or look at it, so that what the machine takes
// with it is known. A look can fail while the machine is still there. The
// container then stays, stopped, and the next pass asks again, until
// siteHoldLimit: a machine that never answers is still removed (#1613).

// siteHoldLimit is how long a container is kept, from the first failed look
// at its workspace. Passes come every ResourceInterval, so a site that
// refuses at once is asked about ten times; each look has its provider's own
// bound, so one that hangs is asked once more. The machine costs money and
// may be another run's room, so it isn't long.
const siteHoldLimit = time.Minute

// siteHold is an ended run whose workspace nothing could look at.
type siteHold struct {
	since time.Time
	cause string // the last one logged
	// over says the limit passed and the container was let go. The hold is
	// remembered until the container is no longer listed: a machine can take
	// several passes to go, and none of them may start another wait.
	over bool
}

// unsettledSite is what a resource provider couldn't settle or look at.
type unsettledSite struct {
	provider string
	extension.ResourceUnsettled
}

// setHeld replaces the holds on a container provider's containers.
func (c *containerState) setHeld(provider string, held map[domain.ID]siteHold) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(held) == 0 {
		delete(c.held, provider)
		return
	}
	if c.held == nil {
		c.held = map[string]map[domain.ID]siteHold{}
	}
	c.held[provider] = held
}

// heldBy are the holds on a container provider's containers.
func (c *containerState) heldBy(provider string) map[domain.ID]siteHold {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held[provider]
}

// holding is whether any container is being kept for another look. A hold
// no pass has ended, since its provider can't be listed or is no longer
// configured, stops counting once its last look has had time to end.
func (c *containerState) holding(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, held := range c.held {
		for _, h := range held {
			//duty:container_reconcile
			if !h.over && now.Sub(h.since) < 2*siteHoldLimit {
				return true
			}
		}
	}
	return false
}

// settleSites gives resource providers a reconcile pass before the
// containers of ids, all of one container provider, are removed, when any of
// them had its workspace at a site. It returns the executions whose
// containers are to stay for another pass.
func (d *daemon) settleSites(ctx context.Context, provider string, ids []domain.ID) []domain.ID {
	c := d.current.Load()
	if c == nil || len(d.resources.providers.all()) == 0 {
		return nil
	}
	leaving := map[domain.ID]runtime.AttemptState{}
	err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) error {
		clear(leaving)
		for _, id := range ids {
			state, err := runtime.AttemptStateInTx(tx, id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if state.AtSite() {
				leaving[id] = state
			}
		}
		return nil
	})
	if err != nil {
		d.log.Warn("couldn't tell which containers had a workspace at a site", "error", err.Error())
		return nil
	}
	var unsettled []unsettledSite
	if len(leaving) > 0 {
		unsettled = d.reconcileProviders(ctx, c, leaving)
	}
	if ctx.Err() != nil {
		return ids // The daemon is stopping: its next start looks again.
	}
	return d.holdSites(provider, leaving, unsettled)
}

// holdSites decides which of the leaving executions' containers stay for
// another look, and logs each look that failed: when the wait begins, when
// the cause changes and when the wait is over, not on every pass.
func (d *daemon) holdSites(provider string, leaving map[domain.ID]runtime.AttemptState, unsettled []unsettledSite) []domain.ID {
	before, now := d.containers.heldBy(provider), d.now()
	held := map[domain.ID]siteHold{}
	var stay []domain.ID
	for _, u := range unsettled {
		id := u.Owner.ExecutionID
		if _, ok := held[id]; ok {
			continue // Another provider's already keeps it.
		}
		h, known := before[id]
		if !known {
			h.since = now
		}
		//duty:container_reconcile
		ended := !h.over && now.Sub(h.since) >= siteHoldLimit
		h.over = h.over || ended
		about := []any{"provider", u.provider, "work", u.Owner.WorkID, "execution", id, "ref", u.Ref, "site", u.Site, "cause", u.Cause}
		switch {
		case ended:
			d.log.Warn("couldn't check a workspace in time, so its machine is removed unchecked", append(about, "waited", now.Sub(h.since).String())...)
		case !h.over && (!known || h.cause != u.Cause):
			d.log.Warn("couldn't check a workspace before its machine is removed; keeping the machine to try again", append(about, "until", h.since.Add(siteHoldLimit).UTC())...)
		}
		h.cause = u.Cause
		held[id] = h
		if !h.over {
			stay = append(stay, id)
		}
	}
	for id, h := range before {
		if _, still := held[id]; still {
			continue
		}
		state, ok := leaving[id]
		if !ok {
			continue // Its container is gone, or a run goes on in it.
		}
		if h.over {
			held[id] = h
			continue
		}
		d.log.Info("checked a workspace after trying again, so its machine can go", "work", state.WorkID, "execution", id, "waited", now.Sub(h.since).String())
	}
	d.containers.setHeld(provider, held)
	return stay
}

// leavingAsked follows what one resource provider's pass asked about the
// leaving executions, to tell which of them it couldn't settle.
type leavingAsked struct {
	provider string
	leaving  map[domain.ID]runtime.AttemptState
	mu       sync.Mutex
	any      bool
	failed   []extension.ResourceUnsettled
}

// answered notes the host's answer about an owner. A provider that wasn't
// told how its run stands can't have settled what it left.
func (a *leavingAsked) answered(o extension.ResourceOwner, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.any = true
	if err != nil {
		a.failed = append(a.failed, extension.ResourceUnsettled{Owner: o, Cause: "the run's state couldn't be read: " + err.Error()})
	}
}

// unsettled is what the pass left unsettled of the leaving executions: what
// the provider reported, what the host couldn't answer for and, when the
// pass failed before it asked about any owner (its package isn't running,
// say), everything the provider was given there. A provider speaks only for
// the runs it served at a site.
func (a *leavingAsked) unsettled(reported []extension.ResourceUnsettled, err error) []unsettledSite {
	if len(a.leaving) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	all := append(slices.Clone(reported), a.failed...)
	if err != nil && !a.any {
		for id, state := range a.leaving {
			all = append(all, extension.ResourceUnsettled{Owner: extension.ResourceOwner{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: id}, Cause: "the provider's pass failed: " + err.Error()})
		}
	}
	var out []unsettledSite
	for _, u := range all {
		state, ok := a.leaving[u.Owner.ExecutionID]
		if !ok || state.WorkID != u.Owner.WorkID || state.ScopeID != u.Owner.ScopeID {
			continue
		}
		at := slices.IndexFunc(state.Served, func(s runtime.SiteProvider) bool {
			return s.Provider == a.provider && (u.Site == "" || s.Site == u.Site)
		})
		if at < 0 {
			continue
		}
		u.Site, u.Cause = state.Served[at].Site, extension.Clip(strings.ReplaceAll(u.Cause, "\n", ": "), maxUnsettledCause)
		out = append(out, unsettledSite{provider: a.provider, ResourceUnsettled: u})
	}
	return out
}

// maxUnsettledCause bounds what a log line takes of a provider's words.
const maxUnsettledCause = 300
