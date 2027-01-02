// Package conformance supplies reusable contract cases independent of backends.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Clock is an explicitly advanced clock; tests never depend on scheduling sleeps.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

func NewClock() *Clock                   { return &Clock{now: time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)} }
func (c *Clock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *Clock) Advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

type StorageCase struct {
	Name  string
	Check func(storage.Store) error
}

func RunStorage(t *testing.T, factory func() storage.Store) {
	t.Helper()
	for _, c := range StorageCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(factory()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

var errRollback = errors.New("injected rollback")

func event(id domain.ID, now time.Time) domain.Event {
	return domain.Event{ID: id, Type: "test.changed.v1", Source: "test", DeliveryID: string(id), OccurredAt: now, ReceivedAt: now}
}
func transact(s storage.Store, c *Clock, fn func(storage.Tx) error) error {
	return s.Transact(context.Background(), storage.Guard{Now: c.Now()}, fn)
}
func seed(s storage.Store, c *Clock) error {
	return transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "work", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, RequestedBy: "test:alice", CorrelationKeys: []domain.CorrelationKey{{Source: "test", ExternalID: "thread"}}}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(event("trigger", c.Now())); err != nil {
			return err
		}
		return tx.PutExecution(domain.Execution{ID: "execution", WorkID: "work", ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}, 0)
	})
}
func wantError(got, want error) error {
	if !errors.Is(got, want) {
		return fmt.Errorf("got %v, want %v", got, want)
	}
	return nil
}
func StorageCases() []StorageCase {
	return []StorageCase{
		{"handoff_and_wait_outcomes", handoffAndWait},
		{"work_display_and_wait_description", displayAndDescription},
		{"recovery_inventory_and_execution_revision", inventoryAndExecutionCAS},
		{"wait_wake_and_timeout_cancellation", waitWakeAndTimerCancel},
		{"terminal_correlation_and_causation", terminalCorrelationAndCausation},
		{"event_identity_not_correlation", eventIdentity},
		{"event_actor_round_trip", eventActor},
		{"retired_event_keeps_identity_and_sequence", retiredEvents},
		{"erased_records_keep_their_place_and_lose_their_words", erasedRecords},
		{"acceptance_separate_from_routing", routeReplay},
		{"atomic_route_work_kv_timer", atomicRoute},
		{"correlation_revision_and_copy_isolation", workRevision},
		{"competing_correlation_owners", competingWork},
		{"competing_claims", competingClaims},
		{"lease_expiry_recovery_and_fencing", leaseFencing},
		{"lease_renew_release", leaseRenew},
		{"lease_renew_survives_clock_step_back", leaseRenewStepBack},
		{"lease_renewals_share_a_transaction", leaseRenewalsShared},
		{"work_changes_stamped_in_order_across_clock_step_back", workStampStepBack},
		{"terminal_work_cancellation_fences_worker", cancelFencing},
		{"timer_fire_rearm_rollback", timerRollback},
		{"one_shot_timer_and_duplicate_fire", oneShotTimer},
		{"wait_registration_atomic_with_park", waitRegistration},
		{"namespaced_kv_and_checkpoint_rollback", kvCheckpoint},
		{"context_cancellation_and_panic_rollback", cancelRollback},
		{"scope_parent_cycle_and_revision", scopeCycle},
		{"attempt_sequence_and_retry_exhaustion", attempts},
		{"per_work_routing_order", routingOrder},
		{"set_aside_event_holds_nothing_up", setAside},
		{"live_reads_follow_state", liveReads},
		{"work_events_follow_naming_and_routing", workEvents},
		{"event_scope_recorded_once_and_indexed", scopeEvents},
		{"type_events_follow_type_scope_cursor_and_limit", typeEvents},
		{"correlation_events_follow_key_cursor_and_limit", correlationEvents},
		{"event_queries_select_order_and_page", eventQueries},
		{"unrouted_input_follows_work_attempts_and_keys", unroutedInput},
		{"work_queries_select_order_page_and_count", workQueries},
		{"execution_queries_select_order_and_page", executionQueries},
		{"attempts_page_by_number", attemptPages},
		{"view_reads_committed_state_alongside_writes", viewAlongsideWrites},
		{"finished_attempt_takes_its_stopped_turns_artifacts", finishedArtifacts},
		{"referenced_artifacts_follow_attempts", referencedArtifacts},
		{"artifact_holders_follow_attempts", artifactHolders},
		{"sequences_visible_in_order_to_a_waiting_reader", sequenceVisibility},
		{"kv_prefixes_and_order_are_bytes", kvBytes},
		{"transient_aborts_commit_nothing_and_retry", transientAborts},
		{"audit_ledger_numbers_chains_and_pages", auditLedger},
		{"identifiers_are_utf8_without_nul", identifierText},
		{"identifiers_and_payloads_are_bounded", boundedInput},
		{"committed_changes_counted_once_and_reads_never", commitsCounted},
	}
}

// retiredEvents: an Event moved out of the live log (RetireEvent) still
// decides everything its identity decided. A redelivery is a duplicate, its
// ID stays taken, a new Event can cite it, its routing stays fixed, and the
// sequence never goes back past it even when it was the newest. Only the
// list reads and its payload lose it, and a rolled back retire changes
// nothing.
func retiredEvents(s storage.Store) error {
	c := NewClock()
	data := domain.Payload{Schema: "test.retired.v1", Data: []byte(`{"a":1}`)}
	var gone domain.AcceptedEvent
	if err := transact(s, c, func(tx storage.Tx) error {
		kept := event("kept", c.Now())
		if _, _, err := tx.AcceptEvent(kept); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(event("unrouted", c.Now())); err != nil {
			return err
		}
		e := event("gone", c.Now())
		e.Data = data
		var err error
		if gone, _, err = tx.AcceptEvent(e); err != nil {
			return err
		}
		if err = tx.MarkRouted("kept", "", "unmatched"); err != nil {
			return err
		}
		if err = tx.MarkRouted("gone", "", "unmatched"); err != nil {
			return err
		}
		if err = wantError(tx.RetireEvent("unrouted"), storage.ErrInvalid); err != nil {
			return fmt.Errorf("retiring an unrouted event: %w", err)
		}
		if err = wantError(tx.RetireEvent("missing"), storage.ErrNotFound); err != nil {
			return fmt.Errorf("retiring an unknown event: %w", err)
		}
		if err = tx.RetireEvent("gone"); err != nil {
			return err
		}
		return tx.RetireEvent("gone")
	}); err != nil {
		return err
	}
	checkTombstone := func(where string, got domain.AcceptedEvent) error {
		if !got.Retired || got.Event.ID != "gone" || got.Sequence != gone.Sequence || got.Disposition != "unmatched" || !got.Routed {
			return fmt.Errorf("tombstone %s: got %+v", where, got)
		}
		if got.Event.Data.Schema != "" || len(got.Event.Data.Data) != 0 {
			return fmt.Errorf("tombstone %s kept its payload", where)
		}
		return nil
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		if latest != gone.Sequence {
			return fmt.Errorf("sequence went backwards: latest %d after retiring %d", latest, gone.Sequence)
		}
		rows, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		typed, err := tx.TypeEvents("test.changed.v1", nil, 0, 0)
		if err != nil {
			return err
		}
		if len(rows) != 2 || len(typed) != 2 {
			return fmt.Errorf("retired event still listed: %d events, %d by type", len(rows), len(typed))
		}
		got, err := tx.Event("gone")
		if err != nil {
			return err
		}
		if err = checkTombstone("by Event", got); err != nil {
			return err
		}
		if got, err = tx.EventByDelivery("test", "gone"); err != nil {
			return err
		}
		if err = checkTombstone("by delivery", got); err != nil {
			return err
		}
		again := event("redelivered", c.Now())
		again.DeliveryID = "gone"
		dup, added, err := tx.AcceptEvent(again)
		if err != nil {
			return err
		}
		if added {
			return fmt.Errorf("redelivery accepted again after retiring")
		}
		if err = checkTombstone("on redelivery", dup); err != nil {
			return err
		}
		taken := event("gone", c.Now())
		taken.DeliveryID = "elsewhere"
		if _, _, err = tx.AcceptEvent(taken); !errors.Is(err, storage.ErrConflict) {
			return fmt.Errorf("retired ID reused: got %v, want conflict", err)
		}
		if err = tx.MarkRouted("gone", "", "unmatched"); err != nil {
			return fmt.Errorf("same route replayed on a tombstone: %w", err)
		}
		if err = wantError(tx.MarkRouted("gone", "", "dropped"), storage.ErrConflict); err != nil {
			return fmt.Errorf("tombstone routing changed: %w", err)
		}
		if err = tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		if err = wantError(tx.SetEventScope("gone", "scope"), storage.ErrConflict); err != nil {
			return fmt.Errorf("tombstone scope changed: %w", err)
		}
		child := event("child", c.Now())
		child.CausationID = "gone"
		next, added, err := tx.AcceptEvent(child)
		if err != nil {
			return fmt.Errorf("citing a retired cause: %w", err)
		}
		if !added || next.Sequence <= gone.Sequence {
			return fmt.Errorf("sequence went backwards: next %d after retired %d", next.Sequence, gone.Sequence)
		}
		return nil
	}); err != nil {
		return err
	}
	rollback := errors.New("roll back")
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.RetireEvent("kept"); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		return fmt.Errorf("retire in a failed transaction: %v", err)
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		got, err := tx.Event("kept")
		if err != nil {
			return err
		}
		if got.Retired {
			return fmt.Errorf("a rolled back retire was kept")
		}
		rows, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.Event.ID == "kept" {
				return nil
			}
		}
		return fmt.Errorf("a rolled back retire left the live log")
	}); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		held, err := tx.Tombstones(0, 0)
		if err != nil {
			return err
		}
		if len(held) != 1 || held[0].Event.ID != "gone" || !held[0].Retired || len(held[0].Event.Data.Data) != 0 {
			return fmt.Errorf("retired events: got %+v, want the one tombstone", held)
		}
		if held, err = tx.Tombstones(held[0].Sequence, 0); err != nil {
			return err
		}
		if len(held) != 0 {
			return fmt.Errorf("retired events after a cursor: got %+v, want none", held)
		}
		return nil
	}); err != nil {
		return err
	}
	return retiredReferences(s, c)
}

// retiredReferences: the records that name an Event hold when it is retired.
// A Timer can cite a retired cause but can't take its ID or delivery, an
// attempt whose trigger was retired can still be updated, a Wait can start at
// a boundary that is a retired Event's sequence, and one can be woken by a
// retired Event. It runs on retiredEvents' store, whose Event "gone" is
// retired and whose Scope "scope" exists.
func retiredReferences(s storage.Store, c *Clock) error {
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "work", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: "test", ExternalID: "thread"}}}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(event("trigger", c.Now())); err != nil {
			return err
		}
		if err := tx.PutExecution(domain.Execution{ID: "execution", WorkID: "work", ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(event("wake", c.Now())); err != nil {
			return err
		}
		for _, id := range []domain.ID{"trigger", "wake"} {
			if err := tx.MarkRouted(id, "", "unmatched"); err != nil {
				return err
			}
			if err := tx.RetireEvent(id); err != nil {
				return err
			}
		}
		fire := c.Now().Add(time.Hour)
		cited := event("timer-cited", c.Now())
		cited.CausationID = "gone"
		if err := tx.PutTimer(domain.Timer{ID: "cites", FireAt: fire, Event: cited}, 0); err != nil {
			return fmt.Errorf("timer citing a retired cause: %w", err)
		}
		sameID := event("gone", c.Now())
		sameID.DeliveryID = "timer-elsewhere"
		if err := wantError(tx.PutTimer(domain.Timer{ID: "same-id", FireAt: fire, Event: sameID}, 0), storage.ErrConflict); err != nil {
			return fmt.Errorf("timer reused a retired event ID: %w", err)
		}
		sameDelivery := event("timer-new", c.Now())
		sameDelivery.DeliveryID = "gone"
		if err := wantError(tx.PutTimer(domain.Timer{ID: "same-delivery", FireAt: fire, Event: sameDelivery}, 0), storage.ErrConflict); err != nil {
			return fmt.Errorf("timer reused a retired delivery: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	ref, err := claim(s, c)
	if err != nil {
		return fmt.Errorf("claiming an attempt whose trigger was retired: %w", err)
	}
	if err = s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, park); err != nil {
		return fmt.Errorf("updating an attempt whose trigger was retired: %w", err)
	}
	return transact(s, c, func(tx storage.Tx) error {
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		v, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		boundary := v
		boundary.ID, boundary.AfterSequence = "boundary", latest
		if err = tx.PutWait(boundary, 0); err != nil {
			return fmt.Errorf("wait at the boundary of a retired event: %w", err)
		}
		v.State, v.WakeEventID = domain.WaitWoken, "wake"
		if err = tx.PutWait(v, v.Revision); err != nil {
			return fmt.Errorf("wait woken by a retired event: %w", err)
		}
		return nil
	})
}

// finishedArtifacts: an attempt fenced while its turn ran takes the
// artifacts that turn wrote once its process stopped
// (PublishFinishedArtifacts), even after its Work is cancelled. They become
// its latest, those it held move to its earlier ones, and nothing else of
// the record changes. A running attempt, no refs, a duplicate ref and an
// unknown attempt are refused; the same refs again change nothing.
func finishedArtifacts(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if _, err := claim(s, c); err != nil {
		return err
	}
	first := []domain.ArtifactRef{{ID: "transcript-1", Size: 10, MediaType: "application/x-ndjson"}}
	second := []domain.ArtifactRef{{ID: "transcript-2", Size: 20, MediaType: "application/x-ndjson"}, {ID: "activity-2", Size: 5, MediaType: "text/plain"}}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := wantError(tx.PublishFinishedArtifacts("execution", first), storage.ErrInvalid); err != nil {
			return fmt.Errorf("finished artifacts: a running attempt: %w", err)
		}
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		x.State = domain.ExecutionCancelled
		return tx.PutExecution(x, x.Revision)
	}); err != nil {
		return err
	}
	var fenced domain.Execution
	c.Advance(time.Second)
	if err := transact(s, c, func(tx storage.Tx) error {
		var err error
		if fenced, err = tx.Execution("execution"); err != nil {
			return err
		}
		for _, q := range []struct {
			id    domain.ID
			refs  []domain.ArtifactRef
			want  error
			label string
		}{
			{"execution", nil, storage.ErrInvalid, "no refs"},
			{"execution", []domain.ArtifactRef{first[0], first[0]}, storage.ErrInvalid, "a duplicate ref"},
			{"execution", []domain.ArtifactRef{{Size: 1}}, storage.ErrInvalid, "a ref without an ID"},
			{"missing", first, storage.ErrNotFound, "an unknown attempt"},
		} {
			if err := wantError(tx.PublishFinishedArtifacts(q.id, q.refs), q.want); err != nil {
				return fmt.Errorf("finished artifacts: %s: %w", q.label, err)
			}
		}
		return tx.PublishFinishedArtifacts("execution", first)
	}); err != nil {
		return err
	}
	check := func(label string, revision domain.Revision, latest, earlier []domain.ArtifactRef) error {
		return transact(s, c, func(tx storage.Tx) error {
			x, err := tx.Execution("execution")
			if err != nil {
				return err
			}
			if !slices.Equal(x.Artifacts, latest) || !slices.Equal(x.EarlierArtifacts, earlier) {
				return fmt.Errorf("finished artifacts: %s: artifacts %+v, earlier %+v; want %+v, %+v", label, x.Artifacts, x.EarlierArtifacts, latest, earlier)
			}
			if x.Revision != revision || x.State != fenced.State || x.Outcome != nil || x.Lease != fenced.Lease || x.FinishedAt == nil || !x.FinishedAt.Equal(*fenced.FinishedAt) {
				return fmt.Errorf("finished artifacts: %s changed the record: %+v, was %+v", label, x, fenced)
			}
			return nil
		})
	}
	if err := check("the stopped turn's transcript", fenced.Revision+1, first, nil); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error { return tx.PublishFinishedArtifacts("execution", first) }); err != nil {
		return err
	}
	if err := check("the same refs again", fenced.Revision+1, first, nil); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		if err = tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		return tx.PublishFinishedArtifacts("execution", second)
	}); err != nil {
		return fmt.Errorf("finished artifacts: after the Work's cancel: %w", err)
	}
	return check("a later turn's after the Work's cancel", fenced.Revision+2, second, first)
}

