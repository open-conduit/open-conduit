package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

type canonicalIdentity struct{ Item, Version, Source, DeliveryID, Signature string }

func validateObservation(tx storage.Tx, r ingressRegistration, o extension.Observation) error {
	if o.ID == "" || o.Version == "" || len(o.ID) > 4096 || len(o.Version) > 4096 {
		return extension.ErrInvalid
	}
	if err := validateEvent(r, o.Event, true); err != nil {
		return err
	}
	if err := validateObservationEnvelope(tx, o.Event); err != nil {
		return err
	}
	// Canonical payload is opaque. Hash its exact normalized envelope, excluding
	// internal ID and actual receipt time, which may differ across transports.
	normalized := o.Event
	normalized.ID = ""
	normalized.ReceivedAt = time.Time{}
	normalized.Revises = false // the host's to say
	b, err := json.Marshal(normalized)
	if err != nil {
		return extension.ErrInvalid
	}
	canonical := canonicalIdentity{Item: o.ID, Version: o.Version, Source: o.Event.Source, DeliveryID: o.Event.DeliveryID, Signature: identity(string(b))}
	ns := sourceNamespace(r.source)
	for _, key := range []string{"identity/" + identity(o.ID, o.Version), "delivery/" + identity(o.Event.Source, o.Event.DeliveryID)} {
		var previous canonicalIdentity
		err = getJSON(tx, ns, key, &previous)
		if err == nil {
			if previous != canonical {
				return extension.ErrConflict
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		} else if err = putJSON(tx, ns, key, canonical); err != nil {
			return err
		}
	}
	return nil
}

// workElsewhere is the Work a source's Event is for when that Work is in
// another Scope than the source, else nil. Work stays in the Scope it was made
// in and goes on owning its keys once finished, so a source moved to another
// Scope reads items it can't give that Scope: the Event would act on Work
// outside the source's authority, or make a second Work for its objective.
func workElsewhere(tx storage.Tx, source extension.Source, event domain.Event) (*domain.Work, error) {
	owner, err := resolveScope(tx, event, "")
	if err != nil || owner == "" || owner == source.ScopeID {
		return nil, err
	}
	w, err := routeOwner(tx, event)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// acceptSourceEventInTx accepts an Event into its source's Scope. revises,
// which may be nil, says whether it revises an item, and is asked only for an
// Event that can be accepted.
//
// An Event whose Work is in another Scope isn't accepted, and elsewhere is
// that Work. One the host accepted into the Scope the source has since moved
// from stays there, whoever its Work is, and is the duplicate it would be had
// the source not moved.
func acceptSourceEventInTx(tx storage.Tx, r ingressRegistration, event domain.Event, revises func() (bool, error)) (accepted domain.AcceptedEvent, added bool, elsewhere *domain.Work, err error) {
	if elsewhere, err = workElsewhere(tx, r.source, event); err != nil {
		return accepted, false, nil, err
	}
	if elsewhere != nil {
		accepted, err = tx.EventByDelivery(event.Source, event.DeliveryID)
		if errors.Is(err, storage.ErrNotFound) {
			return domain.AcceptedEvent{}, false, elsewhere, nil
		}
		return accepted, false, nil, err
	}
	event.Revises = false
	if revises != nil {
		if event.Revises, err = revises(); err != nil {
			return accepted, false, nil, err
		}
	}
	accepted, added, err = acceptInTx(tx, r.source.ScopeID, event)
	if errors.Is(err, errAcceptedElsewhere) {
		err = nil
	}
	return accepted, added, nil, err
}

// firstVersion is the first version of an item the host accepted under one
// correlation key, kept for good under "item/" in its source's namespace.
type firstVersion struct{ ID, Version string }

// acceptObservationInTx accepts an observation's Event, marked as revising
// its item when the host accepted another version of it before under the same
// correlation key. An item whose source moved it to another key is new to
// whoever owns that one. What is kept is the first version, so a version gets
// the same answer however often, and by whichever transport, it arrives.
//
// Of an item whose Work is in another Scope nothing is accepted or kept, and
// elsewhere is that Work (acceptSourceEventInTx).
func acceptObservationInTx(tx storage.Tx, r ingressRegistration, o extension.Observation) (accepted domain.AcceptedEvent, added bool, elsewhere *domain.Work, err error) {
	return acceptSourceEventInTx(tx, r, o.Event, func() (bool, error) {
		first, err := firstVersionInTx(tx, sourceNamespace(r.source), o.ID, o.Version, o.Event.CorrelationKey)
		return first != o.Version, err
	})
}

// firstVersionInTx is the first version of an item accepted under a
// correlation key, recording it when none is: the version of the last complete
// scan, if it had that key, for an item accepted before first versions were
// kept, else version.
func firstVersionInTx(tx storage.Tx, ns, item, version string, under *domain.CorrelationKey) (string, error) {
	var k domain.CorrelationKey
	if under != nil {
		k = *under
	}
	key := identity(item, k.Source, k.ExternalID)
	var first firstVersion
	err := getJSON(tx, ns, "item/"+key, &first)
	if err == nil {
		return first.Version, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	var head observationHead
	if err = getJSON(tx, ns, "current/"+identity(item), &head); err == nil {
		if head.CorrelationKey == nil && under == nil || head.CorrelationKey != nil && *head.CorrelationKey == k {
			version = head.Version
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	return version, putJSON(tx, ns, "item/"+key, firstVersion{ID: item, Version: version})
}

// Validate before assigning a canonical identity or persisting partial staging.
// This mirrors the public B02 envelope preconditions without accepting an event.
func validateObservationEnvelope(tx storage.Tx, event domain.Event) error {
	if event.OccurredAt.IsZero() || event.ReceivedAt.IsZero() {
		return extension.ErrInvalid
	}
	p := event.Data
	if !(p.Schema == "" && len(p.Data) == 0 || validType(p.Schema) && json.Valid(p.Data)) {
		return extension.ErrInvalid
	}
	if event.CorrelationKey != nil && (event.CorrelationKey.Source == "" || event.CorrelationKey.ExternalID == "") {
		return extension.ErrInvalid
	}
	// What the Event names must agree. Whether its Work is in the source's
	// Scope is settled for each item as it is accepted, so one whose Work is
	// elsewhere doesn't refuse the others.
	_, err := resolveScope(tx, event, "")
	return err
}

// Staged records have already passed envelope validation. encoding/json writes
// nil RawMessage as JSON null, then decodes it to literal "null" bytes. Restore
// the absent representation here only; incoming explicit null still fails the
// schema-empty payload precondition in validateObservationEnvelope.
func decodeStagedObservation(data []byte, observation *extension.Observation) error {
	if err := json.Unmarshal(data, observation); err != nil {
		return err
	}
	if observation.Event.Data.Schema == "" && string(observation.Event.Data.Data) == "null" {
		observation.Event.Data.Data = nil
	}
	return nil
}

type ReconcileResult struct {
	Name              string
	Accepted          []domain.AcceptedEvent
	Complete, Partial bool
	ScanID, ErrorCode string
	// Failure says more about ErrorCode, as IngressStatus.Failure does.
	Failure *IngressFailure
	// Deferred is when the provider asked to be asked for this page again
	// (Snapshot.NotBefore); zero otherwise.
	Deferred time.Time
}

// maxDefer bounds how far one deferred page can push a source's next read,
// and minDefer keeps a provider that defers to the past from spinning.
const (
	maxDefer = 24 * time.Hour
	minDefer = time.Second
)

// A generation is abandoned, and the next call starts a new one, when a page
// of it can't be got past. The host refusing maxPageFailures answers in a
// row is enough, as asking again rarely mends one. A provider that fails may
// only be down for a while, and a long scan's progress is worth keeping, so
// it must also have failed for maxPageOutage: by then it may never answer
// that cursor again.
const (
	maxPageFailures = 5
	maxPageOutage   = time.Hour
)

// errScanOverLimit is a scan that outgrew one of its limits.
const errScanOverLimit = "scan_over_limit"

// scanLimitError is a scan that outgrew a limit. A new scan would outgrow
// it too, so only the operator can fix it.
type scanLimitError struct{ code, message string }

func (e *scanLimitError) Error() string { return e.code }
func (e *scanLimitError) Unwrap() error { return extension.ErrInvalid }

func scanLimit(code string, limit int, unit string) error {
	return &scanLimitError{code, fmt.Sprintf("one scan lists more than %d %s; narrow what this source's config entry watches", limit, unit)}
}

// endGeneration forgets the current generation's progress. Its staging is
// the caller's to delete.
func (s *ingressState) endGeneration() {
	s.ScanID, s.Cursor, s.PageCheckpoint = "", "", ""
	s.SeenCursors = nil
	s.PacedSince = time.Time{}
	s.Overlapped = false
	s.FailingSince, s.Refusals = time.Time{}, 0
	s.Unread, s.FirstUnread = 0, nil
}

// clearFailures forgets the failures of a page the provider has answered.
func (s *ingressState) clearFailures() {
	s.LastError, s.Failure, s.Failures = "", nil, 0
	s.FailingSince, s.Refusals = time.Time{}, 0
}

// addUnread counts the items a page of the current generation could not read.
func (s *ingressState) addUnread(items []extension.UnreadItem) {
	if len(items) == 0 {
		return
	}
	if s.FirstUnread == nil {
		first := items[0]
		first.ID = boundFailureText(first.ID, 100)
		first.Code = boundFailureText(first.Code, 64)
		first.Message = boundFailureText(first.Message, ingressFailureMessageLimit)
		s.FirstUnread = &first
	}
	s.Unread += len(items)
}

// inexhaustive is why the current generation, read to its end, still can't
// say what is absent; nil when it can.
func (s *ingressState) inexhaustive() *IngressFailure {
	switch {
	case s.FirstUnread != nil:
		why := s.FirstUnread.Message
		if why == "" {
			why = s.FirstUnread.Code
		}
		message := fmt.Sprintf("%d item(s) could not be read, the rest were accepted; first %s", s.Unread, s.FirstUnread.ID)
		if why != "" {
			message += ": " + why
		}
		return &IngressFailure{Class: IngressFailureScan, Code: "items_unread", Message: boundFailureText(message, ingressFailureMessageLimit)}
	case s.Overlapped:
		return &IngressFailure{Class: IngressFailureScan, Code: "item_changed", Message: "an item changed while the scan read its pages; the changes found were accepted and another scan will confirm what is gone"}
	}
	return nil
}

// addRestart counts a generation that ended without completing.
func (s *ingressState) addRestart() {
	if s.Restarts < 32 {
		s.Restarts++
	}
}

// Reconcile makes one page call for a source, due or not. A push-only source
// has nothing to scan and is refused as storage.ErrInvalid.
func (i *Ingress) Reconcile(ctx context.Context, name string) (ReconcileResult, error) {
	return i.reconcile(ctx, name, false)
}
func (i *Ingress) reconcile(ctx context.Context, name string, onlyDue bool) (result ReconcileResult, err error) {
	result.Name = name
	result.Accepted = []domain.AcceptedEvent{}
	r, err := i.registration(name)
	if err != nil {
		return result, err
	}
	if r.pushOnly {
		if onlyDue {
			return result, ErrIngressBusy
		}
		return result, storage.ErrInvalid
	}
	token, err := randomToken()
	if err != nil {
		return result, err
	}
	var claimed ingressState
	ns := sourceNamespace(r.source)
	err = i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		claimed = ingressState{}
		if e := getJSON(tx, ns, "state", &claimed); e != nil {
			return e
		}
		if e := requireScopeActive(tx, r.source.ScopeID); e != nil {
			return e
		}
		now := i.now()
		if onlyDue && now.Before(claimed.NextDue) {
			return ErrIngressBusy
		}
		if claimed.LeaseToken != "" && now.Before(claimed.LeaseUntil) {
			return ErrIngressBusy
		}
		claimed.LeaseToken = token
		claimed.LeaseUntil = now.Add(i.options.ScanLease)
		if claimed.ScanID == "" {
			claimed.GenerationRequests, claimed.Missed, claimed.Began = claimed.Requests, false, now
		}
		return putJSON(tx, ns, "state", claimed)
	})
	if err != nil {
		return result, err
	}
	scan := extension.Scan{Source: r.source, ScanID: claimed.ScanID, Cursor: claimed.Cursor, Checkpoint: claimed.Checkpoint}
	if claimed.ScanID != "" {
		scan.Checkpoint = claimed.PageCheckpoint
	}
	callCtx, cancel := context.WithTimeout(ctx, i.options.PageTimeout)
	page, providerErr := r.adapter.Reconcile(callCtx, scan)
	cancel()
	if providerErr != nil {
		result.ErrorCode = "provider_failed"
		result.Failure = classifyProviderFailure(ctx, errors.Is(callCtx.Err(), context.DeadlineExceeded), providerErr, i.options.PageTimeout)
		return result, i.finishFailure(ctx, r, token, result.ErrorCode, result.Failure, ErrIngressProvider)
	}
	// Shape checks precede staging; semantic checks and checkpoints join acceptance.
	if err = i.validatePage(claimed, page); err != nil {
		result.ErrorCode, result.Failure = classifyPageFailure(err)
		return result, i.finishFailure(ctx, r, token, result.ErrorCode, result.Failure, err)
	}
	result.ScanID = page.ScanID
	if !page.NotBefore.IsZero() {
		err = i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
			var state ingressState
			if e := getJSON(tx, ns, "state", &state); e != nil {
				return e
			}
			now := i.now()
			if state.LeaseToken != token || !now.Before(state.LeaseUntil) {
				return ErrScanLeaseLost
			}
			if state.ScanID == "" {
				// The generation's first page: later pages must see the
				// checkpoint this one was given.
				state.PageCheckpoint = scan.Checkpoint
			}
			state.ScanID = page.ScanID
			state.LeaseToken, state.LeaseUntil = "", time.Time{}
			state.clearFailures()
			if state.PacedSince.IsZero() {
				state.PacedSince = now
			}
			state.NextDue = page.NotBefore
			if earliest := now.Add(minDefer); state.NextDue.Before(earliest) {
				state.NextDue = earliest
			}
			if latest := now.Add(maxDefer); state.NextDue.After(latest) {
				state.NextDue = latest
			}
			result.Deferred = state.NextDue
			return putJSON(tx, ns, "state", state)
		})
		if errors.Is(err, ErrScanLeaseLost) {
			result.ErrorCode = "scan_lease_lost"
		} else if err != nil {
			result.ErrorCode = "invalid_snapshot"
			return result, i.finishFailure(ctx, r, token, result.ErrorCode, nil, err)
		}
		return result, err
	}
	var fresh []domain.AcceptedEvent
	var since time.Time // when the last complete scan began
	err = i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		result.Accepted, result.Complete, result.Partial = []domain.AcceptedEvent{}, false, false
		var state ingressState
		if e := getJSON(tx, ns, "state", &state); e != nil {
			return e
		}
		now := i.now()
		if state.LeaseToken != token || !now.Before(state.LeaseUntil) {
			return ErrScanLeaseLost
		}
		// A generation may have dropped the scope during the provider call.
		// The lease lapses on its own, and the source isn't due meanwhile.
		if e := requireScopeActive(tx, r.source.ScopeID); e != nil {
			return e
		}
		prefix := "stage/" + identity(page.ScanID) + "/"
		staged, e := tx.List(ns, prefix)
		if e != nil {
			return e
		}
		versions := map[string]string{}
		for _, entry := range staged {
			var o extension.Observation
			if e = decodeStagedObservation(entry.Value, &o); e != nil {
				return e
			}
			versions[o.ID] = o.Version
		}
		inPage := map[string]string{}
		for _, o := range page.Observations {
			if previous, ok := inPage[o.ID]; ok && previous != o.Version {
				return extension.ErrConflict
			}
			inPage[o.ID] = o.Version
			if previous, ok := versions[o.ID]; ok && previous != o.Version {
				// The item changed after an earlier page was read. This page
				// was read later, so its version is the newer one.
				state.Overlapped = true
			}
			versions[o.ID] = o.Version
			if e = validateObservation(tx, r, o); e != nil {
				return e
			}
			if e = putJSON(tx, ns, prefix+identity(o.ID), o); e != nil {
				return e
			}
		}
		if len(versions) > i.options.MaxScanItems {
			return scanLimit("scan_item_limit", i.options.MaxScanItems, "items")
		}
		stagedEntries, listErr := tx.List(ns, prefix)
		if listErr != nil {
			return listErr
		}
		stagedBytes := 0
		for _, entry := range stagedEntries {
			stagedBytes += len(entry.Value)
		}
		if stagedBytes > i.options.MaxScanBytes {
			return scanLimit("scan_byte_limit", i.options.MaxScanBytes, "bytes")
		}

		state.ScanID = page.ScanID
		state.Cursor = page.NextCursor
		state.PageCheckpoint = page.Checkpoint
		state.LeaseToken = ""
		state.LeaseUntil = time.Time{}
		state.clearFailures()
		if page.NextCursor != "" {
			state.SeenCursors = append(state.SeenCursors, page.NextCursor)
		}
		state.NextDue = now
		state.addUnread(page.Unread)
		if page.Complete {
			cause := state.inexhaustive()
			events, found, left, e := i.publishGeneration(tx, r, page.ScanID, cause == nil)
			if e != nil {
				return e
			}
			if fresh = nil; !state.LastComplete.IsZero() {
				fresh = found // a source's first scan reads its history
			}
			if since = state.LastBegan; since.IsZero() {
				since = state.LastComplete
			}
			result.Accepted, state.LeftOut = events, left
			state.Exceeded = nil
			if cause != nil {
				// An item that moved between pages can have pushed another,
				// unread, onto a page already read, and one the provider
				// couldn't read is still there. So the changes stand, but
				// nothing is absent and the checkpoint stays until a scan
				// reads the whole source.
				result.Partial = true
				state.endPartial(now, r.interval, cause)
				return putJSON(tx, ns, "state", state)
			}
			result.Complete = true
			state.Restarts = 0
			state.Checkpoint = page.Checkpoint
			state.LastComplete, state.LastBegan = now, state.Began
			state.NextDue = now.Add(r.interval)
			if state.Missed {
				// A delivery failed during this generation, which may have
				// read its item before.
				state.NextDue = now.Add(min(scanMissedEvery, r.interval))
			}
			if state.Requests != state.GenerationRequests {
				// An operator request arrived during this generation.
				state.NextDue = now
			}
			state.endGeneration()
		} else if page.NextCursor == "" {
			// An exhausted partial generation cannot certify absence. Keep its canonical
			// identity ownership but discard only staging; begin afresh after backoff.
			if e = deletePrefix(tx, ns, prefix); e != nil {
				return e
			}
			result.Partial = true
			state.endPartial(now, r.interval, nil)
		}
		return putJSON(tx, ns, "state", state)
	})
	if err != nil {
		result.Accepted = nil
		result.Complete = false
		result.Partial = false
		if errors.Is(err, ErrScanLeaseLost) {
			result.ErrorCode = "scan_lease_lost"
			return result, err
		}
		result.ErrorCode, result.Failure = classifyPageFailure(err)
		return result, i.finishFailure(ctx, r, token, result.ErrorCode, result.Failure, err)
	}
	done := i.now()
	after := func(e domain.Event) time.Duration {
		return min(done.Sub(e.OccurredAt), done.Sub(since))
	}
	i.late(ctx, r, slices.DeleteFunc(fresh, func(a domain.AcceptedEvent) bool { return after(a.Event) < LateAfter }), func(e domain.Event) IngressLate {
		return IngressLate{After: after(e), Scan: true, Known: e.Revises}
	})
	return result, nil
}

