package runtime

import (
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// A binding may have its resource made on demand (B12): its Work starts
// without one, at a version of it, and has it made only once its agent asks.
// The agent's ask parks the run, and the launch that resumes it makes the
// resource. All of it is in the Work's record (workResource), so an ask
// outlives a launch that fails, a daemon that restarts and a move to another
// host, and is answered once.

// ResourceDemand is how a Work stands with a resource its binding has made on
// demand, as a launch or an ask of it begins.
type ResourceDemand struct {
	// Wanted says a launch is to have the resource made, or hand over the one
	// the Work has. Asked says the Work has waited for an answer to its ask
	// since AskedAt.
	Wanted, Asked bool
	AskedAt       time.Time
	// Snapshot is the version the Work is at, "" for none.
	Snapshot string
}

// ResourceDemandInTx reads how the Work stands with the binding's resource.
func ResourceDemandInTx(tx storage.Tx, work domain.ID, of extension.BindingResource) (ResourceDemand, error) {
	r, err := workResourceInTx(tx, work)
	if err != nil {
		return ResourceDemand{}, err
	}
	d := ResourceDemand{Asked: r.Ask == askPending, AskedAt: r.AskedAt}
	switch r.Ask {
	case askPending, askMade, askHeld:
		d.Wanted = true
	case askNone:
		// Work that had one made at launch, before its binding had it made on
		// demand, keeps it.
		d.Wanted = r.Ref != ""
	}
	if r.Of == resourceIdentity(of) {
		d.Snapshot = r.Snapshot
	}
	return d, nil
}

// UnmadeResource is what a launch found of a resource it doesn't have.
type UnmadeResource struct {
	Of extension.BindingResource
	// Latest is the newest version upstream, "" when it isn't known. A Work
	// that is at no version yet is at this one from now on.
	Latest string
	// Problem, for a launch that was to have it made, is why it couldn't be.
	Problem string
}

// UnmadeResourceInTx records a launch that starts without the binding's
// resource, and reports what its turn is to be told and the version the Work
// is at. With a Problem it settles the Work's ask, which may be made again.
// Work that has ended keeps no record.
func UnmadeResourceInTx(tx storage.Tx, work domain.ID, got UnmadeResource) (news ResourceNews, snapshot string, err error) {
	if w, err := tx.Work(work); err != nil || w.State.Terminal() {
		return ResourceNews{}, "", err
	}
	had, err := workResourceInTx(tx, work)
	if err != nil {
		return ResourceNews{}, "", err
	}
	now := workResource{WorkID: work, Of: resourceIdentity(got.Of), Snapshot: got.Latest, Ask: had.Ask, AskedAt: had.AskedAt, Problem: had.Problem}
	if had.Of == now.Of && had.Snapshot != "" {
		// The version a Work reads moves only when it asks (B12).
		now.Snapshot, now.MovedFrom = had.Snapshot, had.MovedFrom
	}
	if had.Of == now.Of {
		// What it pushed from a resource it no longer has is still there.
		now.Line = had.Line
	}
	now.Latest, now.LatestTold = had.latest(now, got.Latest)
	if got.Problem != "" {
		now.Ask, now.Problem = askFailed, got.Problem
	}
	news.MovedFrom, news.Latest, news.LatestTold = now.MovedFrom, now.Latest, now.LatestTold
	news.Asked, news.Problem = now.Ask == askFailed, now.Problem
	if now == had {
		return news, now.Snapshot, nil
	}
	return news, now.Snapshot, putJSON(tx, resourceNamespace, identity(string(work)), now)
}

// AskResourceInTx records that the Work's agent asked for its resource, in the
// transition that parks its run.
func AskResourceInTx(tx storage.Tx, work domain.ID, now time.Time) error {
	r, err := workResourceInTx(tx, work)
	if err != nil {
		return err
	}
	r.WorkID, r.Ask, r.AskedAt, r.Problem = work, askPending, now.UTC(), ""
	return putJSON(tx, resourceNamespace, identity(string(work)), r)
}

// TriggerInTx is the Event an execution's activity now derives from: the one
// that last woke it, else the one it started on.
func TriggerInTx(tx storage.Tx, x domain.Execution) (domain.ID, error) {
	return executionTriggerInTx(tx, x)
}

// workResourceInTx is the Work's record, empty when it has none.
func workResourceInTx(tx storage.Tx, work domain.ID) (r workResource, err error) {
	err = getJSON(tx, resourceNamespace, identity(string(work)), &r)
	if errors.Is(err, storage.ErrNotFound) {
		return workResource{}, nil
	}
	return r, err
}

// KnownLatestInTx is the newest version of the binding's resource the Work was
// last found to have upstream, "" for none.
func KnownLatestInTx(tx storage.Tx, work domain.ID, of extension.BindingResource) (string, error) {
	r, err := workResourceInTx(tx, work)
	if err != nil || r.Of != resourceIdentity(of) {
		return "", err
	}
	return r.Latest, nil
}
