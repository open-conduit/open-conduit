package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Adopting a running attempt takes two steps. The host looks up what the
// executor is handed (the toolbelt's token and endpoint, secrets, resources,
// the sandbox, the container), then the executor finds the process. Only the
// executor's answer says anything about the process, so a lookup that fails
// ends nothing, and neither does an executor that couldn't tell
// (extension.ErrAdoptionUnavailable): the attempt stays running with what was
// missing recorded (PendingAdoption), and recovery claims it again. The turn's
// deadline still stands, which ends one that can never be decided.
//
// A run already adopted comes back to this when its extension's process
// restarts and can't tell either (Await).

// PendingAdoption is why a running attempt isn't adopted yet.
type PendingAdoption struct {
	// Missing is what couldn't be looked up, or what the executor couldn't ask,
	// at the latest try, as the reason a launch without it fails for
	// (domain.FailureSecret, say).
	Missing string
	// Since is when the first try failed, and Tries how many have.
	Since time.Time
	Tries int
}

// ErrAdoptionPending is a recovery that couldn't look up what adopting the
// run takes, or whose executor couldn't tell, or a handle that lost its run
// and couldn't tell. The attempt is still running, under the lease it had.
var ErrAdoptionPending = errors.New("the run can't be adopted yet")

// AdoptionPendingError is ErrAdoptionPending with what was missing. The host
// keeps the lease for RetryAfter, so the run's toolbelt answers it if it can,
// then releases it for recovery to claim again. A lease nobody keeps lapses,
// to the same end.
type AdoptionPendingError struct {
	Missing    string
	RetryAfter time.Duration
	Err        error
}

func (e *AdoptionPendingError) Error() string {
	return ErrAdoptionPending.Error() + ": " + e.Missing
}
func (e *AdoptionPendingError) Is(target error) bool { return target == ErrAdoptionPending }
func (e *AdoptionPendingError) Unwrap() error        { return e.Err }

// adoptionDelay is how long after the n-th failed try the next one comes: a
// twelfth of a lease (five seconds of a minute's), doubled each time, and at
// most a whole one, which is what a lost lease waits at worst.
func adoptionDelay(n int, lease time.Duration) time.Duration {
	d := lease / 12
	for i := 1; i < n && d < lease; i++ {
		d *= 2
	}
	return min(d, lease)
}

// undecided is what an adoption is short of when the executor couldn't tell
// whether the run can be adopted: the container or sandbox the run was launched
// in, when that couldn't answer the executor, or else the executor itself. The
// host heard the answer, so it doesn't go by what the executor's error says.
func undecided(c extension.ExecutionContext) string {
	if b, ok := c.Container.(heardContainer); ok && b.unsure.Load() {
		return domain.FailureContainer
	}
	if b, ok := c.Sandbox.(heardSandbox); ok && b.unsure.Load() {
		return domain.FailureSandbox
	}
	return domain.FailureExecutor
}

// heardContainer and heardSandbox are an attempt's brokers, and remember
// whether the last answer about its run left it undecided. A refusal after one
// that did settles nothing: the executor goes by the first
// (extension.AdoptionError).
type heardContainer struct {
	extension.ContainerBroker
	unsure *atomic.Bool
}

type heardSandbox struct {
	extension.SandboxBroker
	unsure *atomic.Bool
}

func (b heardContainer) Adopt(ctx context.Context, alive bool) (extension.ContainerExit, error) {
	exit, err := b.ContainerBroker.Adopt(ctx, alive)
	heard(b.unsure, err)
	return exit, err
}

func (b heardContainer) Reattach(ctx context.Context, run string) (extension.SandboxPlan, error) {
	plan, err := b.ContainerBroker.Reattach(ctx, run)
	heard(b.unsure, err)
	return plan, err
}

func (b heardSandbox) Adopt(ctx context.Context, parent int) error {
	err := b.SandboxBroker.Adopt(ctx, parent)
	heard(b.unsure, err)
	return err
}

func heard(unsure *atomic.Bool, err error) {
	if err == nil {
		unsure.Store(false)
	} else if extension.AdoptionUnavailable(err) {
		unsure.Store(true)
	}
}

// deferAdoption records that adopting the run of the attempt ref holds is
// short of missing, and leaves the attempt running. A holder that has lost its
// lease, or whose host is stopping, records nothing.
func (s *Scheduler) deferAdoption(ctx context.Context, ref domain.LeaseRef, missing string, cause error) error {
	tries := 1
	err := s.transact(ctx, &ref, func(tx storage.Tx) error {
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil {
			return err
		}
		p := PendingAdoption{Missing: missing, Since: s.now(), Tries: 1}
		if state.Adoption != nil {
			p.Since, p.Tries = state.Adoption.Since, state.Adoption.Tries+1
		}
		state.Adoption, tries = &p, p.Tries
		return putAttemptState(tx, state)
	})
	pending := &AdoptionPendingError{Missing: missing, RetryAfter: adoptionDelay(tries, s.options.LeaseDuration), Err: cause}
	if err != nil {
		return errors.Join(pending, err)
	}
	return pending
}
