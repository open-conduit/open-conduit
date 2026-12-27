package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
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
// Data is what an extension's check found for a program to read, under the
// extension's own schema: the host passes it on and never reads it.
type Check struct {
	Name, Status, Code, Detail string
	Items                      []string
	Data                       domain.Payload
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
	case s.Inactive || s.PushOnly:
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

	var expired, pending, holds, retention, overBudget, atLimit, unanswered, noSecret []string
	parked := 0
	// The rest only reads, so it runs as a View and never queues behind the
	// daemon's writes. Its cost follows what is outstanding (live attempts,
	// unconfirmed holds, unreleased retention), not the whole history.
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		expired, pending, holds, retention, overBudget, atLimit, unanswered, noSecret, parked = nil, nil, nil, nil, nil, nil, nil, nil, 0
		xs, err := heldCandidates(tx)
		if err != nil {
			return err
		}
		for _, x := range xs {
			switch {
			case x.State == domain.ExecutionRunning:
				// One recovery couldn't adopt says what it is short of,
				// whether its lease is held for the next try or not.
				state, err := attemptState(tx, x.ID)
				if err != nil && !errors.Is(err, storage.ErrNotFound) {
					return err
				}
				if a := state.Adoption; err == nil && a != nil {
					pending = append(pending, fmt.Sprintf("%s of work %s: %s; tried %d time(s) since %s", x.ID, x.WorkID, a.Missing, a.Tries, a.Since.UTC().Format(time.RFC3339)))
				} else if !now.Before(x.Lease.ExpiresAt) {
					expired = append(expired, string(x.ID))
				}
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
		releases, err := pendingRetention(tx)
		if err != nil {
			return err
		}
		for _, r := range releases {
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
			if h.Kind != HoldKindBudget && h.Kind != HoldKindOutage && h.Kind != HoldKindSecret && (h.Kind != HoldKindUsageLimit || h.Limit == nil) {
				continue
			}
			a, err := tx.Event(h.EventID)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			} else if err != nil {
				return err
			}
			item := string(a.Event.WorkID) + ": " + h.Reason
			if h.Kind == HoldKindBudget {
				overBudget = append(overBudget, item)
			} else if h.Kind == HoldKindOutage {
				unanswered = append(unanswered, item)
			} else if h.Kind == HoldKindSecret {
				noSecret = append(noSecret, item)
			} else {
				atLimit = append(atLimit, item+" Next tried "+h.Limit.Until.UTC().Format(time.RFC3339)+".")
			}
		}
		return nil
	})
	if err != nil {
		return append(checks, Check{Name: "executions", Status: CheckFail, Code: "storage_unavailable", Detail: "execution history could not be read"})
	}
	var recovery []string
	code := "expired_leases"
	if len(expired) > 0 {
		recovery = append(recovery, fmt.Sprintf("%d running attempt(s) hold expired leases and await recovery", len(expired)))
	} else {
		code = "adoption_pending"
	}
	if len(pending) > 0 {
		recovery = append(recovery, fmt.Sprintf("%d running attempt(s) can't be adopted until what each is short of can be looked up; that is tried again until the turn's time limit", len(pending)))
	}
	if len(recovery) > 0 {
		checks = append(checks, Check{Name: "lease_recovery", Status: CheckWarn, Code: code, Detail: strings.Join(recovery, "; "), Items: limit(append(expired, pending...))})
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
	checks = append(checks, routingCheck(ctx, store, now, o.UnroutedAge, limit), failedRoutesCheck(ctx, store, now, limit), waitsCheck(ctx, store, now, limit))
	if len(overBudget) > 0 {
		checks = append(checks, Check{Name: "budgets", Status: CheckWarn, Code: "over_budget", Detail: fmt.Sprintf("%d Work held over budget; raise the limit or release the hold", len(overBudget)), Items: limit(overBudget)})
	} else {
		checks = append(checks, Check{Name: "budgets", Status: CheckOK, Code: "within", Detail: "no Work is held over budget"})
	}
	if len(atLimit) > 0 {
		checks = append(checks, Check{Name: "usage_limits", Status: CheckWarn, Code: "held", Detail: fmt.Sprintf("%d Work held at a usage limit; each carries on by itself, or release its hold (open-conduit work release) to try it now", len(atLimit)), Items: limit(atLimit)})
	} else {
		checks = append(checks, Check{Name: "usage_limits", Status: CheckOK, Code: "clear", Detail: "no Work is held at a usage limit"})
	}
	if len(unanswered) > 0 {
		checks = append(checks, Check{Name: "outages", Status: CheckWarn, Code: "held", Detail: fmt.Sprintf("%d Work held because a service isn't answering; one at a time tries again, and all carry on once it does, or release a hold (open-conduit work release) to try that Work now", len(unanswered)), Items: limit(unanswered)})
	} else {
		checks = append(checks, Check{Name: "outages", Status: CheckOK, Code: "clear", Detail: "no Work is held for a service that isn't answering"})
	}

	if len(noSecret) > 0 {
		checks = append(checks, Check{Name: "missing_secrets", Status: CheckWarn, Code: "held", Detail: fmt.Sprintf("%d Work held for a secret that isn't stored; store it (open-conduit secret set) and each starts by itself", len(noSecret)), Items: limit(noSecret)})
	} else {
		checks = append(checks, Check{Name: "missing_secrets", Status: CheckOK, Code: "clear", Detail: "no Work is held for a secret that isn't stored"})
	}

	checks = append(checks, disabledScopesCheck(ctx, store, now, limit))

	if o.Ingress == nil {
		return append(checks, Check{Name: "reconcile_lag", Status: CheckInfo, Code: "no_ingress", Detail: "no ingress sources are registered"})
	}
	statuses, err := o.Ingress.Inspect(ctx)
	if err != nil {
		return append(checks, Check{Name: "reconcile_lag", Status: CheckFail, Code: "storage_unavailable", Detail: "ingress state could not be read"})
	}
	var lagging, failing, stranded, limited, current []string
	scanned := 0
	for _, s := range statuses {
		if s.Inactive {
			continue
		}
		if !s.PushOnly {
			scanned++
		}
		switch {
		case s.PushOnly:
			current = append(current, s.Name+": push only, so there is nothing to reconcile")
		case s.LastError == "" && s.LastComplete.IsZero():
			current = append(current, fmt.Sprintf("%s: first reconcile pending (every %s)%s", s.Name, s.Interval, paced(s, now)))
		case s.LastError == "":
			current = append(current, fmt.Sprintf("%s: reconciled %s ago (every %s)%s%s", s.Name, now.Sub(s.LastComplete).Truncate(time.Second), s.Interval, paced(s, now), leftOut(s)))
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
		case slices.ContainsFunc(s.LeftOut, func(c IngressScopeItems) bool { return c.Unfinished > 0 }):
			stranded = append(stranded, s.Name+leftOut(s))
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
	case len(stranded) > 0:
		checks = append(checks, Check{Name: "reconcile_lag", Status: CheckWarn, Code: "work_in_other_scope", Detail: fmt.Sprintf("%d source(s) read changes for unfinished Work that another source started in another scope, which doesn't get them; finish or cancel that Work, or move the source's entry to its scope", len(stranded)), Items: limit(stranded)})
	default:
		checks = append(checks, Check{Name: "reconcile_lag", Status: CheckOK, Code: "current", Detail: fmt.Sprintf("%d source(s) within their reconcile interval", scanned), Items: limit(current)})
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

// leftOut is a source's note of the items its last scan left out.
func leftOut(s IngressStatus) string {
	var b strings.Builder
	for _, c := range s.LeftOut {
		fmt.Fprintf(&b, ", %d changed item(s) left to Work in scope %s (%d unfinished)", c.Items, c.ScopeID, c.Unfinished)
	}
	return b.String()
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

// waitsCheck warns about open Work that nothing can carry on: a wait with no
// timeout, dependency or correlation able to wake it, one whose timeout is
// gone, one blocked without the hold that would show it, a dependency that
// could not be installed, and a retry that is due with no Timer to start it.
func waitsCheck(ctx context.Context, store storage.Store, now time.Time, limit func([]string) []string) Check {
	var stranded []string
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		stranded = nil
		waits, err := tx.ActiveWaits()
		if err != nil {
			return err
		}
		subscribed := subscribedWaits(tx)
		for _, w := range waits {
			work, err := tx.Work(w.WorkID)
			if err != nil {
				return err
			}
			if work.State.Terminal() {
				continue
			}
			why, err := strandedWaitInTx(tx, w, subscribed)
			if err != nil {
				return err
			}
			if why != "" {
				stranded = append(stranded, fmt.Sprintf("work %s: %s %s", w.WorkID, w.ID, why))
			}
		}
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		for _, w := range works {
			if w.State != domain.WorkReady {
				continue
			}
			lost, err := retryLostInTx(tx, w.ID)
			if err != nil {
				return err
			}
			if lost {
				stranded = append(stranded, fmt.Sprintf("work %s: its retry has no timer to start it; open-conduit work retry starts it", w.ID))
			}
		}
		return nil
	})
	if err != nil {
		return Check{Name: "waits", Status: CheckFail, Code: "storage_unavailable", Detail: "waits could not be read"}
	}
	if len(stranded) > 0 {
		return Check{Name: "waits", Status: CheckWarn, Code: "stranded", Detail: fmt.Sprintf("%d wait(s) or retries can't carry their Work on as they should", len(stranded)), Items: limit(stranded)}
	}
	return Check{Name: "waits", Status: CheckOK, Code: "current", Detail: "everything waiting has something able to wake it"}
}

// disabledScopesCheck lists the Work that would start but for its scope, which
// is disabled. It is no fault: an operator asked for it, or the scope's config
// folder is gone, which the config check reports.
func disabledScopesCheck(ctx context.Context, store storage.Store, now time.Time, limit func([]string) []string) Check {
	var waiting []string
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		waiting = nil
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		for _, w := range works {
			state, err := ScopeHoldingInTx(tx, w)
			if err != nil {
				return err
			}
			if state != ScopeActive {
				waiting = append(waiting, fmt.Sprintf("%s in %s: %s", w.ID, w.ScopeID, state.Waiting()))
			}
		}
		return nil
	})
	if err != nil {
		return Check{Name: "disabled_scopes", Status: CheckFail, Code: "storage_unavailable", Detail: "Work in disabled scopes could not be read"}
	}
	if len(waiting) > 0 {
		return Check{Name: "disabled_scopes", Status: CheckInfo, Code: "waiting", Detail: fmt.Sprintf("%d Work won't start while its scope is disabled; each keeps its input and its retries", len(waiting)), Items: limit(waiting)}
	}
	return Check{Name: "disabled_scopes", Status: CheckOK, Code: "clear", Detail: "no Work is waiting for its scope to be enabled"}
}

