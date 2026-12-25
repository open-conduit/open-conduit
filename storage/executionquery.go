package storage

import (
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// ExecutionOrder is the order QueryExecutions lists attempts in: by
// CreatedAt, oldest or latest first. Attempts created at one instant are in
// ID order either way.
type ExecutionOrder string

const (
	ExecutionCreated     ExecutionOrder = "created"
	ExecutionCreatedDesc ExecutionOrder = "-created"
)

// Valid says whether o is one of the orders; "" is ExecutionCreated.
func (o ExecutionOrder) Valid() bool {
	return o == "" || o == ExecutionCreated || o == ExecutionCreatedDesc
}

// Descending says whether o lists the latest first.
func (o ExecutionOrder) Descending() bool { return o == ExecutionCreatedDesc }

// Before says whether a comes before b in o.
func (o ExecutionOrder) Before(a, b ExecutionKey) bool {
	x, y := a.At.UnixNano(), b.At.UnixNano()
	if x != y {
		return x < y != o.Descending()
	}
	return a.ID < b.ID
}

// ExecutionKey is an attempt's position in an ExecutionOrder: its CreatedAt,
// to the nanosecond, then its ID.
type ExecutionKey struct {
	At time.Time
	ID domain.ID
}

// KeyOf is x's position in either order.
func KeyOf(x domain.Execution) ExecutionKey { return ExecutionKey{At: x.CreatedAt, ID: x.ID} }

// ExecutionQuery selects attempts by what storage indexes, as WorkQuery
// selects Work. Each field left zero selects every attempt, and those given
// narrow each other.
type ExecutionQuery struct {
	// States are the states an attempt may be in, any of them.
	States []domain.ExecutionState
	// WorkID is the attempt's Work, and ScopeID that Work's scope.
	WorkID  domain.ID
	ScopeID domain.ID
	// Within, when not nil, keeps only attempts of Work in one of these
	// scopes: an empty, non-nil Within selects none. As WorkQuery's does,
	// it bounds ScopeID rather than replacing it.
	Within []domain.ID
	// Order, After and Limit page the attempts: those in Order strictly
	// after After, at most Limit of them (zero is all).
	Order ExecutionOrder
	After *ExecutionKey
	Limit int
}

// Scopes is the scopes q's attempts may be in, sorted, each once: ScopeID
// and Within together. every is true when q names neither, so any scope
// will do; without it, no scopes means q selects nothing.
func (q ExecutionQuery) Scopes() (scopes []domain.ID, every bool) {
	switch {
	case q.ScopeID == "" && q.Within == nil:
		return nil, true
	case q.ScopeID == "":
		return slices.Compact(slices.Sorted(slices.Values(q.Within))), false
	case q.Within == nil || slices.Contains(q.Within, q.ScopeID):
		return []domain.ID{q.ScopeID}, false
	}
	return nil, false
}

// ScanExecutions answers QueryExecutions from tx's other reads: every
// attempt of q.WorkID, or every attempt there is when q names no Work, and
// the Work of each. It is the contract's meaning, for a backend with no
// index to read through, for one Work's attempts (which are found by their
// Work) and for tests; its cost follows the attempts read, not the answer.
func ScanExecutions(tx interface {
	ListExecutions(domain.ID) ([]domain.Execution, error)
	Work(domain.ID) (domain.Work, error)
}, q ExecutionQuery) ([]domain.Execution, error) {
	if !q.Order.Valid() {
		return nil, ErrInvalid
	}
	xs, err := tx.ListExecutions(q.WorkID)
	if err != nil {
		return nil, err
	}
	in, every := q.Scopes()
	scopes := map[domain.ID]domain.ID{}
	out := []domain.Execution{}
	for _, x := range xs {
		if len(q.States) > 0 && !slices.Contains(q.States, x.State) || q.After != nil && !q.Order.Before(*q.After, KeyOf(x)) {
			continue
		}
		if !every {
			scope, ok := scopes[x.WorkID]
			if !ok {
				w, err := tx.Work(x.WorkID)
				if err != nil {
					return nil, err
				}
				scope, scopes[x.WorkID] = w.ScopeID, w.ScopeID
			}
			if !slices.Contains(in, scope) {
				continue
			}
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b domain.Execution) int {
		switch {
		case q.Order.Before(KeyOf(a), KeyOf(b)):
			return -1
		case q.Order.Before(KeyOf(b), KeyOf(a)):
			return 1
		}
		return 0
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}
