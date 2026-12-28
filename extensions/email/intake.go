package email

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// arrival is a message as a transport hands it over.
type arrival struct {
	raw []byte
	// ref is the transport's name for it.
	ref string
	at  time.Time
	// rcptTo is the address of the entry's a platform took it at, "" when
	// only its headers can say.
	rcptTo string
	// mailFrom is the envelope's MAIL FROM, nil when only the message's own
	// Return-Path can say.
	mailFrom *string
	// verdicts are the checks a platform made, nil when the daemon makes them.
	verdicts *Verdicts
	// headerOnly is that raw is only the header of a message over MaxMessage.
	headerOnly bool
	// handedOver is that whoever sent it sends it again until the host has its
	// Event, so the entry needn't (pushWaiting).
	handedOver bool
	// lastTry is that a check that can't be made now won't be tried again.
	lastTry bool
}

// errNotOurs is a message for none of the entry's addresses.
var errNotOurs = errors.New("the message is for none of the entry's addresses")

// take takes a message in: it decides once whether the message is heard and
// which thread it is in, and puts it in the log, from which its Event is made.
// A message already taken in is answered as it stands. It is errNotOurs for
// mail that isn't the entry's, of which nothing is kept, and errCheckLater
// when the sender can't be checked now.
func (e *entry) take(ctx context.Context, a arrival) (record, error) {
	e.taking.Lock()
	defer e.taking.Unlock()
	if r, found, err := e.byRef(ctx, a.ref); err != nil || found {
		return r, err
	}
	set := e.settings()
	var p parsed
	if a.headerOnly {
		h, err := readHeader(a.raw)
		if p = parseHeader(h); err != nil {
			p.malformed = "its headers can't be read"
		}
	} else {
		p = parse(a.raw)
	}
	address, named := p.writtenTo(set.Owns)
	from := a.rcptTo
	switch {
	case address == "" && !set.Owns(from):
		return record{}, errNotOurs
	case address == "":
		address = from
	case !set.Owns(from):
		from = set.SendsFrom(address)
	}
	now := e.x.now().UTC()
	at := a.at.UTC()
	if at.IsZero() || at.After(now) {
		at = now
	}
	j, settled := set.judgeKind(p, a.mailFrom)
	switch {
	case settled:
	case a.headerOnly:
		j = unheard(p.kind(), ReasonTooLarge, "it is over %d MiB, too large to check who sent it", MaxMessage>>20)
	default:
		v, err := e.verdicts(ctx, set, p, a)
		if err != nil && !a.lastTry {
			return record{}, err
		}
		if j = set.judgeSender(p, v, named, at); err != nil {
			j = unheard(p.kind(), ReasonUncheckable, "%s", err.Error())
		}
	}
	marks, id := p.marks(), p.messageID
	if id == "" {
		p.messageID = "none:" + digest(string(a.raw)) // what its thread is called after
	}
	if now.Sub(at) > set.History-day {
		at = now // the log is kept by arrival, and forgets by it
	}
	r := record{Kind: j.kind, Arrived: at, Ref: a.ref, SendFrom: from, Refs: latest(p.references, maxRefs), MessagePayload: MessagePayload{
		MessageID: id, Address: address, From: p.from, To: p.to, Cc: p.cc, Subject: p.subject, SentAt: stamp(p.sentAt()), Files: p.files[:min(len(p.files), maxFiles)]}}
	if len(p.references) > maxRefs {
		r.Refs = append(p.references[:1:1], latest(p.references, maxRefs-1)...)
	}
	if len(r.Refs) == 0 && len(p.inReplyTo) > 0 {
		r.Refs = p.inReplyTo[:1]
	}
	text, cut := clip(p.text, maxText)
	if r.Text = text; cut {
		r.TextBytes = len(p.text)
	}
	var out record
	acknowledged := false
	err := e.transact(ctx, func(tx storage.Tx) error {
		out, acknowledged = r, false
		j := j
		out.Message = "m-" + digest(p.messageID)[:24]
		if was, found, err := e.book.message(tx, out.Message); err != nil {
			return err
		} else if found {
			// The same message can come twice, such as straight from its
			// sender and through a list both were sent to, and anyone can
			// send one with another's ID. So one that isn't heard doesn't
			// stand in the way of one that is.
			if was.Heard || !j.heard || was.Reason == ReasonOverLimit {
				out = was
				return nil
			}
			out.Message = "m-" + digest(p.messageID, "heard")[:24]
			if was, found, err = e.book.message(tx, out.Message); err != nil || found {
				out = was
				return err
			}
		}
		var err error
		if out.Thread, out.First, err = e.book.threadFor(tx, p, now); err != nil {
			return err
		}
		tied := j.tiedBy
		if j.heard && j.kind == TypeMessageAuto {
			if ours, err := e.book.answersOwn(tx, p, out.Thread, out.First); err != nil {
				return err
			} else if ours {
				j = unheard(j.kind, ReasonAutomatic, answersOurs)
			}
		}
		if j.heard {
			if ok, err := e.book.once(tx, marks, now); err != nil {
				return err
			} else if !ok {
				j = unheard(j.kind, ReasonRepeated, "it was heard before, and this is the same message sent again")
			}
		}
		if j.heard {
			if ok, err := e.book.count(tx, p.from.Address, set.DailyLimit, now); err != nil {
				return err
			} else if !ok {
				j = unheard(j.kind, ReasonOverLimit, "%s was already heard %d times in a day, the entry's daily_limit", p.from.Address, set.DailyLimit)
			}
		}
		j.tiedBy = tied
		out.Kind, out.Heard, out.Reason, out.Detail, out.TiedBy = j.kind, j.heard, j.reason, j.detail, j.tiedBy
		if err := e.book.add(tx, out, !a.handedOver); err != nil {
			return err
		}
		// Only somebody who is who they say they are is told, so that nobody
		// is sent an answer to mail they never wrote, and no system is.
		if j.reason == ReasonNotAdmitted && j.kind == TypeMessageHuman && named && set.Acknowledgement != "" && !e.x.dry(set) {
			tell, err := e.book.tell(tx, p.from.Address, now)
			if err != nil || !tell {
				return err
			}
			acknowledged = true
			return e.queueAcknowledgement(tx, out, set.Acknowledgement, now)
		}
		return nil
	})
	if err != nil {
		return record{}, err
	}
	if !out.Heard && e.x.h.Log != nil {
		e.x.h.Log.Info("email not heard", "entry", e.name, "message", out.Message, "from", out.From.Address, "reason", out.Reason, "detail", out.Detail)
	}
	if acknowledged {
		e.x.wakeTask(taskSend)
	}
	return out, nil
}

