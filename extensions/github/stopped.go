package github

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Work that stopped for good (issue #1682). A run that failed leaves its Work
// ready, so the state alone can't tell a run about to be tried again from one
// nothing will try. What follows a failure is the runtime's (Host.Retry).
// When nothing does, the issue gets the help label, as when an agent asks for
// help itself, and one comment for each time: the agent can't leave one when
// what failed is its model. A PR's own Work has no labels, so its PR gets the
// comment alone.

// RetryFunc is what the runtime will do about a Work's latest failed attempt
// (inproc.Host.Retry).
type RetryFunc func(ctx context.Context, work domain.ID) (inproc.RetryStatus, bool, error)

// HoldFunc is what keeps a Work from starting (inproc.Host.Hold).
type HoldFunc func(ctx context.Context, work domain.ID) (inproc.HoldStatus, bool, error)

// StoppedNotice is left when an agent's run failed and nothing will try it
// again, and RetryNotice follows it where a comment does. It never says what
// failed: the repository may be public, and an error can hold a path, a host
// name or a provider's message.
const (
	StoppedNotice = "I stopped before I finished this, and I won't try again by myself. Someone who runs me can see why."
	RetryNotice   = " To have me try again, comment here."
)

// FailureComment is the comment left on an issue or PR when its agent's run
// failed and nothing will try it again: Reasons' for why it failed, else Text,
// else StoppedNotice.
type FailureComment struct {
	Disabled bool   `json:"disabled,omitempty"`
	Text     string `json:"text,omitempty"`
	// Reasons is the comment by the failure's reason code
	// (domain.FailureReason): the host's, such as secret_unavailable, or the
	// executor's own. Those of the comments that say what Work waits for
	// (waitNotice) take their place too, which Text never does: nothing failed.
	Reasons map[string]string `json:"reasons,omitempty"`
}

// maxFailureText bounds FailureComment.Text and each of its Reasons, in
// characters.
const maxFailureText = 3000

func (c FailureComment) check(ce *extension.ConfigError) {
	valid := func(text string) bool {
		return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= maxFailureText
	}
	if c.Text != "" && !valid(c.Text) {
		ce.Add("/failure_comment/text", "invalid_text", "failure_comment.text must be 1-3000 characters")
	}
	if len(c.Reasons) > 100 {
		ce.Add("/failure_comment/reasons", "too_many_reasons", "failure_comment.reasons must list at most 100 reasons")
	}
	for _, reason := range slices.Sorted(maps.Keys(c.Reasons)) {
		at := extension.ConfigPointer("failure_comment", "reasons", reason)
		if !domain.ValidTurnStatus(reason) {
			ce.Add(at, "invalid_reason", "failure_comment.reasons is keyed by reason codes, each a lower-case word such as secret_unavailable")
		}
		if !valid(c.Reasons[reason]) {
			ce.Add(at, "invalid_text", "a failure comment must be 1-3000 characters")
		}
	}
}

// words are the entry's own for a run that failed for reason ("" when it gave
// none), "" for the built-in ones.
func (c FailureComment) words(reason string) string {
	if t, ok := c.Reasons[reason]; ok {
		return t
	}
	return c.Text
}

// failuresKey keys the time from which a failure gets a comment.
const failuresKey = "failures/since"

// commentsSince is the time from which a failure gets a comment: the first
// pass that could leave one. So neither an upgrade to a version that comments
// nor turning the comment back on writes on every issue whose agent stopped
// long ago. ok is false while no comment is left.
func (p *Projector) commentsSince(tx storage.Tx) (since time.Time, ok bool, err error) {
	if p.s.get().Projection.DryRun {
		return time.Time{}, false, nil
	}
	var cur changeCursor
	found, err := p.get(tx, failuresKey, &cur)
	switch {
	case err != nil:
		return time.Time{}, false, err
	case p.s.get().FailureComment.Disabled:
		if found {
			err = tx.Delete(p.ns, failuresKey)
		}
		return time.Time{}, false, err
	case !found:
		cur.Since = p.o.Now().UTC()
		err = p.put(tx, failuresKey, cur)
	}
	return cur.Since, err == nil, err
}

// failure is a Work's latest attempt when it failed without a status of the
// agent's own, which would say how things stand better than this can.
type failure struct {
	execution domain.ID
	reason    string // domain.FailureReason
	// comment is whether to say so, once it is known to have stopped the
	// Work for good, and renews whether a comment gives the Work its retries
	// back.
	comment, renews bool
}

// failureInTx is w's failure, nil when its latest attempt of xs (in order)
// didn't fail or declared a status. since is commentsSince's, with say its ok.
func (p *Projector) failureInTx(tx storage.Tx, w domain.Work, xs []domain.Execution, since time.Time, say bool) (*failure, error) {
	if len(xs) == 0 || w.State != domain.WorkReady && w.State != domain.WorkFailed {
		return nil, nil
	}
	x := xs[len(xs)-1]
	d, _ := declaration(&x)
	if x.State != domain.ExecutionFailed || d.Status != "" {
		return nil, nil
	}
	f := &failure{execution: x.ID, reason: domain.FailureReason(x.Outcome)}
	at := x.UpdatedAt
	if x.FinishedAt != nil {
		at = *x.FinishedAt
	}
	if !say || at.Before(since) || strings.TrimSpace(d.Comment) != "" {
		return f, nil
	}
	// One already recorded is posted, or finished from its record.
	recorded, err := p.get(tx, "intent/"+digest(stoppedID(x.ID))[:40], &intentRecord{})
	if err != nil || recorded {
		return f, err
	}
	f.comment = true
	f.renews, err = p.commentRenewsInTx(tx, w)
	return f, err
}

// commentRenewsInTx reports whether a comment on w's issue or PR, by someone
// admit.authors admits, gives w its retries back once they are spent: what the
// first of its scope's `github` routes to take one decides.
func (p *Projector) commentRenewsInTx(tx storage.Tx, w domain.Work) (bool, error) {
	if w.State.Terminal() {
		return false, nil
	}
	scope, err := tx.Scope(w.ScopeID)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if scope.Routes, err = scopeRoutesInTx(tx, w.ScopeID); err != nil {
		return false, err
	}
	data, err := json.Marshal(CommentPayload{Kind: KindIssue, Body: "try again", Standing: StandingAuthor})
	if err != nil {
		return false, err
	}
	for _, k := range w.CorrelationKeys {
		if k.Source != p.s.get().Namespace {
			continue
		}
		e := domain.Event{Type: TypeCommentHuman, Source: k.Source, CorrelationKey: &k, Data: domain.Payload{Schema: SchemaComment, Data: data}}
		for _, r := range scope.Routes {
			if r.Handler != Type {
				continue
			}
			d, err := Route{}.match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: e}, Scope: scope, Work: &w, Route: r})
			if err == nil && d.Match {
				return d.Renew && d.Deliver != extension.DeliverNone, nil
			}
		}
		return false, nil
	}
	return false, nil
}

