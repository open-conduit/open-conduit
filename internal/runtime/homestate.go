package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// A Work's container home is on one host's disk, and its agent's session
// is in it. What the executor says its session needs
// (extension.SessionKeeper) is saved to the artifact store as each segment
// ends, before the segment's result is recorded, so a host with an empty
// state directory resumes the session. The saved content isn't an artifact
// of any attempt: it is never listed, bundled or shown, and each save
// replaces the last. These records are what hold it.

const (
	// homeNamespace keeps each Work's HomeState, by identity(work).
	homeNamespace = "core.home"
	// homeRefNamespace says which Work holds a saved home's content, by
	// identity(artifact ID), so collection leaves it.
	homeRefNamespace = homeNamespace + ".ref"
)

// HomeState is the saved session state of a Work's container home.
type HomeState struct {
	WorkID      domain.ID
	ExecutionID domain.ID
	Ref         domain.ArtifactRef
	SavedAt     time.Time
}

// HomeStateInTx is the Work's saved home; ok is false when it has none.
func HomeStateInTx(tx storage.Tx, work domain.ID) (h HomeState, ok bool, err error) {
	err = getJSON(tx, homeNamespace, identity(string(work)), &h)
	if errors.Is(err, storage.ErrNotFound) {
		return HomeState{}, false, nil
	}
	return h, err == nil, err
}

// homeHeldInTx reports whether a Work's saved home is artifact.
func homeHeldInTx(tx storage.Tx, artifact string) (bool, error) {
	return hasKey(tx, homeRefNamespace, identity(artifact))
}

// DropHomeStateInTx forgets the Work's saved home; its content is then an
// orphan, which collection deletes.
func DropHomeStateInTx(tx storage.Tx, work domain.ID) error {
	old, ok, err := HomeStateInTx(tx, work)
	if err != nil || !ok {
		return err
	}
	if err = tx.Delete(homeRefNamespace, identity(old.Ref.ID)); err != nil {
		return err
	}
	return tx.Delete(homeNamespace, identity(string(work)))
}

// recordHomeState makes ref the attempt's Work's saved home, or with a nil
// ref leaves it none. It is accepted from the attempt's own epoch until its
// stop is confirmed (AttemptState.Excluded), as a stopped turn's artifacts
// are (RecordStopped): no later attempt runs before then, so an attempt
// that was superseded never replaces what a newer one saved. It reports
// whether it was accepted.
func (s *Scheduler) recordHomeState(ctx context.Context, lease domain.LeaseRef, ref *domain.ArtifactRef) (bool, error) {
	accepted := false
	err := s.transact(ctx, nil, func(tx storage.Tx) error {
		accepted = false
		state, err := attemptState(tx, lease.ExecutionID)
		if err != nil {
			return err
		}
		x, err := tx.Execution(lease.ExecutionID)
		if err != nil {
			return err
		}
		if state.Epoch != lease.Epoch || x.Lease.Epoch != lease.Epoch || state.Excluded {
			return nil
		}
		if ref != nil {
			// Collection may have claimed content that was slow to get here.
			released, err := hasKey(tx, retentionReleasedNamespace, identity(ref.ID))
			if err != nil {
				return err
			}
			if released {
				return storage.ErrNotFound
			}
		}
		if err = DropHomeStateInTx(tx, x.WorkID); err != nil {
			return err
		}
		accepted = true
		if ref == nil {
			return nil
		}
		if err = putJSON(tx, homeRefNamespace, identity(ref.ID), x.WorkID); err != nil {
			return err
		}
		return putJSON(tx, homeNamespace, identity(string(x.WorkID)), HomeState{WorkID: x.WorkID, ExecutionID: x.ID, Ref: *ref, SavedAt: s.now().UTC()})
	})
	return accepted && err == nil, err
}

// homeSaveTimeout bounds saving a home, which holds up the segment's result.
const homeSaveTimeout = 5 * time.Minute

