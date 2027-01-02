package slack

import (
	"context"
	"errors"
	"slices"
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
	stands, _, err := p.follows(ctx, f)
	return stands, err
}

// follows is what follows the failure: that it stands (stands), or when the
// retry it waits for is due, zero when it waits for none.
func (p *Projector) follows(ctx context.Context, f *failedRun) (stands bool, retry time.Time, err error) {
	if f == nil {
		return false, time.Time{}, nil
	}
	if f.work.State == domain.WorkFailed {
		return true, time.Time{}, nil
	}
	if p.o.Retry == nil {
		return false, time.Time{}, nil
	}
	r, ok, err := p.o.Retry(ctx, f.work.ID)
	if err != nil {
		return false, time.Time{}, err
	}
	// Not blocked, or another attempt's: the next attempt is starting.
	if !ok || r.Execution != f.x.ID || !r.Blocked {
		return false, time.Time{}, nil
	}
	if r.EligibleAt.IsZero() || r.EligibleAt.Sub(p.o.Now()) > retrySoon {
		return true, time.Time{}, nil
	}
	return false, r.EligibleAt, nil
}

// failureIntent is the intent ID of the reply for a person's message whose
// run failed: one per message, however many attempts fail.
func failureIntent(work, message domain.ID) string {
	return "failure/" + string(work) + "/" + string(message)
}

// failureCursor is how far a failed Work's Events have been read for the
// latest person's message in its thread, so a pass reads only those since.
type failureCursor struct {
	// Message is that message's Event, "" while nobody has written.
	Message domain.ID `json:"message,omitempty"`
	Seq     uint64    `json:"seq"`
	// Thread is the thread it was read for: a run that failed for another
	// of the Work's threads is read for from the start.
	Thread string `json:"thread,omitempty"`
}

// failedMessage is the latest person's message in thread, for w, whose latest
// attempt x failed. Failed Work stays ready and is looked at every pass, so
// the message is kept and only later Events are read again. With no message
// yet, reading resumes from what x started on: the router takes a Work's
// input in order, so none before it is still to come.
func (p *Projector) failedMessage(tx storage.Tx, w domain.Work, x domain.Execution, channel, thread string) (domain.ID, error) {
	key := "failed/" + digest(string(w.ID))[:40]
	var cur failureCursor
	if _, err := p.get(tx, key, &cur); err != nil {
		return "", err
	}
	read := cur
	if cur.Thread != ThreadKey(channel, thread) {
		cur = failureCursor{Thread: ThreadKey(channel, thread)}
	}
	next := cur
	found, err := p.messagesSince(tx, w, channel, thread, cur.Seq)
	if err != nil {
		return "", err
	}
	if len(found) > 0 {
		latest := found[len(found)-1]
		next.Message, next.Seq = latest.event, latest.seq
	} else if cur.Message == "" && x.TriggerID != "" {
		trigger, err := tx.Event(x.TriggerID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return "", err
		}
		next.Seq = max(cur.Seq, trigger.Sequence)
	}
	if next == read {
		return next.Message, nil
	}
	return next.Message, p.put(tx, key, next)
}

// failureIntents derives the reply for each of works whose latest run
// failed, for the latest person's message in its thread. A message already
// answered for is not looked at again; one whose post is unfinished is
// finished from its record (Durable), so a later failure for another reason
// doesn't change it. A run that declared a reply of its own spoke for
// itself. Work held for something it waits out is told the same way
// (holdIntents), and Work held for its person's own budget whether or not
// failure_replies is on: whoever set the budget chose that.
func (p *Projector) failureIntents(ctx context.Context, works []domain.Work) ([]Intent, error) {
	// Read once: an apply in the middle of the pass may turn the replies off,
	// which leaves no text for one that was to be posted.
	set := p.Settings()
	if set.Projection.DryRun {
		return nil, nil
	}
	if !set.FailureReplies {
		return p.holdIntents(ctx, set, works)
	}
	type told struct {
		run *failedRun
		in  Intent
	}
	var found []told
	err := p.transact(ctx, func(tx storage.Tx) error {
		found = nil
		for _, w := range works {
			if _, _, ok := p.Thread(w); !ok || string(w.ScopeID) != set.Scope || w.State != domain.WorkReady && w.State != domain.WorkFailed {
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
			channel, thread, _, err := p.threadFor(tx, w, f.x)
			if err != nil {
				return err
			}
			message, err := p.failedMessage(tx, w, f.x, channel, thread)
			if err != nil {
				return err
			}
			if message == "" {
				continue // nobody wrote: the run was another Work's or a timer's
			}
			id := failureIntent(w.ID, message)
			if done, err := p.get(tx, intentKey(id), &intentRecord{}); err != nil {
				return err
			} else if done {
				continue
			}
			found = append(found, told{f, Intent{ID: id, Work: w.ID, Execution: f.x.ID, Channel: channel, Thread: thread,
				Text: set.failureText(domain.FailureReason(f.x.Outcome), time.Time{}), Durable: true, Binding: f.x.ExecutorBinding}})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out, err := p.holdIntents(ctx, set, works)
	if err != nil {
		return nil, err
	}
	for _, t := range found {
		if slices.ContainsFunc(out, func(in Intent) bool { return in.ID == t.in.ID }) {
			continue
		}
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