// strandedWaitInTx is what is wrong with an active Wait, or "". A blocked one
// whose Work is held shows its reason there already.
func strandedWaitInTx(tx storage.Tx, w domain.Wait, subscribed func() (map[domain.ID]bool, error)) (string, error) {
	var meta waitMetadata
	if err := getJSON(tx, waitNamespace, identity(string(w.ID)), &meta); errors.Is(err, storage.ErrNotFound) {
		return "has no record of what wakes it", nil
	} else if err != nil {
		return "", err
	}
	if meta.Blocked {
		if _, held, err := HoldInTx(tx, w.WorkID); err != nil || held {
			return "", err
		}
		return "is blocked and its Work isn't held; hold and release the Work to unblock it", nil
	}
	able, err := wakeableInTx(tx, w, meta, subscribed)
	if err != nil {
		return "", err
	}
	if !able {
		return "has no timer, dependency or correlation able to wake it", nil
	}
	if len(meta.Refused) > 0 {
		names := make([]string, len(meta.Refused))
		for i, r := range meta.Refused {
			names[i] = r.String()
		}
		return "can't wait on " + strings.Join(names, ", "), nil
	}
	lost, err := timerLostInTx(tx, meta.Timer)
	if err != nil || !lost {
		return "", err
	}
	return "has lost its timeout", nil
}

