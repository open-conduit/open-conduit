package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// What a Work opened (extension.Opened), so that Work which comes to own it can
// be traced to the Work it came from. An item is found by the Work that opened
// it and by each key it can be owned under. The runtime compares keys and reads
// nothing more into them, and nothing it decides rests on a record here.
const (
	openedNamespace = "core.opened"
	// openedWorkNamespace lists a Work's items, as identity(work)/<item>.
	openedWorkNamespace = "core.opened.work"
	// openedKeyNamespace is the item each key belongs to.
	openedKeyNamespace = "core.opened.key"
)

// ErrOpenedRefused is an item the host won't record: it names an attempt that
// isn't the Work's, or an ID another Work's item has.
var ErrOpenedRefused = errors.New("runtime: the opened item isn't this work's")

// OpenedItem is a recorded item: what its extension declared, with the record's
// own name and the extension's.
type OpenedItem struct {
	Record    string `json:"-"`
	Extension string
	extension.Opened
	// Erased says its words were erased, with those of the Work that opened it
	// or of the Work that owned it.
	Erased *domain.Erasure `json:",omitempty"`
}

// OpenedInTx records an item that owner's operation made for a Work, or adds to
// its record what a later declaration of the same ID knows. An item has the
// Work, the attempt and the time it was first declared with, and a key stays
// with the first item to have it: one whose every key is taken already is
// another's, and isn't recorded. The caller has checked that owner may speak for
// the Work and for the keys.
func OpenedInTx(tx storage.Tx, now time.Time, owner string, o extension.Opened) error {
	if err := o.Validate(); err != nil {
		return err
	}
	w, err := tx.Work(o.WorkID)
	if err != nil {
		return err
	}
	if o.ExecutionID != "" {
		x, err := tx.Execution(o.ExecutionID)
		if err != nil {
			return err
		}
		if x.WorkID != w.ID {
			return ErrOpenedRefused
		}
	}
	record := identity(owner, o.ID)
	var free []domain.CorrelationKey
	for _, k := range o.Keys {
		had, err := hasKey(tx, openedKeyNamespace, identity(k.Source, k.ExternalID))
		if err != nil {
			return err
		}
		if !had {
			free = append(free, k)
		}
	}
	var item OpenedItem
	switch err = getJSON(tx, openedNamespace, record, &item); {
	case errors.Is(err, storage.ErrNotFound):
		if len(o.Keys) > 0 && len(free) == 0 {
			return nil
		}
		item = OpenedItem{Extension: owner, Opened: o, Erased: w.Erased}
		item.Keys = nil
		if item.At.IsZero() || item.At.After(now) {
			item.At = now
		}
		if err = putJSON(tx, openedWorkNamespace, identity(string(w.ID))+"/"+record, true); err != nil {
			return err
		}
	case err != nil:
		return err
	case item.WorkID != w.ID:
		return ErrOpenedRefused
	}
	for _, k := range free {
		if len(item.Keys) == extension.MaxOpenedKeys {
			break
		}
		item.Keys = append(item.Keys, k)
		if err = putJSON(tx, openedKeyNamespace, identity(k.Source, k.ExternalID), record); err != nil {
			return err
		}
	}
	if item.ExecutionID == "" {
		item.ExecutionID = o.ExecutionID
	}
	if item.ScopeID == "" {
		item.ScopeID = o.ScopeID
	}
	if o.Display != nil {
		item.Display = o.Display
	}
	if item.Erased != nil {
		item.Display = nil
	}
	return putJSON(tx, openedNamespace, record, item)
}

// HasOpenedInTx reports whether owner has declared the item before, for the same
// Work.
func HasOpenedInTx(tx storage.Tx, owner string, o extension.Opened) (bool, error) {
	item, err := openedInTx(tx, identity(owner, o.ID))
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil && item.WorkID == o.WorkID, err
}

func openedInTx(tx storage.Tx, record string) (OpenedItem, error) {
	item := OpenedItem{}
	err := getJSON(tx, openedNamespace, record, &item)
	item.Record = record
	return item, err
}

// OpenedItemInTx is the item of a record's name (OpenedItem.Record).
func OpenedItemInTx(tx storage.Tx, record string) (OpenedItem, error) { return openedInTx(tx, record) }

// OpenedByWorkInTx is what the Work opened whose keys are known, oldest first.
func OpenedByWorkInTx(tx storage.Tx, work domain.ID) ([]OpenedItem, error) {
	return openedByWorkInTx(tx, work, false)
}

func openedByWorkInTx(tx storage.Tx, work domain.ID, unnamed bool) ([]OpenedItem, error) {
	prefix := identity(string(work)) + "/"
	rows, err := tx.List(openedWorkNamespace, prefix)
	if err != nil {
		return nil, err
	}
	var out []OpenedItem
	for _, row := range rows {
		item, err := openedInTx(tx, strings.TrimPrefix(row.Key, prefix))
		if err != nil {
			return nil, err
		}
		if unnamed || len(item.Keys) > 0 {
			out = append(out, item)
		}
	}
	slices.SortStableFunc(out, func(a, b OpenedItem) int { return a.At.Compare(b.At) })
	return out, nil
}

