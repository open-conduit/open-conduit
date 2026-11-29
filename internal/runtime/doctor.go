package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Check statuses. Info carries declared limitations that are not faults.
const (
	CheckOK   = "ok"
	CheckInfo = "info"
	CheckWarn = "warn"
	CheckFail = "fail"
)

// Check is one safe health/doctor finding. Code is stable; Detail and Items
// carry identifiers and counts only, never payloads, references or secrets.
type Check struct {
	Name, Status, Code, Detail string
	Items                      []string
}

// DoctorOptions selects generic runtime diagnostics. Exporter- or host-
// specific checks are contributed by their extensions through management.
type DoctorOptions struct {
	Ingress *Ingress
	// LagFactor marks a source lagging when its last complete scan is older
	// than LagFactor reconcile intervals (default 2).
	LagFactor int
	// Limit bounds identifiers listed per check (default 20).
	Limit int
	// UnroutedAge is how long an Event may stay unrouted before the
	// routing check warns about it (default 10m).
	UnroutedAge time.Duration
}

const doctorNamespace = "core.doctor"

// SourceLag classifies one ingress source's reconcile: failing when its
// last scan failed, and lagging when it has gone more than factor
// reconcile intervals without a complete scan (or, never having completed
// one, is more than an interval past due).
func SourceLag(s IngressStatus, now time.Time, factor int) (failing, lagging bool) {
	switch {
	case s.Inactive:
		return false, false
	case s.LastError != "":
		return true, false
	case s.LastComplete.IsZero() && !s.PacedSince.IsZero():
		// A deferred page moves NextDue on, so it can't show the wait.
		return false, now.Sub(s.PacedSince) > s.Interval
	case s.LastComplete.IsZero():
		return false, now.Sub(s.NextDue) > s.Interval
	default:
		return false, now.Sub(s.LastComplete) > time.Duration(factor)*s.Interval
	}
}