// endPartial ends a generation that can't certify the whole source. The
// next one starts after a backoff that grows until one completes.
func (s *ingressState) endPartial(now time.Time, interval time.Duration, cause *IngressFailure) {
	s.endGeneration()
	s.addRestart()
	s.LastError, s.Failure, s.Failures = "partial_snapshot", cause, s.Restarts
	s.NextDue = now.Add(retryDelay(s.Restarts, interval))
}

// classifyPageFailure names why the host refused a page.
func classifyPageFailure(err error) (string, *IngressFailure) {
	var over *scanLimitError
	if errors.As(err, &over) {
		return errScanOverLimit, &IngressFailure{Class: IngressFailureScan, Code: over.code, Message: over.message}
	}
	return "invalid_snapshot", nil
}

func (i *Ingress) validatePage(state ingressState, page extension.Snapshot) error {
	encoded, err := json.Marshal(page)
	if err != nil || len(encoded) > i.options.MaxPageBytes || len(page.ScanID) > 4096 || len(page.NextCursor) > 4096 || len(page.Checkpoint) > 4096 {
		return extension.ErrInvalid
	}
	if page.ScanID == "" || state.ScanID != "" && state.ScanID != page.ScanID || page.Complete && page.NextCursor != "" || len(page.Observations) > i.options.MaxPageItems || len(page.Unread) > i.options.MaxPageItems {
		return extension.ErrInvalid
	}
	for _, u := range page.Unread {
		if u.ID == "" || len(u.ID) > 4096 {
			return extension.ErrInvalid
		}
	}
	if !page.NotBefore.IsZero() {
		// A deferred page answers nothing: it asks for the same page later.
		if page.Complete || len(page.Observations) > 0 || len(page.Unread) > 0 || page.NextCursor != state.Cursor {
			return extension.ErrInvalid
		}
		return nil
	}
	if len(state.SeenCursors) >= i.options.MaxScanPages {
		return scanLimit("scan_page_limit", i.options.MaxScanPages, "pages")
	}
	if page.NextCursor != "" {
		if page.NextCursor == state.Cursor {
			return extension.ErrInvalid
		}
		for _, cursor := range state.SeenCursors {
			if cursor == page.NextCursor {
				return extension.ErrInvalid
			}
		}
	}
	return nil
}

