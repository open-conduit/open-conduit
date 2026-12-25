package extproc

import (
	"slices"
	"time"
)

// restartsKept bounds the restarts Health gives the times of. A process that
// exits as soon as it starts comes back about 120 times an hour (MaxBackoff),
// so it holds more than an hour of them.
const restartsKept = 200

// Health is how a process has fared since the host first started it: whether
// it runs now, when it was restarted, and, while it doesn't run, since when
// and why.
type Health struct {
	// Running is whether it has a process that takes calls now.
	Running bool
	// Restarts counts the times it was started again after it exited, and
	// Restarted is when each of the latest of them was, oldest first.
	Restarts  int
	Restarted []time.Time
	// Stopped is when it exited, if it hasn't come back; zero otherwise.
	Stopped time.Time
	// Tries counts the starts that have failed since it exited, Err is why
	// the last one did, and Next is when it is tried again: in the past
	// while a try is under way, and zero once it was refused, which ends the
	// tries (ErrRefused).
	Tries int
	Err   error
	Next  time.Time
}

// outage is a process that exited and hasn't come back.
type outage struct {
	since, next time.Time
	tries       int
	err         error
}

// Health reports how the process has fared.
func (p *Process) Health() Health {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := Health{Running: p.conn != nil && p.fatal == nil && !p.closed, Restarts: p.restart, Restarted: slices.Clone(p.restarted),
		Stopped: p.out.since, Tries: p.out.tries, Err: p.out.err, Next: p.out.next}
	if p.fatal != nil {
		h.Err, h.Next = p.fatal, time.Time{}
	}
	return h
}

// cameBack records that the process was started again. p.mu is held.
func (p *Process) cameBack() {
	p.restart++
	if len(p.restarted) == restartsKept {
		p.restarted = slices.Delete(p.restarted, 0, 1)
	}
	p.restarted = append(p.restarted, p.o.Now())
	p.out = outage{}
}

// retryAt records when the exited process is started again.
func (p *Process) retryAt(at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.out.next = at
}

// failedAgain records that starting the exited process failed.
func (p *Process) failedAgain(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.out.tries++
	p.out.err = err
}