// verdicts are the checks of a message that may be heard: a platform's,
// or what the entry's trusted server says and the daemon's own DKIM check.
func (e *entry) verdicts(ctx context.Context, set Settings, p parsed, a arrival) (Verdicts, error) {
	if a.verdicts != nil {
		return *a.verdicts, nil
	}
	sender := domainOf(p.from.Address)
	trusted := trustedVerdicts(p.header, set.TrustedBy)
	if trusted.ties(sender) != "" {
		return trusted, nil
	}
	own, err := checkDKIM(ctx, a.raw, sender, e.x.o.LookupTXT)
	return trusted.join(own), err
}

// byRef is the message a transport calls ref, when it has been taken in.
func (e *entry) byRef(ctx context.Context, ref string) (r record, found bool, err error) {
	if ref == "" {
		return r, false, nil
	}
	err = e.view(ctx, func(tx storage.Tx) error {
		r, found = record{}, false
		name, known, err := get[string](tx, e.book.ns, refKey(ref))
		if err != nil || !known {
			return err
		}
		r, found, err = e.book.message(tx, name)
		return err
	})
	return r, found, err
}

// Content types of what the entry's deliveries carry to its ingress.
const (
	// contentRecord names a message in the entry's log (delivered).
	contentRecord = "application/vnd.open-conduit.email-record+json"
	// contentMessage is a platform's request, whose signature the handler has
	// checked (Handover).
	contentMessage = "application/vnd.open-conduit.email-message+json"
)