// referencedArtifacts: ReferencedArtifacts reports exactly the asked-for
// IDs some attempt references, latest or earlier, once each and in byte
// order, through a transaction and a View; a rolled-back attachment
// references nothing. An empty ID and an oversized query are refused.
func referencedArtifacts(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if _, err := claim(s, c); err != nil {
		return err
	}
	latest := domain.ArtifactRef{ID: "b-latest", Size: 2, MediaType: "text/plain"}
	earlier := domain.ArtifactRef{ID: "a-earlier", Size: 1, MediaType: "text/plain"}
	// The query asks for refs out of order, an orphan, a repeat and IDs
	// that only share a prefix with a referenced one.
	query := []string{"b-latest", "orphan", "a-earlier", "b-latest", "a-", "b-latest-2"}
	referenced := func(label string, want ...string) error {
		ask := func(tx storage.Tx) error {
			got, err := tx.ReferencedArtifacts(query)
			if err != nil {
				return err
			}
			if !slices.Equal(got, want) {
				return fmt.Errorf("referenced artifacts: %s: got %q, want %q", label, got, want)
			}
			return nil
		}
		if err := transact(s, c, ask); err != nil {
			return err
		}
		return storage.View(context.Background(), s, c.Now(), ask)
	}
	if err := referenced("before any is attached"); err != nil {
		return err
	}
	attach := func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		x.State = domain.ExecutionCancelled
		x.Artifacts = []domain.ArtifactRef{earlier}
		return tx.PutExecution(x, x.Revision)
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := attach(tx); err != nil {
			return err
		}
		return errRollback
	}); !errors.Is(err, errRollback) {
		return fmt.Errorf("referenced artifacts: rollback: %v", err)
	}
	if err := referenced("after a rolled-back attachment"); err != nil {
		return err
	}
	if err := transact(s, c, attach); err != nil {
		return err
	}
	if err := referenced("an attempt's latest", "a-earlier"); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		return tx.PublishFinishedArtifacts("execution", []domain.ArtifactRef{latest})
	}); err != nil {
		return err
	}
	if err := referenced("one latest and one earlier", "a-earlier", "b-latest"); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		if got, err := tx.ReferencedArtifacts(nil); err != nil || len(got) != 0 {
			return fmt.Errorf("referenced artifacts: an empty query: %q, %v", got, err)
		}
		if _, err := tx.ReferencedArtifacts([]string{"a-earlier", ""}); !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("referenced artifacts: an empty ID: got %v, want %v", err, storage.ErrInvalid)
		}
		oversized := make([]string, storage.MaxReferenceQuery+1)
		for i := range oversized {
			oversized[i] = fmt.Sprintf("id-%d", i)
		}
		if _, err := tx.ReferencedArtifacts(oversized); !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("referenced artifacts: an oversized query: got %v, want %v", err, storage.ErrInvalid)
		}
		return nil
	})
}

// artifactHolders: ArtifactHolders names every attempt holding an ID, as
// its latest or earlier artifact, in ID order, none for an ID no attempt
// holds, and refuses an empty ID.
func artifactHolders(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if _, err := claim(s, c); err != nil {
		return err
	}
	first := domain.ArtifactRef{ID: "first", Size: 1, MediaType: "text/plain"}
	second := domain.ArtifactRef{ID: "second", Size: 1, MediaType: "text/plain"}
	if err := transact(s, c, func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		x.State, x.Artifacts = domain.ExecutionCancelled, []domain.ArtifactRef{first}
		if err = tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		// A second attempt, of another Work, holds the same ID.
		if err = tx.PutWork(domain.Work{ID: "other-work", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		if err = tx.PutExecution(domain.Execution{ID: "other-execution", WorkID: "other-work", ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}, 0); err != nil {
			return err
		}
		other, err := tx.Execution("other-execution")
		if err != nil {
			return err
		}
		other.State, other.Artifacts = domain.ExecutionCancelled, []domain.ArtifactRef{first}
		return tx.PutExecution(other, other.Revision)
	}); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		return tx.PublishFinishedArtifacts("execution", []domain.ArtifactRef{second})
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		for id, want := range map[string][]domain.ID{"first": {"execution", "other-execution"}, "second": {"execution"}} {
			if got, err := tx.ArtifactHolders(id); err != nil || !slices.Equal(got, want) {
				return fmt.Errorf("artifact holders of %s: %v, %v, want %v", id, got, err, want)
			}
		}
		if got, err := tx.ArtifactHolders("orphan"); err != nil || len(got) != 0 {
			return fmt.Errorf("artifact holders of an orphan: %v, %v", got, err)
		}
		if _, err := tx.ArtifactHolders(""); !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("artifact holders of an empty ID: got %v, want %v", err, storage.ErrInvalid)
		}
		return nil
	})
}

// eventActor checks that an Event's Actor, the client it acted through
// (Via), the traceparent of its request, whether it revises an item and whether
// only a route may make it input, part of its immutable envelope, survive
// acceptance and every read, in the accepting transaction and after.
func eventActor(s storage.Store) error {
	c := NewClock()
	e := event("acted", c.Now())
	e.Actor, e.Via = "operator:alice", "operator:acme-ui"
	e.TraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	e.Revises, e.RouteOnly = true, true
	check := func(where string, got domain.AcceptedEvent) error {
		if got.Event.Actor != e.Actor {
			return fmt.Errorf("event actor lost %s: got %q, want %q", where, got.Event.Actor, e.Actor)
		}
		if got.Event.Via != e.Via {
			return fmt.Errorf("event via lost %s: got %q, want %q", where, got.Event.Via, e.Via)
		}
		if got.Event.TraceParent != e.TraceParent {
			return fmt.Errorf("event traceparent lost %s: got %q, want %q", where, got.Event.TraceParent, e.TraceParent)
		}
		if !got.Event.Revises {
			return fmt.Errorf("event revises lost %s", where)
		}
		if !got.Event.RouteOnly {
			return fmt.Errorf("event route-only lost %s", where)
		}
		return nil
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		accepted, _, err := tx.AcceptEvent(e)
		if err != nil {
			return err
		}
		return check("on acceptance", accepted)
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		got, err := tx.Event(e.ID)
		if err != nil {
			return err
		}
		if err = check("by Event", got); err != nil {
			return err
		}
		rows, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return fmt.Errorf("events: got %d, want 1", len(rows))
		}
		if err = check("by Events", rows[0]); err != nil {
			return err
		}
		dup, added, err := tx.AcceptEvent(event("acted", c.Now()))
		if err != nil {
			return err
		}
		if added {
			return fmt.Errorf("duplicate delivery accepted")
		}
		return check("on a duplicate delivery", dup)
	})
}
func eventIdentity(s storage.Store) error {
	c := NewClock()
	return transact(s, c, func(tx storage.Tx) error {
		key := domain.CorrelationKey{Source: "test", ExternalID: "thread"}
		e := event("a", c.Now())
		e.CorrelationKey = &key
		first, added, err := tx.AcceptEvent(e)
		if err != nil {
			return err
		}
		if !added {
			return fmt.Errorf("first delivery not accepted")
		}
		duplicate := e
		duplicate.ID = "other-id"
		duplicate.Data = domain.Payload{}
		duplicate.CorrelationKey = &domain.CorrelationKey{Source: "test", ExternalID: "different"}
		old, added, err := tx.AcceptEvent(duplicate)
		if err != nil {
			return err
		}
		if added || old.Event.ID != first.Event.ID || old.Event.CorrelationKey.ExternalID != "thread" {
			return fmt.Errorf("duplicate delivery was accepted or mutated")
		}
		e.ID = "b"
		e.DeliveryID = "second"
		if _, added, err = tx.AcceptEvent(e); err != nil {
			return err
		}
		if !added {
			return fmt.Errorf("shared correlation deduplicated distinct event")
		}
		e.ID = "c"
		e.Source = "another-source"
		if _, added, err = tx.AcceptEvent(e); err != nil {
			return err
		}
		if !added {
			return fmt.Errorf("delivery identity lost source namespace")
		}
		rows, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		if len(rows) != 3 {
			return fmt.Errorf("got %d events, want 3", len(rows))
		}
		for i, row := range rows {
			if i > 0 && row.Sequence <= rows[i-1].Sequence {
				return fmt.Errorf("acceptance order not monotonic")
			}
		}
		page, err := tx.Events(rows[0].Sequence, 1)
		if err != nil {
			return err
		}
		if len(page) != 1 || page[0].Event.ID != "b" {
			return fmt.Errorf("event pagination skipped or duplicated records")
		}
		if latest, err := tx.LatestSequence(); err != nil || latest != rows[2].Sequence {
			return fmt.Errorf("latest sequence %d, want %d: %v", latest, rows[2].Sequence, err)
		}
		if found, err := tx.EventByDelivery("another-source", "second"); err != nil || found.Event.ID != "c" {
			return fmt.Errorf("delivery lookup lost source namespace: %v", err)
		}
		if err := wantError(func() error { _, err := tx.EventByDelivery("test", "missing"); return err }(), storage.ErrNotFound); err != nil {
			return err
		}
		e.ID = "b"
		e.DeliveryID = "third"
		return wantError(func() error { _, _, err := tx.AcceptEvent(e); return err }(), storage.ErrConflict)
	})
}
func hasEvent(events []domain.AcceptedEvent, id domain.ID) bool {
	for _, a := range events {
		if a.Event.ID == id {
			return true
		}
	}
	return false
}
func routeReplay(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.MarkRouted("trigger", "work", "queue"); err != nil {
			return err
		}
		return errRollback
	})
	if err := wantError(err, errRollback); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		a, err := tx.Event("trigger")
		if err != nil {
			return err
		}
		if a.Routed {
			return fmt.Errorf("route rollback lost replay checkpoint")
		}
		unrouted, err := tx.UnroutedEvents(0, 0)
		if err != nil {
			return err
		}
		if !hasEvent(unrouted, "trigger") {
			return fmt.Errorf("unrouted events omitted an unrouted event")
		}
		if err := tx.MarkRouted("trigger", "work", "queue"); err != nil {
			return err
		}
		if err := tx.MarkRouted("trigger", "work", "queue"); err != nil {
			return err
		}
		if unrouted, err = tx.UnroutedEvents(0, 0); err != nil {
			return err
		}
		if hasEvent(unrouted, "trigger") {
			return fmt.Errorf("unrouted events kept a routed event")
		}
		if err := wantError(tx.MarkRouted("trigger", "work", "drop"), storage.ErrConflict); err != nil {
			return err
		}
		a, _ = tx.Event("trigger")
		if a.Event.WorkID != "" || a.RoutedWorkID != "work" {
			return fmt.Errorf("routing mutated immutable event or lost association")
		}
		return nil
	})
}
func atomicRoute(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	mutate := func(tx storage.Tx) error {
		e := event("new", c.Now())
		if _, _, err := tx.AcceptEvent(e); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "child", Kind: "test.child", ScopeID: "scope", State: domain.WorkReady, ParentID: "work", CorrelationKeys: []domain.CorrelationKey{{Source: "test", ExternalID: "child"}}}, 0); err != nil {
			return err
		}
		if err := tx.Put("test", "checkpoint", []byte("new")); err != nil {
			return err
		}
		if err := tx.PutTimer(domain.Timer{ID: "timer", FireAt: c.Now(), Event: event("timer-event", c.Now())}, 0); err != nil {
			return err
		}
		return tx.MarkRouted("new", "child", "created")
	}
	err := transact(s, c, func(tx storage.Tx) error {
		if err := mutate(tx); err != nil {
			return err
		}
		return errRollback
	})
	if err := wantError(err, errRollback); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if _, err := tx.Event("new"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("event leaked from rollback")
		}
		if _, err := tx.WorkByCorrelation(domain.CorrelationKey{Source: "test", ExternalID: "child"}); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("correlation leaked from rollback")
		}
		if _, err := tx.Get("test", "checkpoint"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("KV leaked from rollback")
		}
		if _, err := tx.Timer("timer"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("timer leaked from rollback")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := transact(s, c, mutate); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Work("child")
		if err != nil {
			return err
		}
		a, err := tx.Event("new")
		if err != nil {
			return err
		}
		if w.ParentID != "work" || !a.Routed {
			return fmt.Errorf("route commit incomplete")
		}
		_, err = tx.Get("test", "checkpoint")
		if err != nil {
			return err
		}
		_, err = tx.Timer("timer")
		return err
	})
}
func workRevision(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	var stale domain.Work
	if err := transact(s, c, func(tx storage.Tx) error {
		var err error
		stale, err = tx.Work("work")
		if err != nil {
			return err
		}
		w := stale
		w.CorrelationKeys = append(w.CorrelationKeys, domain.CorrelationKey{Source: "test", ExternalID: "second"})
		return tx.PutWork(w, w.Revision)
	}); err != nil {
		return err
	}
	c.Advance(time.Minute)
	return transact(s, c, func(tx storage.Tx) error {
		if err := wantError(tx.PutWork(stale, stale.Revision), storage.ErrConflict); err != nil {
			return err
		}
		w, err := tx.WorkByCorrelation(domain.CorrelationKey{Source: "test", ExternalID: "second"})
		if err != nil {
			return err
		}
		w.CorrelationKeys[0].ExternalID = "mutated"
		fresh, _ := tx.Work("work")
		if fresh.CorrelationKeys[0].ExternalID != "thread" {
			return fmt.Errorf("read alias mutated stored work")
		}
		if fresh.Revision != 2 || !fresh.CreatedAt.Equal(fresh.UpdatedAt) {
			return fmt.Errorf("revision/timestamp creation contract violated")
		}
		fresh.State = domain.WorkRunning
		if err := tx.PutWork(fresh, fresh.Revision); err != nil {
			return err
		}
		fresh, _ = tx.Work("work")
		if !fresh.UpdatedAt.Equal(c.Now()) || !fresh.CreatedAt.Before(fresh.UpdatedAt) {
			return fmt.Errorf("update timestamp not assigned")
		}
		return nil
	})
}
func competingWork(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return raceTransactions(s, c, func(tx storage.Tx, i int) error {
		return tx.PutWork(domain.Work{ID: domain.ID(fmt.Sprint("candidate", i)), Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: "test", ExternalID: "new-key"}}}, 0)
	}, storage.ErrConflict)
}
func raceTransactions(s storage.Store, c *Clock, fn func(storage.Tx, int) error, loser error) error {
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func(i int) { <-start; results <- transact(s, c, func(tx storage.Tx) error { return fn(tx, i) }) }(i)
	}
	close(start)
	wins, losses := 0, 0
	for i := 0; i < 2; i++ {
		err := <-results
		if err == nil {
			wins++
		} else if errors.Is(err, loser) {
			losses++
		} else {
			return err
		}
	}
	if wins != 1 || losses != 1 {
		return fmt.Errorf("concurrent operations: %d winners, %d rejected; want one each", wins, losses)
	}
	return nil
}
func competingClaims(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return raceTransactions(s, c, func(tx storage.Tx, i int) error {
		_, err := tx.Claim("execution", fmt.Sprint("owner", i), time.Minute)
		return err
	}, storage.ErrClaimed)
}
func claim(s storage.Store, c *Clock) (domain.LeaseRef, error) {
	var ref domain.LeaseRef
	err := transact(s, c, func(tx storage.Tx) error {
		var err error
		ref, err = tx.Claim("execution", "worker", time.Minute)
		return err
	})
	return ref, err
}
func leaseFencing(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	old, err := claim(s, c)
	if err != nil {
		return err
	}
	c.Advance(time.Minute)
	if err := wantError(s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &old}, func(tx storage.Tx) error { return tx.Put("test", "stale", nil) }), storage.ErrLeaseLost); err != nil {
		return err
	}
	fresh, err := claim(s, c)
	if err != nil {
		return err
	}
	if fresh.Epoch <= old.Epoch {
		return fmt.Errorf("recovery reused fence epoch")
	}
	if err := wantError(s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &old}, func(tx storage.Tx) error { return tx.Put("test", "stale", nil) }), storage.ErrLeaseLost); err != nil {
		return err
	}
	return s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &fresh}, func(tx storage.Tx) error {
		if err := wantError(tx.Renew(old, time.Minute), storage.ErrLeaseLost); err != nil {
			return err
		}
		if err := wantError(tx.Release(old), storage.ErrLeaseLost); err != nil {
			return err
		}
		if _, err := tx.Get("test", "stale"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("stale authority wrote KV")
		}
		return tx.Put("test", "fresh", []byte("ok"))
	})
}