// finishFailure records a failed page and when to try again. The page is
// asked for again, except when its generation can't go on: one over a limit
// ends at once and the next waits a full interval, as it reads the source
// from the start, and one stuck on its page (maxPageFailures, maxPageOutage)
// is given up for a new one.
//
// A page the host cut off by stopping is no failure, and nothing is recorded.
// Its lease stays for the next host to drop (Register), as a killed host's
// does.
func (i *Ingress) finishFailure(ctx context.Context, r ingressRegistration, token, code string, failure *IngressFailure, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		var state ingressState
		ns := sourceNamespace(r.source)
		if e := getJSON(tx, ns, "state", &state); e != nil {
			return e
		}
		now := i.now()
		if state.LeaseToken != token || !now.Before(state.LeaseUntil) {
			return ErrScanLeaseLost
		}
		state.LeaseToken = ""
		state.LeaseUntil = time.Time{}
		state.LastError = code
		state.Failure = failure
		if state.Failures < 32 {
			state.Failures++
		}
		if state.FailingSince.IsZero() {
			state.FailingSince = now
		}
		if code == "provider_failed" {
			state.Refusals = 0
		} else {
			state.Refusals++
		}
		// Restarts keeps the backoff growing over generations that each get
		// a page further and fail again.
		state.NextDue = now.Add(retryDelay(state.Failures+state.Restarts, r.interval))
		stuck := state.Refusals >= maxPageFailures || state.Failures >= maxPageFailures && now.Sub(state.FailingSince) >= maxPageOutage
		abandon := state.ScanID != "" && stuck
		if code == errScanOverLimit {
			state.Exceeded = failure
			state.NextDue = now.Add(r.interval)
			abandon = true
		}
		if abandon {
			if e := deletePrefix(tx, ns, "stage/"+identity(state.ScanID)+"/"); e != nil {
				return e
			}
			state.endGeneration()
			state.addRestart()
		}
		return putJSON(tx, ns, "state", state)
	})
	if err != nil {
		return err
	}
	return cause
}
func retryDelay(failures uint32, interval time.Duration) time.Duration {
	delay := 5 * time.Second
	for failures > 1 && delay < interval {
		delay *= 2
		failures--
	}
	if delay > interval {
		delay = interval
	}
	return delay
}
func deletePrefix(tx storage.Tx, ns, prefix string) error {
	entries, err := tx.List(ns, prefix)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err = tx.Delete(ns, entry.Key); err != nil {
			return err
		}
	}
	return nil
}

