package runtime

import (
	"errors"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Why an Event must stay in the live log (RetirementGuard.Blocked).
const (
	RetireBlockedUnrouted   = "unrouted"
	RetireBlockedRetired    = "already_retired"
	RetireBlockedReroutable = "reroutable"
	RetireBlockedControl    = "control_replay"
	RetireBlockedCreation   = "work_creation"
	RetireBlockedOnce       = "once_emission"
	RetireBlockedLiveWork   = "unfinished_work"
	RetireBlockedAttempt    = "attempt_input"
	RetireBlockedWaitScan   = "wait_scan"
)

// RetirementGuard says which Events the live system no longer decides with,
// so their payload may leave the log. Build it, or bring it up to date
// (renewInTx), in the transaction that retires them, so nothing it read can
// change before they go.
//
// It keeps an Event whose payload a later decision reads from the Tx:
//   - one an operator can still route again, whose copy carries the payload;
//   - an operator control or action, whose replay answers from its payload;
//   - a Work's creation Event, which a repeated creation is compared with;
//   - a once-only emission, which a repeat is compared with;
//   - any Event of unfinished Work, and the trigger, inputs and wake of its
//     attempts, wherever they were routed;
//   - anything past the oldest position an active Wait or dependency has yet
//     to scan, which could still wake it.
type RetirementGuard struct {
	live, attempts, once map[domain.ID]bool
	scanned              uint64
	bounded              bool
	ended                endedAttempts
}

// endedAttempts is what the finished attempts of each live Work were given,
// which no longer changes, so one guard after another reads each of them once:
// a scheduled job's Work stays live and has an attempt for every time it ever
// ran (#1721).
type endedAttempts map[domain.ID]*workAttempts

// workAttempts is what was read of one Work's attempts.
type workAttempts struct {
	// read is the revision the Work had when they were, and through the number
	// of the latest one that is settled: every earlier one is too.
	read    domain.Revision
	through uint32
	// going says the latest had not ended, which it can do without moving the
	// revision: cancelling one that was woken leaves its Work ready.
	going bool
	// needs are the Events those that had ended were given.
	needs map[domain.ID]bool
}

// NewRetirementGuardInTx reads what the live system still needs. ended is what
// earlier guards read of attempts that had finished, empty for the first; this
// one adds to it and forgets Work no longer live. Its cost follows the live
// Work, their attempts that ended doesn't hold, the active subscriptions and
// the once-only emissions, not retained history.
func NewRetirementGuardInTx(tx storage.Tx, ended endedAttempts) (*RetirementGuard, error) {
	g := &RetirementGuard{live: map[domain.ID]bool{}, attempts: map[domain.ID]bool{}, once: map[domain.ID]bool{}, ended: ended}
	if err := g.renewInTx(tx); err != nil {
		return nil, err
	}
	for id := range ended {
		if !g.live[id] {
			delete(ended, id)
		}
	}
	return g, nil
}

// renewInTx adds what the live system has come to need since the guard was
// last read, and drops nothing, so it may keep an Event that could now go. It
// doesn't read again the attempts that had ended, whose needs no longer
// change: with hundreds of them, that held the writer for seconds (#1361). A
// start moves the Work's revision, so Work whose attempts had all ended has
// none to read until that moves. An end may not, so an attempt that was still
// going is read again whatever the revision.
func (g *RetirementGuard) renewInTx(tx storage.Tx) error {
	works, err := tx.LiveWorks()
	if err != nil {
		return err
	}
	for _, w := range works {
		g.live[w.ID] = true
		of := g.ended[w.ID]
		if of == nil {
			of = &workAttempts{needs: map[domain.ID]bool{}}
		} else if !of.going && of.read == w.Revision {
			continue
		}
		xs, err := tx.QueryExecutions(storage.ExecutionQuery{WorkID: w.ID, Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: of.through}})
		if err != nil {
			return err
		}
		going := false
		for i, x := range xs {
			if !x.State.Terminal() {
				going = true
				continue // What it was given is read below.
			}
			if err = attemptNeedsInTx(tx, x, of.needs); err != nil {
				return err
			}
			// One that ended waiting is given its wake later, which moves its
			// Work's revision, so it is settled only once another follows it.
			if x.State != domain.ExecutionWaiting || i < len(xs)-1 {
				of.through = x.Attempt
			}
		}
		of.read, of.going, g.ended[w.ID] = w.Revision, going, of
	}
	// An attempt still going can have been given more input, or resumed.
	running, err := tx.LiveExecutions()
	if err != nil {
		return err
	}
	for _, x := range running {
		if err = attemptNeedsInTx(tx, x, g.attempts); err != nil {
			return err
		}
	}
	waits, err := tx.ActiveWaits()
	if err != nil {
		return err
	}
	for _, wait := range waits {
		var meta waitMetadata
		if err = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		g.bound(max(wait.AfterSequence, meta.Scanned))
	}
	subscriptions, err := activeSubscriptionsInTx(tx)
	if err != nil {
		return err
	}
	for _, a := range subscriptions {
		g.bound(a.sub.Checkpoint)
	}
	emitted, err := tx.List(onceNamespace, "")
	if err != nil {
		return err
	}
	for _, row := range emitted {
		g.once[domain.ID(row.Value)] = true
	}
	return nil
}

// attemptNeedsInTx adds to needs the Events attempt x was given.
func attemptNeedsInTx(tx storage.Tx, x domain.Execution, needs map[domain.ID]bool) error {
	need := func(id domain.ID) {
		if id != "" {
			needs[id] = true
		}
	}
	need(x.TriggerID)
	state, err := attemptState(tx, x.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	need(state.WakeEventID)
	for _, id := range state.InputEventIDs {
		need(id)
	}
	return nil
}

// given says whether an attempt of live Work was given the Event.
func (g *RetirementGuard) given(id domain.ID) bool {
	if g.attempts[id] {
		return true
	}
	for work := range g.live {
		if of := g.ended[work]; of != nil && of.needs[id] {
			return true
		}
	}
	return false
}

func (g *RetirementGuard) bound(sequence uint64) {
	if !g.bounded || sequence < g.scanned {
		g.scanned, g.bounded = sequence, true
	}
}

// Blocked is why a must stay in the live log, empty when it may be retired.
func (g *RetirementGuard) Blocked(a domain.AcceptedEvent) string {
	e := a.Event
	switch {
	case a.Retired:
		return RetireBlockedRetired
	case !a.Routed:
		return RetireBlockedUnrouted
	case a.Disposition == DispositionFailed || a.Disposition == DispositionSkipped:
		return RetireBlockedReroutable
	case e.Source == ManualSource || e.Source == extension.ActionSource:
		return RetireBlockedControl
	case e.Source == domain.LineageSource && strings.HasPrefix(e.DeliveryID, "created/"):
		return RetireBlockedCreation
	case g.once[e.ID]:
		return RetireBlockedOnce
	case g.live[e.WorkID] || g.live[a.RoutedWorkID]:
		return RetireBlockedLiveWork
	case g.given(e.ID):
		return RetireBlockedAttempt
	case g.bounded && a.Sequence > g.scanned:
		return RetireBlockedWaitScan
	}
	return ""
}
