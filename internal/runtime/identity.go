package runtime

import (
	"errors"
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// An Event can name Work three ways: by its ID, by one of its Executions and
// by a correlation key. Acceptance and routing ask one question of them
// (namedWork), so what the door lets in is what the router can route. An
// Event the two read differently is accepted and never routed, and holds
// every later input of the Work it names, and its wakes (#1354).

// IdentityError says what an Event names disagrees, so there is no one Work it
// is for. It is storage.ErrConflict, or storage.ErrNotFound when what it names
// doesn't exist.
type IdentityError struct {
	// Reason says which of the Event's names disagree, by their wire names.
	Reason string
	// Work is the Work the Event names outright, by ID or Execution, if it
	// exists.
	Work domain.ID

	scope domain.ID
	err   error
}

func (e *IdentityError) Error() string { return e.Reason }
func (e *IdentityError) Unwrap() error { return e.err }

// namedWork is the one Work an Event names, zero when it names none: an Event
// with neither ID and a key no Work owns yet is for whichever Work comes to
// own it. Names that disagree are an *IdentityError. A key that no Work owns
// disagrees with a Work or Execution named beside it, since attaching it to
// that Work is a route's decision and never a sender's.
func namedWork(tx storage.Tx, e domain.Event) (domain.Work, error) {
	var named domain.Work
	by := "work_id"
	conflict := func(err error, format string, args ...any) (domain.Work, error) {
		return domain.Work{}, &IdentityError{Reason: fmt.Sprintf(format, args...), Work: named.ID, scope: named.ScopeID, err: err}
	}
	if e.WorkID != "" {
		w, err := tx.Work(e.WorkID)
		if errors.Is(err, storage.ErrNotFound) {
			return conflict(err, "work_id names %s, which doesn't exist", e.WorkID)
		}
		if err != nil {
			return domain.Work{}, err
		}
		named = w
	}
	if e.ExecutionID != "" {
		x, err := tx.Execution(e.ExecutionID)
		if errors.Is(err, storage.ErrNotFound) {
			return conflict(err, "execution_id names %s, which doesn't exist", e.ExecutionID)
		}
		if err != nil {
			return domain.Work{}, err
		}
		if named.ID != "" && x.WorkID != named.ID {
			return conflict(storage.ErrConflict, "work_id and execution_id disagree: %s is not an execution of %s", x.ID, named.ID)
		}
		if named.ID == "" {
			if named, err = tx.Work(x.WorkID); err != nil {
				return domain.Work{}, err
			}
			by = "execution_id"
		}
	}
	if e.CorrelationKey == nil {
		return named, nil
	}
	w, err := tx.WorkByCorrelation(*e.CorrelationKey)
	unowned := errors.Is(err, storage.ErrNotFound)
	switch {
	case err != nil && !unowned:
		return domain.Work{}, err
	case named.ID == "" && unowned:
		return domain.Work{}, nil
	case named.ID == "":
		return w, nil
	case unowned:
		return conflict(storage.ErrConflict, "%s and correlation_key disagree: no Work owns the key %s, so it is not one of %s's", by, keyText(*e.CorrelationKey), named.ID)
	case w.ID != named.ID:
		return conflict(storage.ErrConflict, "%s and correlation_key disagree: another Work owns the key %s, not %s", by, keyText(*e.CorrelationKey), named.ID)
	}
	return named, nil
}

// scopeConflict is the IdentityError of an Event for Work w that was given to
// another Scope. It names w only if the Event does: the Scope's readers may
// not know of it.
func scopeConflict(e domain.Event, w domain.Work) error {
	conflict := &IdentityError{err: storage.ErrConflict}
	switch {
	case e.WorkID != "":
		conflict.Reason = "scope_id and work_id disagree: " + string(w.ID) + " is in another scope"
	case e.ExecutionID != "":
		conflict.Reason = "scope_id and execution_id disagree: " + string(e.ExecutionID) + " is in another scope"
	default:
		conflict.Reason = "scope_id and correlation_key disagree: the Work that owns the key " + keyText(*e.CorrelationKey) + " is in another scope"
		return conflict
	}
	conflict.Work = w.ID
	return conflict
}

func keyText(k domain.CorrelationKey) string { return k.Source + "/" + k.ExternalID }

// inputOwner is the Work accepted Event a is input for (routeOwner). Names
// that disagree, with each other or with the Scope a was accepted into, are a
// *RouteError with RouteIdentityConflict (routeIdentityConflict).
func inputOwner(tx storage.Tx, a domain.AcceptedEvent) (domain.Work, error) {
	w, err := routeOwner(tx, a.Event)
	if err == nil {
		var scope domain.ID
		if scope, err = acceptedScope(tx, a); err == nil && scope != "" && scope != w.ScopeID {
			err = scopeConflict(a.Event, w)
		}
	}
	var conflict *IdentityError
	if errors.As(err, &conflict) {
		return domain.Work{}, &RouteError{EventID: a.Event.ID, WorkID: conflict.Work, Code: RouteIdentityConflict, Err: conflict}
	}
	return w, err
}

// routeIdentityConflict reports whether err is inputOwner's for an Event whose
// names disagree.
func routeIdentityConflict(err error) bool {
	var re *RouteError
	return errors.As(err, &re) && re.Code == RouteIdentityConflict
}