func stoppedID(execution domain.ID) string { return "stopped/" + string(execution) }

// stopped asks the host whether execution, w's failed attempt, is how w ended
// for good: nothing is due to try it again. spent says its retries are what
// ran out, which a comment can renew.
func (p *Projector) stopped(ctx context.Context, w domain.Work, execution domain.ID) (stopped, spent bool, err error) {
	if w.State == domain.WorkFailed {
		return true, false, nil
	}
	if w.State != domain.WorkReady || p.o.Retry == nil {
		return false, false, nil
	}
	r, ok, err := p.o.Retry(ctx, w.ID)
	if err != nil {
		return false, false, unsupported(err)
	}
	// Not blocked, or another attempt's: the next attempt is starting.
	return ok && r.Execution == execution && r.Blocked && r.EligibleAt.IsZero(), r.Exhausted, nil
}

// held reports whether something holds w.
func (p *Projector) held(ctx context.Context, w domain.Work) (bool, error) {
	if p.o.Hold == nil {
		return false, nil
	}
	_, held, err := p.o.Hold(ctx, w.ID)
	return held, unsupported(err)
}

// unsupported drops the error of a host too old to be asked, which has
// nothing to say rather than a fault to report.
func unsupported(err error) error {
	if protocol.ErrorCode(err) == protocol.CodeUnsupported {
		return nil
	}
	return err
}