// leaseRenewStepBack: a wall clock stepped back while the lease is held
// (an NTP correction, a VM resume) neither fails the renewal nor shortens
// the stored expiry, so the holder keeps its authority.
// workStampStepBack: a Work written after the clock steps back carries an
// UpdatedAt no earlier than any already stored, so a reader that lists
// Work changed since the latest change it saw (storage.LiveOrChanged)
// still finds it (#707). Claiming the Work stamps it the same way.
func workStampStepBack(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	var seen time.Time
	if err := transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		seen = w.UpdatedAt
		return err
	}); err != nil {
		return err
	}
	c.Advance(-time.Hour)
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "later", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		_, err := tx.Claim("execution", "worker", time.Minute)
		return err
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		changed, err := tx.QueryWorks(storage.WorkQuery{UpdatedSince: seen})
		if err != nil {
			return err
		}
		got := map[domain.ID]bool{}
		for _, w := range changed {
			got[w.ID] = true
			if w.UpdatedAt.Before(seen) {
				return fmt.Errorf("work %s written after the clock stepped back is stamped %s, before %s already seen", w.ID, w.UpdatedAt, seen)
			}
		}
		if !got["later"] || !got["work"] {
			return fmt.Errorf("work changed after the clock stepped back is not listed as changed since %s: %v", seen, got)
		}
		if later, err := tx.Work("later"); err != nil || !later.CreatedAt.Equal(later.UpdatedAt) {
			return fmt.Errorf("new work's creation and change differ: %+v %v", later, err)
		}
		return nil
	})
}

func leaseRenewStepBack(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	ref, err := claim(s, c)
	if err != nil {
		return err
	}
	held := c.Now().Add(time.Minute)
	c.Advance(-30 * time.Second)
	if err := s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(tx storage.Tx) error { return tx.Renew(ref, time.Minute) }); err != nil {
		return fmt.Errorf("renewal after clock step back: %w", err)
	}
	var expires time.Time
	if err := transact(s, c, func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		expires = x.Lease.ExpiresAt
		return err
	}); err != nil {
		return err
	}
	if expires.Before(held) {
		return fmt.Errorf("renewal after clock step back shortened the lease to %s, held until %s", expires, held)
	}
	c.Advance(time.Minute)
	if err := s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(tx storage.Tx) error { return tx.Renew(ref, time.Minute) }); err != nil {
		return fmt.Errorf("renewal once the clock caught up: %w", err)
	}
	return nil
}

// leaseRenewalsShared: a host renews the leases of every attempt it holds
// in one transaction between them, with no lease of its own in the Guard
// (#1033). Each Renew authorizes its own lease, and one it refuses (a
// lease lost) writes nothing and leaves the transaction usable, so the
// other renewals in it commit.
func leaseRenewalsShared(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "other", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		return tx.PutExecution(domain.Execution{ID: "lapsed", WorkID: "other", ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}, 0)
	}); err != nil {
		return err
	}
	var held, lapsed domain.LeaseRef
	if err := transact(s, c, func(tx storage.Tx) (err error) {
		if held, err = tx.Claim("execution", "worker", time.Minute); err != nil {
			return err
		}
		lapsed, err = tx.Claim("lapsed", "worker", 30*time.Second)
		return err
	}); err != nil {
		return err
	}
	c.Advance(45 * time.Second)
	var refused error
	if err := transact(s, c, func(tx storage.Tx) error {
		if refused = tx.Renew(lapsed, time.Minute); refused == nil {
			return nil
		}
		return tx.Renew(held, time.Minute)
	}); err != nil {
		return fmt.Errorf("renewals sharing a transaction: a lease's renewal after another's was refused: %w", err)
	}
	if err := wantError(refused, storage.ErrLeaseLost); err != nil {
		return fmt.Errorf("renewals sharing a transaction: renewing a lapsed lease: %w", err)
	}
	return transact(s, c, func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		if want := c.Now().Add(time.Minute); !x.Lease.ExpiresAt.Equal(want) {
			return fmt.Errorf("renewals sharing a transaction: the held lease expires at %s, want %s", x.Lease.ExpiresAt, want)
		}
		y, err := tx.Execution("lapsed")
		if err != nil {
			return err
		}
		if y.Lease.ExpiresAt.After(c.Now()) {
			return fmt.Errorf("renewals sharing a transaction: the lapsed lease was renewed to %s", y.Lease.ExpiresAt)
		}
		return nil
	})
}
func leaseRenew(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	ref, err := claim(s, c)
	if err != nil {
		return err
	}
	c.Advance(30 * time.Second)
	if err := transact(s, c, func(tx storage.Tx) error { return tx.Renew(ref, time.Minute) }); err != nil {
		return err
	}
	c.Advance(30 * time.Second)
	if err := s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(tx storage.Tx) error { return tx.Release(ref) }); err != nil {
		return err
	}
	if err := wantError(s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(storage.Tx) error { return nil }), storage.ErrLeaseLost); err != nil {
		return err
	}
	fresh, err := claim(s, c)
	if err != nil {
		return err
	}
	if fresh.Epoch <= ref.Epoch {
		return fmt.Errorf("release/reclaim reused fence")
	}
	return nil
}
func cancelFencing(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	ref, err := claim(s, c)
	if err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	}); err != nil {
		return err
	}
	return wantError(s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(tx storage.Tx) error { return tx.Put("test", "late-result", nil) }), storage.ErrLeaseLost)
}
func timerRollback(s storage.Store) error {
	c := NewClock()
	current := domain.Timer{ID: "timer", FireAt: c.Now(), Event: event("tick-1", c.Now())}
	if err := transact(s, c, func(tx storage.Tx) error { return tx.PutTimer(current, 0) }); err != nil {
		return err
	}
	next := current
	next.FireAt = c.Now().Add(time.Hour)
	next.Event = event("tick-2", c.Now())
	err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.FireTimer("timer", 1, &next); err != nil {
			return err
		}
		if err := tx.Put("schedule", "cursor", []byte("2")); err != nil {
			return err
		}
		return errRollback
	})
	if err := wantError(err, errRollback); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		v, err := tx.Timer("timer")
		if err != nil {
			return err
		}
		if v.Event.ID != "tick-1" || v.Revision != 1 || eventCount(tx) != 0 {
			return fmt.Errorf("fire/rearm rollback was not atomic")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error { return tx.FireTimer("timer", 1, &next) }); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		v, err := tx.Timer("timer")
		if err != nil {
			return err
		}
		if v.Event.ID != "tick-2" || v.Revision != 2 {
			return fmt.Errorf("timer not rearmed")
		}
		e, err := tx.Event("tick-1")
		if err != nil {
			return err
		}
		if !e.Event.OccurredAt.Equal(current.FireAt) {
			return fmt.Errorf("timer occurrence time changed")
		}
		if err := wantError(tx.FireTimer("timer", 1, &next), storage.ErrConflict); err != nil {
			return err
		}
		return wantError(tx.FireTimer("timer", 2, nil), storage.ErrInvalid)
	})
}
func oneShotTimer(s storage.Store) error {
	c := NewClock()
	return transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutTimer(domain.Timer{ID: "once", FireAt: c.Now(), Event: event("once", c.Now())}, 0); err != nil {
			return err
		}
		if err := tx.FireTimer("once", 1, nil); err != nil {
			return err
		}
		if err := wantError(tx.FireTimer("once", 1, nil), storage.ErrNotFound); err != nil {
			return err
		}
		if eventCount(tx) != 1 {
			return fmt.Errorf("one-shot timer duplicated")
		}
		return nil
	})
}
func park(tx storage.Tx) error {
	x, err := tx.Execution("execution")
	if err != nil {
		return err
	}
	x.State = domain.ExecutionParked
	x.Outcome = &domain.Outcome{Kind: domain.OutcomeWaiting}
	if err := tx.PutExecution(x, x.Revision); err != nil {
		return err
	}
	w, err := tx.Work("work")
	if err != nil {
		return err
	}
	w.State = domain.WorkRunning
	if err := tx.PutWork(w, w.Revision); err != nil {
		return err
	}
	w, err = tx.Work("work")
	if err != nil {
		return err
	}
	w.State = domain.WorkWaiting
	if err := tx.PutWork(w, w.Revision); err != nil {
		return err
	}
	return tx.PutWait(domain.Wait{State: domain.WaitActive, ID: "wait", WorkID: "work", ExecutionID: "execution", Match: domain.EventMatch{Keys: w.CorrelationKeys, Types: []string{"test.changed.v1"}}, AfterSequence: 1}, 0)
}
func waitRegistration(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	ref, err := claim(s, c)
	if err != nil {
		return err
	}
	err = s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(tx storage.Tx) error {
		if err := park(tx); err != nil {
			return err
		}
		return errRollback
	})
	if err := wantError(err, errRollback); err != nil {
		return err
	}
	if err := s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, park); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		work, err := tx.Work("work")
		if err != nil {
			return err
		}
		if x.State != domain.ExecutionParked || x.Lease.Owner != "" || work.State != domain.WorkWaiting || w.AfterSequence != 1 {
			return fmt.Errorf("park/wait registration not atomic")
		}
		bad := w
		bad.ID = "foreign-wait"
		bad.Match.Keys = []domain.CorrelationKey{{Source: "test", ExternalID: "foreign"}}
		return wantError(tx.PutWait(bad, 0), storage.ErrInvalid)
	})
}
func kvCheckpoint(s storage.Store) error {
	c := NewClock()
	if err := transact(s, c, func(tx storage.Tx) error {
		for _, key := range []string{"observation/b", "observation/a", "cursor"} {
			if err := tx.Put("ingress.scope", key, []byte(key)); err != nil {
				return err
			}
		}
		if err := tx.Put("other", "cursor", []byte("isolated")); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.Delete("ingress.scope", "cursor"); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(event("diff", c.Now())); err != nil {
			return err
		}
		return errRollback
	})
	if err := wantError(err, errRollback); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		b, err := tx.Get("ingress.scope", "cursor")
		if err != nil {
			return err
		}
		if string(b) != "cursor" {
			return fmt.Errorf("checkpoint advanced without events")
		}
		b[0] = 'X'
		b, _ = tx.Get("ingress.scope", "cursor")
		if string(b) != "cursor" {
			return fmt.Errorf("KV read alias")
		}
		rows, err := tx.List("ingress.scope", "observation/")
		if err != nil {
			return err
		}
		if len(rows) != 2 || rows[0].Key != "observation/a" || rows[1].Key != "observation/b" {
			return fmt.Errorf("prefix scan not isolated and sorted")
		}
		other, err := tx.Get("other", "cursor")
		if err != nil {
			return err
		}
		if string(other) != "isolated" {
			return fmt.Errorf("namespace collision")
		}
		if err := wantError(tx.Put("", "key", nil), storage.ErrInvalid); err != nil {
			return err
		}
		if eventCount(tx) != 0 {
			return fmt.Errorf("diff event leaked")
		}
		return tx.Delete("ingress.scope", "missing")
	})
}
func cancelRollback(s storage.Store) error {
	c := NewClock()
	ctx, cancel := context.WithCancel(context.Background())
	err := s.Transact(ctx, storage.Guard{Now: c.Now()}, func(tx storage.Tx) error {
		if err := tx.Put("test", "cancelled", nil); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if err := wantError(err, context.Canceled); err != nil {
		return err
	}
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		_ = transact(s, c, func(tx storage.Tx) error {
			if err := tx.Put("test", "panic", nil); err != nil {
				return err
			}
			panic("rollback")
		})
	}()
	if !panicked {
		return fmt.Errorf("callback panic swallowed")
	}
	return transact(s, c, func(tx storage.Tx) error {
		for _, k := range []string{"cancelled", "panic"} {
			if _, err := tx.Get("test", k); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("%s transaction leaked", k)
			}
		}
		return nil
	})
}
func scopeCycle(s storage.Store) error {
	c := NewClock()
	return transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "parent", Name: "parent"}, 0); err != nil {
			return err
		}
		if err := tx.PutScope(domain.Scope{ID: "child", Name: "child", ParentID: "parent"}, 0); err != nil {
			return err
		}
		parent, err := tx.Scope("parent")
		if err != nil {
			return err
		}
		parent.ParentID = "child"
		if err := wantError(tx.PutScope(parent, parent.Revision), storage.ErrInvalid); err != nil {
			return err
		}
		return wantError(tx.PutScope(parent, 99), storage.ErrConflict)
	})
}
func attempts(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if _, err := claim(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		// A failed attempt does not implicitly fail its objective.
		x.State = domain.ExecutionFailed
		x.Outcome = &domain.Outcome{Kind: domain.OutcomeFailed, Summary: "retryable"}
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		if w.State.Terminal() {
			return fmt.Errorf("attempt failure terminated Work")
		}
		next := domain.Execution{ID: "next", WorkID: "work", Attempt: 3, ExecutorBinding: "shell", State: domain.ExecutionPending, TriggerID: "trigger"}
		if err := wantError(tx.PutExecution(next, 0), storage.ErrConflict); err != nil {
			return err
		}
		next.Attempt = 2
		if err := tx.PutExecution(next, 0); err != nil {
			return err
		}
		if _, err := tx.Claim("next", "worker", time.Minute); err != nil {
			return err
		}
		x, err = tx.Execution("next")
		if err != nil {
			return err
		}
		x.State = domain.ExecutionFailed
		x.Outcome = &domain.Outcome{Kind: domain.OutcomeFailed}
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		w.State = domain.WorkFailed
		if err := tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		w, err = tx.Work("work")
		if err != nil {
			return err
		}
		w.State = domain.WorkReady
		if err := wantError(tx.PutWork(w, w.Revision), storage.ErrInvalid); err != nil {
			return err
		}
		next.ID = "third"
		next.Attempt = 3
		return wantError(tx.PutExecution(next, 0), storage.ErrInvalid)
	})
}
func routingOrder(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		first := event("first", c.Now())
		first.CorrelationKey = &domain.CorrelationKey{Source: "test", ExternalID: "thread"}
		if _, _, err := tx.AcceptEvent(first); err != nil {
			return err
		}
		second := first
		second.ID = "second"
		second.DeliveryID = "second"
		if _, _, err := tx.AcceptEvent(second); err != nil {
			return err
		}
		if err := wantError(tx.MarkRouted("second", "work", "queue"), storage.ErrConflict); err != nil {
			return err
		}
		// Uncorrelated trigger is not globally ahead of independent per-work routes.
		if err := tx.MarkRouted("first", "work", "queue"); err != nil {
			return err
		}
		return tx.MarkRouted("second", "work", "drop")
	})
}

