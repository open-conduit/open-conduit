package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// A run whose toolbelt stops answering can't push, comment or declare what it
// did, so it hands its turn back unfinished: it needs help, or a merge wasn't
// made (#1191). Nothing in such a handoff says that the host was at fault.
// The host knows: it saw the run's last call go unanswered, or refused it an
// authority the run should still have had. CutOffs keeps that, per execution,
// until a later call is answered or the turn ends, and Complete then has a
// turn handed back tried again instead of passing it on to a person.
//
// It is kept in memory, since the state's writer may be what isn't answering.
// A daemon that restarts forgets it, and the result stands as before.
type CutOffs struct {
	mu sync.Mutex
	at map[domain.ID]cutOff
}

type cutOff struct {
	operation string
	at        time.Time
}

const (
	// unansweredAfter is how long a call had to go without an answer, when
	// its caller gives up on it, to be the host's failure rather than the
	// caller's change of mind. The os client waits a minute.
	unansweredAfter = 45 * time.Second
	// cutOffKept is how long one is kept for a run whose turn never ends
	// here (its Work cancelled, say).
	cutOffKept = 24 * time.Hour
	// cutOffDelay is how long after the turn ends it is tried again: long
	// enough for a stall to pass, short enough that nobody need notice.
	cutOffDelay = 30 * time.Second
)

// answered notes how a call of execution's ended: err is its answer, began
// when it was made, and ctx its caller's.
func (c *CutOffs) answered(ctx context.Context, execution domain.ID, operation string, began, now time.Time, err error) {
	if c == nil || execution == "" {
		return
	}
	cut := false
	switch {
	case ctx.Err() != nil:
		// Whatever the answer was, nobody was left to hear it.
		if now.Sub(began) < unansweredAfter {
			return
		}
		cut = true
	case errors.Is(err, storage.ErrTransient), errors.Is(err, extension.ErrAuthorityRecovering):
		cut = true
	case errors.Is(err, extension.ErrUnauthorized):
		// The token ran out with its turn's time, and the turn goes on: the
		// deadline hasn't been applied yet.
		cut = refusalReason(err) == RefusalTokenEnded
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !cut {
		delete(c.at, execution)
		return
	}
	if c.at == nil {
		c.at = map[domain.ID]cutOff{}
	}
	for id, old := range c.at {
		if now.Sub(old.at) > cutOffKept {
			delete(c.at, id)
		}
	}
	c.at[execution] = cutOff{operation, now}
}

// of is the call of execution's that was cut off last, if none was answered
// since.
func (c *CutOffs) of(execution domain.ID) (cutOff, bool) {
	if c == nil {
		return cutOff{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cut, ok := c.at[execution]
	return cut, ok
}

func (c *CutOffs) forget(execution domain.ID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.at, execution)
}

// retryCutOff fails a turn handed back after the host stopped answering it, so
// that the retry policy runs it again, and reports whether it did. Only a
// handoff is: a turn that completed did its work, whatever became of its last
// call, and running it again would repeat it. One that failed by itself is
// the policy's already, and one that declared how it ended was answered. With no retry left the result stands: a person hears
// what the agent managed to say, which a failure would hide.
func (s *Scheduler) retryCutOff(ctx context.Context, ref domain.LeaseRef, result extension.Result) (bool, error) {
	if s.options.Toolbelt == nil || result.Outcome.Kind != domain.OutcomeHandoff {
		return false, nil
	}
	cut, ok := s.options.Toolbelt.options.CutOffs.of(ref.ExecutionID)
	if !ok {
		return false, nil
	}
	retry := false
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		retry = false
		if declared, err := declarationInTx(tx, ref); err != nil || declared != nil {
			return err
		}
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		state, err := attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		policy := s.options.Retry
		if state.Retry.MaxAttempts != 0 {
			policy = state.Retry
		}
		if policy, err = normalizeRetryPolicy(policy); err != nil {
			return err
		}
		old, err := retryState(tx, x.WorkID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		retry = old.FailureCount+1 < policy.MaxAttempts
		return nil
	}); err != nil || !retry {
		return false, err
	}
	result.Outcome = domain.FailedOutcome(domain.FailureToolbelt, "Open Conduit stopped answering this run (its last call, "+cut.operation+", had no answer), so the turn is tried again.")
	at := s.now().Add(cutOffDelay)
	return true, s.fail(ctx, ref, result, byHost, true, resultHint{RetryHint{ResetAt: &at}})
}
