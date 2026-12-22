package slack

import (
	"context"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// Failed runs (issue #1110). A run that failed leaves its Work ready, so
// the state alone can't tell a run about to start from one that failed and
// waits minutes for its retry, or for a person. What follows a failure is
// the runtime's (Host.Retry). With failure_replies on, the person whose
// message the run was for is told in the thread, once, in the operator's
// words: the agent can't say so itself when what failed is its model. The
// progress message shows such a run as failed, whatever that setting says.

// RetryFunc is what the runtime will do about a Work's latest failed
// attempt (inproc.Host.Retry).
type RetryFunc func(ctx context.Context, work domain.ID) (inproc.RetryStatus, bool, error)

const (
	// retrySoon is how near a retry must be for a failure to go unsaid.
	retrySoon = time.Minute
	// failureWindow is how old a failure may be and still be told, so
	// turning the setting on doesn't post into every thread that ever
	// failed.
	failureWindow = 24 * time.Hour
)

// failedRun is a Work's latest attempt when it failed.
type failedRun struct {
	work domain.Work
	x    domain.Execution
}

// at is when the attempt failed.
func (f failedRun) at() time.Time {
	if f.x.FinishedAt != nil {
		return *f.x.FinishedAt
	}
	return f.x.UpdatedAt
}

// latestFailed is w's latest attempt of xs, if it failed.
func latestFailed(w domain.Work, xs []domain.Execution) *failedRun {
	var last *domain.Execution
	for i := range xs {
		if last == nil || xs[i].Attempt >= last.Attempt {
			last = &xs[i]
		}
	}
	if last == nil || last.State != domain.ExecutionFailed || w.State != domain.WorkReady && w.State != domain.WorkFailed {
		return nil
	}
	return &failedRun{work: w, x: *last}
}

// stands reports whether the failure is how the run ended for now: nothing
// is due to try it again, or not within retrySoon.
func (p *Projector) stands(ctx context.Context, f *failedRun) (bool, error) {
	if f == nil {
		return false, nil
	}
	if f.work.State == domain.WorkFailed {
		return true, nil
	}
	if p.o.Retry == nil {
		return false, nil
	}
	r, ok, err := p.o.Retry(ctx, f.work.ID)
	if err != nil {
		return false, err
	}
	// Not blocked, or another attempt's: the next attempt is starting.
	if !ok || r.Execution != f.x.ID || !r.Blocked {
		return false, nil
	}
	return r.EligibleAt.IsZero() || r.EligibleAt.Sub(p.o.Now()) > retrySoon, nil
}

// failureIntent is the intent ID of the reply for a person's message whose
// run failed: one per message, however many attempts fail.
func failureIntent(work, message domain.ID) string {
	return "failure/" + string(work) + "/" + string(message)
}

// failureIntents derives the reply for each of works whose latest run
// failed, for the latest person's message in its thread. A message already
// answered for is not looked at again; one whose post is unfinished is
// finished from its record (Durable), so a later failure for another reason
// doesn't change it. A run that declared a reply of its own spoke for
// itself.
func (p *Projector) failureIntents(ctx context.Context, works []domain.Work) ([]Intent, error) {
	if !p.o.Settings.FailureReplies || p.o.Settings.Projection.DryRun {
		return nil, nil
	}
	type told struct {
		run *failedRun
		in  Intent
	}
	var found []told
	err := p.transact(ctx, func(tx storage.Tx) error {
		found = nil
		for _, w := range works {
			channel, thread, ok := p.Thread(w)
			if !ok || string(w.ScopeID) != p.o.Settings.Scope || w.State != domain.WorkReady && w.State != domain.WorkFailed {
				continue
			}
			xs, err := tx.ListExecutions(w.ID)
			if err != nil {
				return err
			}
			f := latestFailed(w, xs)
			if f == nil || p.o.Now().Sub(f.at()) > failureWindow {
				continue
			}
			if _, spoke := replyDeclaration(f.x); spoke {
				continue
			}
			message, err := p.latestRun(tx, w, channel, thread, 0)
			if err != nil {
				return err
			}
			if message == nil {
				continue // nobody wrote: the run was another Work's or a timer's
			}
			id := failureIntent(w.ID, message.Event.ID)
			if done, err := p.get(tx, intentKey(id), &intentRecord{}); err != nil {
				return err
			} else if done {
				continue
			}
			found = append(found, told{f, Intent{ID: id, Work: w.ID, Execution: f.x.ID, Channel: channel, Thread: thread,
				Text: p.o.Settings.FailureReply(domain.FailureReason(f.x.Outcome)), Durable: true, Binding: f.x.ExecutorBinding}})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []Intent
	for _, t := range found {
		stands, err := p.stands(ctx, t.run)
		if err != nil {
			p.hostRefused("retry", err)
			continue
		}
		if stands {
			out = append(out, t.in)
		}
	}
	return out, nil
}