// setAside: an unrouted Event set aside for its Work no longer holds back that
// Work's later input, stays unrouted and in the Work's history until it is
// routed, and is then routed like any other. Only the Event set aside is let
// past: an earlier one still holds.
func setAside(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	key := domain.CorrelationKey{Source: "test", ExternalID: "thread"}
	if err := transact(s, c, func(tx storage.Tx) error {
		for _, id := range []domain.ID{"first", "second", "third", "named"} {
			e := event(id, c.Now())
			if id == "named" {
				e.WorkID = "work"
			} else {
				e.CorrelationKey = &key
			}
			if _, _, err := tx.AcceptEvent(e); err != nil {
				return err
			}
		}
		if err := tx.SetAside("second", "work"); err != nil {
			return fmt.Errorf("set aside: %w", err)
		}
		if err := wantError(tx.MarkRouted("third", "work", "queue"), storage.ErrConflict); err != nil {
			return fmt.Errorf("an earlier event that was not set aside: %w", err)
		}
		return tx.SetAside("first", "work")
	}); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.MarkRouted("third", "work", "queue"); err != nil {
			return fmt.Errorf("an event set aside held later input: %w", err)
		}
		if err := tx.SetAside("named", "work"); err != nil {
			return err
		}
		for _, id := range []domain.ID{"first", "second", "named"} {
			if a, err := tx.Event(id); err != nil || a.Routed || a.RoutedWorkID != "work" || a.Disposition != storage.DispositionUnanswered {
				return fmt.Errorf("set aside as %+v, %v", a, err)
			}
		}
		reads := map[string]func() ([]domain.AcceptedEvent, error){
			"unrouted events": func() ([]domain.AcceptedEvent, error) { return tx.UnroutedEvents(0, 0) },
			"unrouted input": func() ([]domain.AcceptedEvent, error) {
				return tx.UnroutedInput(storage.InputTarget{Work: "work", Keys: []domain.CorrelationKey{key}}, 0, 0)
			},
			"work events": func() ([]domain.AcceptedEvent, error) { return tx.WorkEvents("work", 0, 0) },
		}
		for name, read := range reads {
			events, err := read()
			if err != nil {
				return err
			}
			for _, id := range []domain.ID{"first", "second", "named"} {
				if !slices.ContainsFunc(events, func(a domain.AcceptedEvent) bool { return a.Event.ID == id }) {
					return fmt.Errorf("%s leave out %s, which is set aside", name, id)
				}
			}
		}
		if err := tx.SetAside("first", "work"); err != nil {
			return fmt.Errorf("set aside twice: %w", err)
		}
		for name, got := range map[string]error{"a routed event": wantError(tx.SetAside("third", "work"), storage.ErrConflict),
			"no work": wantError(tx.SetAside("first", ""), storage.ErrInvalid), "an unknown work": wantError(tx.SetAside("first", "missing"), storage.ErrNotFound),
			"an unknown event": wantError(tx.SetAside("missing", "work"), storage.ErrNotFound), "retiring one": wantError(tx.RetireEvent("first"), storage.ErrInvalid)} {
			if got != nil {
				return fmt.Errorf("setting aside, %s: %w", name, got)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		for id, to := range map[domain.ID]struct {
			work        domain.ID
			disposition string
		}{"first": {"work", "queue"}, "second": {"", "unmatched"}} {
			if err := tx.MarkRouted(id, to.work, to.disposition); err != nil {
				return fmt.Errorf("routing %s once it was set aside: %w", id, err)
			}
			if a, err := tx.Event(id); err != nil || !a.Routed || a.RoutedWorkID != to.work || a.Disposition != to.disposition {
				return fmt.Errorf("routed after it was set aside as %+v, %v", a, err)
			}
		}
		return wantError(tx.SetAside("first", "work"), storage.ErrConflict)
	})
}

func eventCount(tx storage.Tx) int {
	rows, err := tx.Events(0, 0)
	if err != nil {
		return -1
	}
	return len(rows)
}

func inventoryAndExecutionCAS(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if _, err := claim(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		scopes, err := tx.ListScopes()
		if err != nil {
			return err
		}
		works, err := tx.ListWorks()
		if err != nil {
			return err
		}
		runs, err := tx.ListExecutions("")
		if err != nil {
			return err
		}
		if len(scopes) != 1 || len(works) != 1 || len(runs) != 1 || runs[0].StartedAt == nil || !runs[0].StartedAt.Equal(c.Now()) {
			return fmt.Errorf("recovery enumeration lost records or claim timestamp")
		}
		none, err := tx.ListExecutions("foreign")
		if err != nil {
			return err
		}
		if len(none) != 0 {
			return fmt.Errorf("execution scan leaked unrelated work")
		}
		x := runs[0]
		if err := wantError(tx.PutExecution(x, x.Revision-1), storage.ErrConflict); err != nil {
			return err
		}
		x.State = domain.ExecutionCompleted
		x.Outcome = &domain.Outcome{Kind: domain.OutcomeCompleted}
		x.Artifacts = []domain.ArtifactRef{{ID: "artifact", Size: 12, MediaType: "text/plain"}}
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		done, err := tx.Execution(x.ID)
		if err != nil {
			return err
		}
		if done.FinishedAt == nil || !done.FinishedAt.Equal(c.Now()) || len(done.Artifacts) != 1 {
			return fmt.Errorf("completion timestamp/artifact reference missing")
		}
		done.State = domain.ExecutionRunning
		return wantError(tx.PutExecution(done, done.Revision), storage.ErrInvalid)
	})
}
func waitWakeAndTimerCancel(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if _, err := claim(s, c); err != nil {
		return err
	}
	if err := transact(s, c, park); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		waits, err := tx.ListWaits("work")
		if err != nil {
			return err
		}
		if len(waits) != 1 || waits[0].State != domain.WaitActive {
			return fmt.Errorf("active wait missing from recovery scan")
		}
		wait := waits[0]
		e := event("wake", c.Now())
		e.CorrelationKey = &wait.Match.Keys[0]
		if _, _, err := tx.AcceptEvent(e); err != nil {
			return err
		}
		wait.State = domain.WaitWoken
		wait.WakeEventID = e.ID
		if err := tx.PutWait(wait, wait.Revision); err != nil {
			return err
		}
		wait, err = tx.Wait(wait.ID)
		if err != nil {
			return err
		}
		if err := wantError(tx.PutWait(wait, wait.Revision), storage.ErrInvalid); err != nil {
			return err
		}
		timer := domain.Timer{ID: "cancel-timeout", FireAt: c.Now().Add(time.Hour), Event: event("timeout", c.Now())}
		if err := tx.PutTimer(timer, 0); err != nil {
			return err
		}
		if err := wantError(tx.DeleteTimer(timer.ID, 2), storage.ErrConflict); err != nil {
			return err
		}
		if err := tx.DeleteTimer(timer.ID, 1); err != nil {
			return err
		}
		timers, err := tx.ListTimers()
		if err != nil {
			return err
		}
		if len(timers) != 0 {
			return fmt.Errorf("cancelled timeout remained armed")
		}
		if err := tx.PutTimer(timer, 0); err != nil {
			return err
		}
		recreated, err := tx.Timer(timer.ID)
		if err != nil {
			return err
		}
		if recreated.Revision <= 1 {
			return fmt.Errorf("timer recreation reused a stale revision")
		}
		return wantError(tx.FireTimer(timer.ID, 1, nil), storage.ErrConflict)
	})
}
func terminalCorrelationAndCausation(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		e := event("derived", c.Now())
		e.CausationID = "missing"
		if _, _, err := tx.AcceptEvent(e); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("dangling causation accepted: %v", err)
		}
		e.CausationID = "trigger"
		if _, _, err := tx.AcceptEvent(e); err != nil {
			return err
		}
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		if err := tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		other := w
		other.ID = "replacement"
		other.State = domain.WorkReady
		if err := wantError(tx.PutWork(other, 0), storage.ErrConflict); err != nil {
			return err
		}
		owner, err := tx.WorkByCorrelation(w.CorrelationKeys[0])
		if err != nil {
			return err
		}
		if owner.ID != w.ID || owner.State != domain.WorkCancelled {
			return fmt.Errorf("terminal correlation ownership lost")
		}
		return nil
	})
}

func handoffAndWait(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		for _, terminal := range []domain.ExecutionState{domain.ExecutionHandoff, domain.ExecutionWaiting} {
			id := domain.ID(terminal)
			if err := tx.PutWork(domain.Work{ID: id, Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
				return err
			}
			x := domain.Execution{ID: id, WorkID: id, ExecutorBinding: "test", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}
			if err := tx.PutExecution(x, 0); err != nil {
				return err
			}
			ref, err := tx.Claim(id, "worker", time.Minute)
			if err != nil {
				return err
			}
			x, err = tx.Execution(id)
			if err != nil {
				return err
			}
			x.State = terminal
			x.Outcome = &domain.Outcome{Kind: domain.OutcomeKind(terminal), Summary: "continue later"}
			if err := tx.PutExecution(x, x.Revision); err != nil {
				return err
			}
			if err := wantError(tx.Renew(ref, time.Minute), storage.ErrLeaseLost); err != nil {
				return err
			}
			w, err := tx.Work(id)
			if err != nil {
				return err
			}
			w.State = domain.WorkReady
			if err := tx.PutWork(w, w.Revision); err != nil {
				return err
			}
			x.ID += "-next"
			x.Attempt = 2
			x.State = domain.ExecutionPending
			x.Outcome = nil
			x.Lease = domain.Lease{}
			if err := tx.PutExecution(x, 0); err != nil {
				return err
			}
		}
		return nil
	})
}

// displayAndDescription: a Work's display round-trips and can be replaced
// like any other field; a Wait's description and owner round-trip and are
// fixed once the Wait is stored, and only an owned active Wait's progress
// changes.
func displayAndDescription(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	shown := &domain.WorkDisplay{Title: "Fix the example widget", Ref: "#1", Requester: "example-user", Links: []domain.Link{{Label: "Issue #1", URL: "https://tracker.example/issues/1"}}}
	if err := transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		if w.Display != nil {
			return fmt.Errorf("seeded Work has a display: %+v", w.Display)
		}
		w.Display = shown
		return tx.PutWork(w, w.Revision)
	}); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		if w.Display == nil || !reflect.DeepEqual(*w.Display, *shown) {
			return fmt.Errorf("display did not round-trip: %+v", w.Display)
		}
		// A stored record is a copy: changing what was read changes nothing.
		w.Display.Links[0].URL = "https://tracker.example/other"
		again, err := tx.Work("work")
		if err != nil || again.Display.Links[0].URL != shown.Links[0].URL {
			return fmt.Errorf("display shares memory with the store: %+v %v", again.Display, err)
		}
		return nil
	}); err != nil {
		return err
	}
	ref, err := claim(s, c)
	if err != nil {
		return err
	}
	if err := s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(tx storage.Tx) error {
		if err := park(tx); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		// park stores no description; a described Wait is a new one.
		described := w
		described.ID, described.Revision, described.Description = "described-wait", 0, "a reply in the example thread"
		if err := tx.PutWait(described, 0); err != nil {
			return err
		}
		got, err := tx.Wait("described-wait")
		if err != nil || got.Description != described.Description {
			return fmt.Errorf("description did not round-trip: %q %v", got.Description, err)
		}
		got.Description, got.State = "something else", domain.WaitCancelled
		if err := wantError(tx.PutWait(got, got.Revision), storage.ErrInvalid); err != nil {
			return err
		}
		// Only an owned Wait's progress changes while it is active, and it
		// freezes once the Wait is cancelled.
		got, err = tx.Wait("described-wait")
		if err != nil {
			return err
		}
		got.Progress = "1 of 2 example steps"
		if err := wantError(tx.PutWait(got, got.Revision), storage.ErrInvalid); err != nil {
			return fmt.Errorf("unowned progress: %w", err)
		}
		owned := w
		owned.ID, owned.Revision, owned.Owner = "owned-wait", 0, "example"
		if err := tx.PutWait(owned, 0); err != nil {
			return err
		}
		owned, err = tx.Wait("owned-wait")
		if err != nil {
			return err
		}
		owned.Progress = "1 of 2 example steps"
		if err := tx.PutWait(owned, owned.Revision); err != nil {
			return fmt.Errorf("progress: %w", err)
		}
		owned, err = tx.Wait("owned-wait")
		if err != nil || owned.Progress != "1 of 2 example steps" || owned.Owner != "example" {
			return fmt.Errorf("progress did not round-trip: %+v %v", owned, err)
		}
		changed := owned
		changed.Owner = "other"
		if err := wantError(tx.PutWait(changed, changed.Revision), storage.ErrInvalid); err != nil {
			return fmt.Errorf("owner change: %w", err)
		}
		owned.State = domain.WaitCancelled
		if err := tx.PutWait(owned, owned.Revision); err != nil {
			return err
		}
		owned, err = tx.Wait("owned-wait")
		if err != nil || owned.Progress != "1 of 2 example steps" {
			return fmt.Errorf("cancel did not keep progress: %+v %v", owned, err)
		}
		owned.Progress = "2 of 2 example steps"
		return wantError(tx.PutWait(owned, owned.Revision), storage.ErrInvalid)
	})
}

