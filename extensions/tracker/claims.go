package tracker

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Claiming an issue again. Finished Work goes on owning its issue's key
// (storage.Tx.PutWork), which is the key the tracker's news of it carries. So
// the Work a later claim by hand starts succeeds it
// (extension.RouteDecision.Successor) under a key of its own that no news
// carries: the issue generation's with /claim/2 on the end, then /claim/3 and
// on. The host leads the issue's news along that chain to the last Work in it.
// The github extension does the same, and may not import this kit.

var claimKeyPattern = regexp.MustCompile(`^(.+)/claim/([0-9]{1,9})$`)

// claimKey is the key of the Work the nth claim of an issue generation
// starts. The first owns the generation's own key.
func claimKey(item domain.CorrelationKey, nth int) domain.CorrelationKey {
	if nth > 1 {
		item.ExternalID += "/claim/" + strconv.Itoa(nth)
	}
	return item
}

// splitClaim undoes claimKey. Any other key is its generation's first.
func splitClaim(k domain.CorrelationKey) (item domain.CorrelationKey, nth int) {
	if m := claimKeyPattern.FindStringSubmatch(k.ExternalID); m != nil {
		if n, err := strconv.Atoi(m[2]); err == nil && n > 1 {
			return domain.CorrelationKey{Source: k.Source, ExternalID: m[1]}, n
		}
	}
	return k, 1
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
// or, once that has finished, the last to claim the issue after it. It is
// storage.ErrNotFound when no Work has had the issue.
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

// onIssue is the context of Work whose own key is key: the issue it is on,
// which the key of a reopened generation or a later claim isn't, and how a pull
// request refers to it, for whichever code host opens one.
func (r Route) onIssue(key domain.CorrelationKey) domain.Payload {
	issue, _, ok := ParseIssueKey(key.ExternalID)
	if !ok {
		return domain.Payload{}
	}
	schema, item := r.Type+".work.v1", IssueKey(issue, "")
	if r.RefFor == nil {
		return extension.ItemContext(schema, item)
	}
	return extension.RefContext(schema, item, extension.ItemRef{Key: issue, Text: r.RefFor(issue)})
}

// claim is the decision on an operator's claim of the issue generation the
// Event names, which carries the issue as it was then. It overrides labels and
// match, and starts Work only when none alive has that generation: it never
// feeds Work that does. Actions refuses a claim while Work on another does.
func (r Route) claim(in extension.RouteInput) extension.RouteDecision {
	e := in.Event.Event
	item := *e.CorrelationKey
	var p IssuePayload
	if e.Data.Schema != TypesOf(r.Type).SchemaIssue || json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("the issue data is unreadable")
	}
	d := extension.RouteDecision{Match: true, Kind: WorkKind(r.Type), RequestedBy: e.Actor, Reason: "claimed by hand", Display: r.display(p), Context: r.onIssue(item)}
	if in.Work == nil {
		return d
	}
	if !in.Work.State.Terminal() {
		return extension.Skip("the issue already has Work " + string(in.Work.ID) + " (" + string(in.Work.State) + "); once that has ended it can be claimed again")
	}
	d.Successor = true
	d.AttachKeys = []domain.CorrelationKey{claimKey(item, max(claimOf(*in.Work, item), 1)+1)}
	d.Context = r.onIssue(d.AttachKeys[0])
	d.Reason += "; the Work that had it is " + string(in.Work.State)
	return d
}