// timerLostInTx reports whether timer, armed once, is gone without its Event.
func timerLostInTx(tx storage.Tx, timer domain.Timer) (bool, error) {
	if timer.ID == "" {
		return false, nil
	}
	if _, err := tx.Timer(timer.ID); !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	_, err := tx.Event(timer.Event.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return true, nil
	}
	return false, err
}

func retryLostInTx(tx storage.Tx, work domain.ID) (bool, error) {
	state, ok, err := RetryStateInTx(tx, work)
	if err != nil || !ok || !state.Blocked || state.Exhausted || state.TimerID == "" {
		return false, err
	}
	if _, held, err := HoldInTx(tx, work); err != nil || held {
		return false, err
	}
	return timerLostInTx(tx, domain.Timer{ID: state.TimerID, Event: domain.Event{ID: state.RetryEventID}})
}

// routingCheck warns about Events still unrouted after age: each holds the
// Work it targets, unless it is set aside until its route answers, when its Work
// may be missing it. Routing gives up on a failing one by itself; one stuck
// for another reason (its identity no longer resolves) needs `events skip`.
func routingCheck(ctx context.Context, store storage.Store, now time.Time, age time.Duration, limit func([]string) []string) Check {
	var stuck []string
	var aside int
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		stuck, aside = nil, 0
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
			if setAside(a) {
				item += "; holds nothing up"
				aside++
			}
			stuck = append(stuck, item)
		}
		return nil
	})
	if err != nil {
		return Check{Name: "routing", Status: CheckFail, Code: "storage_unavailable", Detail: "unrouted events could not be read"}
	}
	if len(stuck) > 0 && aside == len(stuck) {
		return Check{Name: "routing", Status: CheckWarn, Code: "unrouted_events", Detail: fmt.Sprintf("%d event(s) unanswered for over %s: their route keeps failing, so the Work they are for hasn't been given them; open-conduit events reroute ID asks it again now", len(stuck), age), Items: limit(stuck)}
	}
	if len(stuck) > 0 {
		return Check{Name: "routing", Status: CheckWarn, Code: "unrouted_events", Detail: fmt.Sprintf("%d event(s) unrouted for over %s hold their Work; open-conduit events skip ID lets it move on", len(stuck), age), Items: limit(stuck)}
	}
	return Check{Name: "routing", Status: CheckOK, Code: "current", Detail: "no event has been waiting to be routed"}
}

