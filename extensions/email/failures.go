package email

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/yuin/goldmark/util"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Runs that failed, and Work that is held (issue #1876). Nothing in a mailbox
// shows a person that their message arrived, so one whose run failed would hear
// nothing at all: the agent can't say so itself when what failed is its model.
// With failure_replies on, the entry tells them, once for each message, in the
// operator's words. What follows a failure, and what holds Work, is the
// runtime's to say (Host.Retry, Host.Hold).
//
// Work held for the budget of the person who began it (issue #1933) is told
// whether or not failure_replies is on: whoever set the budget chose that. Work
// their conversation handed on is told in the conversation's thread.
//
// It is an answer like any other: only a person's message that was heard gets
// one, so its sender was checked and no system wrote it, and it says that it is
// automatic. It goes to that sender alone. The others on the message didn't
// ask for anything.

const (
	// retrySoon is how near the next try must be for a failure to go unsaid.
	retrySoon = time.Minute
	// failureWindow is how old a failure may be and still be told, so turning
	// the setting on doesn't write to everybody whose message ever failed.
	failureWindow = day
	// maxCauses bounds how far back ledTo looks.
	maxCauses = 64
)

// tellFailures looks at the entries' Work again when Work changes or a person
// writes, which are all that can give it somebody new to tell. A message queued
// for Work that is held already doesn't change the Work.
func (x *Extension) tellFailures(ctx context.Context) (inproc.TaskPlan, error) {
	on := func(e *entry) bool { return !x.dry(e.settings()) }
	if !slices.ContainsFunc(x.list(), on) {
		return inproc.TaskPlan{Idle: true}, nil // until the config changes
	}
	failed := make(chan error, len(x.list()))
	x.each(ctx, func(ctx context.Context, e *entry) {
		if on(e) {
			failed <- e.tellFailures(ctx)
		}
	})
	close(failed)
	var err error
	for one := range failed {
		err = errors.Join(err, one)
	}
	return inproc.TaskPlan{Families: []string{TypeMessageHuman}, Work: true}, err
}

// handedOn is Work a conversation of the entry's handed on, with that
// conversation.
type handedOn struct{ work, from domain.Work }

