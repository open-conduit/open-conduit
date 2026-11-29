package runtime

import (
	"errors"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// ErrScopeInactive refuses new Events or Work in a scope the active
// generation has disabled or no longer contains.
var ErrScopeInactive = errors.New("scope is not active in the current configuration")

// scopeStateNamespace holds a marker for each stored scope that is not
// active. A scope with no marker is active. Stored scope rows outlive their
// removal, because history refers to them, so the row's presence doesn't say
// whether the scope may take anything new.
const scopeStateNamespace = "core.scope.inactive"

// ScopeState is what the active generation says of a stored scope.
type ScopeState string

const (
	ScopeActive   ScopeState = ""
	ScopeDisabled ScopeState = "disabled"
	ScopeRemoved  ScopeState = "removed"
)

// ScopeStateInTx reads a scope's state in the caller's transaction, so a
// check and the write it guards commit on one side of a generation's
// activation.
func ScopeStateInTx(tx storage.Tx, scope domain.ID) (ScopeState, error) {
	b, err := tx.Get(scopeStateNamespace, string(scope))
	if errors.Is(err, storage.ErrNotFound) {
		return ScopeActive, nil
	}
	if err != nil {
		return ScopeActive, err
	}
	return ScopeState(b), nil
}

// SyncScopeStatesInTx records every stored scope's state under a generation,
// given whether each scope it contains is enabled. It writes only what
// changed, and joins the transaction that activates the generation.
func SyncScopeStatesInTx(tx storage.Tx, enabled map[domain.ID]bool) error {
	scopes, err := tx.ListScopes()
	if err != nil {
		return err
	}
	for _, scope := range scopes {
		want := ScopeRemoved
		if on, ok := enabled[scope.ID]; ok {
			want = ScopeDisabled
			if on {
				want = ScopeActive
			}
		}
		have, err := ScopeStateInTx(tx, scope.ID)
		if err != nil {
			return err
		}
		switch {
		case have == want:
		case want == ScopeActive:
			err = tx.Delete(scopeStateNamespace, string(scope.ID))
		default:
			err = tx.Put(scopeStateNamespace, string(scope.ID), []byte(want))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// requireScopeActive refuses with ErrScopeInactive unless scope is active.
func requireScopeActive(tx storage.Tx, scope domain.ID) error {
	state, err := ScopeStateInTx(tx, scope)
	if err != nil {
		return err
	}
	if state != ScopeActive {
		return ErrScopeInactive
	}
	return nil
}