// settleFailures marks each of items whose failed run stopped its Work for
// good, and adds the comment that says so. One the host holds, or can't be
// asked about now, is left as its issue shows it.
func (p *Projector) settleFailures(ctx context.Context, items []projected, res *ProjectionResult, unsettled map[domain.ID]bool) {
	for i := range items {
		item := &items[i]
		f := item.failure
		if f == nil {
			continue
		}
		stopped, spent, err := p.stopped(ctx, item.work, f.execution)
		held := false
		if err == nil && stopped {
			held, err = p.held(ctx, item.work)
		}
		if err != nil {
			res.Codes = append(res.Codes, "retry:"+errorCode(err))
			unsettled[item.work.ID] = true
		}
		item.leave = err != nil || held
		if item.stopped = stopped && !item.leave; !item.stopped || !f.comment {
			continue
		}
		body := p.s.get().FailureComment.words(f.reason)
		if body == "" {
			body = StoppedNotice
			if spent && f.renews {
				body += RetryNotice
			}
		}
		item.intents = append(item.intents, Intent{ID: stoppedID(f.execution), Work: item.work.ID, Number: item.number, Body: body, Durable: true, Derived: true, Stopped: f.execution})
	}
}

// waitingPrefix starts the IDs of the comments that say what Work waits for.
const waitingPrefix = "waiting/"

// WaitingNotice follows what a comment says the agent waits for.
const WaitingNotice = " I'll carry on by myself once it is."

// mayWait reports whether a secret may be what keeps w, whose attempts are xs
// (in order), from starting: a launch without one gives its claim back, which
// leaves the attempt cancelled, or parked as it was (runtime.ErrSecretHeld). It
// keeps a pass from asking the host about all the Work that is only idle.
func mayWait(w domain.Work, xs []domain.Execution) bool {
	if w.State != domain.WorkReady || len(xs) == 0 {
		return false
	}
	last := xs[len(xs)-1].State
	return last == domain.ExecutionCancelled || last == domain.ExecutionParked
}

// maxUnheld bounds the Work remembered between passes.
const maxUnheld = 4096

// mayBeOver reports whether the budget of the person who asked for w (#1933) may
// be what keeps it from starting, as it can before its first attempt and after
// any. A hold changes the Work, so the host is asked once for each revision that
// has none.
func (p *Projector) mayBeOver(w domain.Work) bool {
	was, asked := p.unheld[w.ID]
	return p.o.Hold != nil && w.State == domain.WorkReady && w.RequestedBy != "" && !(asked && was == w.Revision)
}

// handedOn is the item for w, which has no issue or PR of its own here, on the one
// whose Work handed it on: the person who asked for it asked there, so that is
// where they are told their budget holds it. ok is false when there is nothing to
// ask about, or nowhere to say it.
func (p *Projector) handedOn(tx storage.Tx, w domain.Work) (item projected, ok bool, err error) {
	if w.ParentID == "" || !p.mayBeOver(w) {
		return projected{}, false, nil
	}
	number := 0
	_, ok, err = storage.Ancestor(tx, w, func(a domain.Work) bool {
		if n, own := ownPull(a, p.s.get().Namespace); own {
			number = n
		}
		for _, k := range a.CorrelationKeys {
			if n, _, issue := ParseIssueKey(k.ExternalID); issue && k.Source == p.s.get().Namespace && number == 0 {
				number = n
			}
		}
		return number != 0
	})
	if err == nil && !ok {
		p.notHeld(w)
	}
	return projected{work: w, number: number, pull: true, mayWait: true}, ok, err
}

