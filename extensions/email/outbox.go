package email

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// The outbox sends each message once. A message is composed and recorded
// before it is handed over, so a call that is cut short, or a daemon that
// stops, leaves something to finish and never something to guess at.

// States of an outgoing message.
const (
	// statePending is a message that hasn't been handed over, or was turned
	// away for a reason that may pass.
	statePending = "pending"
	// stateAttempted is one handed over whose answer isn't known yet.
	stateAttempted = "attempted"
	stateSent      = "sent"
	// stateFailed is one turned down for good.
	stateFailed = "failed"
	// stateUncertain is one handed over whose answer was lost. It is never
	// sent again, since it may have arrived, unless whoever took it would know
	// it for the same (transport.repeats).
	stateUncertain = "uncertain"
)

// outgoing is a message the entry sends, as its outbox has it.
type outgoing struct {
	// ID is what makes a retried call the same message.
	ID   string    `json:"id"`
	Work domain.ID `json:"work,omitempty"`
	// Execution is the attempt whose agent wrote it, "" when the entry did.
	Execution domain.ID `json:"execution,omitempty"`
	// Digest is of what the call asked for, to tell an ID used again for
	// something else.
	Digest    string   `json:"digest"`
	From      string   `json:"from"`
	To        []Person `json:"to"`
	Cc        []Person `json:"cc,omitempty"`
	Subject   string   `json:"subject"`
	Text      string   `json:"text"`
	Thread    string   `json:"thread"`
	Address   string   `json:"address"`
	MessageID string   `json:"message_id"`
	Refs      []string `json:"refs,omitempty"`
	// Raw is the composed message, until it is sent.
	Raw       []byte    `json:"raw,omitempty"`
	State     string    `json:"state"`
	Detail    string    `json:"detail,omitempty"`
	Attempts  int       `json:"attempts,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	NextAt    time.Time `json:"next_at,omitzero"`
	// Erased: its words were taken out with the Work's (EraseWork).
	Erased bool `json:"erased,omitempty"`
	// begins marks a message that answers none, as it is submitted.
	begins bool
}

const (
	// sendFor is how long a message that can't be sent is tried again.
	sendFor = 24 * time.Hour
	// sendTimeout bounds sending one message.
	sendTimeout = 40 * time.Second
)

func outKey(id string) string { return digest(id)[:40] }

// queue records a message to send. The Message-ID it goes out under names its
// thread from now on, so an answer that comes before the server's does is
// still found.
func (b book) queue(tx storage.Tx, o outgoing) error {
	key := outKey(o.ID)
	if err := put(tx, b.ns, idKey(o.MessageID), o.Thread); err != nil {
		return err
	}
	if err := put(tx, b.ns, "queue/"+key, o.ID); err != nil {
		return err
	}
	return put(tx, b.ns, "out/"+key, o)
}

// ownID is the Message-ID of the message id names, sent from an address, and
// ownName what is before its @.
func ownID(set Settings, id, from string) string {
	return "oc." + digest(set.Namespace, id)[:40] + "@" + domainOf(from)
}

var ownName = regexp.MustCompile(`^oc\.[0-9a-f]{40}$`)

// compose makes the message that answers r. id is what makes it the same
// message when it is asked for again.
func compose(id string, r record, set Settings, senderOnly bool, text string, now time.Time) (outgoing, error) {
	to, cc := replyAll(r, set.Owns, senderOnly)
	a := answer{from: r.SendFrom, to: to, cc: cc, subject: answerSubject(r.Subject), text: text, at: now.UTC(), parent: r,
		messageID: ownID(set, id, r.SendFrom)}
	raw, err := a.raw()
	return outgoing{ID: id, From: a.from, To: to, Cc: cc, Subject: a.subject, Text: text, Thread: r.Thread, Address: r.Address, MessageID: a.messageID,
		Refs: references(r), Raw: raw, State: statePending, CreatedAt: now.UTC()}, err
}

// begin makes a message that answers none, and so begins a thread. id is as in
// compose.
func begin(id string, set Settings, to []Person, subject, text string, now time.Time) (outgoing, error) {
	from := set.Addresses[0]
	a := answer{from: from, to: to, subject: subject, text: text, at: now.UTC(), messageID: ownID(set, id, from)}
	raw, err := a.raw()
	return outgoing{ID: id, From: from, To: to, Subject: subject, Text: text, Thread: threadOf(a.messageID), Address: from, MessageID: a.messageID,
		Raw: raw, State: statePending, CreatedAt: now.UTC()}, err
}

// queueAcknowledgement queues the answer to somebody who isn't admitted, for
// the outbox to send.
func (e *entry) queueAcknowledgement(tx storage.Tx, r record, text string, now time.Time) error {
	o, err := compose("told/"+r.Message, r, e.settings(), true, text, now)
	if err != nil {
		return err
	}
	return e.book.queue(tx, o)
}

// errReused is a request ID used again for another message.
var errReused = errors.New("request ID reused for a different message")

// submit records a message a tool call asks for, unless it already is, and
// sends it. One that was turned down is tried again: the call asks for it.
func (e *entry) submit(ctx context.Context, o outgoing) (outgoing, error) {
	if err := e.transact(ctx, func(tx storage.Tx) error {
		was, found, err := get[outgoing](tx, e.book.ns, "out/"+outKey(o.ID))
		switch {
		case err != nil:
			return err
		case found && was.Digest != o.Digest:
			return errReused
		case found && was.State != stateFailed:
			return nil
		}
		if o.begins && e.x.h.OpenedInTx != nil {
			// An answer to it starts Work of its own, for the entry's routes to
			// decide on.
			if err := e.x.h.OpenedInTx(tx, extension.Opened{ID: o.ID, WorkID: o.Work, ExecutionID: o.Execution, ScopeID: e.scope,
				Keys:    []domain.CorrelationKey{{Source: e.namespace, ExternalID: ThreadKey(o.Thread)}},
				Display: &domain.WorkDisplay{Title: extension.Clip(o.Subject, extension.MaxDisplayTitle), Ref: "Email"}}); err != nil {
				return err
			}
		}
		return e.book.queue(tx, o)
	}); err != nil {
		return outgoing{}, err
	}
	return e.dispatch(ctx, o.ID)
}

// dispatch sends a recorded message if it still has to be, and answers how it
// stands. Its error is only a failure to read or keep the record.
func (e *entry) dispatch(ctx context.Context, id string) (outgoing, error) {
	e.sending.Lock()
	defer e.sending.Unlock()
	var o outgoing
	key := "out/" + outKey(id)
	if err := e.view(ctx, func(tx storage.Tx) error {
		found := false
		var err error
		if o, found, err = get[outgoing](tx, e.book.ns, key); err == nil && !found {
			err = storage.ErrNotFound
		}
		return err
	}); err != nil {
		return o, err
	}
	if err := ctx.Err(); err != nil {
		return o, err
	}
	mail := e.mail()
	switch {
	case o.State != statePending && o.State != stateAttempted:
		return o, nil
	case o.State == stateAttempted && !mail.repeats():
		// The daemon stopped, or the answer never came: it may have gone.
		o.State, o.Detail = stateUncertain, errAnswerLost.Error()
		return o, e.settle(ctx, o)
	}
	keep := func(o outgoing) error {
		return e.transact(ctx, func(tx storage.Tx) error { return put(tx, e.book.ns, key, o) })
	}
	// From here on it runs to its end whatever becomes of the call that asked
	// for it: one cut short leaves nobody knowing whether the message went.
	ctx = context.WithoutCancel(ctx)
	limited, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	went, err := mail.send(limited, o, func() error {
		o.State = stateAttempted
		return keep(o)
	})
	var refused *refusedError
	var not *notSentError
	switch {
	case err == nil:
		o.State, o.Detail = stateSent, went.note
		if went.messageID != "" {
			// The platform's own mail service renamed it, and an answer names
			// it as it went out.
			o.MessageID = went.messageID
		}
		return o, e.settle(ctx, o)
	case errors.As(err, &refused):
		o.State, o.Detail = stateFailed, refused.Detail
		return o, e.settle(ctx, o)
	case errors.As(err, &not) || mail.repeats():
		_, detail := failure(err)
		if errors.As(err, &not) {
			o.State = statePending
		}
		o.Detail, o.Attempts = detail, o.Attempts+1
		if now := e.x.now(); now.Sub(o.CreatedAt) >= sendFor {
			o.State, o.Detail = stateFailed, "it couldn't be sent for a day: "+detail
			return o, e.settle(ctx, o)
		} else {
			o.NextAt = now.Add(retryAfter(o.Attempts)).UTC()
		}
		return o, keep(o)
	}
	o.State, o.Detail = stateUncertain, errAnswerLost.Error()
	return o, e.settle(ctx, o)
}

// retryAfter is how long after the nth attempt in a row that failed the next
// is made.
func retryAfter(n int) time.Duration {
	return min(time.Minute<<min(n-1, 10), 30*time.Minute)
}

// settle ends a message: it is taken off the queue, and one that went, or may
// have, joins its thread in the log and becomes an Event of its Work's
// history.
func (e *entry) settle(ctx context.Context, o outgoing) error {
	o.Raw, o.NextAt = nil, time.Time{}
	err := e.transact(ctx, func(tx storage.Tx) error {
		if err := tx.Delete(e.book.ns, "queue/"+outKey(o.ID)); err != nil {
			return err
		}
		if o.State != stateFailed {
			r := record{Kind: TypeMessageAgent, Arrived: e.x.now().UTC(), Refs: o.Refs, MessagePayload: MessagePayload{
				Message: "m-" + digest(o.MessageID)[:24], MessageID: o.MessageID, Thread: o.Thread, Address: o.Address,
				From: Person{Address: o.From}, To: o.To, Cc: o.Cc, Subject: o.Subject, Text: o.Text, SentAt: stamp(o.CreatedAt), Reason: ReasonOwn}}
			if o.State == stateUncertain {
				r.Detail = o.Detail
			}
			if o.Execution != "" {
				r.Agent = &Agent{Work: string(o.Work), Execution: string(o.Execution)}
			}
			if _, found, err := e.book.message(tx, r.Message); err != nil {
				return err
			} else if !found {
				if err := e.book.add(tx, r, true); err != nil {
					return err
				}
			}
		}
		return put(tx, e.book.ns, "out/"+outKey(o.ID), o)
	})
	if err != nil {
		return err
	}
	if o.State != stateSent && e.x.h.Log != nil {
		e.x.h.Log.Warn("email not sent", "entry", e.name, "work", o.Work, "state", o.State, "detail", o.Detail)
	}
	e.x.wakeTask(taskReceive) // which hands the log's news to the host
	return nil
}

// unsent lists the messages still to send, and drains them: each that is due
// is tried. next is when the next is due, zero for none.
func (e *entry) drain(ctx context.Context) (next time.Time, err error) {
	var ids []string
	due := map[string]time.Time{}
	if err := e.view(ctx, func(tx storage.Tx) error {
		ids = nil
		clear(due)
		rows, err := tx.List(e.book.ns, "queue/")
		if err != nil {
			return err
		}
		for _, row := range rows {
			o, found, err := get[outgoing](tx, e.book.ns, "out/"+strings.TrimPrefix(row.Key, "queue/"))
			if err != nil {
				return err
			}
			if found {
				ids = append(ids, o.ID)
				due[o.ID] = o.NextAt
			}
		}
		return nil
	}); err != nil {
		return next, err
	}
	for _, id := range ids {
		at := due[id]
		if !at.After(e.x.now()) {
			if end, ok := ctx.Deadline(); ok && time.Until(end) < sendTimeout {
				return e.x.now(), ctx.Err() // the next pass has time for it
			}
			o, err := e.dispatch(ctx, id)
			if err != nil {
				return next, err
			}
			if at = o.NextAt; o.State != statePending && o.State != stateAttempted {
				continue
			}
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next, nil
}

// unsettled are the messages that couldn't be sent lately, for doctor.
func (b book) unsettled(tx storage.Tx, since time.Time) (waiting, lost []outgoing, err error) {
	rows, err := tx.List(b.ns, "out/")
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		var o outgoing
		if json.Unmarshal(row.Value, &o) != nil || o.CreatedAt.Before(since) {
			continue
		}
		switch o.State {
		case statePending, stateAttempted:
			if o.Attempts > 0 {
				waiting = append(waiting, o)
			}
		case stateFailed, stateUncertain:
			lost = append(lost, o)
		}
	}
	return waiting, lost, nil
}

// refusal is err as a tool call's answer.
func refusal(err error) error {
	var op *extension.OperationError
	var m *mailError
	switch {
	case errors.As(err, &op), errors.Is(err, extension.ErrUnauthorized), errors.Is(err, extension.ErrInvalid),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, errReused):
		return refuse("intent_conflict", "this request ID was already used for a different message; use a new request ID")
	case errors.As(err, &m):
		return refuse(m.Code, "%s; try again, and report it as a problem if it goes on", m.Detail)
	}
	return refuse("email_unavailable", "the mail server couldn't be reached, or the daemon's records couldn't be read; try again")
}