type observationHead struct {
	ID, Version    string
	CorrelationKey *domain.CorrelationKey
	WorkID         domain.ID
}

// IngressScopeItems counts the changed items the last scan left out because
// their Work is in ScopeID and not in the source's Scope. Unfinished is how
// many are for Work that hasn't finished, which goes on without the news.
type IngressScopeItems struct {
	ScopeID           domain.ID
	Items, Unfinished int
}

func countLeftOut(counts []IngressScopeItems, w domain.Work) []IngressScopeItems {
	n, found := slices.BinarySearchFunc(counts, w.ScopeID, func(c IngressScopeItems, scope domain.ID) int { return cmp.Compare(c.ScopeID, scope) })
	if !found {
		counts = slices.Insert(counts, n, IngressScopeItems{ScopeID: w.ScopeID})
	}
	counts[n].Items++
	if !w.State.Terminal() {
		counts[n].Unfinished++
	}
	return counts
}

// publishGeneration accepts a generation's changes and drops its staging.
// Only an exhaustive one says what is absent; after any other, an item it
// didn't list keeps the head it had. So does an item left out for its Work in
// another Scope, which left counts: the source moved back to that Scope then
// gives the Work what it missed. found is those of events that a scan was the
// first to bring.
func (i *Ingress) publishGeneration(tx storage.Tx, r ingressRegistration, scanID string, exhaustive bool) (events, found []domain.AcceptedEvent, left []IngressScopeItems, err error) {
	ns := sourceNamespace(r.source)
	prefix := "stage/" + identity(scanID) + "/"
	staged, err := tx.List(ns, prefix)
	if err != nil {
		return nil, nil, nil, err
	}
	current, err := tx.List(ns, "current/")
	if err != nil {
		return nil, nil, nil, err
	}
	old := map[string]observationHead{}
	for _, entry := range current {
		var head observationHead
		if err = json.Unmarshal(entry.Value, &head); err != nil {
			return nil, nil, nil, err
		}
		old[head.ID] = head
	}
	observations := make([]extension.Observation, 0, len(staged))
	for _, entry := range staged {
		var o extension.Observation
		if err = decodeStagedObservation(entry.Value, &o); err != nil {
			return nil, nil, nil, err
		}
		observations = append(observations, o)
	}
	sort.Slice(observations, func(a, b int) bool { return observations[a].ID < observations[b].ID })
	events = []domain.AcceptedEvent{}
	for _, o := range observations {
		previous, exists := old[o.ID]
		delete(old, o.ID)
		if !exists || previous.Version != o.Version {
			accepted, added, elsewhere, e := acceptObservationInTx(tx, r, o)
			if e != nil {
				return nil, nil, nil, e
			}
			if elsewhere != nil {
				left = countLeftOut(left, *elsewhere)
				continue
			}
			events = append(events, accepted)
			if added {
				found = append(found, accepted)
			}
		}
		if err = putJSON(tx, ns, "current/"+identity(o.ID), observationHead{ID: o.ID, Version: o.Version, CorrelationKey: o.Event.CorrelationKey, WorkID: o.Event.WorkID}); err != nil {
			return nil, nil, nil, err
		}
	}
	if !exhaustive {
		clear(old)
	}
	absent := make([]string, 0, len(old))
	for id := range old {
		absent = append(absent, id)
	}
	sort.Strings(absent)
	for _, id := range absent {
		head := old[id]
		data, err := json.Marshal(struct {
			Source      string `json:"source"`
			Item        string `json:"item"`
			LastVersion string `json:"last_version"`
		}{r.source.Namespace, id, head.Version})
		if err != nil {
			return nil, nil, nil, err
		}
		delivery := identity(r.source.Namespace, scanID, id)
		event := domain.Event{ID: domain.ID("ingress-absent-" + delivery), Type: "core.ingress.absent", Source: "core.ingress", DeliveryID: "core.absent/" + delivery, CorrelationKey: head.CorrelationKey, WorkID: head.WorkID, OccurredAt: i.now(), ReceivedAt: i.now(), Data: domain.Payload{Schema: "core.ingress.absent.v1", Data: data}}
		elsewhere, err := workElsewhere(tx, r.source, event)
		if err != nil {
			return nil, nil, nil, err
		}
		if elsewhere != nil && !elsewhere.State.Terminal() {
			left = countLeftOut(left, *elsewhere)
			continue
		}
		// Finished Work in another Scope has no use for the news, and the
		// head of an item that is gone would stay for good.
		if elsewhere == nil {
			accepted, _, err := AcceptInTx(tx, r.source.ScopeID, event)
			if err != nil {
				return nil, nil, nil, err
			}
			events = append(events, accepted)
		}
		// Its head goes, so what the host accepted of it is kept as its
		// first version: listed again, it is not new.
		if _, err = firstVersionInTx(tx, ns, id, head.Version, head.CorrelationKey); err != nil {
			return nil, nil, nil, err
		}
		if err = tx.Delete(ns, "current/"+identity(id)); err != nil {
			return nil, nil, nil, err
		}
	}
	if err = deletePrefix(tx, ns, prefix); err != nil {
		return nil, nil, nil, err
	}
	return events, found, left, nil
}