// liveReads: LiveWorks, LiveExecutions and ActiveWaits return exactly the
// unfinished Work, unfinished attempts and active Waits as states change,
// so the host's hot paths can read them instead of every record.
func liveReads(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	ids := func(tx storage.Tx) (string, error) {
		works, err := tx.LiveWorks()
		if err != nil {
			return "", err
		}
		xs, err := tx.LiveExecutions()
		if err != nil {
			return "", err
		}
		waits, err := tx.ActiveWaits()
		if err != nil {
			return "", err
		}
		var parts []string
		for _, w := range works {
			parts = append(parts, "work:"+string(w.ID))
		}
		for _, x := range xs {
			parts = append(parts, "execution:"+string(x.ID)+":"+string(x.State))
		}
		for _, w := range waits {
			parts = append(parts, "wait:"+string(w.ID))
		}
		return strings.Join(parts, " "), nil
	}
	want := func(expected string) error {
		return transact(s, c, func(tx storage.Tx) error {
			got, err := ids(tx)
			if err == nil && got != expected {
				err = fmt.Errorf("live reads %q, want %q", got, expected)
			}
			return err
		})
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "done", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		w, err := tx.Work("done")
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	}); err != nil {
		return err
	}
	if err := want("work:work execution:execution:pending"); err != nil {
		return err
	}
	if _, err := claim(s, c); err != nil {
		return err
	}
	if err := transact(s, c, park); err != nil {
		return err
	}
	if err := want("work:work execution:execution:parked wait:wait"); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		wait, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		e := event("wake", c.Now())
		e.CorrelationKey = &wait.Match.Keys[0]
		if _, _, err := tx.AcceptEvent(e); err != nil {
			return err
		}
		wait.State = domain.WaitWoken
		wait.WakeEventID = e.ID
		return tx.PutWait(wait, wait.Revision)
	}); err != nil {
		return err
	}
	if err := want("work:work execution:execution:parked"); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		x.State = domain.ExecutionCancelled
		x.Outcome = nil
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	}); err != nil {
		return err
	}
	return want("")
}

// workEvents: WorkEvents returns exactly the Events naming the Work or
// routed to it, once each, in acceptance order after the cursor and within
// the limit, so a view of one Work reads its own events instead of the log.
func workEvents(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "other", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		named := event("named", c.Now())
		named.WorkID = "work"
		elsewhere := event("elsewhere", c.Now())
		elsewhere.WorkID = "other"
		for _, e := range []domain.Event{named, event("unrelated", c.Now()), elsewhere, event("routed", c.Now()), event("routed-away", c.Now())} {
			if _, _, err := tx.AcceptEvent(e); err != nil {
				return err
			}
		}
		// named is routed to its own Work too, and must still come once.
		// Events are routed in order: an earlier unrouted input of a Work
		// blocks marking a later one routed to it.
		for _, r := range []struct{ event, work domain.ID }{{"named", "work"}, {"elsewhere", "other"}, {"routed", "work"}, {"routed-away", "other"}, {"unrelated", ""}} {
			disposition := "queue"
			if r.work == "" {
				disposition = "ignored"
			}
			if err := tx.MarkRouted(r.event, r.work, disposition); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		ids := func(work domain.ID, after uint64, limit int) (string, []domain.AcceptedEvent, error) {
			got, err := tx.WorkEvents(work, after, limit)
			var parts []string
			for _, a := range got {
				parts = append(parts, string(a.Event.ID))
			}
			return strings.Join(parts, " "), got, err
		}
		all, events, err := ids("work", 0, 0)
		if err != nil {
			return err
		}
		if all != "named routed" {
			return fmt.Errorf("work events %q, want %q", all, "named routed")
		}
		for _, q := range []struct {
			work        domain.ID
			after       uint64
			limit       int
			want, label string
		}{
			{"work", events[0].Sequence, 0, "routed", "after the first"},
			{"work", 0, 1, "named", "limited to one"},
			{"other", 0, 0, "elsewhere routed-away", "of the other Work"},
			{"missing", 0, 0, "", "of a missing Work"},
			{"", 0, 0, "", "of no Work"},
		} {
			got, _, err := ids(q.work, q.after, q.limit)
			if err != nil {
				return err
			}
			if got != q.want {
				return fmt.Errorf("work events %s %q, want %q", q.label, got, q.want)
			}
		}
		return nil
	})
}

// unroutedInput: UnroutedInput returns exactly the unrouted Events that
// could be input to a Work, those naming it or one of its attempts or
// carrying one of the keys asked for, in acceptance order between the
// bounds; and UnroutedOfType exactly the unrouted Events of the types asked
// for. Routing makes the first read for every Event it routes, so a backend
// answers it from the Work's own input, not the backlog (#705).
func unroutedInput(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	thread := domain.CorrelationKey{Source: "test", ExternalID: "thread"}
	otherKey := domain.CorrelationKey{Source: "test", ExternalID: "other"}
	seq := map[domain.ID]uint64{}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "other", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{otherKey}}, 0); err != nil {
			return err
		}
		if err := tx.PutExecution(domain.Execution{ID: "other-execution", WorkID: "other", ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}, 0); err != nil {
			return err
		}
		retry := func(id domain.ID) domain.Event {
			e := event(id, c.Now())
			e.Type = "test.retry.v1"
			return e
		}
		with := func(id domain.ID, f func(*domain.Event)) domain.Event {
			e := event(id, c.Now())
			f(&e)
			return e
		}
		for _, e := range []domain.Event{
			with("routed", func(e *domain.Event) { e.WorkID = "work" }),
			retry("retry-routed"),
		} {
			if _, _, err := tx.AcceptEvent(e); err != nil {
				return err
			}
		}
		if err := tx.MarkRouted("routed", "work", "queue"); err != nil {
			return err
		}
		if err := tx.MarkRouted("retry-routed", "", "ignored"); err != nil {
			return err
		}
		for _, e := range []domain.Event{
			with("by-work", func(e *domain.Event) { e.WorkID = "work" }),
			with("by-key", func(e *domain.Event) { e.CorrelationKey = &thread }),
			with("by-attempt", func(e *domain.Event) { e.ExecutionID = "execution" }),
			with("elsewhere", func(e *domain.Event) { e.WorkID = "other" }),
			with("other-key", func(e *domain.Event) { e.CorrelationKey = &otherKey }),
			with("other-attempt", func(e *domain.Event) { e.ExecutionID = "other-execution" }),
			event("unrelated", c.Now()),
			retry("retry"),
			with("later-key", func(e *domain.Event) { e.CorrelationKey = &thread }),
		} {
			a, _, err := tx.AcceptEvent(e)
			if err != nil {
				return err
			}
			seq[e.ID] = a.Sequence
		}
		return nil
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		joined := func(got []domain.AcceptedEvent) string {
			var parts []string
			for _, a := range got {
				parts = append(parts, string(a.Event.ID))
			}
			return strings.Join(parts, " ")
		}
		work := storage.InputTarget{Work: "work", Keys: []domain.CorrelationKey{thread}}
		for _, q := range []struct {
			target        storage.InputTarget
			after, before uint64
			want, label   string
		}{
			{work, 0, 0, "by-work by-key by-attempt later-key", "of a Work"},
			{work, 0, seq["by-attempt"], "by-work by-key", "before its attempt's"},
			{work, seq["by-work"], seq["later-key"], "by-key by-attempt", "between two"},
			{work, seq["later-key"], 0, "", "after the last"},
			{work, seq["by-key"], seq["by-key"] + 1, "", "between adjacent sequences"},
			{storage.InputTarget{Work: "work"}, 0, 0, "by-work by-attempt", "of a Work without its keys"},
			{storage.InputTarget{Keys: []domain.CorrelationKey{thread}}, 0, 0, "by-key later-key", "of a key alone"},
			{storage.InputTarget{Keys: []domain.CorrelationKey{thread, thread}}, 0, 0, "by-key later-key", "of a key named twice"},
			{storage.InputTarget{Work: "unstored", Keys: []domain.CorrelationKey{otherKey}}, 0, 0, "other-key", "of Work not stored yet"},
			{storage.InputTarget{Work: "other", Keys: []domain.CorrelationKey{otherKey, thread}}, 0, 0, "by-key elsewhere other-key other-attempt later-key", "of another Work with a key attached"},
			{storage.InputTarget{Work: "missing"}, 0, 0, "", "of a missing Work"},
			{storage.InputTarget{}, 0, 0, "", "of nothing"},
		} {
			got, err := tx.UnroutedInput(q.target, q.after, q.before)
			if err != nil {
				return err
			}
			if joined(got) != q.want {
				return fmt.Errorf("unrouted input %s %q, want %q", q.label, joined(got), q.want)
			}
		}
		for _, q := range []struct {
			types       []string
			want, label string
		}{
			{[]string{"test.retry.v1"}, "retry", "of one type"},
			{[]string{"test.retry.v1", "test.retry.v1", "test.missing.v1"}, "retry", "of a type named twice and a missing one"},
			{nil, "", "of no type"},
		} {
			got, err := tx.UnroutedOfType(q.types)
			if err != nil {
				return err
			}
			if joined(got) != q.want {
				return fmt.Errorf("unrouted of type %s %q, want %q", q.label, joined(got), q.want)
			}
		}
		return nil
	})
}

// typeEvents: TypeEvents returns exactly the Events of one type, in
// acceptance order after the cursor and within the limit, narrowed to the
// scopes asked for when there are any ("" for those not recorded yet).
func typeEvents(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "other", Name: "other"}, 0); err != nil {
			return err
		}
		seq := map[domain.ID]uint64{}
		for _, r := range []struct {
			id, scope domain.ID
			typ       string
		}{{"u1", "scope", "test.usage.v1"}, {"x1", "scope", "test.changed.v1"}, {"u2", "other", "test.usage.v1"}, {"u3", "", "test.usage.v1"}, {"u4", "scope", "test.usage.v1"}} {
			e := event(r.id, c.Now())
			e.Type = r.typ
			a, _, err := tx.AcceptEvent(e)
			if err != nil {
				return err
			}
			seq[r.id] = a.Sequence
			if r.scope != "" {
				if err = tx.SetEventScope(r.id, r.scope); err != nil {
					return err
				}
			}
		}
		for _, q := range []struct {
			typ         string
			scopes      []domain.ID
			after       uint64
			limit       int
			want, label string
		}{
			{"test.usage.v1", nil, 0, 0, "u1 u2 u3 u4", "of a type"},
			{"test.usage.v1", nil, seq["u1"], 0, "u2 u3 u4", "after a cursor"},
			{"test.usage.v1", nil, seq["u1"], 2, "u2 u3", "after a cursor, limited"},
			{"test.usage.v1", []domain.ID{"scope"}, 0, 0, "u1 u4", "in one scope"},
			{"test.usage.v1", []domain.ID{"scope", ""}, 0, 0, "u1 u3 u4", "in a scope and the unrecorded"},
			{"test.usage.v1", []domain.ID{"scope", "scope"}, seq["u1"], 1, "u4", "in a scope named twice, limited"},
			{"test.usage.v1", []domain.ID{}, 0, 0, "", "in no scope"},
			{"test.missing.v1", nil, 0, 0, "", "of a missing type"},
		} {
			got, err := tx.TypeEvents(q.typ, q.scopes, q.after, q.limit)
			if err != nil {
				return err
			}
			var parts []string
			for _, a := range got {
				parts = append(parts, string(a.Event.ID))
			}
			if joined := strings.Join(parts, " "); joined != q.want {
				return fmt.Errorf("type events %s: %q, want %q", q.label, joined, q.want)
			}
		}
		return nil
	})
}

// correlationEvents: CorrelationEvents returns exactly the Events carrying one
// key, routed or not, in acceptance order after the cursor and within the
// limit. Both parts of the key count, and a retired Event is omitted.
func correlationEvents(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		wanted := domain.CorrelationKey{Source: "test.keys", ExternalID: "wanted"}
		seq := map[domain.ID]uint64{}
		for _, r := range []struct {
			id  domain.ID
			key *domain.CorrelationKey
		}{
			{"k1", &wanted}, {"none", nil}, {"k2", &wanted},
			{"source", &domain.CorrelationKey{Source: "test.others", ExternalID: "wanted"}},
			{"external", &domain.CorrelationKey{Source: "test.keys", ExternalID: "other"}},
			{"k3", &wanted}, {"k4", &wanted},
		} {
			e := event(r.id, c.Now())
			e.CorrelationKey = r.key
			a, _, err := tx.AcceptEvent(e)
			if err != nil {
				return err
			}
			seq[r.id] = a.Sequence
		}
		for _, id := range []domain.ID{"k2", "k4"} {
			if err := tx.MarkRouted(id, "", "ignored"); err != nil {
				return err
			}
		}
		if err := tx.RetireEvent("k4"); err != nil {
			return err
		}
		for _, q := range []struct {
			key         domain.CorrelationKey
			after       uint64
			limit       int
			want, label string
		}{
			{wanted, 0, 0, "k1 k2 k3", "of a key"},
			{wanted, seq["k1"], 0, "k2 k3", "after a cursor"},
			{wanted, seq["k1"], 1, "k2", "after a cursor, limited"},
			{wanted, seq["k4"], 0, "", "after the last"},
			{domain.CorrelationKey{Source: "test.keys", ExternalID: "missing"}, 0, 0, "", "of a missing key"},
			{domain.CorrelationKey{Source: "test.keys"}, 0, 0, "", "of a key with an empty part"},
		} {
			got, err := tx.CorrelationEvents(q.key, q.after, q.limit)
			if err != nil {
				return err
			}
			var parts []string
			for _, a := range got {
				parts = append(parts, string(a.Event.ID))
			}
			if joined := strings.Join(parts, " "); joined != q.want {
				return fmt.Errorf("correlation events %s: %q, want %q", q.label, joined, q.want)
			}
		}
		return nil
	})
}