// OpenedByKeyInTx is the item key belongs to; ok is false when no Work is known
// to have opened it.
func OpenedByKeyInTx(tx storage.Tx, key domain.CorrelationKey) (item OpenedItem, ok bool, err error) {
	var record string
	if err = getJSON(tx, openedKeyNamespace, identity(key.Source, key.ExternalID), &record); errors.Is(err, storage.ErrNotFound) {
		return OpenedItem{}, false, nil
	}
	if err != nil {
		return OpenedItem{}, false, err
	}
	item, err = openedInTx(tx, record)
	return item, err == nil, err
}

// eraseOpened takes the words out of what the Work opened, and out of the item
// it was about, which another Work may have opened.
func (s *Scheduler) eraseOpened(ctx context.Context, r erasureRecord, w domain.Work) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		items, err := openedByWorkInTx(tx, w.ID, true)
		if err != nil {
			return err
		}
		for _, k := range w.CorrelationKeys {
			item, ok, err := OpenedByKeyInTx(tx, k)
			if err != nil {
				return err
			}
			if ok {
				items = append(items, item)
			}
		}
		for _, item := range items {
			if item.Erased != nil {
				continue
			}
			item.Display, item.Erased = nil, &r.By
			if err = putJSON(tx, openedNamespace, item.Record, item); err != nil {
				return err
			}
		}
		return nil
	})
}

// SuccessionInTx is the Work a route opened to succeed the Work, and the one it
// succeeds; each "" when there is none.
func SuccessionInTx(tx storage.Tx, work domain.ID) (next, previous domain.ID, err error) {
	for ns, to := range map[string]*domain.ID{successorNamespace: &next, predecessorNamespace: &previous} {
		if err = getJSON(tx, ns, identity(string(work)), to); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return "", "", err
		}
	}
	return next, previous, nil
}

// Awaited is one thing a Work waited for that came, or would come, on a key
// that needn't be its own.
type Awaited struct {
	// WaitID is the Wait it was for, "" when that can't be told any more.
	WaitID domain.ID
	// ScopeID is the scope the key is in, SourceKey the key whose Events count
	// and ItemKey what they are about (extension.Dependency.ItemKey), which is
	// SourceKey when the Wait didn't say.
	ScopeID            domain.ID
	SourceKey, ItemKey domain.CorrelationKey
}

func (r SubscriptionRequest) awaited() Awaited {
	a := Awaited{WaitID: r.WaitID, ScopeID: r.SourceScopeID, SourceKey: r.SourceKey, ItemKey: r.SourceKey}
	if r.ItemKey != nil {
		a.ItemKey = *r.ItemKey
	}
	return a
}

// IsAlias reports whether the Event told a Work of another key's Event that its
// Wait was for.
func IsAlias(e domain.Event) bool { return e.Source == subscriptionSource }

// AliasInTx is what an alias (IsAlias) told its Work of: the dependency, and the
// Event that met it. waits are the Work's own. A dependency whose words were
// erased is told by the Event it came from.
func AliasInTx(tx storage.Tx, alias domain.Event, waits []domain.Wait) (a Awaited, met domain.AcceptedEvent, ok bool, err error) {
	var p struct {
		Subscription string    `json:"subscription"`
		Event        domain.ID `json:"event"`
	}
	_ = json.Unmarshal(alias.Data.Data, &p)
	if p.Event == "" {
		p.Event = alias.CausationID
	}
	if met, err = tx.Event(p.Event); errors.Is(err, storage.ErrNotFound) {
		return a, met, false, nil
	} else if err != nil {
		return a, met, false, err
	}
	for _, w := range waits {
		if p.Subscription == "" || !strings.HasPrefix(p.Subscription, string(w.ID)+"/") {
			continue
		}
		var sub subscription
		if err = getJSON(tx, subscriptionNamespace, identity(w.Owner)+"/"+identity(p.Subscription), &sub); err == nil {
			return sub.Request.awaited(), met, true, nil
		} else if !errors.Is(err, storage.ErrNotFound) {
			return a, met, false, err
		}
	}
	if met.Event.CorrelationKey == nil {
		return a, met, false, nil
	}
	return Awaited{ScopeID: met.ScopeID, SourceKey: *met.Event.CorrelationKey, ItemKey: *met.Event.CorrelationKey}, met, true, nil
}

// AwaitingInTx is what the Work's active Wait waits for on other keys, installed
// yet or not.
func AwaitingInTx(tx storage.Tx, wait domain.Wait) ([]Awaited, error) {
	var out []Awaited
	var p pendingSubscriptions
	if err := getJSON(tx, pendingSubscriptionNamespace, identity(string(wait.ID)), &p); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	for _, r := range p.Requests {
		out = append(out, r.awaited())
	}
	active, err := activeSubscriptionsInTx(tx)
	if err != nil {
		return nil, err
	}
	for _, a := range active {
		if a := a.sub.Request.awaited(); a.WaitID == wait.ID && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out, nil
}