// ReconcileDue performs at most limit external page calls in stable source-name
// order. Each source appears at most once per call; failures cannot block peers.
// It is DueSources and ReconcileSource in turn, one source after another; a
// host that must not wait on one provider for another runs ReconcileSource
// for each due source on its own instead.
func (i *Ingress) ReconcileDue(ctx context.Context, limit int) ([]ReconcileResult, error) {
	if limit < 1 || limit > 200 {
		return nil, storage.ErrInvalid
	}
	names, err := i.DueSources(ctx)
	if err != nil {
		return nil, err
	}
	out := []ReconcileResult{}
	for _, name := range names {
		if len(out) >= limit {
			break
		}
		result, e := i.ReconcileSource(ctx, name)
		if errors.Is(e, ErrIngressBusy) {
			continue
		}
		if e != nil {
			return out, e
		}
		out = append(out, result)
	}
	return out, nil
}

// DueSources names the registered sources whose next scan is due, in a
// durable lexical ring that starts after the source last reconciled, so one
// many-page source cannot starve its peers even when deterministic clocks do
// not advance between bounded polls.
func (i *Ingress) DueSources(ctx context.Context) ([]string, error) {
	statuses, err := i.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	var last string
	err = storage.View(ctx, i.store, i.now(), func(tx storage.Tx) error {
		last = ""
		e := getJSON(tx, "core.ingress.scheduler", "last_source", &last)
		if errors.Is(e, storage.ErrNotFound) {
			return nil
		}
		return e
	})
	if err != nil {
		return nil, err
	}
	pivot := sort.Search(len(statuses), func(n int) bool { return statuses[n].Name > last })
	statuses = append(statuses[pivot:], statuses[:pivot]...)
	now := i.now()
	names := []string{}
	for _, status := range statuses {
		if !status.Inactive && !status.PushOnly && !now.Before(status.NextDue) {
			names = append(names, status.Name)
		}
	}
	return names, nil
}

