package extension

import (
	"fmt"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// Opened limits.
const (
	// MaxOpenedID bounds Opened.ID, and each part of a key, in bytes.
	MaxOpenedID = 1024
	// MaxOpenedKeys bounds Opened.Keys.
	MaxOpenedKeys = 32
)

// Opened says that an extension's operation made something for a Work that
// other Work may come to own: an issue, a pull request, a thread. It is how the
// host knows that one Work led to another when nothing else links them: the new
// Work starts from an Event about the item, which says nothing the host can
// trust of who made it.
//
// An extension declares it in the transaction that records what it made
// (inproc.Host.OpenedInTx, or a kv.commit's Opened), so the two are kept or
// lost together. The host records it against the Work and compares its keys with
// the keys of other Work. It reads nothing more into them.
//
// What isn't known yet is left out and declared later under the same ID. An
// item whose number the service hasn't answered with is declared without Keys as
// it is asked for, and again with them once they are known, by whatever finds
// out: the call is long over by then. One that is never made has no keys, and no
// view shows it.
type Opened struct {
	// ID is the extension's own name for the item, such as that of the write
	// that makes it. The same ID is the same item.
	ID string
	// WorkID is the Work it was made for, and ExecutionID the attempt whose
	// call made it ("" when that isn't known).
	WorkID, ExecutionID domain.ID
	// Keys are every correlation key under which Work may come to own the
	// item, in the extension's own source namespace: an item may start Work in
	// more than one entry, each with a key of its own. An item is opened once,
	// so a key another Opened has already isn't taken from it.
	Keys []domain.CorrelationKey
	// ScopeID is the scope the item is in, when that isn't the Work's own.
	// Whoever may not read it is shown nothing of the item.
	ScopeID domain.ID
	// Display is what the item is, in its source's words. Its Requester isn't
	// shown.
	Display *domain.WorkDisplay
	// At is when it was made. Zero is when it is first declared.
	At time.Time
}

// Validate reports why o can't be recorded, or nil.
func (o Opened) Validate() error {
	if o.ID == "" || len(o.ID) > MaxOpenedID {
		return fmt.Errorf("%w: an opened item needs an ID of at most %d bytes", ErrInvalid, MaxOpenedID)
	}
	if o.WorkID == "" {
		return fmt.Errorf("%w: an opened item names the Work it was made for", ErrInvalid)
	}
	if len(o.Keys) > MaxOpenedKeys {
		return fmt.Errorf("%w: an opened item has more than %d keys", ErrInvalid, MaxOpenedKeys)
	}
	for i, k := range o.Keys {
		if k.Source == "" || k.ExternalID == "" || len(k.Source) > MaxOpenedID || len(k.ExternalID) > MaxOpenedID || slices.Contains(o.Keys[:i], k) {
			return fmt.Errorf("%w: an opened item's keys are distinct, each with a source and an ID", ErrInvalid)
		}
	}
	if err := ValidateDisplay(o.Display); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}