// keyedEvents are the Events a query selects among, for both the live log
// and the archive: one subject's keys under two sources, one of them nested,
// and the keys a prefix match or a collation would mistake for them. Three come
// from a source of their own.
var keyedEvents = []keyedEvent{
	{"opened", "test.keys", "issue/12", "test.wanted", "", "work", "scope", "test"},
	{"longer", "test.keys", "issue/120", "test.wanted", "", "", "scope", "test"},
	{"sibling", "test.keys", "issue/12-draft", "test.wanted", "", "", "scope", "test"},
	{"none", "", "", "test.wanted", "work", "", "scope", "test.away"},
	{"reopened", "test.keys", "issue/12/generation/2", "test.wanted", "", "", "scope", "test.away"},
	{"elsewhere", "test.others", "issue/12", "test.wanted", "", "", "other", "test.away"},
	{"digit", "test.keys", "issue/12:1", "test.wanted", "", "", "scope", "test"},
	{"unrecorded", "test.keys", "issue/12", "test.changed", "", "", "", "test"},
}

// keyedEvent is an Event with the key, type, Work and scope a query selects
// it by.
type keyedEvent struct {
	id                domain.ID
	source, key, kind string
	// named is the Work the Event names, and routed the one it went to.
	named, routed domain.ID
	scope         domain.ID
	from          string
}

func (k keyedEvent) event(now time.Time) domain.Event {
	e := event(k.id, now)
	e.Type, e.WorkID, e.Source = k.kind, k.named, k.from
	if k.source != "" {
		e.CorrelationKey = &domain.CorrelationKey{Source: k.source, ExternalID: k.key}
	}
	return e
}

// eventQueryCases are queries over keyedEvents, whose sequences seq gives.
func eventQueryCases(seq map[domain.ID]uint64) []struct {
	q           storage.EventQuery
	want, label string
} {
	type c = struct {
		q           storage.EventQuery
		want, label string
	}
	return []c{
		{storage.EventQuery{Key: "issue/12"}, "opened reopened elsewhere unrecorded", "of a key, whatever its source, and those beneath it"},
		{storage.EventQuery{Key: "issue/12", Newest: true}, "unrecorded elsewhere reopened opened", "of a key, newest first"},
		{storage.EventQuery{Key: "issue/12", Newest: true, Limit: 2}, "unrecorded elsewhere", "of a key, its newest two"},
		{storage.EventQuery{Key: "issue/12", Newest: true, Limit: 2, Before: seq["elsewhere"]}, "reopened opened", "of a key, the page before a cursor"},
		{storage.EventQuery{Key: "issue/12", Limit: 1, After: seq["opened"]}, "reopened", "of a key, the page after a cursor"},
		{storage.EventQuery{Key: "issue/12", Within: []domain.ID{"scope"}}, "opened reopened", "of a key in a scope"},
		{storage.EventQuery{Key: "issue/12", Within: []domain.ID{"scope", ""}, Newest: true}, "unrecorded reopened opened", "of a key in a scope and the unrecorded"},
		{storage.EventQuery{Key: "issue/12", Type: "test.wanted", Newest: true, Limit: 1}, "elsewhere", "of a key and a type"},
		{storage.EventQuery{Key: "issue/12", WorkID: "work"}, "opened", "of a key and a Work"},
		{storage.EventQuery{Key: "issue/12/generation"}, "reopened", "of a key only others are beneath"},
		{storage.EventQuery{Key: "issue/1"}, "", "of a key others only begin with"},
		{storage.EventQuery{Key: "issue/%"}, "", "of a key that reads as a pattern"},
		{storage.EventQuery{WorkID: "work", Newest: true}, "none opened", "of a Work, newest first"},
		{storage.EventQuery{WorkID: "work", Newest: true, Before: seq["none"]}, "opened", "of a Work, before a cursor"},
		{storage.EventQuery{Type: "test.wanted", Within: []domain.ID{"other"}}, "elsewhere", "of a type in a scope"},
		{storage.EventQuery{Type: "test.wanted", Newest: true, Limit: 2}, "digit elsewhere", "of a type, its newest two"},
		{storage.EventQuery{Within: []domain.ID{"other", ""}, After: seq["opened"], Newest: true}, "unrecorded elsewhere", "in a scope and the unrecorded, newest first"},
		{storage.EventQuery{Source: "test.away"}, "none reopened elsewhere", "of a source, whatever its keys'"},
		{storage.EventQuery{Source: "test.keys"}, "", "of a source only keys name"},
		{storage.EventQuery{Source: "test.away", Type: "test.wanted", Limit: 1, After: seq["none"]}, "reopened", "of a source and a type, the page after a cursor"},
		{storage.EventQuery{Source: "test", Type: "test.wanted", Limit: 2, After: seq["sibling"]}, "digit", "of a source and a type, past the others'"},
		{storage.EventQuery{Source: "test.away", Newest: true, Limit: 2, Before: seq["unrecorded"]}, "elsewhere reopened", "of a source, its newest two before a cursor"},
		{storage.EventQuery{Source: "test.away", Type: "test.wanted", Within: []domain.ID{"scope"}}, "none reopened", "of a source and a type in a scope"},
		{storage.EventQuery{Source: "test.away", Key: "issue/12", Newest: true}, "elsewhere reopened", "of a source and a key, newest first"},
		{storage.EventQuery{After: seq["none"], Before: seq["digit"]}, "reopened elsewhere", "between two sequences"},
		{storage.EventQuery{After: seq["none"], Newest: true, Limit: 3}, "unrecorded digit elsewhere", "the newest three"},
		{storage.EventQuery{Key: "issue/12", Within: []domain.ID{}}, "", "in no scope"},
		{storage.EventQuery{Key: "issue/12", Before: math.MaxUint64}, "opened reopened elsewhere unrecorded", "before a cursor past any sequence"},
		{storage.EventQuery{Key: "issue/12", After: math.MaxUint64 - 1, Before: math.MaxUint64}, "", "after a cursor past any sequence"},
	}
}

// checkEventQueries reads every query of eventQueryCases through read.
func checkEventQueries(seq map[domain.ID]uint64, read func(storage.EventQuery) ([]domain.AcceptedEvent, error)) error {
	for _, q := range eventQueryCases(seq) {
		got, err := read(q.q)
		if err != nil {
			return fmt.Errorf("event queries %s: %w", q.label, err)
		}
		var found []string
		for _, a := range got {
			found = append(found, string(a.Event.ID))
		}
		if joined := strings.Join(found, " "); joined != q.want {
			return fmt.Errorf("event queries %s: %q, want %q", q.label, joined, q.want)
		}
	}
	return nil
}

// eventQueries: QueryEvents returns exactly the Events a query selects, in
// either order, between its cursors and within its limit. A key finds the
// Events carrying it or one beneath it, under every source, and none whose
// key it only begins; a retired Event is omitted.
func eventQueries(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "other", Name: "other"}, 0); err != nil {
			return err
		}
		seq := map[domain.ID]uint64{}
		for _, r := range keyedEvents {
			a, _, err := tx.AcceptEvent(r.event(c.Now()))
			if err != nil {
				return err
			}
			seq[r.id] = a.Sequence
			if r.scope != "" {
				if err = tx.SetEventScope(r.id, r.scope); err != nil {
					return err
				}
			}
			if r.routed != "" {
				if err = tx.MarkRouted(r.id, r.routed, "matched"); err != nil {
					return err
				}
			}
		}
		retired := keyedEvents[0]
		retired.id = "retired"
		if _, _, err := tx.AcceptEvent(retired.event(c.Now())); err != nil {
			return err
		}
		if err := tx.MarkRouted("retired", "", "ignored"); err != nil {
			return err
		}
		if err := tx.RetireEvent("retired"); err != nil {
			return err
		}
		return checkEventQueries(seq, tx.QueryEvents)
	})
}

// scopeEvents: SetEventScope records an Event's scope once, the record
// keeps it through every rewrite (routing, a duplicate delivery), and
// ScopeEvents returns exactly the Events recorded in the scopes asked for,
// with "" standing for those not recorded yet, in acceptance order after the
// cursor and within the limit.
func scopeEvents(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "other", Name: "other"}, 0); err != nil {
			return err
		}
		for _, id := range []domain.ID{"mine", "unscoped", "theirs", "later"} {
			if _, _, err := tx.AcceptEvent(event(id, c.Now())); err != nil {
				return err
			}
		}
		for _, r := range []struct{ event, scope domain.ID }{{"trigger", "scope"}, {"mine", "scope"}, {"theirs", "other"}, {"later", "scope"}} {
			if err := tx.SetEventScope(r.event, r.scope); err != nil {
				return fmt.Errorf("set event scope %s: %w", r.event, err)
			}
		}
		for _, q := range []struct {
			event, scope domain.ID
			want         error
			label        string
		}{
			{"mine", "scope", nil, "the same scope again"},
			{"mine", "other", storage.ErrConflict, "another scope"},
			{"unscoped", "", storage.ErrInvalid, "an empty scope"},
			{"missing", "scope", storage.ErrNotFound, "a missing event"},
			{"unscoped", "missing", storage.ErrNotFound, "a missing scope"},
		} {
			if err := tx.SetEventScope(q.event, q.scope); q.want == nil && err != nil || q.want != nil && !errors.Is(err, q.want) {
				return fmt.Errorf("scope events: set event scope to %s: %v, want %v", q.label, err, q.want)
			}
		}
		// Routing rewrites the record; the scope must survive it.
		return tx.MarkRouted("mine", "", "ignored")
	}); err != nil {
		return err
	}
	return transact(s, c, func(tx storage.Tx) error {
		if a, err := tx.Event("mine"); err != nil || a.ScopeID != "scope" || !a.Routed {
			return fmt.Errorf("scope events: recorded scope %q routed %v after routing (%v), want %q", a.ScopeID, a.Routed, err, "scope")
		}
		if a, added, err := tx.AcceptEvent(event("theirs", c.Now())); err != nil || added || a.ScopeID != "other" {
			return fmt.Errorf("scope events: duplicate delivery scope %q added %v (%v), want %q", a.ScopeID, added, err, "other")
		}
		if a, err := tx.Event("unscoped"); err != nil || a.ScopeID != "" {
			return fmt.Errorf("scope events: unrecorded scope %q (%v), want none", a.ScopeID, err)
		}
		ids := func(scopes []domain.ID, after uint64, limit int) (string, []domain.AcceptedEvent, error) {
			got, err := tx.ScopeEvents(scopes, after, limit)
			var parts []string
			for _, a := range got {
				parts = append(parts, string(a.Event.ID))
			}
			return strings.Join(parts, " "), got, err
		}
		all, events, err := ids([]domain.ID{"scope", ""}, 0, 0)
		if err != nil {
			return err
		}
		if want := "trigger mine unscoped later"; all != want {
			return fmt.Errorf("scope events of a scope and the unrecorded %q, want %q", all, want)
		}
		for _, q := range []struct {
			scopes      []domain.ID
			after       uint64
			limit       int
			want, label string
		}{
			{[]domain.ID{"scope"}, 0, 0, "trigger mine later", "of one scope"},
			{[]domain.ID{""}, 0, 0, "unscoped", "not recorded"},
			{[]domain.ID{"other", "scope"}, 0, 0, "trigger mine theirs later", "of two scopes"},
			{[]domain.ID{"scope", "scope"}, 0, 0, "trigger mine later", "of a scope named twice"},
			{[]domain.ID{"scope", ""}, events[1].Sequence, 0, "unscoped later", "after the second"},
			{[]domain.ID{"scope", ""}, events[1].Sequence, 1, "unscoped", "after the second, limited to one"},
			{[]domain.ID{"missing"}, 0, 0, "", "of a missing scope"},
			{nil, 0, 0, "", "of no scope"},
		} {
			got, _, err := ids(q.scopes, q.after, q.limit)
			if err != nil {
				return err
			}
			if got != q.want {
				return fmt.Errorf("scope events %s %q, want %q", q.label, got, q.want)
			}
		}
		return nil
	})
}

// viewWait bounds how long a View may take while a Transact is open: a View
// never waits for one, so it is a deadline on a condition, not a delay.
const viewWait = 3 * time.Second

