package runtime

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Usage limits (#1404). A turn whose account has reached its usage limit
// (extension.Result.Limit) hasn't failed at anything: the Work waits and
// carries on. The attempt ends with what it did on record, its inputs go back
// on the queue, the budget charge is refunded, the retry count is left alone,
// and the Work is held with a hold of kind "usage_limit", recorded by a
// core.limit.held Event.
//
// The limit belongs to the account the turn signed in with, as its executor
// tells it (extension.AccountExecutor), so it is kept per account and every
// start asks it: other Work on the account is held before it starts, and Work
// on any other runs. A limit on one class of the account's use (a model
// family) holds only that class.
//
// A hold ends, with a core.limit.released Event, at the first of:
//
//   - its Timer: a little after the provider's reset, or limitRetry after a
//     limit with no known one, for as long as it takes;
//   - a turn on the account getting an answer, which also forgets the limit
//     (answeredInTx);
//   - the Work's binding signing in with another account, because its
//     credential was replaced or its config changed (RecheckLimits), or
//     because the Work was moved to another binding (Control.Rebind);
//   - an operator's release, which lets the Work's next start past the limit
//     once, since only trying tells whether it still stands.
//
// No credential is kept to tell that one was replaced. An account is known by
// an ID its executor makes with a key of the host's
// (extension.AccountRequest.ID).

const (
	// HoldKindUsageLimit marks a hold placed because the account the Work's
	// binding signs in with is at its usage limit.
	HoldKindUsageLimit = "usage_limit"

	// typeLimitDue is the Event a usage-limit hold's Timer fires.
	typeLimitDue = "core.limit.due"

	// limitNamespace holds the limit each account is at (accountLimit) and
	// limitPassNamespace, per Work, the operator's release that lets its next
	// start past one.
	limitNamespace     = "core.limit.accounts"
	limitPassNamespace = "core.limit.pass"

	// limitGrace is how long after the provider's reset the Work is tried,
	// and limitRetry how long after a limit with no known one.
	limitGrace = 2 * time.Minute
	limitRetry = 30 * time.Minute
	// limitMax is how far off a reset may be and still be believed. The
	// longest window a provider counts use over is a week, so one further off
	// is a misreading, which would hold every agent on the account until then.
	limitMax = 8 * 24 * time.Hour

	// limitLaunchState is the LaunchState of an attempt a usage limit ended.
	// client.Run.UsageLimited reads it.
	limitLaunchState = "usage_limit"

	// accountTimeout bounds asking an executor for one binding's account,
	// secrets included, and accountKept how long an answer is used again when
	// it is only for show (CarryOnBindings, PlanUsage).
	accountTimeout = 5 * time.Second
	accountKept    = 30 * time.Second
	// recheckEvery is how often held Work's accounts are asked for again.
	// The limit's end doesn't wait for it: only a credential replaced where
	// the host can't see it does.
	recheckEvery = time.Minute
)

// ErrUsageLimitHeld is a start refused because the account it would sign in
// with is at its usage limit; the Work has been held. It matches ErrWorkHeld.
var ErrUsageLimitHeld = fmt.Errorf("%w: its account is at its usage limit", ErrWorkHeld)

// LimitHold is what a usage-limit hold is waiting for.
type LimitHold struct {
	// Account is the name a person knows the account by, and AccountID what
	// tells it from the executor's others ("" when the executor couldn't
	// say: only time ends the hold then).
	Account   string `json:"account,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	Executor  string `json:"executor"`
	Agent     string `json:"agent,omitempty"`
	// Class is the only use the limit is on, "" for all of the account's,
	// and RunClass what the Work's own runs count towards.
	Class    string `json:"class,omitempty"`
	RunClass string `json:"run_class,omitempty"`
	// Until is when the Work is next tried by itself, and ResetsAt the
	// provider's reset, nil when it gave none.
	Until    time.Time  `json:"until"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

// accountLimit is the limit an account is at.
type accountLimit struct {
	Executor  string `json:"executor"`
	AccountID string `json:"account_id"`
	Class     string `json:"class,omitempty"`
	// Until is when it is taken to have lifted, and ResetsAt the reset
	// behind that, nil when there is none to believe. Given is the reset the
	// provider gave with the latest refusal, believed or not.
	Until    time.Time  `json:"until"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
	Given    *time.Time `json:"given,omitempty"`
}

func limitKey(executor, account, class string) string { return identity(executor, account, class) }

// limitDue is the data of a core.limit.due Event: the hold it ends.
type limitDue struct {
	HeldEventID domain.ID `json:"held_event_id"`
}

// LimitNotice is the data of a core.limit.* Event (schema core.limit.v1).
type LimitNotice struct {
	Reason    string     `json:"reason"`
	Execution domain.ID  `json:"execution,omitempty"`
	Account   string     `json:"account,omitempty"`
	Until     *time.Time `json:"until,omitempty"`
	ResetsAt  *time.Time `json:"resets_at,omitempty"`
}

// limitReason is the sentence a person reads of a usage-limit hold. The time
// is the daemon's own, with the date when it isn't today.
func limitReason(agent string, resets *time.Time, now time.Time) string {
	if resets == nil {
		return agent + " is at its usage limit. It's tried again every " + fmt.Sprint(int(limitRetry/time.Minute)) + " minutes."
	}
	return agent + " is at its usage limit until " + clockText(*resets, now) + ". It carries on by itself then."
}

// clockText is at as a hold's reason says it: the daemon's own time, with the
// date when it isn't today.
func clockText(at, now time.Time) string {
	at, today := at.Local(), now.Local()
	if at.YearDay() != today.YearDay() || at.Year() != today.Year() {
		return at.Format("2 Jan, 15:04")
	}
	return at.Format("15:04")
}

// accountCache keeps what executors answered for CarryOnBindings and
// PlanUsage, which a page asks for each time it is read.
type accountCache struct {
	mu      sync.Mutex
	entries map[string]cachedAccount
}

type cachedAccount struct {
	account extension.Account
	ok      bool
	until   time.Time
}

// limitWatch is when RecheckLimits next has something to look at. It is this
// process's own: a start looks at once. asked counts the calls that set it, so
// a pass that read the holds before one doesn't undo it: a secret hold has no
// Timer to end it if the watch forgot it.
type limitWatch struct {
	mu    sync.Mutex
	idle  bool
	next  time.Time
	asked uint64
}

// accountKey is the key an executor makes its accounts' IDs with, one for
// each executor, so none can make or check another's.
func (s *Scheduler) accountKey(executor string) []byte {
	mac := hmac.New(sha256.New, s.options.AccountKey)
	mac.Write([]byte("account/" + executor))
	return mac.Sum(nil)
}

// newAccountKey is a key for a host that gave none: IDs then last as long as
// the process, and a hold from before it reads as a replaced credential.
func newAccountKey() ([]byte, error) {
	key := make([]byte, 32)
	_, err := rand.Read(key)
	return key, err
}

// account asks state's executor which account its runs sign in with. It is
// false when the executor doesn't say, can't tell, or can't be asked: the
// launch itself then says what is wrong. secrets are the attempt's, resolved.
func (s *Scheduler) account(ctx context.Context, state AttemptState, w domain.Work, secrets map[string]string) (extension.Account, bool) {
	executor, err := s.executorFor(state)
	if err != nil {
		return extension.Account{}, false
	}
	x, ok := executor.(extension.AccountExecutor)
	if !ok {
		return extension.Account{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, accountTimeout)
	defer cancel()
	r := extension.AccountRequest{Work: w, Config: state.Binding.Config, Secrets: secrets, HostEnv: s.hostEnv(state.Binding.PassEnv), Key: s.accountKey(state.Executor)}
	if s.options.InContainer != nil {
		r.Container = s.options.InContainer(state)
	}
	a, err := x.Account(ctx, r)
	if err != nil || !a.Valid() {
		return extension.Account{}, false
	}
	return a, true
}

// accountOf is account with the attempt's secrets resolved for it.
func (s *Scheduler) accountOf(ctx context.Context, state AttemptState, w domain.Work) (extension.Account, bool) {
	var secrets map[string]string
	if s.options.Secrets != nil {
		cx, cancel := context.WithTimeout(ctx, accountTimeout)
		defer cancel()
		var err error
		if secrets, err = s.options.Secrets(cx, state); err != nil {
			return extension.Account{}, false
		}
	}
	return s.account(ctx, state, w, secrets)
}

// standingLimitInTx is the limit that covers a run on account a now, nil when
// there is none: the one that lasts longest when several do.
func standingLimitInTx(tx storage.Tx, now time.Time, executor string, a extension.Account) (*accountLimit, error) {
	var found *accountLimit
	for _, class := range slices.Compact([]string{"", a.Class}) {
		var l accountLimit
		err := getJSON(tx, limitNamespace, limitKey(executor, a.ID, class), &l)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if now.Before(l.Until) && (found == nil || l.Until.After(found.Until)) {
			found = &l
		}
	}
	return found, nil
}

// limitsStandInTx reports whether any account is at a limit now, which is all
// a start needs to know when none is.
func limitsStandInTx(tx storage.Tx, now time.Time) (bool, error) {
	rows, err := tx.List(limitNamespace, "")
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		var l accountLimit
		if err = json.Unmarshal(row.Value, &l); err != nil {
			return false, err
		}
		if now.Before(l.Until) {
			return true, nil
		}
	}
	return false, nil
}

// limitOf is how long the limit u stands from now. A reset already past has
// lifted, so only the grace is left; but one the provider gave before and
// that has passed since says nothing, and neither does one too far off.
func limitOf(now time.Time, executor, account string, u extension.UsageLimit, before *accountLimit) accountLimit {
	l := accountLimit{Executor: executor, AccountID: account, Class: u.Class, Until: now.Add(limitRetry).UTC()}
	if u.ResetsAt == nil {
		return l
	}
	at := u.ResetsAt.UTC()
	l.Given = &at
	stale := !at.After(now) && before != nil && before.Given != nil && before.Given.Equal(at)
	if at.IsZero() || at.Sub(now) > limitMax || stale {
		return l
	}
	l.ResetsAt, l.Until = &at, at.Add(limitGrace)
	if !at.After(now) {
		l.Until = now.Add(limitGrace).UTC()
	}
	return l
}

// recordLimitInTx keeps the limit a turn on account a met. The provider's
// latest word replaces what it said before. Limits that have lifted go.
func recordLimitInTx(tx storage.Tx, now time.Time, executor string, a *extension.Account, u extension.UsageLimit) (accountLimit, error) {
	if a == nil {
		return limitOf(now, executor, "", u, nil), nil
	}
	key := limitKey(executor, a.ID, u.Class)
	var before *accountLimit
	rows, err := tx.List(limitNamespace, "")
	if err != nil {
		return accountLimit{}, err
	}
	for _, row := range rows {
		var l accountLimit
		if err = json.Unmarshal(row.Value, &l); err != nil {
			return accountLimit{}, err
		}
		if row.Key == key {
			before = &l
		} else if !now.Before(l.Until) {
			if err = tx.Delete(limitNamespace, row.Key); err != nil {
				return accountLimit{}, err
			}
		}
	}
	l := limitOf(now, executor, a.ID, u, before)
	return l, putJSON(tx, limitNamespace, key, l)
}

func limitEventInTx(tx storage.Tx, now time.Time, w domain.Work, typ string, n LimitNotice) (domain.ID, error) {
	data, err := json.Marshal(n)
	if err != nil {
		return "", err
	}
	// The Work's revision moves with every hold and release of it, so it
	// tells two of the same moment apart.
	delivery := strings.TrimPrefix(typ, "core.limit.") + "/" + identity(string(w.ID), now.UTC().Format(time.RFC3339Nano), string(n.Execution), fmt.Sprint(w.Revision))
	e := domain.Event{ID: domain.ID("limit-" + delivery), Type: typ, Source: "core.limit", DeliveryID: delivery, WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.limit.v1", Data: data}}
	accepted, _, err := AcceptInTx(tx, w.ScopeID, e)
	if err != nil {
		return "", err
	}
	return accepted.Event.ID, tx.MarkRouted(accepted.Event.ID, "", "control")
}

// limitTimerID is the Timer that ends work's usage-limit hold.
func limitTimerID(work domain.ID) domain.ID { return domain.ID("limit/" + string(work)) }

func disarmLimitTimerInTx(tx storage.Tx, work domain.ID) error {
	return disarmTimerInTx(tx, limitTimerID(work))
}

// disarmTimerInTx takes a Timer back, if it is armed.
func disarmTimerInTx(tx storage.Tx, id domain.ID) error {
	old, err := tx.Timer(id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = tx.DeleteTimer(old.ID, old.Revision); err != nil {
		return err
	}
	return tx.Delete(timerNamespace, timerKey(old.ID))
}

// placeLimitHoldInTx holds w until l lifts, in place of any usage-limit hold
// it has, and arms the Timer that ends the hold. execution is the attempt that
// met the limit, "" for Work held before it starts.
func placeLimitHoldInTx(tx storage.Tx, now time.Time, w domain.Work, execution domain.ID, l accountLimit, a *extension.Account) error {
	hold := LimitHold{AccountID: l.AccountID, Executor: l.Executor, Agent: l.Executor, Class: l.Class, Until: l.Until, ResetsAt: l.ResetsAt}
	if a != nil {
		hold.Account, hold.RunClass = a.Name, a.Class
		if a.Agent != "" {
			hold.Agent = a.Agent
		}
	}
	reason := limitReason(hold.Agent, l.ResetsAt, now)
	event, err := limitEventInTx(tx, now, w, domain.EventLimitHeld, LimitNotice{Reason: reason, Execution: execution, Account: hold.Account, Until: &l.Until, ResetsAt: l.ResetsAt})
	if err != nil {
		return err
	}
	if err = putJSON(tx, holdNamespace, identity(string(w.ID)), Hold{EventID: event, Reason: reason, At: now.UTC(), Kind: HoldKindUsageLimit, Limit: &hold}); err != nil {
		return err
	}
	if err = disarmLimitTimerInTx(tx, w.ID); err != nil {
		return err
	}
	data, err := json.Marshal(limitDue{HeldEventID: event})
	if err != nil {
		return err
	}
	due := "due/" + identity(string(event))
	if err = tx.PutTimer(domain.Timer{ID: limitTimerID(w.ID), FireAt: l.Until, Event: domain.Event{ID: domain.ID("limit-" + due), Type: typeLimitDue, Source: "core.limit", DeliveryID: due, OccurredAt: l.Until, ReceivedAt: l.Until, CausationID: event, WorkID: w.ID, Data: domain.Payload{Schema: "core.limit.due.v1", Data: data}}}, 0); err != nil {
		return err
	}
	// Advance the revision, as an operator hold does, so views see it.
	current, err := tx.Work(w.ID)
	if err != nil {
		return err
	}
	return tx.PutWork(current, current.Revision)
}

// endLimitHoldInTx ends w's usage-limit hold, and says why in its history.
func endLimitHoldInTx(tx storage.Tx, now time.Time, w domain.Work, h Hold, reason string) error {
	if err := disarmLimitTimerInTx(tx, w.ID); err != nil {
		return err
	}
	if err := tx.Delete(holdNamespace, identity(string(w.ID))); err != nil {
		return err
	}
	n := LimitNotice{Reason: reason}
	if h.Limit != nil {
		n.Account = h.Limit.Account
	}
	if _, err := limitEventInTx(tx, now, w, domain.EventLimitReleased, n); err != nil {
		return err
	}
	current, err := tx.Work(w.ID)
	if err != nil || current.State.Terminal() {
		return err
	}
	return tx.PutWork(current, current.Revision)
}

// limitHeldInTx is every Work held at a usage limit, with its hold.
func limitHeldInTx(tx storage.Tx) (map[domain.ID]Hold, error) {
	return heldWhereInTx(tx, func(h Hold) bool { return h.Kind == HoldKindUsageLimit && h.Limit != nil })
}

// heldWhereInTx is every Work whose hold is one of those which picks, with it.
func heldWhereInTx(tx storage.Tx, which func(Hold) bool) (map[domain.ID]Hold, error) {
	rows, err := tx.List(holdNamespace, "")
	if err != nil {
		return nil, err
	}
	out := map[domain.ID]Hold{}
	for _, row := range rows {
		var h Hold
		if err = json.Unmarshal(row.Value, &h); err != nil {
			return nil, err
		}
		if !which(h) {
			continue
		}
		// The hold is kept under the Work's identity, which its Event names.
		held, err := tx.Event(h.EventID)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[held.Event.WorkID] = h
	}
	return out, nil
}

// answered forgets the limits that covered a run on the account ref's attempt
// signed in with, and the outage of the service it is with (outage.go), now
// that one has been answered, and ends every hold they placed. It reads first,
// so a turn with no account at either costs no write.
func (s *Scheduler) answered(ctx context.Context, ref domain.LeaseRef) error {
	var state AttemptState
	stands, away := false, false
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		state, stands, away = AttemptState{}, false, false
		limits, err := tx.List(limitNamespace, "")
		if err != nil {
			return err
		}
		outages, err := tx.List(outageNamespace, "")
		if err != nil || len(limits)+len(outages) == 0 {
			return err
		}
		if state, err = attemptState(tx, ref.ExecutionID); err != nil {
			return err
		}
		has := func(rows []storage.Entry, key string) bool {
			return slices.ContainsFunc(rows, func(r storage.Entry) bool { return r.Key == key })
		}
		away = has(outages, attemptOutage(state))
		if a := state.Account; a != nil {
			stands = has(limits, limitKey(state.Executor, a.ID, "")) || has(limits, limitKey(state.Executor, a.ID, a.Class))
		}
		return nil
	}); err != nil || !stands && !away {
		return err
	}
	return s.transact(ctx, &ref, func(tx storage.Tx) error {
		if err := endOutageInTx(tx, s.now(), attemptOutage(state)); err != nil || !stands {
			return err
		}
		a := state.Account
		for _, class := range slices.Compact([]string{"", a.Class}) {
			if err := tx.Delete(limitNamespace, limitKey(state.Executor, a.ID, class)); err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
		}
		held, err := limitHeldInTx(tx)
		if err != nil {
			return err
		}
		for id, h := range held {
			if h.Limit.Executor != state.Executor || h.Limit.AccountID != a.ID || h.Limit.Class != "" && h.Limit.Class != a.Class {
				continue
			}
			w, err := tx.Work(id)
			if err != nil {
				return err
			}
			if err = endLimitHoldInTx(tx, s.now(), w, h, "The account answers again."); err != nil {
				return err
			}
		}
		return nil
	})
}

// completeLimited applies the result of a turn that met its account's usage
// limit, and reports whether that held the Work. A turn that had already
// declared a wait or an outcome ended as it said: only the limit is kept, for
// the other Work on the account, and the result is applied as any other.
func (s *Scheduler) completeLimited(ctx context.Context, ref domain.LeaseRef, result extension.Result) (held bool, err error) {
	if err = extension.ValidateResult(result); err != nil {
		return false, err
	}
	declared := false
	if err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		d, e := declarationInTx(tx, ref)
		declared = d != nil && (d.Wait != nil || d.Outcome != nil)
		return e
	}); err != nil {
		return false, err
	}
	if declared {
		return false, s.noteLimit(ctx, ref, *result.Limit)
	}
	return true, s.holdForLimit(ctx, ref, result)
}

// holdForLimit ends an attempt whose turn met its account's usage limit, and
// holds its Work until the limit lifts, with everything the turn was given
// back on the queue. It is fenced by the attempt's lease.
func (s *Scheduler) holdForLimit(ctx context.Context, ref domain.LeaseRef, result extension.Result) error {
	limit := *result.Limit
	err := s.transact(ctx, &ref, func(tx storage.Tx) error {
		now := s.now()
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil {
			return err
		}
		w, err := s.handBackInTx(tx, now, ref.ExecutionID, result, limitLaunchState)
		if err != nil {
			return err
		}
		l, err := recordLimitInTx(tx, now, state.Executor, state.Account, limit)
		if err != nil {
			return err
		}
		// A hold someone else placed meanwhile stands: it says when the
		// Work may start, and that start asks the limit.
		if _, held, err := HoldInTx(tx, w.ID); err != nil || held {
			return err
		}
		return placeLimitHoldInTx(tx, now, w, ref.ExecutionID, l, state.Account)
	})
	if err == nil {
		s.watchLimits()
	}
	return err
}

// handBackInTx ends the attempt id, whose turn stopped for what is nobody's
// failure, with launchState to say so, and gives its ready Work, for the caller
// to hold. What the turn did is on record, everything it was given is back on
// the queue, what its start was charged is refunded and the retry count is as
// it was.
func (s *Scheduler) handBackInTx(tx storage.Tx, now time.Time, id domain.ID, result extension.Result, launchState string) (domain.Work, error) {
	if err := withoutReleased(tx, id, &result); err != nil {
		return domain.Work{}, err
	}
	x, err := tx.Execution(id)
	if err != nil {
		return domain.Work{}, err
	}
	state, err := attemptState(tx, x.ID)
	if err != nil {
		return domain.Work{}, err
	}
	w, err := tx.Work(x.WorkID)
	if err != nil {
		return domain.Work{}, err
	}
	if err = CancelExecutionDeadlineInTx(tx, x.ID); err != nil {
		return domain.Work{}, err
	}
	// What was injected and never proved to be handled is still queued.
	if _, err = requeueInputsInTx(tx, w.ID, x.ID, state.InputEventIDs); err != nil {
		return domain.Work{}, err
	}
	if err = refundBudgetInTx(tx, state.StartCharge, s.options.Budgets, w, state.Binding.Name); err != nil {
		return domain.Work{}, err
	}
	state.StartCharge, state.MetOutage, state.Excluded, state.LaunchState = nil, nil, true, launchState
	// A turn that declared an outcome is never handed back, so what it says
	// is its executor's.
	state.Origin = &OutcomeOrigin{}
	state.Result, state.landedAt = &result, now
	state.turnOutput(result)
	if err = putAttemptState(tx, state); err != nil {
		return domain.Work{}, err
	}
	result.Outcome.Kind = domain.OutcomeFailed
	x.State, x.Outcome = domain.ExecutionFailed, &result.Outcome
	publishArtifacts(&x, result.Artifacts)
	if err = tx.PutExecution(x, x.Revision); err != nil {
		return domain.Work{}, err
	}
	if err = stageFinishedInTx(tx, x.ID); err != nil {
		return domain.Work{}, err
	}
	w.State = domain.WorkReady
	if err = tx.PutWork(w, w.Revision); err != nil {
		return domain.Work{}, err
	}
	if err = s.turnEndedInTx(tx, x, now); err != nil {
		return domain.Work{}, err
	}
	return tx.Work(w.ID)
}

// noteLimit keeps the limit a turn met when the turn had already said how it
// ended (a wait or an outcome it declared): that stands, so nothing is held
// for it, and other Work on the account is still held before it starts.
func (s *Scheduler) noteLimit(ctx context.Context, ref domain.LeaseRef, limit extension.UsageLimit) error {
	return s.transact(ctx, &ref, func(tx storage.Tx) error {
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil || state.Account == nil {
			return err
		}
		_, err = recordLimitInTx(tx, s.now(), state.Executor, state.Account, limit)
		return err
	})
}

// holdAtLimit holds ready Work, before it starts, when a, the account state's
// binding signs in with, is at a limit, and reports whether it did. state is
// the attempt a claim would make or resume.
func (s *Scheduler) holdAtLimit(ctx context.Context, ready domain.Work, state AttemptState, a extension.Account) (held bool, err error) {
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		held = false
		l, err := standingLimitInTx(tx, s.now(), state.Executor, a)
		if err != nil || l == nil {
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
		held = true
		return placeLimitHoldInTx(tx, s.now(), w, "", *l, &a)
	})
	if err == nil && held {
		s.watchLimits()
	}
	return held && err == nil, err
}

// ProcessLimitDue consumes a usage-limit hold's fired Timer Event. It ends the
// hold the Event names; a hold since released or replaced, or Work since
// finished, is left as it is. When the limit was met again meanwhile, by Work
// tried sooner, the hold goes on until that one lifts.
func (s *Scheduler) ProcessLimitDue(ctx context.Context, eventID domain.ID) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		e, err := tx.Event(eventID)
		if err != nil {
			return err
		}
		if e.Event.Type != typeLimitDue || e.Event.WorkID == "" {
			return storage.ErrInvalid
		}
		if e.Routed {
			return nil
		}
		var due limitDue
		if err = json.Unmarshal(e.Event.Data.Data, &due); err != nil {
			return storage.ErrInvalid
		}
		w, err := tx.Work(e.Event.WorkID)
		if err != nil {
			return err
		}
		h, held, err := HoldInTx(tx, w.ID)
		if err != nil {
			return err
		}
		if w.State.Terminal() || !held || h.Kind != HoldKindUsageLimit || h.Limit == nil || h.EventID != due.HeldEventID {
			return tx.MarkRouted(eventID, w.ID, "stale_limit")
		}
		a := extension.Account{ID: h.Limit.AccountID, Name: h.Limit.Account, Agent: h.Limit.Agent, Class: h.Limit.RunClass}
		var l *accountLimit
		if a.ID != "" {
			if l, err = standingLimitInTx(tx, s.now(), h.Limit.Executor, a); err != nil {
				return err
			}
		}
		if l != nil {
			err = placeLimitHoldInTx(tx, s.now(), w, "", *l, &a)
		} else {
			err = endLimitHoldInTx(tx, s.now(), w, h, "The usage limit should have lifted. Trying again.")
		}
		if err != nil {
			return err
		}
		return tx.MarkRouted(eventID, w.ID, "limit")
	})
}

// watchLimits has the next pass look for replaced credentials, and for secrets
// stored since, again.
func (s *Scheduler) watchLimits() {
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	s.limits.asked++
	if s.limits.idle {
		s.limits.idle, s.limits.next = false, s.now().Add(recheckEvery)
	}
}

// RecheckLimitsNow makes RecheckLimits due, and has every account asked for
// again, for a host that knows a credential was stored or replaced.
func (s *Scheduler) RecheckLimitsNow() {
	s.accounts.mu.Lock()
	s.accounts.entries = nil
	s.accounts.mu.Unlock()
	s.plans.looked.Store(false)
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	s.limits.idle, s.limits.next = false, time.Time{}
	s.limits.asked++
}

// LimitsDue reports whether RecheckLimits has something to look at now. It
// costs no read, and is false for as long as no Work is held at a limit, for an
// outage or for a secret.
func (s *Scheduler) LimitsDue() bool {
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	return !s.limits.idle && !s.now().Before(s.limits.next)
}

// RecheckLimits ends the usage-limit or outage hold of Work whose next start
// would sign in with another account than the one it waits on: its credential
// was replaced, or its binding's config changed. It ends the secret hold of
// Work whose secrets are all stored now (recheckSecret). It asks executors and
// resolves secrets, outside transactions, so a host runs it off its loop.
func (s *Scheduler) RecheckLimits(ctx context.Context) ([]domain.ID, error) {
	type candidate struct {
		work  domain.Work
		hold  Hold
		state AttemptState
	}
	var candidates []candidate
	idle := false
	s.limits.mu.Lock()
	asked := s.limits.asked
	s.limits.mu.Unlock()
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		candidates = nil
		held, err := heldWhereInTx(tx, func(h Hold) bool {
			return h.Kind == HoldKindUsageLimit && h.Limit != nil || h.Kind == HoldKindOutage && h.Outage != nil && h.Outage.AccountID != "" || h.Kind == HoldKindSecret
		})
		if err != nil {
			return err
		}
		idle = len(held) == 0
		for id, h := range held {
			w, err := tx.Work(id)
			if err != nil {
				return err
			}
			if w.State != domain.WorkReady || h.Limit != nil && h.Limit.AccountID == "" {
				continue
			}
			state, ok, err := s.nextStartInTx(tx, w, "")
			if err != nil {
				return err
			}
			if ok {
				candidates = append(candidates, candidate{w, h, state})
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.limits.mu.Lock()
	if s.limits.asked == asked {
		s.limits.idle, s.limits.next = idle, s.now().Add(recheckEvery)
	}
	s.limits.mu.Unlock()
	var ended []domain.ID
	looked := secretLook{}
	for _, c := range candidates {
		if c.hold.Kind == HoldKindSecret {
			released, err := s.recheckSecret(ctx, c.work.ID, c.hold, c.state, looked)
			if err != nil {
				return ended, err
			}
			if released {
				ended = append(ended, c.work.ID)
			}
			continue
		}
		a, ok := s.accountOf(ctx, c.state, c.work)
		if ctx.Err() != nil {
			return ended, ctx.Err()
		}
		if !ok || c.hold.waitsOn(c.state.Executor, a) {
			continue
		}
		released := false
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			released = false
			h, held, err := HoldInTx(tx, c.work.ID)
			if err != nil || !held || h.EventID != c.hold.EventID {
				return err
			}
			w, err := tx.Work(c.work.ID)
			if err != nil || w.State.Terminal() {
				return err
			}
			released = true
			// Its start asks about the new account's own limit or outage.
			const why = "It signs in with another credential now."
			if h.Kind == HoldKindOutage {
				return endOutageHoldInTx(tx, s.now(), w, h, why)
			}
			return endLimitHoldInTx(tx, s.now(), w, h, why)
		}); err != nil {
			return ended, err
		}
		if released {
			ended = append(ended, c.work.ID)
		}
	}
	return ended, nil
}

// nextStartInTx is the attempt state w's next start would launch with, enough
// of it to resolve its secrets and account: its parked attempt's, or a new
// one's on the binding its input is queued for. binding, when set, is asked
// about instead. It is false when no start could be made.
func (s *Scheduler) nextStartInTx(tx storage.Tx, w domain.Work, binding string) (AttemptState, bool, error) {
	if binding == "" {
		x, err := unfinishedAttemptInTx(tx, w.ID)
		if err != nil {
			return AttemptState{}, false, err
		}
		if x != nil && x.State == domain.ExecutionParked {
			state, err := attemptState(tx, x.ID)
			return state, err == nil, err
		}
		if binding, err = workBindingInTx(tx, w); err != nil || binding == "" {
			return AttemptState{}, false, err
		}
	}
	b, err := effectiveBinding(tx, w.ScopeID, binding)
	if errors.Is(err, extension.ErrInvalid) {
		return AttemptState{}, false, nil
	}
	if err != nil {
		return AttemptState{}, false, err
	}
	b, grants := b.Granted(w.Grants)
	return AttemptState{WorkID: w.ID, ScopeID: w.ScopeID, Generation: s.options.Generation, Executor: b.Executor, Binding: b, Grants: grants}, true, nil
}

// CarryOnBindings are the bindings that Work held at a usage limit could be
// moved to and run on now: those of its scope that sign in with another
// account, itself at no limit. It is nil for any other Work. The answer is
// for show, and up to accountKept old.
func (s *Scheduler) CarryOnBindings(ctx context.Context, work domain.ID) ([]string, error) {
	var w domain.Work
	var hold *LimitHold
	var states []AttemptState
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		hold, states = nil, nil
		h, held, err := HoldInTx(tx, work)
		if err != nil || !held || h.Kind != HoldKindUsageLimit || h.Limit == nil || h.Limit.AccountID == "" {
			return err
		}
		if w, err = tx.Work(work); err != nil {
			return err
		}
		hold = h.Limit
		chain, err := scopeChain(tx, w.ScopeID)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, id := range chain {
			scope, err := tx.Scope(id)
			if err != nil {
				return err
			}
			for _, b := range scope.Bindings {
				if seen[b.Name] {
					continue
				}
				seen[b.Name] = true
				state, ok, err := s.nextStartInTx(tx, w, b.Name)
				if err != nil {
					return err
				}
				if ok {
					states = append(states, state)
				}
			}
		}
		return nil
	}); err != nil || hold == nil {
		return nil, err
	}
	accounts := make([]cachedAccount, len(states))
	var wg sync.WaitGroup
	for i, state := range states {
		wg.Add(1)
		go func() {
			defer wg.Done()
			accounts[i] = s.cachedAccount(ctx, state, w)
		}()
	}
	wg.Wait()
	var out []string
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		out = nil
		for i, state := range states {
			a := accounts[i].account
			if !accounts[i].ok || state.Executor == hold.Executor && a.ID == hold.AccountID {
				continue
			}
			l, err := standingLimitInTx(tx, s.now(), state.Executor, a)
			if err != nil {
				return err
			}
			if l == nil {
				out = append(out, state.Binding.Name)
			}
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

func (s *Scheduler) cachedAccount(ctx context.Context, state AttemptState, w domain.Work) cachedAccount {
	key := identity(string(state.ScopeID), state.Binding.Name, string(state.Binding.Config.Data), string(w.Context.Data))
	now := s.now()
	s.accounts.mu.Lock()
	c, ok := s.accounts.entries[key]
	s.accounts.mu.Unlock()
	if ok && now.Before(c.until) {
		return c
	}
	c = cachedAccount{until: now.Add(accountKept)}
	c.account, c.ok = s.accountOf(ctx, state, w)
	if ctx.Err() != nil {
		return c
	}
	s.accounts.mu.Lock()
	defer s.accounts.mu.Unlock()
	if s.accounts.entries == nil {
		s.accounts.entries = map[string]cachedAccount{}
	}
	for k, old := range s.accounts.entries {
		if !now.Before(old.until) {
			delete(s.accounts.entries, k)
		}
	}
	s.accounts.entries[key] = c
	return c
}