// Diagnose runs generic runtime checks: storage read/write, reconcile lag,
// lease recovery backlog, unconfirmed resource holds, retention backlog and
// declared non-re-derivable delivery families. It never mutates domain state:
// only the storage probe writes, and every other check reads through a View.
func Diagnose(ctx context.Context, store storage.Store, now time.Time, o DoctorOptions) []Check {
	if o.LagFactor <= 0 {
		o.LagFactor = 2
	}
	if o.Limit <= 0 {
		o.Limit = 20
	}
	if o.UnroutedAge <= 0 {
		o.UnroutedAge = 10 * time.Minute
	}
	limit := func(items []string) []string {
		sort.Strings(items)
		if len(items) > o.Limit {
			return append(items[:o.Limit:o.Limit], fmt.Sprintf("(+%d more)", len(items)-o.Limit))
		}
		return items
	}
	var checks []Check
	storageCheck := Check{Name: "storage", Status: CheckOK, Code: "ready", Detail: "coordination storage read/write transaction committed"}
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if _, err := tx.ListScopes(); err != nil {
			return err
		}
		if err := tx.Put(doctorNamespace, "probe", []byte(`"`+now.UTC().Format(time.RFC3339Nano)+`"`)); err != nil {
			return err
		}
		return tx.Delete(doctorNamespace, "probe")
	}); err != nil {
		storageCheck = Check{Name: "storage", Status: CheckFail, Code: "storage_unavailable", Detail: "coordination storage transaction failed"}
		return append(checks, storageCheck)
	}
	checks = append(checks, storageCheck)

	var expired, holds, retention, overBudget []string
	parked := 0
	// The rest only reads, so it runs as a View and never queues behind the
	// daemon's writes. Its cost follows what is outstanding (live attempts,
	// unconfirmed holds, unreleased retention), not the whole history.
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		expired, holds, retention, overBudget, parked = nil, nil, nil, nil, 0
		xs, err := heldCandidates(tx)
		if err != nil {
			return err
		}
		for _, x := range xs {
			switch {
			case x.State == domain.ExecutionRunning && !now.Before(x.Lease.ExpiresAt):
				expired = append(expired, string(x.ID))
			case x.State == domain.ExecutionParked:
				parked++
			case x.State.Terminal():
				state, err := attemptState(tx, x.ID)
				if err == nil && !state.Excluded {
					holds = append(holds, fmt.Sprintf("%s blocks work %s", x.ID, x.WorkID))
				} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
					return err
				}
			}
		}
		pending, err := pendingRetention(tx)
		if err != nil {
			return err
		}
		for _, r := range pending {
			retention = append(retention, string(r.ExecutionID))
		}
		held, err := tx.List(holdNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range held {
			var h Hold
			if err = json.Unmarshal(row.Value, &h); err != nil {
				return err
			}
			if h.Kind != HoldKindBudget {
				continue
			}
			if a, err := tx.Event(h.EventID); err == nil {
				overBudget = append(overBudget, string(a.Event.WorkID)+": "+h.Reason)
			} else if !errors.Is(err, storage.ErrNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return append(checks, Check{Name: "executions", Status: CheckFail, Code: "storage_unavailable", Detail: "execution history could not be read"})
	}
	if len(expired) > 0 {
		checks = append(checks, Check{Name: "lease_recovery", Status: CheckWarn, Code: "expired_leases", Detail: fmt.Sprintf("%d running attempt(s) hold expired leases and await recovery", len(expired)), Items: limit(expired)})
	} else {
		checks = append(checks, Check{Name: "lease_recovery", Status: CheckOK, Code: "current", Detail: fmt.Sprintf("no expired leases; %d parked attempt(s)", parked)})
	}
	if len(holds) > 0 {
		checks = append(checks, Check{Name: "resource_holds", Status: CheckWarn, Code: "unconfirmed_stop", Detail: fmt.Sprintf("%d finished attempt(s) still hold capacity, and their Work's next attempt, until a verified stop is confirmed", len(holds)), Items: limit(holds)})
	} else {
		checks = append(checks, Check{Name: "resource_holds", Status: CheckOK, Code: "released", Detail: "every finished attempt has confirmed resource exclusion"})
	}
	if len(retention) > 0 {
		checks = append(checks, Check{Name: "retention", Status: CheckWarn, Code: "release_pending", Detail: fmt.Sprintf("%d expired attempt(s) still have content or executor state to release", len(retention)), Items: limit(retention)})
	} else {
		checks = append(checks, Check{Name: "retention", Status: CheckOK, Code: "current", Detail: "no pending retention releases"})
	}
	checks = append(checks, routingCheck(ctx, store, now, o.UnroutedAge, limit))
	if len(overBudget) > 0 {
		checks = append(checks, Check{Name: "budgets", Status: CheckWarn, Code: "over_budget", Detail: fmt.Sprintf("%d Work held over budget; raise the limit or release the hold", len(overBudget)), Items: limit(overBudget)})
	} else {
		checks = append(checks, Check{Name: "budgets", Status: CheckOK, Code: "within", Detail: "no Work is held over budget"})
	}

	if o.Ingress == nil {
		return append(checks, Check{Name: "reconcile_lag", Status: CheckInfo, Code: "no_ingress", Detail: "no ingress sources are registered"})
	}
	statuses, err := o.Ingress.Inspect(ctx)
	if err != nil {
		return append(checks, Check{Name: "reconcile_lag", Status: CheckFail, Code: "storage_unavailable", Detail: "ingress state could not be read"})
	}
	var lagging, failing, limited, current []string
	for _, s := range statuses {
		if s.Inactive {
			continue
		}
		switch {
		case s.LastError == "" && s.LastComplete.IsZero():
			current = append(current, fmt.Sprintf("%s: first reconcile pending (every %s)%s", s.Name, s.Interval, paced(s, now)))
		case s.LastError == "":
			current = append(current, fmt.Sprintf("%s: reconciled %s ago (every %s)%s", s.Name, now.Sub(s.LastComplete).Truncate(time.Second), s.Interval, paced(s, now)))
		}
		switch fails, lags := SourceLag(s, now, o.LagFactor); {
		case fails:
			cause := s.LastError
			if s.Failure != nil {
				cause += ": " + s.Failure.String()
			}
			failing = append(failing, fmt.Sprintf("%s: %s (failures %d, next %s)", s.Name, cause, s.Failures, s.NextDue.UTC().Format(time.RFC3339)))
		case lags && s.LastComplete.IsZero():
			lagging = append(lagging, fmt.Sprintf("%s: no complete scan yet (every %s)%s", s.Name, s.Interval, paced(s, now)))
		case lags:
			lagging = append(lagging, fmt.Sprintf("%s: last complete %s ago (every %s)%s", s.Name, now.Sub(s.LastComplete).Truncate(time.Second), s.Interval, paced(s, now)))
		}
		for _, f := range s.Families {
			if !f.ReDerivable {
				limited = append(limited, fmt.Sprintf("%s %s: %s", s.Name, f.Type, f.Loss))
			}
		}
	}
	switch {
	case len(failing) > 0:
		checks = append(checks, Check{Name: "reconcile_lag", Status: CheckWarn, Code: "scan_failing", Detail: fmt.Sprintf("%d source(s) failing reconcile", len(failing)), Items: limit(append(failing, lagging...))})
	case len(lagging) > 0:
		checks = append(checks, Check{Name: "reconcile_lag", Status: CheckWarn, Code: "lagging", Detail: fmt.Sprintf("%d source(s) behind their reconcile interval", len(lagging)), Items: limit(lagging)})
	default:
		checks = append(checks, Check{Name: "reconcile_lag", Status: CheckOK, Code: "current", Detail: fmt.Sprintf("%d source(s) within their reconcile interval", len(statuses)), Items: limit(current)})
	}
	if len(limited) > 0 {
		checks = append(checks, Check{Name: "non_rederivable", Status: CheckInfo, Code: "declared", Detail: fmt.Sprintf("%d declared delivery famil(ies) cannot be recovered by reconcile if push is lost", len(limited)), Items: limit(limited)})
	} else {
		checks = append(checks, Check{Name: "non_rederivable", Status: CheckOK, Code: "none", Detail: "every registered delivery family is recoverable by reconcile"})
	}
	return checks
}

// paced is a source's note that the provider is pacing its scan.
func paced(s IngressStatus, now time.Time) string {
	if s.PacedSince.IsZero() || !s.NextDue.After(now) {
		return ""
	}
	return ", paced by the provider until " + s.NextDue.UTC().Format(time.RFC3339)
}

// PinnedExecutorCheck reports attempts that still need their pinned executor
// (live, parked or holding an unconfirmed resource) but whose generation and
// registration are not installed, so recovery, resume or stop cannot run.
func (s *Scheduler) PinnedExecutorCheck(ctx context.Context) Check {
	var missing []string
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		missing = nil
		xs, err := heldCandidates(tx)
		if err != nil {
			return err
		}
		for _, x := range xs {
			state, err := attemptState(tx, x.ID)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if x.State.Terminal() && state.Excluded {
				continue
			}
			if _, err := s.executorFor(state); err != nil {
				missing = append(missing, fmt.Sprintf("%s (generation %s, executor %s)", x.ID, state.Generation, state.Executor))
			}
		}
		return nil
	})
	switch {
	case err != nil:
		return Check{Name: "pinned_executors", Status: CheckFail, Code: "storage_unavailable", Detail: "attempt pins could not be read"}
	case len(missing) > 0:
		sort.Strings(missing)
		return Check{Name: "pinned_executors", Status: CheckFail, Code: "executor_missing", Detail: fmt.Sprintf("%d attempt(s) pin an executor that is not installed", len(missing)), Items: missing}
	}
	return Check{Name: "pinned_executors", Status: CheckOK, Code: "installed", Detail: "every live or held attempt has its pinned executor installed"}
}