// notHeld remembers that nobody is to be told of a hold on w as it is, so that
// nothing is asked about it again until it changes.
func (p *Projector) notHeld(w domain.Work) {
	if len(p.unheld) >= maxUnheld || p.unheld == nil {
		p.unheld = map[domain.ID]domain.Revision{}
	}
	p.unheld[w.ID] = w.Revision
}

// waitNotice is what a comment says of h, which holds w, and what the comment is
// about, "" for a hold nobody is told of. Work held again for the same thing
// says nothing more.
//
// A missing secret (issue #1823) is told where a run that failed on it would
// have been. The notice names the secret, as the config does: that is what has to
// be stored, and a name the config chose holds no value or address.
//
// The person whose own budget is used up (issue #1933) is told so, once for each
// limit and time it is used up. How much the limit is isn't said: the repository
// may be public.
//
// Reasons gives the entry's own words for either, by the code a run that failed
// for it would have.
func (c FailureComment) waitNotice(h inproc.HoldStatus, w domain.Work) (about, body string) {
	code := ""
	switch {
	case h.Kind == inproc.HoldSecret:
		code, about, body = domain.FailureSecret, digest(h.Reason)[:16], h.Reason+WaitingNotice
	case h.Kind == inproc.HoldBudget && h.ReasonCode == extension.ReasonPersonBudget:
		code, about, body = h.ReasonCode, digest(h.ReasonCode, h.Detail, h.ResetsAt.UTC().Format(time.RFC3339))[:16], OthersLimitNotice
		if login, ok := strings.CutPrefix(w.RequestedBy, Type+":"); ok {
			body = "@" + login + ", " + LimitNotice
		}
	}
	if own, ok := c.Reasons[code]; ok {
		body = own
	}
	return about, body
}

// LimitNotice follows a mention of the person whose own budget holds the Work
// they asked for, and OthersLimitNotice says it of somebody GitHub doesn't know,
// such as an operator who claimed the issue by hand.
const (
	LimitNotice       = "you've reached your own limit on what I can use for you, so I've put this on hold. Someone who runs me can let it go on, or raise your limit."
	OthersLimitNotice = "Whoever asked me for this has reached their own limit on what I can use for them, so I've put it on hold. Someone who runs me can let it go on, or raise the limit."
)

// settleWaits adds, to each of items that waits for something its people are
// told of (waitNotice), the comment that says so.
func (p *Projector) settleWaits(ctx context.Context, items []projected, read pass, res *ProjectionResult, unsettled map[domain.ID]bool) {
	if p.o.Hold == nil || !read.comments {
		return
	}
	for i := range items {
		item := &items[i]
		if !item.mayWait {
			continue
		}
		h, held, err := p.o.Hold(ctx, item.work.ID)
		if err = unsupported(err); err != nil {
			res.Codes = append(res.Codes, "hold:"+errorCode(err))
			unsettled[item.work.ID] = true
			continue
		}
		about, body := "", ""
		if held {
			about, body = p.s.get().FailureComment.waitNotice(h, item.work)
		}
		if body == "" || h.At.Before(read.commented) {
			p.notHeld(item.work)
			continue
		}
		item.intents = append(item.intents, Intent{ID: waitingPrefix + string(item.work.ID) + "/" + about, Work: item.work.ID, Number: item.number, Body: body, Durable: true, Derived: true, Waiting: true})
	}
}

// overtaken reports whether in says that Work stopped which has started again
// since, or waits for what it no longer does, so that saying so now would be
// wrong.
func (p *Projector) overtaken(ctx context.Context, in Intent) (bool, error) {
	waiting := in.Waiting && p.o.Hold != nil
	if !waiting && in.Stopped == "" {
		return false, nil
	}
	var w domain.Work
	if err := p.transact(ctx, func(tx storage.Tx) error {
		var err error
		w, err = tx.Work(in.Work)
		return err
	}); err != nil {
		return false, err
	}
	if waiting {
		h, held, err := p.o.Hold(ctx, in.Work)
		_, body := p.s.get().FailureComment.waitNotice(h, w)
		return !held || body != in.Body, err
	}
	stopped, _, err := p.stopped(ctx, w, in.Stopped)
	return !stopped, err
}