// delivered is contentRecord's body.
type delivered struct {
	Message string `json:"message"`
}

// ingress turns a delivery into its message's Event.
type ingress struct{ e *entry }

var _ extension.Ingress = ingress{}

func (ingress) Spec() extension.IngressSpec { return extension.IngressSpec{Families: Families()} }

func (in ingress) Push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	var out extension.PushResult
	if src.Namespace != in.e.namespace {
		return out, extension.ErrInvalid
	}
	var r record
	switch d.ContentType {
	case contentRecord:
		var body delivered
		if strict(d.Body, &body) != nil {
			return out, extension.ErrInvalid
		}
		found := false
		if err := in.e.view(ctx, func(tx storage.Tx) (err error) {
			r, found, err = in.e.book.message(tx, body.Message)
			return err
		}); err != nil {
			return out, err
		}
		if !found {
			return out, extension.ErrInvalid
		}
	case contentMessage:
		a, err := readHandover(d.Body, d.ReceivedAt)
		if err != nil {
			return out, extension.ErrInvalid
		}
		if r, err = in.e.take(ctx, a); errors.Is(err, errNotOurs) {
			return out, extension.ErrInvalid
		} else if err != nil {
			return out, err
		}
	default:
		return out, extension.ErrInvalid
	}
	ev, err := event(src.Namespace, r)
	if err != nil {
		return out, err
	}
	return extension.PushResult{Events: []domain.Event{ev}}, nil
}

// Reconcile has nothing to list: a message is taken in once and never changes
// (Loss), and what the host hasn't accepted is delivered again (pushWaiting).
func (in ingress) Reconcile(_ context.Context, scan extension.Scan) (extension.Snapshot, error) {
	if scan.Source.Namespace != in.e.namespace {
		return extension.Snapshot{}, extension.ErrInvalid
	}
	return extension.Snapshot{ScanID: "none", Complete: true}, nil
}

// pushWaiting delivers the messages the host has yet to accept, oldest first.
// One the host refuses for what it is stays and is tried again, without
// holding back those after it.
func (e *entry) pushWaiting(ctx context.Context) error {
	var waiting []record
	if err := e.view(ctx, func(tx storage.Tx) (err error) {
		waiting, err = e.book.waiting(tx)
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, r := range waiting {
		body, _ := json.Marshal(delivered{Message: r.Message})
		err := e.x.h.Deliver(ctx, e.name, extension.Delivery{ID: r.Message, ReceivedAt: r.Arrived, ContentType: contentRecord, Body: body})
		if err == nil {
			err = e.accepted(ctx, r)
		}
		if err != nil {
			failed = errors.Join(failed, err)
			if !errors.Is(err, extension.ErrInvalid) {
				break
			}
			if err := e.refused(ctx, r); err != nil {
				return errors.Join(failed, err)
			}
		}
	}
	return failed
}

// refused records that the host won't take a message, as it is.
func (e *entry) refused(ctx context.Context, r record) error {
	return e.transact(ctx, func(tx storage.Tx) error {
		if mark, _, err := get[string](tx, e.book.ns, r.pendingKey()); err != nil || mark == refusedMark {
			return err
		}
		return put(tx, e.book.ns, r.pendingKey(), refusedMark)
	})
}

// accepted records that the host has a message's Event.
func (e *entry) accepted(ctx context.Context, r record) error {
	return e.transact(ctx, func(tx storage.Tx) error { return tx.Delete(e.book.ns, r.pendingKey()) })
}