// viewAlongsideWrites: storage.View reads committed state and refuses every
// write, keeping none. A Viewer's View, while a Transact is open, neither
// waits for it nor sees its writes, which a View after the commit does see:
// operator reads go through it, so a read never queues behind the
// runtime's writes.
func viewAlongsideWrites(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	ctx := context.Background()
	if err := storage.View(ctx, s, c.Now(), func(tx storage.Tx) error {
		if w, err := tx.Work("work"); err != nil || w.ID != "work" {
			return fmt.Errorf("view of committed Work: %+v %v", w, err)
		}
		named := event("in-view", c.Now())
		_, _, acceptErr := tx.AcceptEvent(named)
		w, _ := tx.Work("work")
		for name, err := range map[string]error{
			"Put":         tx.Put("view", "key", []byte("v")),
			"Delete":      tx.Delete("view", "key"),
			"AcceptEvent": acceptErr,
			"MarkRouted":  tx.MarkRouted("trigger", "work", "queue"),
			"SetAside":    tx.SetAside("trigger", "work"),
			"PutWork":     tx.PutWork(w, w.Revision),
			"PutScope":    tx.PutScope(domain.Scope{ID: "view-scope", Name: "view"}, 0),
		} {
			if !errors.Is(err, storage.ErrReadOnly) {
				return fmt.Errorf("view write %s: got %v, want ErrReadOnly", name, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		if _, err := tx.Get("view", "key"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("view write was kept: %v", err)
		}
		if _, err := tx.Event("in-view"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("view event was kept: %v", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// A store that is no Viewer reads in a Transact, which waits its turn.
	v, ok := s.(storage.Viewer)
	if !ok {
		return nil
	}
	// Hold a Transact open with a write in it.
	inside, release := make(chan struct{}), make(chan struct{})
	committed := make(chan error, 1)
	go func() {
		committed <- transact(s, c, func(tx storage.Tx) error {
			if err := tx.Put("view", "pending", []byte("v")); err != nil {
				return err
			}
			close(inside)
			<-release
			return nil
		})
	}()
	select {
	case <-inside:
	case err := <-committed:
		return fmt.Errorf("writer ended early: %v", err)
	}
	viewed := make(chan error, 1)
	go func() {
		viewed <- v.View(ctx, func(tx storage.Tx) error {
			if _, err := tx.Get("view", "pending"); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("view saw a write not yet committed: %v", err)
			}
			_, err := tx.Work("work")
			return err
		})
	}()
	var err error
	select {
	case err = <-viewed:
	case <-time.After(viewWait):
		err = fmt.Errorf("view waited for a write to commit")
	}
	close(release)
	if e := <-committed; e != nil {
		return e
	}
	if err != nil {
		return err
	}
	return v.View(ctx, func(tx storage.Tx) error {
		if _, err := tx.Get("view", "pending"); err != nil {
			return fmt.Errorf("view after the commit: %v", err)
		}
		return nil
	})
}

// workQueries checks QueryWorks, CountWorks and WorkFacets against the
// Work they select: each filter, both orders both ways with ties broken by
// ID and times compared across zones, keyset paging, counts and facets;
// that the executor is the latest attempt's; and that an attempt's
// recorded executor is write-once and survives updates that omit it.
func workQueries(s storage.Store) error {
	c := NewClock()
	t0 := c.Now()
	if err := seed(s, c); err != nil {
		return err
	}
	at := func(d time.Duration, zone *time.Location, fn func(storage.Tx) error) error {
		return s.Transact(context.Background(), storage.Guard{Now: t0.Add(d).In(zone)}, fn)
	}
	attempt := func(tx storage.Tx, work domain.ID, n uint32, executor string) error {
		id := domain.ID(fmt.Sprintf("%s/attempt/%d", work, n))
		if err := tx.PutExecution(domain.Execution{ID: id, WorkID: work, ExecutorBinding: "run", Executor: executor, Attempt: n, State: domain.ExecutionPending, TriggerID: "trigger"}, 0); err != nil {
			return err
		}
		x, err := tx.Execution(id)
		if err != nil {
			return err
		}
		if x.Executor != executor {
			return fmt.Errorf("work queries: attempt recorded executor %q, want %q", x.Executor, executor)
		}
		x.State, x.Executor = domain.ExecutionCancelled, ""
		return tx.PutExecution(x, x.Revision)
	}
	finish := func(tx storage.Tx, id domain.ID, state domain.WorkState) error {
		w, err := tx.Work(id)
		if err != nil {
			return err
		}
		w.State = state
		return tx.PutWork(w, w.Revision)
	}
	east := time.FixedZone("east", 5*3600)
	github := []domain.CorrelationKey{{Source: "github.issue", ExternalID: "issue/1"}, {Source: "test.pager", ExternalID: "caf\u00ff/1"}}
	steps := []struct {
		d    time.Duration
		zone *time.Location
		fn   func(storage.Tx) error
	}{
		{0, time.UTC, func(tx storage.Tx) error {
			if err := tx.PutScope(domain.Scope{ID: "other", Name: "other"}, 0); err != nil {
				return err
			}
			if err := tx.SetExecutionExecutor("execution", "shell"); err != nil {
				return fmt.Errorf("work queries: set executor: %w", err)
			}
			for _, q := range []struct {
				id       domain.ID
				executor string
				want     error
				label    string
			}{
				{"execution", "shell", nil, "the same executor again"},
				{"execution", "claude", storage.ErrConflict, "another executor"},
				{"execution", "", storage.ErrInvalid, "an empty executor"},
				{"missing", "shell", storage.ErrNotFound, "a missing attempt"},
			} {
				if err := tx.SetExecutionExecutor(q.id, q.executor); q.want == nil && err != nil || q.want != nil && !errors.Is(err, q.want) {
					return fmt.Errorf("work queries: set executor to %s: %v, want %v", q.label, err, q.want)
				}
			}
			x, err := tx.Execution("execution")
			if err != nil {
				return err
			}
			x.Executor = "claude"
			if err = wantError(tx.PutExecution(x, x.Revision), storage.ErrInvalid); err != nil {
				return fmt.Errorf("work queries: an update changing the executor: %w", err)
			}
			x.Executor = ""
			return tx.PutExecution(x, x.Revision)
		}},
		{time.Second, time.UTC, func(tx storage.Tx) error {
			if err := tx.PutWork(domain.Work{ID: "w1", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, CorrelationKeys: github}, 0); err != nil {
				return err
			}
			if err := attempt(tx, "w1", 1, "claude"); err != nil {
				return err
			}
			if err := attempt(tx, "w1", 2, "shell"); err != nil {
				return err
			}
			return finish(tx, "w1", domain.WorkCancelled)
		}},
		// w2 and w3 are created at the same instant, written in two zones.
		{2 * time.Second, east, func(tx storage.Tx) error {
			// A writer's LatestExecutor is ignored: storage keeps it.
			// w2 owns only its lineage key, which names no source: it is
			// from its kind.
			if err := tx.PutWork(domain.Work{ID: "w2", Kind: "test.other", ScopeID: "other", State: domain.WorkReady, LatestExecutor: "forged", CorrelationKeys: []domain.CorrelationKey{domain.LineageKey("w2")}}, 0); err != nil {
				return err
			}
			if err := attempt(tx, "w2", 1, "claude"); err != nil {
				return err
			}
			return finish(tx, "w2", domain.WorkFailed)
		}},
		{2 * time.Second, time.UTC, func(tx storage.Tx) error {
			// w3 gained its lineage key before its issue's: it is from the
			// issue. Its last key, from another source, is beneath w1's.
			return tx.PutWork(domain.Work{ID: "w3", Kind: "test.objective", ScopeID: "scope", ParentID: "w1", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{domain.LineageKey("w3"), {Source: "github.issue", ExternalID: "issue/20"}, {Source: "test.pager", ExternalID: "issue/1/generation/2"}}}, 0)
		}},
		// Written five hours east, the time reads later than it is.
		{5*time.Second + 500*time.Millisecond, east, func(tx storage.Tx) error {
			w, err := tx.Work("w3")
			if err != nil {
				return err
			}
			w.Display = &domain.WorkDisplay{Title: "three"}
			return tx.PutWork(w, w.Revision)
		}},
		{6*time.Second + 1, time.UTC, func(tx storage.Tx) error {
			w, err := tx.Work("work")
			if err != nil {
				return err
			}
			w.Display = &domain.WorkDisplay{Title: "seed"}
			return tx.PutWork(w, w.Revision)
		}},
	}
	for _, st := range steps {
		if err := at(st.d, st.zone, st.fn); err != nil {
			return err
		}
	}
	return transact(s, c, func(tx storage.Tx) error {
		if x, err := tx.Execution("execution"); err != nil || x.Executor != "shell" {
			return fmt.Errorf("work queries: recorded executor %q after an update that omitted it (%v), want shell", x.Executor, err)
		}
		works, err := tx.ListWorks()
		if err != nil {
			return err
		}
		for _, w := range works {
			want := map[domain.ID]string{"work": "shell", "w1": "shell", "w2": "claude", "w3": ""}[w.ID]
			if w.LatestExecutor != want {
				return fmt.Errorf("work queries: %s's latest executor %q, want %q", w.ID, w.LatestExecutor, want)
			}
		}
		key := func(id domain.ID, o storage.WorkOrder) *storage.WorkKey {
			for _, w := range works {
				if w.ID == id {
					k := o.Key(w)
					return &k
				}
			}
			return nil
		}
		closed := []domain.WorkState{domain.WorkCancelled, domain.WorkFailed}
		prefix := func(source, id string) domain.CorrelationKey {
			return domain.CorrelationKey{Source: source, ExternalID: id}
		}
		for _, q := range []struct {
			q           storage.WorkQuery
			want, label string
		}{
			{storage.WorkQuery{}, "work w1 w2 w3", "every Work by creation"},
			{storage.WorkQuery{Order: storage.WorkCreatedDesc}, "w3 w2 w1 work", "latest created first"},
			{storage.WorkQuery{Order: storage.WorkUpdated}, "w1 w2 w3 work", "by update"},
			{storage.WorkQuery{Order: storage.WorkUpdatedDesc}, "work w3 w2 w1", "latest updated first"},
			{storage.WorkQuery{States: closed}, "w1 w2", "of two states"},
			{storage.WorkQuery{States: []domain.WorkState{domain.WorkRunning}}, "", "of a state no Work is in"},
			{storage.WorkQuery{ScopeID: "other"}, "w2", "of a scope"},
			{storage.WorkQuery{Within: []domain.ID{"other", "missing"}}, "w2", "within scopes"},
			{storage.WorkQuery{Within: []domain.ID{}}, "", "within no scope"},
			{storage.WorkQuery{ScopeID: "scope", Within: []domain.ID{"other"}}, "", "of a scope outside those within"},
			{storage.WorkQuery{Kind: "test.other"}, "w2", "of a kind"},
			{storage.WorkQuery{ParentID: "w1"}, "w3", "of a parent"},
			{storage.WorkQuery{Key: "issue/1"}, "w1 w3", "owning a key or one beneath it, whatever its source"},
			{storage.WorkQuery{Key: "issue/1", Order: storage.WorkCreatedDesc, Limit: 1}, "w3", "owning a key, the latest"},
			{storage.WorkQuery{Key: "issue/1", ScopeID: "scope", States: closed, Executor: "shell"}, "w1", "owning a key, of every other filter"},
			{storage.WorkQuery{Key: "issue"}, "w1 w3", "owning a key beneath one nobody owns"},
			{storage.WorkQuery{Key: "issue/2"}, "", "owning a key another's only begins with"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue/")}, "w1 w3", "owning a key of a source that begins with a prefix"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue/2")}, "w3", "owning a key that goes on from a prefix with no slash"},
			{storage.WorkQuery{KeyPrefix: prefix("test.pager", "issue/1")}, "w3", "owning a key of one source with a prefix another's has too"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue/20")}, "w3", "owning a key that is the whole prefix"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue/200")}, "", "owning a key a prefix goes on from"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue_")}, "", "owning a key a prefix would match as a pattern"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "")}, "w1 w3", "owning any key of a source"},
			{storage.WorkQuery{KeyPrefix: prefix("test.pager", "caf\u00ff")}, "w1", "owning a key with a prefix whose last byte has none above it in text"},
			{storage.WorkQuery{KeyPrefix: prefix("missing", "issue/")}, "", "owning a key of a source nobody has"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue/"), Order: storage.WorkCreatedDesc, Limit: 1}, "w3", "owning a key with a prefix, the latest"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue/"), After: key("w1", storage.WorkCreated), Limit: 1}, "w3", "owning a key with a prefix, a second page"},
			{storage.WorkQuery{KeyPrefix: prefix("github.issue", "issue/"), Key: "issue/1/generation/2", ScopeID: "scope", States: []domain.WorkState{domain.WorkReady}}, "w3", "owning a key with a prefix, of other filters"},
			{storage.WorkQuery{Sources: []string{"github.issue"}}, "w1 w3", "from a correlation source"},
			{storage.WorkQuery{Sources: []string{"test", "test.other"}}, "work w2", "from a source or kind"},
			{storage.WorkQuery{Executor: "shell"}, "work w1", "whose latest attempt is shell's"},
			{storage.WorkQuery{Executor: "claude"}, "w2", "whose latest attempt is claude's, not an earlier one"},
			{storage.WorkQuery{Executor: "missing"}, "", "of an executor no attempt has"},
			{storage.WorkQuery{Executor: "forged"}, "", "of an executor a writer claimed"},
			{storage.WorkQuery{UpdatedSince: t0.Add(2 * time.Second).In(east)}, "work w2 w3", "updated since an instant, inclusive"},
			{storage.WorkQuery{States: closed, ScopeID: "scope", Sources: []string{"github.issue"}, Executor: "shell"}, "w1", "of every filter at once"},
			{storage.WorkQuery{Order: storage.WorkCreatedDesc, Limit: 2}, "w3 w2", "a first page"},
			{storage.WorkQuery{Order: storage.WorkCreatedDesc, After: key("w2", storage.WorkCreatedDesc), Limit: 2}, "w1 work", "the page after a tie"},
			{storage.WorkQuery{Order: storage.WorkCreated, After: key("w2", storage.WorkCreated)}, "w3", "after a tie, ascending"},
			{storage.WorkQuery{Order: storage.WorkUpdatedDesc, States: []domain.WorkState{domain.WorkReady}, After: key("work", storage.WorkUpdatedDesc), Limit: 1}, "w3", "a filtered page by update"},
		} {
			got, err := tx.QueryWorks(q.q)
			if err != nil {
				return fmt.Errorf("work queries %s: %w", q.label, err)
			}
			var ids []string
			for _, w := range got {
				ids = append(ids, string(w.ID))
			}
			if g := strings.Join(ids, " "); g != q.want {
				return fmt.Errorf("work queries %s: got %q, want %q", q.label, g, q.want)
			}
			cq := q.q
			cq.Order, cq.After, cq.Limit = "", nil, 0
			all, err := tx.QueryWorks(cq)
			if err != nil {
				return err
			}
			if n, err := tx.CountWorks(q.q); err != nil || n != len(all) {
				return fmt.Errorf("work queries count %s: %d (%v), want %d", q.label, n, err, len(all))
			}
		}
		if _, err := tx.QueryWorks(storage.WorkQuery{Order: "sideways"}); !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("work queries in an unknown order: %v, want %v", err, storage.ErrInvalid)
		}
		for _, q := range []struct {
			q           storage.WorkQuery
			want, label string
		}{
			{storage.WorkQuery{}, "4 [other scope] [github.issue test test.other] [claude shell]", "of every Work"},
			{storage.WorkQuery{States: closed}, "2 [other scope] [github.issue test.other] [claude shell]", "of closed Work"},
			{storage.WorkQuery{Executor: "claude"}, "1 [other] [test.other] [claude]", "of an executor's Work"},
			{storage.WorkQuery{ScopeID: "scope", States: []domain.WorkState{domain.WorkReady}}, "2 [scope] [github.issue test] [shell]", "of ready Work in a scope, one without attempts"},
			{storage.WorkQuery{ScopeID: "missing"}, "0 [] [] []", "of no Work"},
			{storage.WorkQuery{Within: []domain.ID{"other"}}, "1 [other] [test.other] [claude]", "of Work within a scope"},
			{storage.WorkQuery{Within: []domain.ID{}}, "0 [] [] []", "of Work within no scope"},
		} {
			f, err := tx.WorkFacets(q.q)
			if err != nil {
				return fmt.Errorf("work facets %s: %w", q.label, err)
			}
			if g := fmt.Sprintf("%d %v %v %v", f.Count, f.ScopeIDs, f.Sources, f.Executors); g != q.want {
				return fmt.Errorf("work facets %s: got %q, want %q", q.label, g, q.want)
			}
		}
		return nil
	})
}