// routingCheck warns about Events still unrouted after age: each holds the
// Work it targets. Routing gives up on a failing one by itself; one stuck
// for another reason (its identity no longer resolves) needs `events skip`.
func routingCheck(ctx context.Context, store storage.Store, now time.Time, age time.Duration, limit func([]string) []string) Check {
	var stuck []string
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		stuck = nil
		events, err := tx.UnroutedEvents(0, 0)
		if err != nil {
			return err
		}
		for _, a := range events {
			if a.Routed || now.Sub(a.Event.ReceivedAt) < age {
				continue
			}
			// Input a disabled scope holds until it is enabled again is
			// waiting as it should, not stuck.
			if scope, e := scopeForEvent(tx, a); e == nil && scope != "" {
				if state, e := ScopeStateInTx(tx, scope); e != nil {
					return e
				} else if state == ScopeDisabled {
					continue
				}
			}
			item := fmt.Sprintf("%s (%s, unrouted for %s)", a.Event.ID, a.Event.Type, now.Sub(a.Event.ReceivedAt).Round(time.Minute))
			if f, ok, e := RouteFailureInTx(tx, a.Event.ID); e != nil {
				return e
			} else if ok {
				item += fmt.Sprintf(": %d route failure(s), last %s", f.Attempts, f.Code)
			}
			stuck = append(stuck, item)
		}
		return nil
	})
	if err != nil {
		return Check{Name: "routing", Status: CheckFail, Code: "storage_unavailable", Detail: "unrouted events could not be read"}
	}
	if len(stuck) > 0 {
		return Check{Name: "routing", Status: CheckWarn, Code: "unrouted_events", Detail: fmt.Sprintf("%d event(s) unrouted for over %s hold their Work; open-conduit events skip ID lets it move on", len(stuck), age), Items: limit(stuck)}
	}
	return Check{Name: "routing", Status: CheckOK, Code: "current", Detail: "no event has been waiting to be routed"}
}
