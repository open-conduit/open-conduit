package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// ForgetInvoke makes an attempt's open segment look like one an earlier
// release began, which recorded no Invoke and no Isolated.
func ForgetInvoke(tx storage.Tx, id domain.ID) error {
	state, err := attemptState(tx, id)
	if err != nil {
		return err
	}
	if n := len(state.Segments); n > 0 {
		state.Segments[n-1].Invoke, state.Segments[n-1].Isolated = "", false
	}
	return putAttemptState(tx, state)
}

// ForgetOrigin makes an ended attempt look like one an earlier release ended,
// which didn't record whose its outcome was.
func ForgetOrigin(tx storage.Tx, id domain.ID) error {
	state, err := attemptState(tx, id)
	if err != nil {
		return err
	}
	state.Origin = nil
	return putAttemptState(tx, state)
}

// DeclareUnchecked records the outcome ref's agent declared, as a release
// before #1938 did: whatever its data.
func DeclareUnchecked(tx storage.Tx, ref domain.LeaseRef, outcome domain.Outcome) error {
	state, err := attemptState(tx, ref.ExecutionID)
	if err != nil {
		return err
	}
	state.Declaration = &ToolbeltDeclaration{Epoch: ref.Epoch, Outcome: &outcome}
	return putAttemptState(tx, state)
}

// PutLegacyAttemptState records an attempt's state naming its executor, as
// a release from before attempts recorded it on the Execution did.
func PutLegacyAttemptState(tx storage.Tx, execution, work domain.ID, executor string) error {
	return putAttemptState(tx, AttemptState{ExecutionID: execution, WorkID: work, Executor: executor})
}

// TakeInUnanswered leaves Event id as a release before #1686 did when its route
// failed while work waited: the Work's input already, with the failure on
// record.
func TakeInUnanswered(tx storage.Tx, work, id domain.ID, now time.Time) error {
	a, err := tx.Event(id)
	if err != nil {
		return err
	}
	if err = queueWaitInput(tx, work, a, dispositionWaitContext, QueuedInput{Binding: "fixture"}); err != nil {
		return err
	}
	return putJSON(tx, routeFailureNamespace, routeFailureKey(id), RouteFailure{EventID: id, WorkID: work, Route: "default", Code: RouteHandlerFailed, Attempts: 1, First: now, Last: now, Next: now})
}

// UsageRoutableInTx exposes the depth check routing applies to usage records.
func UsageRoutableInTx(tx storage.Tx, id domain.ID, limits CausalLimits) (bool, error) {
	return usageRoutableInTx(tx, id, limits)
}

// WaitScanned is the highest sequence the wake scans of Wait id have
// already judged.
func WaitScanned(tx storage.Tx, id domain.ID) (uint64, error) {
	var meta waitMetadata
	err := getJSON(tx, waitNamespace, identity(string(id)), &meta)
	return meta.Scanned, err
}

// HoldForCapacity exposes holdForCapacity to the external test package.
func HoldForCapacity(ctx context.Context, s *Scheduler, ref domain.LeaseRef, r *extension.NoCapacityError) error {
	return s.holdForCapacity(ctx, ref, r)
}

// MemArtifacts is an artifact store in memory. It gives the same content the
// same ID, so a test must not send the same twice.
func MemArtifacts() storage.Artifacts { return &memArtifacts{content: map[string][]byte{}} }

// GuardedArtifacts is a with Delete going through the release claim, as
// scrubbing uses it.
func GuardedArtifacts(s *Scheduler, a storage.Artifacts) storage.Artifacts {
	return releaseGuarded{a, s}
}

// RenewingScheduler is a Scheduler over store that only renews leases, for
// tests of how renewals are batched.
func RenewingScheduler(store storage.Store, now func() time.Time, lease time.Duration) *Scheduler {
	return &Scheduler{store: store, now: now, options: SchedulerOptions{LeaseDuration: lease}}
}

// ForgetSubscriptionIndex leaves the subscriptions as a daemon from before
// their index writes them; ready keeps the record that it was built.
func ForgetSubscriptionIndex(tx storage.Tx, ready bool) error {
	for _, ns := range []string{activeSubscriptionNamespace, subscriptionSourceNamespace} {
		rows, err := tx.List(ns, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err = tx.Delete(ns, row.Key); err != nil {
				return err
			}
		}
	}
	if ready {
		return putJSON(tx, indexNamespace, subscriptionsReady, true)
	}
	err := tx.Delete(indexNamespace, subscriptionsReady)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	return err
}

// IndexedSubscriptions is how many subscriptions the index names.
func IndexedSubscriptions(tx storage.Tx) (int, error) {
	rows, err := tx.List(activeSubscriptionNamespace, "")
	return len(rows), err
}

// QueuedRenewals is how many renewals wait for the next batch.
func (s *Scheduler) QueuedRenewals() int {
	s.renewals.mu.Lock()
	defer s.renewals.mu.Unlock()
	return len(s.renewals.queue)
}

// PutPendingSubscriptions records requests as wait's dependencies to install,
// as registering a declared wait does.
func PutPendingSubscriptions(tx storage.Tx, wait domain.ID, requests ...SubscriptionRequest) error {
	return putJSON(tx, pendingSubscriptionNamespace, identity(string(wait)), pendingSubscriptions{WaitID: wait, Requests: requests})
}

// RefuseTimerAsBefore leaves an armed timer as an earlier release left one the
// causal limits refused: gone, with only the refusal on record.
func RefuseTimerAsBefore(tx storage.Tx, id domain.ID) error {
	timer, err := tx.Timer(id)
	if err != nil {
		return err
	}
	if err = tx.DeleteTimer(id, timer.Revision); err != nil {
		return err
	}
	return putJSON(tx, timerFiringNamespace, firingKey(id, timer.Revision), timerFiring{TimerID: id, Revision: timer.Revision, ParentID: timer.Event.CausationID, Rejected: true})
}

// Identity is the key a record is kept under, for a test that seeds one.
func Identity(parts ...string) string { return identity(parts...) }

// LimitWork holds ready work as a start on an account at its limit does.
func LimitWork(s *Scheduler, work domain.ID, resets *time.Time) error {
	return s.transact(context.Background(), nil, func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		a := extension.Account{ID: "fixture", Name: "fixture"}
		l, err := recordLimitInTx(tx, s.now(), "fixture", &a, extension.UsageLimit{ResetsAt: resets})
		if err != nil {
			return err
		}
		return placeLimitHoldInTx(tx, s.now(), w, "", l, &a)
	})
}

// LinkSuccessor stores w as the Work a route opened to succeed the finished
// Work predecessor.
func LinkSuccessor(tx storage.Tx, predecessor domain.ID, w domain.Work) error {
	if err := tx.PutWork(w, 0); err != nil {
		return err
	}
	if err := putJSON(tx, successorNamespace, identity(string(predecessor)), w.ID); err != nil {
		return err
	}
	return putJSON(tx, predecessorNamespace, identity(string(w.ID)), predecessor)
}

// HoldForSecret exposes holdForSecret to the external test package.
func HoldForSecret(ctx context.Context, s *Scheduler, ref domain.LeaseRef, name string) error {
	return s.holdForSecret(ctx, ref, name)
}

// DelayRouteRetry puts off asking the failed route of event id again until next.
func DelayRouteRetry(tx storage.Tx, id domain.ID, next time.Time) error {
	f, _, err := RouteFailureInTx(tx, id)
	if err != nil {
		return err
	}
	f.Next = next
	return putJSON(tx, routeFailureNamespace, routeFailureKey(id), f)
}
