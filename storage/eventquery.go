package storage

import (
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
)

// EventQuery selects Events by what storage indexes, as WorkQuery selects
// Work. Each field left zero selects every Event, and those given narrow
// each other.
type EventQuery struct {
	// Key is the external ID, whatever its source, of the CorrelationKey
	// Events carry: that ID itself or one beneath it (UnderKey).
	Key string
	// WorkID is the Work Events name (Event.WorkID) or were routed to
	// (RoutedWorkID).
	WorkID domain.ID
	// Type is the Event's own type.
	Type string
	// Source is the Event's own source, whatever that of its
	// CorrelationKey. No index leads with it: it narrows what the rest find,
	// so a read costs those, and gives the caller only the source's.
	Source string
	// Within, when not nil, keeps only Events recorded in one of these
	// scopes, "" standing for "not recorded yet": an empty, non-nil Within
	// selects none.
	Within []domain.ID
	// After and Before bound the sequence, both exclusive. A zero Before
	// is no bound.
	After, Before uint64
	// Newest lists the latest accepted first, so a Limit keeps the newest
	// Events, not the oldest.
	Newest bool
	// Limit is the most Events to return; zero is all.
	Limit int
}

// UnderKey says whether a correlation key's external ID is key or lies
// beneath it. An extension that gives one subject several keys nests them
// with slashes ("issue/12", "issue/12/generation/reopen-9"), so asking for
// the subject finds them all without storage knowing what each one means:
// "issue/120" is not beneath "issue/12".
func UnderKey(externalID, key string) bool {
	return externalID == key || strings.HasPrefix(externalID, key+"/")
}

// KeysBeneath is the range of external IDs beneath key (UnderKey, key itself
// left out) for a backend to search a byte-ordered index by: from and above,
// below to.
func KeysBeneath(key string) (from, to string) {
	return key + "/", key + string(rune('/'+1))
}

// Matches says whether a is one q selects. It ignores Newest and Limit.
func (q EventQuery) Matches(a domain.AcceptedEvent) bool {
	return a.Sequence > q.After && (q.Before == 0 || a.Sequence < q.Before) &&
		(q.Key == "" || a.Event.CorrelationKey != nil && UnderKey(a.Event.CorrelationKey.ExternalID, q.Key)) &&
		(q.WorkID == "" || a.Event.WorkID == q.WorkID || a.RoutedWorkID == q.WorkID) &&
		(q.Type == "" || a.Event.Type == q.Type) &&
		(q.Source == "" || a.Event.Source == q.Source) &&
		(q.Within == nil || slices.Contains(q.Within, a.ScopeID))
}

// SelectEvents answers QueryEvents over events, which are in sequence order,
// by reading them all. It is the contract's meaning, for a backend with no
// index to read through and for tests; its cost follows events, not the
// answer.
func SelectEvents(events []domain.AcceptedEvent, q EventQuery) []domain.AcceptedEvent {
	out := []domain.AcceptedEvent{}
	for _, a := range events {
		if q.Matches(a) {
			out = append(out, a)
		}
	}
	if q.Newest {
		slices.Reverse(out)
	}
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out
}

// sourcePage is how many Events SelectSource reads at once.
const sourcePage = 500

// SelectSource answers q, which names a Source, for a backend that keeps no
// Event's source beside its record: it reads what the rest of q selects, a
// page at a time, and keeps the source's. read answers a query without one.
func SelectSource(q EventQuery, read func(EventQuery) ([]domain.AcceptedEvent, error)) ([]domain.AcceptedEvent, error) {
	out := []domain.AcceptedEvent{}
	rest := q
	rest.Source, rest.Limit = "", sourcePage
	for {
		page, err := read(rest)
		if err != nil {
			return nil, err
		}
		for _, a := range page {
			if a.Event.Source != q.Source {
				continue
			}
			if out = append(out, a); len(out) == q.Limit {
				return out, nil
			}
		}
		if len(page) < sourcePage {
			return out, nil
		}
		if last := page[len(page)-1].Sequence; q.Newest {
			rest.Before = last
		} else {
			rest.After = last
		}
	}
}
