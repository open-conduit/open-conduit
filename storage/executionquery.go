package storage

import (
	"errors"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// ExecutionOrder is the order QueryExecutions lists attempts in: by
// CreatedAt, oldest or latest first, by ID, or one Work's by Attempt, first
// or latest first. Attempts created at one instant are in ID order either way.
type ExecutionOrder string

const (
	ExecutionCreated     ExecutionOrder = "created"
	ExecutionCreatedDesc ExecutionOrder = "-created"
	// ExecutionByID is ListExecutions's order, for reading it a page at a
	// time. Storage indexes no state in it, so a query in it names none.
	ExecutionByID ExecutionOrder = "id"
	// ExecutionAttempt and ExecutionAttemptDesc order one Work's attempts
	// by number, so a query in them names its WorkID. A page of them costs
	// the page, however many attempts the Work has had.
	ExecutionAttempt     ExecutionOrder = "attempt"
	ExecutionAttemptDesc ExecutionOrder = "-attempt"
)

// Valid says whether o is one of the orders; "" is ExecutionCreated.
func (o ExecutionOrder) Valid() bool {
	return o == "" || o == ExecutionCreated || o == ExecutionCreatedDesc || o == ExecutionByID || o.ByAttempt()
}

// ByAttempt says whether o orders one Work's attempts by number.
func (o ExecutionOrder) ByAttempt() bool {
	return o == ExecutionAttempt || o == ExecutionAttemptDesc
}

// Descending says whether o lists the latest first.
func (o ExecutionOrder) Descending() bool {
	return o == ExecutionCreatedDesc || o == ExecutionAttemptDesc
}

// Before says whether a comes before b in o.
func (o ExecutionOrder) Before(a, b ExecutionKey) bool {
	if o.ByAttempt() {
		return a.Attempt != b.Attempt && a.Attempt < b.Attempt != o.Descending()
	}
	if o == ExecutionByID {
		return a.ID < b.ID
	}
	x, y := a.At.UnixNano(), b.At.UnixNano()
	if x != y {
		return x < y != o.Descending()
	}
	return a.ID < b.ID
}

// ExecutionKey is an attempt's position in an ExecutionOrder: its CreatedAt,
// to the nanosecond, then its ID; or, by ID or by attempt, that alone.
type ExecutionKey struct {
	At      time.Time
	ID      domain.ID
	Attempt uint32
}

// KeyOf is x's position in any order.
func KeyOf(x domain.Execution) ExecutionKey {
	return ExecutionKey{At: x.CreatedAt, ID: x.ID, Attempt: x.Attempt}
}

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
	// after After, at most Limit of them (zero is all). An order by attempt
	// needs WorkID, and the order by ID takes no States.
	Order ExecutionOrder
	After *ExecutionKey
	Limit int
}

// Valid says whether q's Order is one that q can be answered in.
func (q ExecutionQuery) Valid() bool {
	return q.Order.Valid() && (q.WorkID != "" || !q.Order.ByAttempt()) && (len(q.States) == 0 || q.Order != ExecutionByID)
}

// ByAttemptAlone says whether q selects by nothing but its Work and pages by
// attempt, so storage answers it from the attempts' own key.
func (q ExecutionQuery) ByAttemptAlone() bool {
	return q.WorkID != "" && q.Order.ByAttempt() && len(q.States) == 0 && q.ScopeID == "" && q.Within == nil
}

// WithinWork is q, which names a Work, with its scopes checked against that
// Work's own, which all its attempts share, and so left out. ok is false when
// q selects nothing: the Work is in none of them, or there is no such Work.
func (q ExecutionQuery) WithinWork(tx interface {
	Work(domain.ID) (domain.Work, error)
}) (within ExecutionQuery, ok bool, err error) {
	scopes, every := q.Scopes()
	if every {
		return q, true, nil
	}
	if len(scopes) == 0 {
		return q, false, nil
	}
	w, err := tx.Work(q.WorkID)
	if errors.Is(err, ErrNotFound) {
		return q, false, nil
	}
	if err != nil {
		return q, false, err
	}
	q.ScopeID, q.Within = "", nil
	return q, slices.Contains(scopes, w.ScopeID), nil
}

// LatestAttempt is work's attempt with the highest number; ok is false before
// its first. A Work starts an attempt only once every earlier one has
// finished, so this is also the only one that can be unfinished.
func LatestAttempt(tx interface {
	QueryExecutions(ExecutionQuery) ([]domain.Execution, error)
}, work domain.ID) (x domain.Execution, ok bool, err error) {
	if work == "" {
		return x, false, nil
	}
	xs, err := tx.QueryExecutions(ExecutionQuery{WorkID: work, Order: ExecutionAttemptDesc, Limit: 1})
	if err != nil || len(xs) == 0 {
		return x, false, err
	}
	return xs[0], true, nil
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
// index to read through, for one Work's attempts by number in some states,
// which no index holds, and for tests; its cost follows the attempts read, not
// the answer.
func ScanExecutions(tx interface {
	ListExecutions(domain.ID) ([]domain.Execution, error)
	Work(domain.ID) (domain.Work, error)
}, q ExecutionQuery) ([]domain.Execution, error) {
	if !q.Valid() {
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
