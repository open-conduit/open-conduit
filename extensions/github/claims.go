package github

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Claiming an issue or PR again. Finished Work goes on owning its item's key
// (storage.Tx.PutWork), which is the key GitHub's news of the item carries.
// So the Work a later claim by hand starts succeeds it
// (extension.RouteDecision.Successor) under a key of its own that no news
// carries: the item's with /claim/2 on the end, then /claim/3 and on. The
// host leads the item's news along that chain to the last Work in it.

var claimKeyPattern = regexp.MustCompile(`^(.+)/claim/([0-9]+)$`)

// claimKey is the key of the Work the nth claim of an item starts. The first
// owns the item's own key.
func claimKey(item domain.CorrelationKey, nth int) domain.CorrelationKey {
	if nth > 1 {
		item.ExternalID += "/claim/" + strconv.Itoa(nth)
	}
	return item
}

// splitClaim undoes claimKey. Any other key is its item's first.
func splitClaim(k domain.CorrelationKey) (item domain.CorrelationKey, nth int) {
	if m := claimKeyPattern.FindStringSubmatch(k.ExternalID); m != nil {
		if n, ok := parseNumber(m[2]); ok && n > 1 {
			return domain.CorrelationKey{Source: k.Source, ExternalID: m[1]}, n
		}
	}
	return k, 1
}

// newsKey is the key GitHub's news of k's item carries.
func newsKey(k domain.CorrelationKey) domain.CorrelationKey {
	item, _ := splitClaim(k)
	return item
}

// claimOf is which claim of item w is, 0 for Work that doesn't hold it.
func claimOf(w domain.Work, item domain.CorrelationKey) int {
	last := 0
	for _, k := range w.CorrelationKeys {
		if of, nth := splitClaim(k); of == item {
			last = max(last, nth)
		}
	}
	return last
}

// holderInTx is the Work that news carrying key reaches: the one that owns it
// or, once that has finished, the last to claim the item after it. It is
// storage.ErrNotFound when no Work has had the item.
func holderInTx(tx storage.Tx, key domain.CorrelationKey) (domain.Work, error) {
	w, err := tx.WorkByCorrelation(key)
	if err != nil {
		return domain.Work{}, err
	}
	item, nth := splitClaim(key)
	for w.State.Terminal() {
		nth++
		next, err := tx.WorkByCorrelation(claimKey(item, nth))
		if errors.Is(err, storage.ErrNotFound) {
			break
		}
		if err != nil {
			return domain.Work{}, err
		}
		w = next
	}
	return w, nil
}

// sameItem reports whether w holds the issue or PR whose key is item: an
// issue in any of its generations, since reopening it doesn't end the Work
// that had it before.
func sameItem(w domain.Work, item domain.CorrelationKey) bool {
	number, _, issue := ParseIssueKey(item.ExternalID)
	return slices.ContainsFunc(w.CorrelationKeys, func(k domain.CorrelationKey) bool {
		if k.Source != item.Source {
			return false
		}
		if n, _, ok := ParseIssueKey(k.ExternalID); issue && ok {
			return n == number
		}
		return newsKey(k) == item
	})
}

// claimed is decision d, which starts Work for the item claimed by hand,
// made to succeed the finished Work that had the item when some did.
func claimed(in extension.RouteInput, d extension.RouteDecision) extension.RouteDecision {
	if in.Work == nil {
		return d
	}
	item := *in.Event.Event.CorrelationKey
	d.Successor = true
	d.AttachKeys = []domain.CorrelationKey{claimKey(item, max(claimOf(*in.Work, item), 1)+1)}
	d.Reason += "; the Work that had it is " + string(in.Work.State)
	return d
}

// displayAgain is the display of the Work that succeeds prev on Event e, a
// claim. An issue's claim carries only its number, so what the issue is comes
// from prev, without the links to what prev made.
func displayAgain(prev domain.Work, e domain.Event) *domain.WorkDisplay {
	if d := display(nil, e); d != nil || prev.Display == nil {
		return d
	}
	d := *prev.Display
	d.Links = slices.DeleteFunc(slices.Clone(d.Links), func(l domain.Link) bool { return !strings.HasPrefix(l.Label, "Issue ") })
	return &d
}