// failedRoutesFor is how long doctor names an Event routing gave up on. Nothing
// says that an operator has seen one and is content to leave it, and Work can
// stay open for months.
const failedRoutesFor = 7 * 24 * time.Hour

// failedRoutesCheck warns about Events routing gave up on in the last
// failedRoutesFor for Work that is still open: the Work was told of each
// (domain.TypeInputFailed) and never given it. One sent again is left out.
func failedRoutesCheck(ctx context.Context, store storage.Store, now time.Time, limit func([]string) []string) Check {
	const name = "failed_routes"
	var failed []string
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		failed = nil
		told, err := tx.TypeEvents(domain.TypeInputFailed, nil, 0, 0)
		if err != nil || len(told) == 0 {
			return err
		}
		rerouted, err := reroutedInTx(tx)
		if err != nil {
			return err
		}
		for _, a := range told {
			f, ok := domain.InputFailedOf(a.Event)
			event := a.Event.CausationID
			if !ok || rerouted[event] || now.Sub(a.Event.ReceivedAt) > failedRoutesFor {
				continue
			}
			w, err := tx.Work(a.Event.WorkID)
			if errors.Is(err, storage.ErrNotFound) || err == nil && w.State.Terminal() {
				continue
			}
			if err != nil {
				return err
			}
			var rec RouteRecord
			if err := getJSON(tx, routeNamespace, identity(string(event)), &rec); err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			item := fmt.Sprintf("%s (%s) for %s: route %s failed %d time(s), last %s", event, f.Type, w.ID, rec.Route, rec.Attempts, f.Reason)
			if rec.Error != "" {
				item += ": " + rec.Error
			}
			failed = append(failed, item)
		}
		return nil
	})
	if err != nil {
		return Check{Name: name, Status: CheckFail, Code: "storage_unavailable", Detail: "failed routes could not be read"}
	}
	if len(failed) > 0 {
		return Check{Name: name, Status: CheckWarn, Code: "events_given_up_on", Detail: fmt.Sprintf("%d event(s) never reached the Work they were for, as their route failed; each Work was told so. Once the route is fixed, open-conduit events reroute ID sends one again", len(failed)), Items: limit(failed)}
	}
	return Check{Name: name, Status: CheckOK, Code: "clear", Detail: "no open Work has missed an event because its route failed"}
}

// reroutedInTx is the routed Events an operator has sent again.
func reroutedInTx(tx storage.Tx) (map[domain.ID]bool, error) {
	controls, err := tx.TypeEvents(rerouteEventType, nil, 0, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[domain.ID]bool, len(controls))
	for _, a := range controls {
		var p eventControlPayload
		if a.Event.Source == ManualSource && json.Unmarshal(a.Event.Data.Data, &p) == nil && p.RoutedAs != "" {
			out[p.EventID] = true
		}
	}
	return out, nil
}
