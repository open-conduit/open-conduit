package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Outages (#1681). A turn that stopped because a service it can't do without
// didn't answer hasn't failed at anything, as one at a usage limit hasn't
// (usagelimit.go): the attempt ends with what it did on record, its inputs go
// back on the queue, the budget charge is refunded, the retry count is left
// alone, and the Work is held with a hold of kind "outage", recorded by a
// core.outage.held Event.
//
// There are two ways to meet one:
//
//   - the turn did, with the service its account is with
//     (extension.Result.Outage). It is kept per account
//     (extension.AccountExecutor), and a start asks it first, so other Work on
//     the account waits before it starts and Work on any other runs. When the
//     executor can't tell the account, it is kept for the one Work.
//   - its launch did, when the resource provider refused with an
//     extension.OutageError and the attempt then failed. It is kept per service
//     the provider names. Whether other Work needs that service is only known
//     by trying (a workspace that is already there needs nothing fetched), so
//     only Work that met it waits. A container provider's engine that didn't
//     answer as the launch was placed, planned or created is the same (#2072),
//     and ends once a launch gets its container.
//
// One Work at a time tries, so an outage doesn't start every Work at every
// try: a minute after the outage was first met, then 5, 15 and every 30 minutes
// after a try that failed (outageDelays). A record per service says when, and
// has the one Timer. When it fires, the Work held longest is let go to try, and
// the rest stay held. One that brings no news in outageTrial (its scope has no
// slot, say, or its executor doesn't say when it was answered) has the next one
// try too.
//
// Every hold ends, with a core.outage.released Event, once a turn is answered:
// when its executor says so (extension.RunRequest.Answered), or its result
// shows it. A failure of another kind ends only that Work's try, and the next
// has its own. An operator's release lets the Work's next start past the
// outage, and a hold also ends when the Work signs in with another account
// (RecheckLimits, Control.Rebind).
//
// After outageMax it is no outage to wait out but something for a person to
// look at, such as a wrong address: the holds end, and meeting it is an
// ordinary failure, until the service answers or nothing has met it for as long.

const (
	// HoldKindOutage marks a hold placed because a service the Work can't run
	// without didn't answer.
	HoldKindOutage = "outage"

	// typeOutageDue is the Event an outage's Timer fires.
	typeOutageDue = "core.outage.due"

	// outageNamespace holds each service's outage (serviceOutage), and
	// outagePassNamespace, per Work, the outage its next start is let past.
	outageNamespace     = "core.outage.services"
	outagePassNamespace = "core.outage.pass"

	// outageTrial is how long a try may go on with no news before the next
	// Work tries as well.
	outageTrial = 10 * time.Minute
	// outageMax is how long an outage may last, and how long one that nothing
	// has met is remembered.
	outageMax = 24 * time.Hour

	// outageLaunchState is the LaunchState of an attempt an outage ended.
	// client.Run.Unanswered reads it.
	outageLaunchState = "outage"
)

// outageDelays are the waits before each try. The last repeats.
var outageDelays = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// ErrOutageHeld is a start refused because the service its account is with
// isn't answering; the Work has been held. It matches ErrWorkHeld.
var ErrOutageHeld = fmt.Errorf("%w: the service it runs on isn't answering", ErrWorkHeld)

// OutageHold is what an outage hold is waiting for.
type OutageHold struct {
	// Key is the outage's record, and Service what a sentence calls the
	// service.
	Key     string `json:"key"`
	Service string `json:"service"`
	// Account is the name a person knows the Work's account by, and AccountID
	// and Executor what tell it from others; "" when the outage isn't an
	// account's.
	Account   string `json:"account,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	Executor  string `json:"executor,omitempty"`
	// Until is when one of the Work held for it is next tried: past while one
	// is trying.
	Until time.Time `json:"until"`
}

// serviceOutage is the record of a service that isn't answering.
type serviceOutage struct {
	Key     string `json:"key"`
	Service string `json:"service"`
	// Account says it is kept for an account, which a start asks about,
	// Resource for a service a resource provider named, and Container for a
	// container provider's engine. It is for one Work when none is set.
	Account   bool `json:"account,omitempty"`
	Resource  bool `json:"resource,omitempty"`
	Container bool `json:"container,omitempty"`
	// Since is when it was first met, and Met when it last was.
	Since time.Time `json:"since"`
	Met   time.Time `json:"met"`
	// Failed counts the tries that met it again, NextAt is when the next is
	// due and Trying the Work let go to make it.
	Failed int       `json:"failed,omitempty"`
	NextAt time.Time `json:"next_at"`
	Trying domain.ID `json:"trying,omitempty"`
	// Due is the Event of the armed Timer, "" when none is, and Armed counts
	// them, so no two are taken for one.
	Due   domain.ID `json:"due,omitempty"`
	Armed int       `json:"armed,omitempty"`
}

// over reports whether o has lasted too long to hold Work for.
func (o serviceOutage) over(now time.Time) bool { return !now.Before(o.Since.Add(outageMax)) }

// forgotten reports whether nothing has met o for so long that it says nothing
// about now.
func (o serviceOutage) forgotten(now time.Time) bool { return !now.Before(o.Met.Add(outageMax)) }

// reason is the sentence a person reads of a hold for o.
func (o serviceOutage) reason(now time.Time) string {
	next := "Next try at " + clockText(o.NextAt, now) + "."
	if o.Trying != "" {
		next = "Other Work is trying it now."
	}
	return "Waiting for " + o.Service + " to answer. " + next
}

// outageDue is the data of a core.outage.due Event: the outage to try.
type outageDue struct {
	Key string `json:"key"`
}

// OutageNotice is the data of a core.outage.* Event (schema core.outage.v1).
type OutageNotice struct {
	Reason    string     `json:"reason"`
	Execution domain.ID  `json:"execution,omitempty"`
	Service   string     `json:"service,omitempty"`
	Until     *time.Time `json:"until,omitempty"`
}

// MetOutage is the outage an attempt's launch met as it acquired its resource
// or, when Container is set, as it was given its container.
type MetOutage struct {
	Key       string `json:"key"`
	Service   string `json:"service"`
	Container bool   `json:"container,omitempty"`
}

// The keys of the records: an account's, that of a service a resource provider
// named, that of a container provider's engine, and that of one Work whose
// account can't be told.
func accountOutage(executor, account string) string { return identity("account", executor, account) }
func resourceOutage(service string) string          { return identity("resource", service) }
func containerOutage(provider, service string) string {
	return identity("container", provider, service)
}
func workOutage(work domain.ID) string { return identity("work", string(work)) }

// attemptOutage is the record a turn of state's attempt is met or answered
// under.
func attemptOutage(state AttemptState) string {
	if state.Account == nil {
		return workOutage(state.WorkID)
	}
	return accountOutage(state.Executor, state.Account.ID)
}

func outageInTx(tx storage.Tx, key string) (*serviceOutage, error) {
	var o serviceOutage
	err := getJSON(tx, outageNamespace, key, &o)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	return &o, err
}

// accountOutagesStandInTx reports whether any account's service isn't
// answering, which is all a start needs to know when none is.
func accountOutagesStandInTx(tx storage.Tx, now time.Time) (bool, error) {
	rows, err := tx.List(outageNamespace, "")
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		var o serviceOutage
		if err = json.Unmarshal(row.Value, &o); err != nil {
			return false, err
		}
		if o.Account && !o.over(now) && !o.forgotten(now) {
			return true, nil
		}
	}
	return false, nil
}

// meetOutageInTx is the record of the outage met names once an attempt has met
// it at now. A try that was due moves the next one on; any other, such as a
// turn that was already running when the first failed, leaves it where it is.
func meetOutageInTx(tx storage.Tx, now time.Time, met serviceOutage) (*serviceOutage, error) {
	if err := forgetOutagesInTx(tx, now, met.Key); err != nil {
		return nil, err
	}
	o, err := outageInTx(tx, met.Key)
	if err != nil {
		return nil, err
	}
	switch {
	case o == nil || o.forgotten(now):
		armed := 0
		if o != nil {
			armed = o.Armed
		}
		o = &serviceOutage{Key: met.Key, Account: met.Account, Resource: met.Resource, Container: met.Container, Since: now, NextAt: now.Add(outageDelays[0]), Armed: armed}
	case !now.Before(o.NextAt) && !o.over(now):
		o.Failed++
		o.NextAt = now.Add(outageDelays[min(o.Failed, len(outageDelays)-1)])
		// Its last try is at its end, so that none is let go only then.
		if end := o.Since.Add(outageMax); o.NextAt.After(end) {
			o.NextAt = end
		}
		o.Trying = ""
	}
	o.Service, o.Met = met.Service, now
	return o, nil
}

// forgetOutagesInTx drops the records nothing has met for outageMax, but for
// but. One that Work is still held for stays: its Timer ends that.
func forgetOutagesInTx(tx storage.Tx, now time.Time, but string) error {
	rows, err := tx.List(outageNamespace, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var o serviceOutage
		if err = json.Unmarshal(row.Value, &o); err != nil {
			return err
		}
		if row.Key != but && o.forgotten(now) && o.Due == "" {
			if err = tx.Delete(outageNamespace, row.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

func outageEventInTx(tx storage.Tx, now time.Time, w domain.Work, typ string, n OutageNotice) (domain.ID, error) {
	data, err := json.Marshal(n)
	if err != nil {
		return "", err
	}
	// As limitEventInTx, told apart by the Work's revision.
	delivery := strings.TrimPrefix(typ, "core.outage.") + "/" + identity(string(w.ID), now.UTC().Format(time.RFC3339Nano), string(n.Execution), fmt.Sprint(w.Revision))
	e := domain.Event{ID: domain.ID("outage-" + delivery), Type: typ, Source: "core.outage", DeliveryID: delivery, WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.outage.v1", Data: data}}
	accepted, _, err := AcceptInTx(tx, w.ScopeID, e)
	if err != nil {
		return "", err
	}
	return accepted.Event.ID, tx.MarkRouted(accepted.Event.ID, "", "control")
}

// outageHeld is Work held for an outage.
type outageHeld struct {
	work domain.Work
	hold Hold
}

// outageHeldInTx is the Work held for the outage under key that could still
// run, longest held first.
func outageHeldInTx(tx storage.Tx, key string) ([]outageHeld, error) {
	holds, err := heldWhereInTx(tx, func(h Hold) bool { return h.Kind == HoldKindOutage && h.Outage != nil && h.Outage.Key == key })
	if err != nil {
		return nil, err
	}
	var out []outageHeld
	for id, h := range holds {
		w, err := tx.Work(id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !w.State.Terminal() {
			out = append(out, outageHeld{w, h})
		}
	}
	slices.SortFunc(out, func(a, b outageHeld) int {
		return cmp.Or(a.hold.At.Compare(b.hold.At), strings.Compare(string(a.work.ID), string(b.work.ID)))
	})
	return out, nil
}

// outageTimerID is the Timer that has an outage tried.
func outageTimerID(key string) domain.ID { return domain.ID("outage/" + key) }

// settleOutageInTx keeps o, has its Timer fire at at while Work is held for it,
// and brings what those holds say up to date.
func settleOutageInTx(tx storage.Tx, now time.Time, o *serviceOutage, at time.Time) error {
	if err := disarmTimerInTx(tx, outageTimerID(o.Key)); err != nil {
		return err
	}
	held, err := outageHeldInTx(tx, o.Key)
	if err != nil {
		return err
	}
	o.Due = ""
	if len(held) > 0 {
		data, err := json.Marshal(outageDue{Key: o.Key})
		if err != nil {
			return err
		}
		o.Armed++
		due := "due/" + identity(o.Key, o.Since.UTC().Format(time.RFC3339Nano), strconv.Itoa(o.Armed))
		o.Due = domain.ID("outage-" + due)
		first := held[0]
		if err = tx.PutTimer(domain.Timer{ID: outageTimerID(o.Key), FireAt: at, Event: domain.Event{ID: o.Due, Type: typeOutageDue, Source: "core.outage", DeliveryID: due, OccurredAt: at, ReceivedAt: at, CausationID: first.hold.EventID, WorkID: first.work.ID, Data: domain.Payload{Schema: "core.outage.due.v1", Data: data}}}, 0); err != nil {
			return err
		}
	}
	reason := o.reason(now)
	for _, h := range held {
		if h.hold.Reason == reason && h.hold.Outage.Until.Equal(o.NextAt) {
			continue
		}
		waits := *h.hold.Outage
		waits.Service, waits.Until = o.Service, o.NextAt
		h.hold.Reason, h.hold.Outage = reason, &waits
		if err = putJSON(tx, holdNamespace, identity(string(h.work.ID)), h.hold); err != nil {
			return err
		}
		// Advance the revision, as placing the hold does, so views see it.
		if err = tx.PutWork(h.work, h.work.Revision); err != nil {
			return err
		}
	}
	return putJSON(tx, outageNamespace, o.Key, o)
}

// placeOutageHoldInTx holds w for o. execution is the attempt that met it, ""
// for Work held before it starts, and a what it signs in with, nil when the
// outage isn't an account's.
func placeOutageHoldInTx(tx storage.Tx, now time.Time, w domain.Work, execution domain.ID, o *serviceOutage, executor string, a *extension.Account) error {
	hold := OutageHold{Key: o.Key, Service: o.Service, Until: o.NextAt}
	if a != nil {
		hold.Account, hold.AccountID, hold.Executor = a.Name, a.ID, executor
	}
	reason := o.reason(now)
	event, err := outageEventInTx(tx, now, w, domain.EventOutageHeld, OutageNotice{Reason: reason, Execution: execution, Service: o.Service, Until: &o.NextAt})
	if err != nil {
		return err
	}
	if err = putJSON(tx, holdNamespace, identity(string(w.ID)), Hold{EventID: event, Reason: reason, At: now.UTC(), Kind: HoldKindOutage, Outage: &hold}); err != nil {
		return err
	}
	current, err := tx.Work(w.ID)
	if err != nil {
		return err
	}
	return tx.PutWork(current, current.Revision)
}

// endOutageHoldInTx ends w's outage hold, and says why in its history.
func endOutageHoldInTx(tx storage.Tx, now time.Time, w domain.Work, h Hold, reason string) error {
	if err := tx.Delete(holdNamespace, identity(string(w.ID))); err != nil {
		return err
	}
	n := OutageNotice{Reason: reason}
	if h.Outage != nil {
		n.Service = h.Outage.Service
	}
	if _, err := outageEventInTx(tx, now, w, domain.EventOutageReleased, n); err != nil {
		return err
	}
	current, err := tx.Work(w.ID)
	if err != nil || current.State.Terminal() {
		return err
	}
	return tx.PutWork(current, current.Revision)
}

// endOutageHoldsInTx ends every hold for the outage under key, and its Timer.
func endOutageHoldsInTx(tx storage.Tx, now time.Time, key, reason string) error {
	held, err := outageHeldInTx(tx, key)
	if err != nil {
		return err
	}
	for _, h := range held {
		if err = endOutageHoldInTx(tx, now, h.work, h.hold, reason); err != nil {
			return err
		}
	}
	return disarmTimerInTx(tx, outageTimerID(key))
}

// completeOutage applies the result of an attempt that met an outage, and
// reports whether that held the Work. met is one its launch met, nil when the
// turn met it. An attempt that had already declared a wait or an outcome ended
// as it said, and one that met an outage that has gone on for outageMax failed
// as any other does: neither is held, and the outage is only kept.
func (s *Scheduler) completeOutage(ctx context.Context, ref domain.LeaseRef, result extension.Result, met *MetOutage) (held bool, err error) {
	if err = extension.ValidateResult(result); err != nil {
		return false, err
	}
	err = s.transact(ctx, &ref, func(tx storage.Tx) error {
		held = false
		now := s.now()
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil {
			return err
		}
		account := state.Account
		this := serviceOutage{Key: attemptOutage(state), Account: account != nil}
		if met != nil {
			this, account = serviceOutage{Key: met.Key, Service: met.Service, Resource: !met.Container, Container: met.Container}, nil
		} else if this.Service = result.Outage.Service; this.Service == "" {
			this.Service = state.Executor + "'s service"
			if account != nil && account.Agent != "" {
				this.Service = account.Agent + "'s service"
			}
		}
		o, err := meetOutageInTx(tx, now, this)
		if err != nil {
			return err
		}
		if o.over(now) {
			o.Due, o.Trying = "", ""
			if err = endOutageHoldsInTx(tx, now, o.Key, o.Service+" hasn't answered for "+strconv.Itoa(int(outageMax/time.Hour))+" hours. Trying again, as after any other failure."); err != nil {
				return err
			}
			return putJSON(tx, outageNamespace, o.Key, o)
		}
		d, err := declarationInTx(tx, ref)
		if err != nil {
			return err
		}
		if d != nil && (d.Wait != nil || d.Outcome != nil) {
			return settleOutageInTx(tx, now, o, o.NextAt)
		}
		held = true
		w, err := s.handBackInTx(tx, now, ref.ExecutionID, result, outageLaunchState)
		if err != nil {
			return err
		}
		// A hold someone else placed meanwhile stands: it says when the Work
		// may start, and that start asks about the outage.
		if _, other, err := HoldInTx(tx, w.ID); err != nil {
			return err
		} else if !other {
			if err = placeOutageHoldInTx(tx, now, w, ref.ExecutionID, o, state.Executor, account); err != nil {
				return err
			}
		}
		return settleOutageInTx(tx, now, o, o.NextAt)
	})
	if err != nil {
		return false, err
	}
	if held {
		s.watchLimits()
	}
	return held, nil
}

// holdAtOutage holds ready Work, before it starts, while the service that a,
// the account state's binding signs in with, is with isn't answering, and
// reports whether it did. Work an operator or the outage's Timer let past
// starts, and so does the first to come once a try is due with nobody to make
// it.
func (s *Scheduler) holdAtOutage(ctx context.Context, ready domain.Work, state AttemptState, a extension.Account) (held bool, err error) {
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		held = false
		now := s.now()
		o, err := outageInTx(tx, accountOutage(state.Executor, a.ID))
		if err != nil || o == nil || o.over(now) || o.forgotten(now) {
			return err
		}
		w, err := tx.Work(ready.ID)
		if err != nil {
			return err
		}
		if w.Revision != ready.Revision || w.State != domain.WorkReady {
			return storage.ErrConflict
		}
		if err = heldInTx(tx, w.ID); err != nil {
			return err
		}
		if pass, err := outagePassInTx(tx, w.ID); err != nil || pass == o.Key {
			return err
		}
		if o.Trying == "" && !now.Before(o.NextAt) {
			o.Trying = w.ID
			if err = putJSON(tx, outagePassNamespace, identity(string(w.ID)), o.Key); err != nil {
				return err
			}
			return settleOutageInTx(tx, now, o, now.Add(outageTrial))
		}
		held = true
		if err = placeOutageHoldInTx(tx, now, w, "", o, state.Executor, &a); err != nil {
			return err
		}
		if o.Due != "" {
			return nil
		}
		at := o.NextAt
		if o.Trying != "" {
			at = now.Add(outageTrial)
		}
		return settleOutageInTx(tx, now, o, at)
	})
	if err != nil {
		return false, err
	}
	if held {
		s.watchLimits()
	}
	return held, nil
}

// outagePassInTx is the outage work's next start is let past, "" for none.
func outagePassInTx(tx storage.Tx, work domain.ID) (key string, err error) {
	err = getJSON(tx, outagePassNamespace, identity(string(work)), &key)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	return key, err
}

// takeOutagePassInTx is outagePassInTx for the start it is spent on.
func takeOutagePassInTx(tx storage.Tx, work domain.ID) (string, error) {
	key, err := outagePassInTx(tx, work)
	if err != nil || key == "" {
		return "", err
	}
	return key, tx.Delete(outagePassNamespace, identity(string(work)))
}

// ProcessOutageDue consumes an outage's fired Timer Event: the Work held for it
// longest is let go to try whether the service answers, and the rest wait for
// its news. It is that of a Timer since armed again, or of an outage since
// over, when the record names another, and then does nothing.
func (s *Scheduler) ProcessOutageDue(ctx context.Context, eventID domain.ID) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		e, err := tx.Event(eventID)
		if err != nil {
			return err
		}
		if e.Event.Type != typeOutageDue || e.Event.WorkID == "" {
			return storage.ErrInvalid
		}
		if e.Routed {
			return nil
		}
		var due outageDue
		if err = json.Unmarshal(e.Event.Data.Data, &due); err != nil {
			return storage.ErrInvalid
		}
		o, err := outageInTx(tx, due.Key)
		if err != nil {
			return err
		}
		if o == nil || o.Due != eventID {
			return tx.MarkRouted(eventID, e.Event.WorkID, "stale_outage")
		}
		now := s.now()
		held, err := outageHeldInTx(tx, o.Key)
		if err != nil {
			return err
		}
		o.Trying = ""
		if len(held) > 0 {
			next := held[0]
			for _, h := range held {
				// Work whose scope is paused couldn't try.
				if requireScopeActive(tx, h.work.ScopeID) == nil {
					next = h
					break
				}
			}
			if err = endOutageHoldInTx(tx, now, next.work, next.hold, "Trying "+o.Service+" again."); err != nil {
				return err
			}
			if err = putJSON(tx, outagePassNamespace, identity(string(next.work.ID)), o.Key); err != nil {
				return err
			}
			o.Trying = next.work.ID
		}
		if err = settleOutageInTx(tx, now, o, now.Add(outageTrial)); err != nil {
			return err
		}
		return tx.MarkRouted(eventID, e.Event.WorkID, "outage")
	})
}

// endOutageTryInTx has the next Work try, now that work's own try ended without
// showing whether the service answers.
func endOutageTryInTx(tx storage.Tx, now time.Time, work domain.ID) error {
	rows, err := tx.List(outageNamespace, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var o serviceOutage
		if err = json.Unmarshal(row.Value, &o); err != nil {
			return err
		}
		if o.Trying != work {
			continue
		}
		o.Trying = ""
		if err = settleOutageInTx(tx, now, &o, now); err != nil {
			return err
		}
	}
	return nil
}

// endOutageInTx forgets the outage under key, whose service has answered, and
// ends every hold it placed.
func endOutageInTx(tx storage.Tx, now time.Time, key string) error {
	o, err := outageInTx(tx, key)
	if err != nil || o == nil {
		return err
	}
	if err = endOutageHoldsInTx(tx, now, key, o.Service+" answers again."); err != nil {
		return err
	}
	return tx.Delete(outageNamespace, key)
}

// launchWatch keeps, for one launch, which service its resource provider or its
// container provider found not answering, and ends the outage its start was let
// past once that service did.
type launchWatch struct {
	s     *Scheduler
	lease domain.LeaseRef
	// past is the outage the start was let past, and met the one the attempt's
	// state names, nil for none.
	past string
	met  atomic.Pointer[MetOutage]
}

// outage notes err when it is an outage that names its service, and reports
// whether it is.
func (w *launchWatch) outage(ctx context.Context, err error) bool {
	var o *extension.OutageError
	if !errors.As(err, &o) || !extension.ValidService(o.Service) {
		return false
	}
	met := &MetOutage{Key: resourceOutage(o.Service), Service: o.Service}
	if o.Provider != "" {
		met.Key, met.Container = containerOutage(o.Provider, o.Service), true
	}
	w.note(ctx, met)
	return true
}

// over forgets what the launch met of its resource provider, or of its
// container provider, now that a later call went on without it.
func (w *launchWatch) over(ctx context.Context, container bool) {
	if met := w.met.Load(); met != nil && met.Container == container {
		w.note(ctx, nil)
	}
}

// answered ends the outage the start was let past, if it is one of that kind.
func (w *launchWatch) answered(ctx context.Context, container bool) {
	if w.past == "" {
		return
	}
	// Best effort: the next Work's try finds it out again.
	_ = w.s.transact(ctx, &w.lease, func(tx storage.Tx) error {
		o, err := outageInTx(tx, w.past)
		if err != nil || o == nil || container && !o.Container || !container && !o.Resource {
			return err
		}
		return endOutageInTx(tx, w.s.now(), w.past)
	})
}

// note records met in the attempt's state, for Complete, which may run in
// another daemon. Without it the attempt fails as it did before outages were
// told apart.
func (w *launchWatch) note(ctx context.Context, met *MetOutage) {
	if err := w.s.transact(ctx, &w.lease, func(tx storage.Tx) error {
		state, err := attemptState(tx, w.lease.ExecutionID)
		if err != nil {
			return err
		}
		state.MetOutage = met
		return putAttemptState(tx, state)
	}); err == nil {
		w.met.Store(met)
	}
}

// watchedResources tells a launch's watch how its acquisitions went. One that
// places the launch first can meet its container provider's outage too.
type watchedResources struct {
	extension.ResourceBroker
	watch *launchWatch
}

func (r watchedResources) Acquire(ctx context.Context, req extension.ResourceRequest) (extension.Resource, error) {
	res, err := r.ResourceBroker.Acquire(ctx, req)
	if !r.watch.outage(ctx, err) && (err == nil || errors.Is(err, extension.ErrResourceSetup)) {
		r.watch.over(ctx, false)
		r.watch.answered(ctx, false)
	}
	return res, err
}

// Lookup finds what is there already, so its success says nothing of the
// service an acquisition needs.
func (r watchedResources) Lookup(ctx context.Context, ref string) (extension.Resource, error) {
	res, err := r.ResourceBroker.Lookup(ctx, ref)
	r.watch.outage(ctx, err)
	return res, err
}

// watchedContainer tells a launch's watch how it was given its container.
type watchedContainer struct {
	extension.ContainerBroker
	watch *launchWatch
}

func (c watchedContainer) Launch(ctx context.Context, needs extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	plan, err := c.ContainerBroker.Launch(ctx, needs, l)
	if c.watch.outage(ctx, err) {
		return plan, err
	}
	// Whatever else refused this launch is what stopped it.
	c.watch.over(ctx, true)
	if err == nil {
		c.watch.answered(ctx, true)
	}
	return plan, err
}