// tellFailures queues what is to be told of each of the entry's Work.
func (e *entry) tellFailures(ctx context.Context) error {
	var works []domain.Work
	var handed []handedOn
	oldest := e.x.now().Add(-failureWindow)
	if err := e.view(ctx, func(tx storage.Tx) error {
		works, handed = nil, nil
		all, err := tx.QueryWorks(storage.WorkQuery{ScopeID: e.scope, States: []domain.WorkState{domain.WorkReady}, UpdatedSince: oldest})
		if err != nil {
			return err
		}
		for _, w := range all {
			if w.ParentID == "" || w.RequestedBy == "" || threadIn(w, e.namespace) != "" {
				continue
			}
			from, ok, err := storage.Ancestor(tx, w, func(a domain.Work) bool { return threadIn(a, e.namespace) != "" })
			if err != nil {
				return err
			}
			if ok {
				handed = append(handed, handedOn{w, from})
			}
		}
		ours := storage.WorkQuery{ScopeID: e.scope, KeyPrefix: domain.CorrelationKey{Source: e.namespace, ExternalID: ThreadKey("")}}
		ready, failed := ours, ours
		ready.States = []domain.WorkState{domain.WorkReady}
		failed.States, failed.UpdatedSince = []domain.WorkState{domain.WorkFailed}, oldest
		for _, q := range []storage.WorkQuery{ready, failed} {
			found, err := tx.QueryWorks(q)
			if err != nil {
				return err
			}
			for _, w := range found {
				// Work whose retries are spent stays ready for good. Only a
				// change to it, or a message, makes it news again.
				t, _, err := get[thread](tx, e.book.ns, "thread/"+threadIn(w, e.namespace))
				if err != nil {
					return err
				}
				if !w.UpdatedAt.Before(oldest) || !t.LastAt.Before(oldest) {
					works = append(works, w)
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	var failed error
	for _, w := range works {
		held, err := e.tellHeld(ctx, w)
		if err == nil && !held && e.settings().FailureReplies {
			err = e.tellFailed(ctx, w)
		}
		failed = errors.Join(failed, unsupported(err))
	}
	for _, h := range handed {
		failed = errors.Join(failed, unsupported(e.tellHandedOn(ctx, h)))
	}
	return failed
}

// tellHandedOn tells the person whose own budget holds h.work that it does, in
// answer to the last message they wrote in the conversation it came from.
func (e *entry) tellHandedOn(ctx context.Context, h handedOn) error {
	hold, held, err := e.x.h.Hold(ctx, h.work.ID)
	if err != nil || !held || !overBudget(hold) || e.x.now().Sub(hold.At) > failureWindow {
		return err
	}
	var theirs []record
	if err := e.view(ctx, func(tx storage.Tx) error {
		theirs = nil
		t, _, err := get[thread](tx, e.book.ns, "thread/"+threadIn(h.from, e.namespace))
		if err != nil {
			return err
		}
		return e.back(tx, t, func(r record, _ domain.ID) (bool, error) {
			if r.Kind == TypeMessageHuman && domain.SamePerson(r.From.person(), h.work.RequestedBy) {
				theirs = append(theirs, r)
			}
			return len(theirs) == 0, nil
		})
	}); err != nil {
		return err
	}
	return e.tell(ctx, h.from, theirs, e.settings().limitText(hold, true))
}

// overBudget reports whether h is a hold for the budget of the person who asked
// for the Work.
func overBudget(h inproc.HoldStatus) bool {
	return h.Kind == inproc.HoldBudget && h.ReasonCode == extension.ReasonPersonBudget
}

// threadIn is the thread of a source's that Work was made for, "" for none.
func threadIn(w domain.Work, namespace string) string {
	for _, k := range w.CorrelationKeys {
		if id, ok := ParseOwnedKey(k.ExternalID); ok && k.Source == namespace {
			return id
		}
	}
	return ""
}

// unsupported drops the error of a host too old to be asked, which has nothing
// to say rather than a fault to report.
func unsupported(err error) error {
	if protocol.ErrorCode(err) == protocol.CodeUnsupported {
		return nil
	}
	return err
}

// tellHeld tells those whose messages wait on a hold of w's, and reports
// whether there are any.
func (e *entry) tellHeld(ctx context.Context, w domain.Work) (bool, error) {
	if w.State != domain.WorkReady {
		return false, nil
	}
	if !e.settings().FailureReplies && w.RequestedBy == "" {
		return false, nil
	}
	h, held, err := e.x.h.Hold(ctx, w.ID)
	if err != nil || !held || !told(h, e.x.now()) || !e.settings().FailureReplies && !overBudget(h) {
		return false, err
	}
	inputs, err := e.x.h.Pending(ctx, w.ID)
	if err != nil {
		return false, err
	}
	var waiting []record
	if err := e.view(ctx, func(tx storage.Tx) error {
		waiting = nil
		unread := map[domain.ID]bool{}
		for _, in := range inputs {
			if in.Type == TypeMessageHuman {
				unread[in.EventID] = true
			}
		}
		if len(unread) == 0 {
			return nil
		}
		t, _, err := get[thread](tx, e.book.ns, "thread/"+threadIn(w, e.namespace))
		if err != nil {
			return err
		}
		return e.back(tx, t, func(r record, id domain.ID) (bool, error) {
			if unread[id] {
				delete(unread, id)
				waiting = append(waiting, r)
			}
			return len(unread) > 0, nil
		})
	}); err != nil {
		return false, err
	}
	some := len(waiting) > 0
	now := e.x.now()
	waiting = slices.DeleteFunc(waiting, func(r record) bool { return now.Sub(h.At) > failureWindow && now.Sub(r.Arrived) > failureWindow })
	if overBudget(h) {
		var theirs, others []record
		for _, r := range waiting {
			if domain.SamePerson(r.From.person(), w.RequestedBy) {
				theirs = append(theirs, r)
			} else {
				others = append(others, r)
			}
		}
		set := e.settings()
		return some, errors.Join(e.tell(ctx, w, theirs, set.limitText(h, true)), e.tell(ctx, w, others, set.limitText(h, false)))
	}
	return some, e.tell(ctx, w, waiting, e.settings().heldText(h))
}

// told reports whether those whose messages wait on h hear of it at now: a
// usage limit, a secret nobody has stored, a launch refused for a reason with a
// code, or an outage whose next try isn't about to be made. Room that is only
// taken frees in minutes, and a hold a person placed is theirs to explain.
func told(h inproc.HoldStatus, now time.Time) bool {
	switch h.Kind {
	case inproc.HoldUsageLimit, inproc.HoldSecret:
		return true
	case inproc.HoldBudget:
		return overBudget(h)
	case inproc.HoldCapacity:
		return h.ReasonCode != ""
	case inproc.HoldOutage:
		return h.Until.Sub(now) > retrySoon
	}
	return false
}

// tellFailed tells those whose messages w's latest run was for, when it failed
// and nothing is due to try it again soon.
func (e *entry) tellFailed(ctx context.Context, w domain.Work) error {
	var x domain.Execution
	var asked []record
	if err := e.view(ctx, func(tx storage.Tx) (err error) {
		asked = nil
		if x, _, err = storage.LatestAttempt(tx, w.ID); err != nil || x.State != domain.ExecutionFailed || e.x.now().Sub(endedAt(x)) > failureWindow {
			return err
		}
		asked, err = e.askedOf(tx, w, x)
		return err
	}); err != nil || len(asked) == 0 {
		return err
	}
	// Asked once the messages are read: one that has come since gives the Work
	// its tries back, and its run is about to start.
	if w.State != domain.WorkFailed {
		r, failed, err := e.x.h.Retry(ctx, w.ID)
		if err != nil || !failed || r.Execution != x.ID || !r.Blocked || !r.EligibleAt.IsZero() && r.EligibleAt.Sub(e.x.now()) <= retrySoon {
			return err
		}
	}
	return e.tell(ctx, w, asked, e.settings().failedText(domain.FailureReason(x.Outcome), time.Time{}))
}

func endedAt(x domain.Execution) time.Time {
	if x.FinishedAt != nil {
		return *x.FinishedAt
	}
	return x.UpdatedAt
}

// askedOf are the messages the latest turn of x, an attempt of w, was for,
// latest first: the one that led to it and any its Work was given since. When
// no message led to it, it is the thread's latest.
func (e *entry) askedOf(tx storage.Tx, w domain.Work, x domain.Execution) (asked []record, err error) {
	t, _, err := get[thread](tx, e.book.ns, "thread/"+threadIn(w, e.namespace))
	if err != nil {
		return nil, err
	}
	led, err := e.ledTo(tx, x)
	if err != nil {
		return nil, err
	}
	known := slices.Contains(t.Messages, led)
	err = e.back(tx, t, func(r record, id domain.ID) (bool, error) {
		a, err := tx.Event(id)
		if errors.Is(err, storage.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !a.Routed || a.RoutedWorkID != w.ID || a.Disposition == extension.DispositionAttach || a.Disposition == extension.DispositionUnmatched {
			return true, nil // no input of its Work's, or not yet
		}
		asked = append(asked, r)
		return known && r.Message != led, nil
	})
	return asked, err
}

// ledTo is the message that led to x's latest turn, "" when none did: the Event
// that last woke the attempt, or else the one it began with, or the nearest
// message behind that. A retry, a wait's timeout and a child's result each name
// what caused them.
func (e *entry) ledTo(tx storage.Tx, x domain.Execution) (string, error) {
	waits, err := tx.ListWaits(x.WorkID)
	if err != nil {
		return "", err
	}
	var last domain.Wait
	for _, w := range waits {
		if w.ExecutionID == x.ID && w.State == domain.WaitWoken && !w.UpdatedAt.Before(last.UpdatedAt) {
			last = w
		}
	}
	id := cmp.Or(last.WakeEventID, x.TriggerID)
	for range maxCauses {
		if id == "" {
			break
		}
		a, err := tx.Event(id)
		if errors.Is(err, storage.ErrNotFound) {
			break // another scope's: nothing behind it is this entry's to read
		}
		if err != nil {
			return "", err
		}
		if p, ok := payloadOf(a.Event); ok && a.Event.Source == e.namespace {
			return p.Message, nil
		}
		id = a.Event.CausationID
	}
	return "", nil
}

// back goes through the messages of a thread that were heard, latest first, for
// as long as each says to go on. id is the message's Event.
func (e *entry) back(tx storage.Tx, t thread, each func(r record, id domain.ID) (more bool, err error)) error {
	for _, name := range slices.Backward(t.Messages) {
		r, found, err := e.book.message(tx, name)
		if err != nil {
			return err
		}
		if !found || !r.Heard {
			continue
		}
		if more, err := each(r, eventID(e.namespace, name)); err != nil || !more {
			return err
		}
	}
	return nil
}

// tell queues text as the answer to the latest message of each sender of asked,
// which is latest first, unless that message has had one: however many of its
// runs fail, and whatever holds them between, it is told of once. Somebody the
// entry has stopped admitting is told nothing, nor is the sender of automatic
// mail, and nobody is told of Work that has been erased: asked was read before,
// and its words would come back.
func (e *entry) tell(ctx context.Context, w domain.Work, asked []record, text string) error {
	set, now := e.settings(), e.x.now()
	queued := false
	if err := e.transact(ctx, func(tx storage.Tx) error {
		queued = false
		if w, err := tx.Work(w.ID); err != nil || w.Erased != nil {
			return err
		}
		var senders []string
		for _, r := range asked {
			if r.Kind != TypeMessageHuman || slices.Contains(senders, r.From.Address) || !set.Admits(r.From.Address) {
				continue
			}
			senders = append(senders, r.From.Address)
			if first, err := e.book.once(tx, []string{"failure:" + r.Message}, now); err != nil {
				return err
			} else if !first {
				continue
			}
			o, err := compose("failure/"+r.Message, r, set, true, text, now)
			if err != nil {
				return err
			}
			o.Work = w.ID // but no Execution: no agent wrote it
			if err := e.book.queue(tx, o); err != nil {
				return err
			}
			queued = true
		}
		return nil
	}); err != nil || !queued {
		return err
	}
	e.x.wakeTask(taskSend)
	return nil
}

// resetsAtToken in a failure reply's text is when what the message waits for
// ends: a usage limit's reset, or the end of what a launch was refused for.
const resetsAtToken = "{resets_at}"

// failedText is the entry's reply for a failure's reason.
func (s Settings) failedText(reason string, resets time.Time) string {
	return withReset(s.FailureReply(reason), resets, "when the limit resets")
}

// heldText is the reply for a message that waits on h. A code with no words of
// the entry's gets a sentence of our own around what the provider said, never
// the entry's general text: nothing went wrong.
func (s Settings) heldText(h inproc.HoldStatus) string {
	switch h.Kind {
	case inproc.HoldUsageLimit:
		return s.failedText(inproc.HoldUsageLimit, h.ResetsAt)
	case inproc.HoldSecret:
		return s.failedText(domain.FailureSecret, time.Time{})
	}
	const unknown = "when that changes"
	if text, ok := s.FailureTexts[h.ReasonCode]; ok {
		return withReset(text, h.ResetsAt, unknown)
	}
	why := ""
	if d := strings.TrimRight(strings.Join(strings.Fields(h.Detail), " "), ". "); d != "" {
		why = ": " + literal(d)
	}
	if h.Kind == inproc.HoldOutage {
		// Its run may have been under way.
		return "I can't go on yet" + why + ". I'll carry on by myself once that changes."
	}
	return withReset("I can't start yet"+why+". I'll carry on by myself "+resetsAtToken+".", h.ResetsAt, unknown)
}

// limitText is the reply for Work held for the budget h of the person who began
// its conversation, to them (theirs) or to somebody else who wrote in it, who
// isn't told what the limit is.
func (s Settings) limitText(h inproc.HoldStatus, theirs bool) string {
	if text, ok := s.FailureTexts[h.ReasonCode]; ok {
		return withReset(text, h.ResetsAt, "when that changes")
	}
	if !theirs {
		return "Whoever began this conversation has reached their own limit on what I can use for them, so I've put it on hold. Someone who runs me can let it go on."
	}
	text := "You've reached your limit of " + literal(h.Detail) + ", so I've put this on hold. Someone who runs me can let it go on, or raise your limit."
	if !h.ResetsAt.IsZero() {
		text += withReset(" Your count starts again on "+resetsAtToken+", but this stays on hold until they do.", h.ResetsAt, "")
	}
	return text
}

// withReset is text with resets, or unknown when that isn't known, where it asks
// for it. An email can't show a time in its reader's own zone, so it names one.
func withReset(text string, resets time.Time, unknown string) string {
	if !resets.IsZero() {
		unknown = resets.UTC().Format("2 Jan at 15:04 UTC")
	}
	return strings.ReplaceAll(text, resetsAtToken, unknown)
}

// literal is a provider's plain text as Markdown that reads the same, so that
// nothing in it makes a link.
func literal(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if util.IsPunct(s[i]) {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