// saveHome saves the home of a segment whose process has ended and records
// it. A save cut off because the host is stopping records nothing: the
// segment's result isn't recorded either, and a recovery saves again.
func (s *Scheduler) saveHome(ctx context.Context, lease domain.LeaseRef, c ContainerBinding) {
	// A launch refused before it had a container changed nothing.
	if state, err := s.InspectAttempt(ctx, lease.ExecutionID); err != nil || state.ContainerPin() == nil {
		return
	}
	saving, cancel := context.WithTimeout(ctx, homeSaveTimeout)
	defer cancel()
	ref, err := c.SaveHome(saving, func(b []byte) []byte {
		if s.options.Served != nil {
			b, _ = scrubBytes(b, s.options.Served.Values(lease.ExecutionID))
		}
		return b
	})
	if ctx.Err() != nil {
		return
	}
	accepted, recordErr := s.recordHomeState(ctx, lease, ref)
	if recordErr != nil && ref != nil {
		// Not left with the save before this one, which lacks this turn.
		_, dropErr := s.recordHomeState(ctx, lease, nil)
		recordErr = errors.Join(recordErr, dropErr)
	}
	if err = errors.Join(err, recordErr); err != nil || !accepted {
		ref = nil
	}
	if c.HomeSaved != nil && (accepted || err != nil) {
		c.HomeSaved(ref, err)
	}
}

// A resource provider keeps its resources, and its record of them, on the
// host. On another host, or an empty disk, it makes the Work's workspace
// again and can't tell that there was one. The host remembers which
// resource the Work last had, so it can tell the agent.

// resourceNamespace keeps the resource each Work last acquired, by
// identity(work).
const resourceNamespace = "core.resource"

type workResource struct {
	WorkID domain.ID
	// Ref is the resource's provider-scoped reference (extension.Resource).
	Ref string
	// Remade says the provider made it again after the Work had it, and no
	// turn has ended normally since: until one has, each is told.
	Remade bool `json:",omitempty"`
}

// AcquiredResourceInTx records that the Work acquired the resource ref,
// created when the provider made it for this acquisition, and reports
// whether it stands in for one the Work had and lost.
func AcquiredResourceInTx(tx storage.Tx, work domain.ID, ref string, created bool) (remade bool, err error) {
	var had workResource
	key := identity(string(work))
	if err = getJSON(tx, resourceNamespace, key, &had); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	now := workResource{WorkID: work, Ref: ref}
	if had.Ref == ref {
		now.Remade = had.Remade || created
	}
	if now == had {
		return now.Remade, nil
	}
	return now.Remade, putJSON(tx, resourceNamespace, key, now)
}

// toldRemade records that a turn of the attempt's Work ended normally, so
// the Work's next one need not be told its resource was made again.
func (s *Scheduler) toldRemade(ctx context.Context, execution domain.ID) error {
	read := func(tx storage.Tx) (r workResource, err error) {
		x, err := tx.Execution(execution)
		if err != nil {
			return r, err
		}
		err = getJSON(tx, resourceNamespace, identity(string(x.WorkID)), &r)
		if errors.Is(err, storage.ErrNotFound) {
			err = nil
		}
		return r, err
	}
	var r workResource
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (err error) {
		r, err = read(tx)
		return err
	}); err != nil || !r.Remade {
		return err
	}
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		r, err := read(tx)
		if err != nil || !r.Remade {
			return err
		}
		r.Remade = false
		return putJSON(tx, resourceNamespace, identity(string(r.WorkID)), r)
	})
}

// ForgetFinishedInTx drops the saved home and the resource record of every
// Work that is finished or gone, since it runs no further turn.
func ForgetFinishedInTx(tx storage.Tx) error {
	works := map[domain.ID]bool{}
	for _, namespace := range []string{homeNamespace, resourceNamespace} {
		entries, err := tx.List(namespace, "")
		if err != nil {
			return err
		}
		for _, entry := range entries {
			var r struct{ WorkID domain.ID }
			if err := json.Unmarshal(entry.Value, &r); err != nil {
				return err
			}
			works[r.WorkID] = true
		}
	}
	ids := make([]domain.ID, 0, len(works))
	for id := range works {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		w, err := tx.Work(id)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if err == nil && !w.State.Terminal() {
			continue
		}
		if err = DropHomeStateInTx(tx, id); err != nil {
			return err
		}
		if err = tx.Delete(resourceNamespace, identity(string(id))); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	return nil
}