// attemptPages checks QueryExecutions in the orders by attempt: one Work's
// attempts by number, whatever order they were created in or their IDs come
// in, either way, from a cursor and up to a limit, narrowed as in any order;
// the same attempts by creation and by ID, which here aren't by number; that a
// query by number must name its Work; and that LatestAttempt follows a
// transaction's own writes.
func attemptPages(s storage.Store) error {
	c := NewClock()
	t0 := c.Now()
	if err := seed(s, c); err != nil {
		return err
	}
	latest := func(tx storage.Tx, want domain.ID, label string) error {
		x, ok, err := storage.LatestAttempt(tx, "a")
		if err != nil || x.ID != want || ok != (want != "") {
			return fmt.Errorf("the latest attempt %s: got %q %v (%v), want %q", label, x.ID, ok, err, want)
		}
		return nil
	}
	// Twelve attempts of a, so that a/10 comes before a/2 as text, each
	// created before the one it follows: the clock steps back.
	const attempts = 12
	at := func(n uint32) time.Time { return t0.Add(time.Hour - time.Duration(n)*time.Minute) }
	for n := uint32(1); n <= attempts; n++ {
		if err := s.Transact(context.Background(), storage.Guard{Now: at(n)}, func(tx storage.Tx) error {
			if n == 1 {
				for _, id := range []domain.ID{"a", "b"} {
					if err := tx.PutWork(domain.Work{ID: id, Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
						return err
					}
				}
				if err := latest(tx, "", "before the first"); err != nil {
					return err
				}
				if err := tx.PutExecution(domain.Execution{ID: "b/1", WorkID: "b", ExecutorBinding: "run", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}, 0); err != nil {
					return err
				}
			}
			x := domain.Execution{ID: domain.ID(fmt.Sprintf("a/%d", n)), WorkID: "a", ExecutorBinding: "run", Attempt: n, State: domain.ExecutionPending, TriggerID: "trigger"}
			if err := tx.PutExecution(x, 0); err != nil {
				return err
			}
			if err := latest(tx, x.ID, "in the transaction that wrote it"); err != nil || n == attempts {
				return err
			}
			x.State = domain.ExecutionCancelled
			return tx.PutExecution(x, 1)
		}); err != nil {
			return err
		}
	}
	return transact(s, c, func(tx storage.Tx) error {
		up, down := storage.ExecutionAttempt, storage.ExecutionAttemptDesc
		after := func(n uint32) *storage.ExecutionKey { return &storage.ExecutionKey{Attempt: n} }
		created := func(n uint32) *storage.ExecutionKey {
			return &storage.ExecutionKey{At: at(n), ID: domain.ID(fmt.Sprintf("a/%d", n))}
		}
		pending := []domain.ExecutionState{domain.ExecutionPending}
		for _, q := range []struct {
			q           storage.ExecutionQuery
			want, label string
		}{
			{storage.ExecutionQuery{WorkID: "a", Order: up}, "1 2 3 4 5 6 7 8 9 10 11 12", "first to last"},
			{storage.ExecutionQuery{WorkID: "a", Order: down}, "12 11 10 9 8 7 6 5 4 3 2 1", "last to first"},
			{storage.ExecutionQuery{WorkID: "a", Order: down, Limit: 1}, "12", "the latest"},
			{storage.ExecutionQuery{WorkID: "a", Order: up, After: after(9)}, "10 11 12", "after one"},
			{storage.ExecutionQuery{WorkID: "a", Order: up, After: after(9), Limit: 2}, "10 11", "a page after one"},
			{storage.ExecutionQuery{WorkID: "a", Order: down, After: after(3)}, "2 1", "after one, last to first"},
			{storage.ExecutionQuery{WorkID: "a", Order: up, After: after(0), Limit: 1}, "1", "after none"},
			{storage.ExecutionQuery{WorkID: "a", Order: up, After: after(12)}, "", "after the last"},
			{storage.ExecutionQuery{WorkID: "a", Order: up, States: pending}, "12", "of a state"},
			{storage.ExecutionQuery{WorkID: "a", Order: up, ScopeID: "other"}, "", "of another scope"},
			{storage.ExecutionQuery{WorkID: "a", Order: up, Within: []domain.ID{"scope"}, Limit: 2}, "1 2", "within its scope"},
			{storage.ExecutionQuery{WorkID: "missing", Order: down}, "", "of a Work that isn't there"},
			// The latest was created first, so by creation they run backwards.
			{storage.ExecutionQuery{WorkID: "a"}, "12 11 10 9 8 7 6 5 4 3 2 1", "by creation"},
			{storage.ExecutionQuery{WorkID: "a", Order: storage.ExecutionCreatedDesc, Within: []domain.ID{"other", "scope"}, Limit: 3}, "1 2 3", "latest created first, a page within its scope"},
			{storage.ExecutionQuery{WorkID: "a", After: created(9), Limit: 2}, "8 7", "by creation, a page after one"},
			{storage.ExecutionQuery{WorkID: "a", Order: storage.ExecutionCreatedDesc, After: created(9), Limit: 2}, "10 11", "latest created first, a page after one"},
			{storage.ExecutionQuery{WorkID: "a", States: pending}, "12", "by creation, of a state"},
			{storage.ExecutionQuery{WorkID: "a", States: append(pending, domain.ExecutionCancelled), After: created(12), Limit: 2}, "11 10", "by creation, a page of two states"},
			{storage.ExecutionQuery{WorkID: "a", Within: []domain.ID{"other"}}, "", "by creation, of another scope"},
			{storage.ExecutionQuery{WorkID: "missing", ScopeID: "scope"}, "", "by creation, of a Work that isn't there"},
			{storage.ExecutionQuery{WorkID: "a", Order: storage.ExecutionByID, ScopeID: "scope", After: &storage.ExecutionKey{ID: "a/10"}, Limit: 3}, "11 12 2", "by ID, a page after one"},
		} {
			xs, err := tx.QueryExecutions(q.q)
			var got []string
			for _, x := range xs {
				if x.WorkID != q.q.WorkID {
					return fmt.Errorf("attempts by number, %s: one of %s", q.label, x.WorkID)
				}
				got = append(got, fmt.Sprint(x.Attempt))
			}
			if g := strings.Join(got, " "); err != nil || g != q.want {
				return fmt.Errorf("attempts by number, %s: got %q (%v), want %q", q.label, g, err, q.want)
			}
		}
		for _, order := range []storage.ExecutionOrder{up, down} {
			if _, err := tx.QueryExecutions(storage.ExecutionQuery{Order: order, Limit: 1}); !errors.Is(err, storage.ErrInvalid) {
				return fmt.Errorf("attempts by number of no Work: %v, want %v", err, storage.ErrInvalid)
			}
		}
		return nil
	})
}

// executionQueries checks QueryExecutions against the attempts it selects:
// each filter and every order but by attempt, attempts of one instant in ID
// order either way, times compared across zones and keyset paging; and that a query
// follows an attempt's state as it changes and a transaction's own writes.
func executionQueries(s storage.Store) error {
	c := NewClock()
	t0 := c.Now()
	if err := seed(s, c); err != nil {
		return err
	}
	at := func(d time.Duration, zone *time.Location, fn func(storage.Tx) error) error {
		return s.Transact(context.Background(), storage.Guard{Now: t0.Add(d).In(zone)}, fn)
	}
	attempt := func(tx storage.Tx, work domain.ID, n uint32) error {
		return tx.PutExecution(domain.Execution{ID: domain.ID(fmt.Sprintf("%s/%d", work, n)), WorkID: work, ExecutorBinding: "run", Attempt: n, State: domain.ExecutionPending, TriggerID: "trigger"}, 0)
	}
	cancel := func(tx storage.Tx, id domain.ID) error {
		x, err := tx.Execution(id)
		if err != nil {
			return err
		}
		x.State = domain.ExecutionCancelled
		return tx.PutExecution(x, x.Revision)
	}
	ids := func(tx storage.Tx, q storage.ExecutionQuery) (string, error) {
		xs, err := tx.QueryExecutions(q)
		var out []string
		for _, x := range xs {
			out = append(out, string(x.ID))
		}
		return strings.Join(out, " "), err
	}
	pending := []domain.ExecutionState{domain.ExecutionPending}
	east := time.FixedZone("east", 5*3600)
	for _, st := range []struct {
		d    time.Duration
		zone *time.Location
		fn   func(storage.Tx) error
	}{
		// b, then a, each with an attempt created at the same instant, in
		// two zones.
		{time.Second, east, func(tx storage.Tx) error {
			for _, scope := range []domain.ID{"other", "third"} {
				if err := tx.PutScope(domain.Scope{ID: scope, Name: string(scope)}, 0); err != nil {
					return err
				}
			}
			for id, scope := range map[domain.ID]domain.ID{"a": "scope", "b": "other", "c": "third"} {
				if err := tx.PutWork(domain.Work{ID: id, Kind: "test.objective", ScopeID: scope, State: domain.WorkReady}, 0); err != nil {
					return err
				}
			}
			return attempt(tx, "b", 1)
		}},
		{time.Second, time.UTC, func(tx storage.Tx) error {
			if err := attempt(tx, "a", 1); err != nil {
				return err
			}
			if got, err := ids(tx, storage.ExecutionQuery{States: pending, Within: []domain.ID{"scope", "other"}}); err != nil || got != "execution a/1 b/1" {
				return fmt.Errorf("execution queries in the transaction that wrote: got %q (%v), want %q", got, err, "execution a/1 b/1")
			}
			return cancel(tx, "a/1")
		}},
		// Written five hours east, the time reads later than it is.
		{2*time.Second + 1, east, func(tx storage.Tx) error { return attempt(tx, "a", 2) }},
		{2*time.Second + 2, time.UTC, func(tx storage.Tx) error { return attempt(tx, "c", 1) }},
		{time.Minute, time.UTC, func(tx storage.Tx) error { return cancel(tx, "b/1") }},
	} {
		if err := at(st.d, st.zone, st.fn); err != nil {
			return err
		}
	}
	return transact(s, c, func(tx storage.Tx) error {
		key := func(id domain.ID) *storage.ExecutionKey {
			x, err := tx.Execution(id)
			if err != nil {
				return nil
			}
			k := storage.KeyOf(x)
			return &k
		}
		cancelled := []domain.ExecutionState{domain.ExecutionCancelled}
		// The scopes a reader with many covers, among them two of the three.
		many := []domain.ID{"scope", "third"}
		for i := range 600 {
			many = append(many, domain.ID(fmt.Sprintf("absent/%d", i)))
		}
		desc, byID := storage.ExecutionCreatedDesc, storage.ExecutionByID
		for _, q := range []struct {
			q           storage.ExecutionQuery
			want, label string
		}{
			{storage.ExecutionQuery{}, "execution a/1 b/1 a/2 c/1", "every attempt by creation"},
			{storage.ExecutionQuery{Order: desc}, "c/1 a/2 a/1 b/1 execution", "latest first, one instant's still by ID"},
			{storage.ExecutionQuery{States: pending}, "execution a/2 c/1", "of a state"},
			{storage.ExecutionQuery{States: cancelled}, "a/1 b/1", "of the state attempts moved to"},
			{storage.ExecutionQuery{States: append(cancelled, pending...), Order: desc, Limit: 3}, "c/1 a/2 a/1", "of two states, a page"},
			{storage.ExecutionQuery{States: append(pending, pending...)}, "execution a/2 c/1", "of a state named twice"},
			{storage.ExecutionQuery{States: []domain.ExecutionState{domain.ExecutionFailed}}, "", "of a state no attempt is in"},
			{storage.ExecutionQuery{ScopeID: "scope"}, "execution a/1 a/2", "of a scope"},
			{storage.ExecutionQuery{ScopeID: "scope", States: pending, Order: desc}, "a/2 execution", "of a scope and state"},
			{storage.ExecutionQuery{ScopeID: "missing"}, "", "of a scope with none"},
			{storage.ExecutionQuery{Within: []domain.ID{"third", "other"}}, "b/1 c/1", "within scopes"},
			{storage.ExecutionQuery{Within: []domain.ID{"scope", "other"}, States: cancelled, Order: desc}, "a/1 b/1", "within scopes, of a state"},
			{storage.ExecutionQuery{Within: many, Order: desc, Limit: 3}, "c/1 a/2 a/1", "within many scopes, a page"},
			{storage.ExecutionQuery{Within: []domain.ID{}}, "", "within no scope"},
			{storage.ExecutionQuery{Within: []domain.ID{}, States: pending, Order: desc, After: key("a/2"), Limit: 2}, "", "within no scope, a page"},
			{storage.ExecutionQuery{ScopeID: "scope", Within: []domain.ID{"other"}}, "", "of a scope outside those within"},
			{storage.ExecutionQuery{ScopeID: "scope", Within: []domain.ID{"other", "scope"}}, "execution a/1 a/2", "of a scope among those within"},
			{storage.ExecutionQuery{WorkID: "a", Order: desc}, "a/2 a/1", "of a Work"},
			{storage.ExecutionQuery{WorkID: "a", States: cancelled, ScopeID: "scope"}, "a/1", "of a Work, of every other filter"},
			{storage.ExecutionQuery{WorkID: "a", Within: []domain.ID{"other"}}, "", "of a Work outside the scopes within"},
			{storage.ExecutionQuery{WorkID: "missing"}, "", "of a Work that isn't there"},
			{storage.ExecutionQuery{Limit: 2}, "execution a/1", "a first page"},
			{storage.ExecutionQuery{After: key("a/1"), Limit: 2}, "b/1 a/2", "the page after one of an instant"},
			{storage.ExecutionQuery{Order: desc, Limit: 3}, "c/1 a/2 a/1", "a first page, latest first"},
			{storage.ExecutionQuery{Order: desc, After: key("a/1"), Limit: 2}, "b/1 execution", "the page after one of an instant, latest first"},
			{storage.ExecutionQuery{Order: desc, After: key("a/2"), States: cancelled, Within: []domain.ID{"scope", "other"}, Limit: 1}, "a/1", "a page of every filter"},
			{storage.ExecutionQuery{WorkID: "a", After: key("a/1")}, "a/2", "a Work's page"},
			{storage.ExecutionQuery{After: key("c/1")}, "", "the page after the last"},
			{storage.ExecutionQuery{Order: byID}, "a/1 a/2 b/1 c/1 execution", "every attempt by ID"},
			{storage.ExecutionQuery{Order: byID, Limit: 2}, "a/1 a/2", "a first page by ID"},
			{storage.ExecutionQuery{Order: byID, After: &storage.ExecutionKey{ID: "a/2"}, Limit: 2}, "b/1 c/1", "the page after one by ID"},
			{storage.ExecutionQuery{Order: byID, After: &storage.ExecutionKey{ID: "a/3"}}, "b/1 c/1 execution", "the page after an ID nothing has"},
			{storage.ExecutionQuery{Order: byID, ScopeID: "scope"}, "a/1 a/2 execution", "of a scope by ID"},
			{storage.ExecutionQuery{Order: byID, Within: []domain.ID{"third", "other"}, Limit: 1}, "b/1", "within scopes, a page by ID"},
			{storage.ExecutionQuery{Order: byID, Within: []domain.ID{"scope", "third"}, After: &storage.ExecutionKey{ID: "a/1"}, Limit: 2}, "a/2 c/1", "within scopes, the page after one by ID"},
			{storage.ExecutionQuery{Order: byID, Within: []domain.ID{}}, "", "within no scope by ID"},
			{storage.ExecutionQuery{Order: byID, WorkID: "a", After: &storage.ExecutionKey{ID: "a/1"}}, "a/2", "a Work's page by ID"},
		} {
			if got, err := ids(tx, q.q); err != nil || got != q.want {
				return fmt.Errorf("execution queries %s: got %q (%v), want %q", q.label, got, err, q.want)
			}
		}
		for _, work := range []domain.ID{"", "a"} {
			if _, err := tx.QueryExecutions(storage.ExecutionQuery{Order: "sideways", WorkID: work}); !errors.Is(err, storage.ErrInvalid) {
				return fmt.Errorf("execution queries in an unknown order: %v, want %v", err, storage.ErrInvalid)
			}
			if _, err := tx.QueryExecutions(storage.ExecutionQuery{Order: byID, WorkID: work, States: pending}); !errors.Is(err, storage.ErrInvalid) {
				return fmt.Errorf("execution queries by ID of a state: %v, want %v", err, storage.ErrInvalid)
			}
		}
		return nil
	})
}
