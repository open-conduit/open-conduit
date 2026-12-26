package github

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// An issue whose agent hasn't started looks the same on GitHub whether it is
// still held or its wait is over and there is no slot for it yet: the label and
// the empty thread don't change until the first turn (#1707). github.issue.view
// says which, so an agent waiting on the issue doesn't take it for stuck.

// notStarted is what github.issue.view says of an open issue whose Work here
// has had no agent's turn yet.
type notStarted struct {
	// State is held (it waits for WaitingFor), queued (it starts by itself
	// when its turn comes) or blocked (something has to change first).
	State      string `json:"state"`
	WaitingFor string `json:"waiting_for,omitempty"`
	// WaitEndedAt is when a held issue's wait ended, and Why what ended it.
	WaitEndedAt string `json:"wait_ended_at,omitempty"`
	Why         string `json:"why,omitempty"`
	Note        string `json:"note"`
}

const (
	startHeld    = "held"
	startQueued  = "queued"
	startBlocked = "blocked"
)

// agentStarted reports whether an agent has had a turn on w, whose attempts are
// xs. A held issue's first attempts are its hold's: its agent's begin with the
// one the release triggers.
func agentStarted(tx storage.Tx, w domain.Work, xs []domain.Execution) bool {
	if w.Kind != WorkKindHeld {
		return len(xs) > 0
	}
	for _, x := range xs {
		if trigger, err := tx.Event(x.TriggerID); err == nil && trigger.Event.Type == TypeHoldReleased {
			return true
		}
	}
	return false
}

// notStarted says why the agent on src's issue number hasn't started, nil when
// it has, or no Work here has the issue. Work of another project is left out
// unless this one may read that project's events: that is what lets it wait on
// the issue's agent (github.wait), and filing issues there doesn't.
func (t *Tools) notStarted(ctx context.Context, b *bound, src Source, number int) (*notStarted, error) {
	item := domain.CorrelationKey{Source: src.Settings.Namespace, ExternalID: IssueKey(number, "")}
	var work *domain.Work
	var out *notStarted
	if err := storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		work, out = nil, nil
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		for _, w := range works {
			if sameItem(w, item) && (work == nil || supersedes(w, *work)) {
				work = &w
			}
		}
		if work == nil || work.ID == b.work.ID || !t.mayReadWork(b, *work) {
			work = nil
			return nil
		}
		xs, err := tx.ListExecutions(work.ID)
		if err != nil {
			return err
		}
		if agentStarted(tx, *work, xs) {
			work = nil
			return nil
		}
		out, err = holdOf(tx, *work)
		return err
	}); err != nil || work == nil {
		return nil, err
	}
	state, why, err := t.startOf(ctx, *work)
	switch {
	case err != nil:
		return nil, err
	case out.State != startHeld:
		out.State, out.Note = state, out.Note+why
	case state == startBlocked:
		out.State, out.Note = state, "It won't start even once what it waits for happens: "+why
	}
	return out, nil
}

func (t *Tools) mayReadWork(b *bound, w domain.Work) bool {
	return w.ScopeID == b.work.ScopeID || t.o.MayRead != nil && t.o.MayRead(b.work.ScopeID, w.ScopeID) == nil
}

// holdOf is how the hold of w, which no agent has started, stands: held, or
// what ended it, with the start of a note that startOf ends. Work that was
// never held has nothing to say here.
func holdOf(tx storage.Tx, w domain.Work) (*notStarted, error) {
	if w.Kind != WorkKindHeld {
		return &notStarted{Note: "Its agent hasn't started yet: "}, nil
	}
	waits, err := tx.ListWaits(w.ID)
	if err != nil {
		return nil, err
	}
	if wait := activeWait(waits); wait != nil {
		return &notStarted{State: startHeld, WaitingFor: wait.Description, Note: "It is held, and its agent starts by itself once what it waits for happens."}, nil
	}
	events, err := tx.WorkEvents(w.ID, 0, 0)
	if err != nil {
		return nil, err
	}
	out := &notStarted{}
	var last *domain.Wait
	for i := range waits {
		if waits[i].State == domain.WaitWoken && (last == nil || waits[i].CreatedAt.After(last.CreatedAt)) {
			last = &waits[i]
		}
	}
	if last != nil {
		out.WaitEndedAt = stamp(last.UpdatedAt)
	}
	for _, a := range events {
		e := a.Event
		switch {
		case e.Type == TypeHoldReleased:
			var p ReleasedPayload
			if json.Unmarshal(e.Data.Data, &p) == nil {
				out.Why = p.Why
			}
			if out.WaitEndedAt == "" {
				out.WaitEndedAt = stamp(e.OccurredAt) // nothing was left to wait for
			}
		case last != nil && e.ID == last.WakeEventID && e.Type == TypeDependencyMet && !unscheduledWake(e):
			out.Why = heldWake(e, nil)
		}
	}
	switch {
	case out.Why != "":
		out.Note = "Its wait is over, but its agent hasn't started yet: "
	case last != nil:
		// Its time came, or GitHub is to be asked again whether anything
		// still holds it. The hold's next attempt says which, and that waits
		// for a slot as an agent's does.
		out.Note = "Its wait ended, and it is checked once more before its agent starts: "
	default:
		out.Note = "It is held, and what it waits for hasn't been looked at yet: "
	}
	return out, nil
}

// startOf is whether w, its own wait aside, starts by itself (queued) or not
// (blocked), and why it hasn't, to end a sentence with.
// It says only what the agent asking can act on: how the project is limited or
// who holds its Work is the owner's to see.
func (t *Tools) startOf(ctx context.Context, w domain.Work) (state, why string, err error) {
	const blocked = " The owner can see why, so ask them if you need it to start."
	if t.o.Hold != nil {
		h, held, err := t.o.Hold(ctx, w.ID)
		if err != nil {
			return "", "", err
		}
		switch {
		case !held:
		case h.Kind == inproc.HoldAdmission:
			return startQueued, "its project has as much Work open as it allows. It starts by itself when some of that finishes.", nil
		case !h.Until.IsZero():
			return startQueued, fmt.Sprintf("something it needs isn't available. It is tried again by itself, next at %s.", stamp(h.Until)), nil
		case h.Kind == "":
			return startBlocked, "a person put it on hold." + blocked, nil
		default:
			return startBlocked, fmt.Sprintf("it is on hold (%s).", h.Kind) + blocked, nil
		}
	}
	if t.o.Retry != nil {
		r, failed, err := t.o.Retry(ctx, w.ID)
		if err != nil {
			return "", "", err
		}
		switch {
		case !failed || !r.Blocked:
		case r.EligibleAt.IsZero():
			return startBlocked, "its last start failed, and nothing is due to try it again." + blocked, nil
		default:
			return startQueued, fmt.Sprintf("its last start failed. It is tried again by itself at %s.", stamp(r.EligibleAt)), nil
		}
	}
	if t.o.StartDelay != nil {
		d, delayed, err := t.o.StartDelay(ctx, w.ID)
		if err != nil {
			return "", "", err
		}
		switch {
		case !delayed:
		case d.Queued:
			return startQueued, "other Work is ahead of it for a slot. It starts by itself when its turn comes, so there is nothing to do.", nil
		default:
			return startBlocked, fmt.Sprintf("something other than a busy slot keeps it back (%s). Tell the owner if it stays like this.", d.Code), nil
		}
	}
	return startQueued, "it is about to.", nil
}