// ReconcileSource makes one page call for a source whose scan is due, under
// the source's scan lease, and moves the ring past it. It returns
// ErrIngressBusy when the source is not due, as a push-only one never is, or
// another scan holds its lease.
// A provider failure, an invalid or conflicting page, a lost lease or a
// source that went away is the source's own outcome, reported in the
// result's ErrorCode with a nil error; any other error (storage failing, the
// context ending) is returned.
func (i *Ingress) ReconcileSource(ctx context.Context, name string) (ReconcileResult, error) {
	result, e := i.reconcile(ctx, name, true)
	if errors.Is(e, ErrIngressBusy) {
		return result, e
	}
	if errors.Is(e, ErrScopeInactive) {
		result.Accepted, result.ErrorCode = []domain.AcceptedEvent{}, "scope_inactive"
		return result, nil
	}
	if e != nil && !errors.Is(e, ErrIngressProvider) && !errors.Is(e, extension.ErrInvalid) && !errors.Is(e, extension.ErrConflict) && !errors.Is(e, ErrScanLeaseLost) && !errors.Is(e, storage.ErrInvalid) && !errors.Is(e, storage.ErrConflict) && !errors.Is(e, storage.ErrNotFound) {
		return result, e
	}
	if e != nil && result.ErrorCode == "" {
		result.ErrorCode = "reconcile_failed"
	}
	if err := i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error { return putJSON(tx, "core.ingress.scheduler", "last_source", name) }); err != nil {
		return result, err
	}
	return result, nil
}

// RestartScan discards only resumable staging after a provider invalidates its
// snapshot/cursor. Accepted events, identity ownership and the last complete
// checkpoint remain intact. It cannot steal a live external call's lease.
func (i *Ingress) RestartScan(ctx context.Context, name, expectedScanID string) error {
	r, err := i.registration(name)
	if err != nil {
		return err
	}
	return i.store.Transact(ctx, storage.Guard{Now: i.now()}, func(tx storage.Tx) error {
		ns := sourceNamespace(r.source)
		var state ingressState
		if err := getJSON(tx, ns, "state", &state); err != nil {
			return err
		}
		now := i.now()
		if state.ScanID != expectedScanID {
			return storage.ErrConflict
		}
		if state.LeaseToken != "" && now.Before(state.LeaseUntil) {
			return ErrIngressBusy
		}
		if state.ScanID != "" {
			if err := deletePrefix(tx, ns, "stage/"+identity(state.ScanID)+"/"); err != nil {
				return err
			}
		}
		state.endGeneration()
		state.LeaseToken = ""
		state.LeaseUntil = time.Time{}
		state.NextDue = now
		state.clearFailures()
		return putJSON(tx, ns, "state", state)
	})
}
