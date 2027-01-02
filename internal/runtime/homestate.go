package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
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

// dropHomeStateInTx forgets the Work's saved home; its content is then an
// orphan, which collection deletes, or an erasure of the Work before that
// (leaveContentInTx).
func dropHomeStateInTx(tx storage.Tx, now time.Time, work domain.ID) error {
	old, ok, err := HomeStateInTx(tx, work)
	if err != nil || !ok {
		return err
	}
	if err = tx.Delete(homeRefNamespace, identity(old.Ref.ID)); err != nil {
		return err
	}
	if err = leaveContentInTx(tx, work, old.Ref, now); err != nil {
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
		// An attempt whose Work was ended under it can save after the end
		// dropped what was held.
		if w, err := tx.Work(x.WorkID); err != nil || w.State.Terminal() {
			return err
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
		if err = dropHomeStateInTx(tx, s.now(), x.WorkID); err != nil {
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
	state, err := s.InspectAttempt(ctx, lease.ExecutionID)
	// A launch refused before it had a container changed nothing.
	if err != nil || state.ContainerPin() == nil {
		return
	}
	// The home holds every turn's session, so it is scrubbed of what any
	// of the Work's executions was served. The values are read before the
	// Work is seen open, since they are forgotten once it has ended.
	var secrets []string
	if s.options.Served != nil {
		secrets = s.options.Served.WorkValues(state.WorkID)
	}
	if open, err := s.OpenWorks(ctx, []domain.ID{state.WorkID}); err != nil || !open[state.WorkID] {
		return
	}
	saving, cancel := context.WithTimeout(ctx, homeSaveTimeout)
	defer cancel()
	ref, err := c.SaveHome(saving, func(b []byte) []byte {
		b, _ = scrubBytes(b, secrets)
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
	// Of is what the resource is of (resourceIdentity): versions of
	// different things are never compared.
	Of string `json:",omitempty"`
	// Snapshot is the version the Work is at (extension.Resource.Snapshot),
	// whichever of its resources holds it: a mode that makes one for each
	// execution still carries on from the last.
	Snapshot string `json:",omitempty"`
	// Line is what the Work's changes to it go on (extension.Resource.Line).
	Line string `json:",omitempty"`
	// MovedFrom is the version the Work's last turn to end normally started
	// with, when Snapshot is another: until one more has, each is told.
	MovedFrom string `json:",omitempty"`
	// Latest is the newest version upstream the Work was handed a resource
	// or a refresh with (extension.Resource.Latest), and LatestTold that a
	// turn that ended normally knew of it.
	Latest     string `json:",omitempty"`
	LatestTold bool   `json:",omitempty"`
	// Ask is how the Work stands with a resource made on demand, and AskedAt
	// when it last asked for one. Problem says why a failed ask was.
	Ask     askState  `json:",omitempty"`
	AskedAt time.Time `json:",omitzero"`
	Problem string    `json:",omitempty"`
}

// askState is how a Work stands with a resource made on demand (B12).
type askState string

const (
	// askNone: it has none and hasn't asked, or has been told that what it
	// asked for couldn't be made.
	askNone askState = ""
	// askPending: it asked, and no launch has settled that yet.
	askPending askState = "pending"
	// askMade: it was made, and no turn has ended normally since.
	askMade askState = "made"
	// askFailed: it couldn't be made, and no turn has ended normally since.
	askFailed askState = "failed"
	// askHeld: it was made, and the Work's turns know. Every launch from here
	// on has it, as one whose binding makes it at launch does.
	askHeld askState = "held"
)

// AcquiredResource is a resource a Work has just been handed.
type AcquiredResource struct {
	// Of is the binding's resource it was acquired under.
	Of extension.BindingResource
	// Ref is its provider-scoped reference, and Created that the provider
	// made it for this acquisition (extension.Resource).
	Ref     string
	Created bool
	// Snapshot is the version it holds, "" when the provider named none, and
	// Latest the newest the provider knows of upstream, "" for none.
	Snapshot, Latest string
	// Line is what the Work's changes to it go on, "" for none.
	Line string
	// SetupFailed says it was made and can't be used, which answers no ask for
	// it.
	SetupFailed bool
}

// ResourceNews is what a turn is to be told of the resource it was handed:
// that it stands in for one the Work had and lost, the version the Work's
// last turn started with when that was another, and the newest version
// upstream, with whether an earlier turn was told of it.
type ResourceNews struct {
	Remade     bool
	MovedFrom  string
	Latest     string
	LatestTold bool
	// Asked says the Work asked for the resource and no turn that ended
	// normally knows how that went, and Problem why it couldn't be made.
	Asked   bool
	Problem string
}

// resourceIdentity says what a binding's resource is of: its provider and
// that provider's config. A changed config counts as another resource even
// when it names the same one, which costs a Work one notice and never tells
// it that one repository's version became another's. The config is compared
// by value: a stored token's copy is written differently from the config
// file's.
func resourceIdentity(r extension.BindingResource) string {
	config := []byte(r.Config)
	var value any
	d := json.NewDecoder(bytes.NewReader(config))
	d.UseNumber()
	if d.Decode(&value) == nil {
		if canonical, err := json.Marshal(value); err == nil {
			config = canonical
		}
	}
	return identity(r.Provider, string(config))
}

// AcquiredResourceInTx records the resource the Work was handed, and
// reports what its turn is to be told of it. A resource whose version the
// provider couldn't name leaves the Work at the one it was at. Work that has
// ended keeps no record.
func AcquiredResourceInTx(tx storage.Tx, work domain.ID, got AcquiredResource) (ResourceNews, error) {
	if w, err := tx.Work(work); err != nil || w.State.Terminal() {
		return ResourceNews{}, err
	}
	var had workResource
	key := identity(string(work))
	if err := getJSON(tx, resourceNamespace, key, &had); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return ResourceNews{}, err
	}
	now := workResource{WorkID: work, Ref: got.Ref, Of: resourceIdentity(got.Of), Snapshot: got.Snapshot, Line: got.Line, Ask: had.Ask, AskedAt: had.AskedAt}
	if had.Ref == got.Ref {
		now.Remade = had.Remade || got.Created
	}
	if had.Ask == askPending && !got.SetupFailed {
		now.Ask = askMade
	}
	if had.Of == now.Of && had.Snapshot != "" {
		if now.Snapshot == "" {
			now.Snapshot = had.Snapshot
		}
		now.MovedFrom = had.movedFrom(now.Snapshot)
	}
	now.Latest, now.LatestTold = had.latest(now, got.Latest)
	news := ResourceNews{Remade: now.Remade, MovedFrom: now.MovedFrom, Latest: now.Latest, LatestTold: now.LatestTold, Asked: now.Ask == askMade}
	if got.Snapshot == "" {
		// There is no version to say it moved to, or is behind from.
		news.MovedFrom, news.Latest, news.LatestTold = "", "", false
	}
	if now == had {
		return news, nil
	}
	return news, putJSON(tx, resourceNamespace, key, now)
}

// movedFrom is the version the Work's turns are to be told of once it is at
// snapshot: the one its last turn to end normally started with, "" when that
// is snapshot itself.
func (r workResource) movedFrom(snapshot string) string {
	from := r.MovedFrom
	if from == "" {
		from = r.Snapshot
	}
	if from == snapshot {
		return ""
	}
	return from
}

// latest is the newest version upstream to record for now, which follows r,
// and whether a turn that ended normally was told of it. When the provider
// named none, the last one it did name is still newer than what the Work
// holds, unless the Work has moved since.
func (r workResource) latest(now workResource, named string) (latest string, told bool) {
	if r.Of != now.Of {
		return named, false
	}
	if named == "" && r.Snapshot == now.Snapshot {
		named = r.Latest
	}
	return named, r.LatestTold && named == r.Latest
}

// WorkResource is the binding's resource a Work last had: its provider-scoped
// reference, the version the Work is at and the line its changes go on, each ""
// for none.
type WorkResource struct{ Ref, Snapshot, Line string }

// WorkResourceInTx is the binding's resource the Work last had.
func WorkResourceInTx(tx storage.Tx, work domain.ID, of extension.BindingResource) (WorkResource, error) {
	var had workResource
	err := getJSON(tx, resourceNamespace, identity(string(work)), &had)
	if errors.Is(err, storage.ErrNotFound) || err == nil && had.Of != resourceIdentity(of) {
		return WorkResource{}, nil
	}
	return WorkResource{had.Ref, had.Snapshot, had.Line}, err
}

// RefreshedResourceInTx moves the Work to the version of the binding's
// resource a refresh found it to hold, and reports the one it was at when that
// was another. latest is the newest version the refresh found upstream, "" for
// none. The run that asked is told by the answer, so a turn that ends normally
// leaves nothing to tell the next; one that doesn't leaves its move and the
// newer version to be told again (ResourceNews). Work that has ended keeps no
// record.
func RefreshedResourceInTx(tx storage.Tx, work domain.ID, of extension.BindingResource, snapshot, latest string) (from string, err error) {
	if w, err := tx.Work(work); err != nil || w.State.Terminal() {
		return "", err
	}
	var had workResource
	key := identity(string(work))
	if err := getJSON(tx, resourceNamespace, key, &had); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	now := workResource{WorkID: work, Of: resourceIdentity(of), Snapshot: snapshot, Ask: had.Ask, AskedAt: had.AskedAt, Problem: had.Problem}
	if had.Of == now.Of {
		now.Ref, now.Line, now.Remade, now.MovedFrom = had.Ref, had.Line, had.Remade, had.movedFrom(snapshot)
		if had.Snapshot != snapshot {
			from = had.Snapshot
		}
	}
	now.Latest, now.LatestTold = had.latest(now, latest)
	if now == had {
		return "", nil
	}
	return from, putJSON(tx, resourceNamespace, key, now)
}

// toldResourceInTx records that a turn of the Work ended normally, so the
// Work's next one need not be told again what this one was (ResourceNews). It
// is part of the transition that ends the turn (turnEndedInTx): the next turn
// may launch as soon as that commits, and what its launch records is its own
// to be told.
func toldResourceInTx(tx storage.Tx, work domain.ID) error {
	r, err := workResourceInTx(tx, work)
	if err != nil || !r.untold() {
		return err
	}
	r.Remade, r.MovedFrom, r.LatestTold = false, "", r.behind()
	switch r.Ask {
	case askMade:
		r.Ask = askHeld
	case askFailed:
		r.Ask, r.Problem = askNone, ""
	}
	return putJSON(tx, resourceNamespace, identity(string(work)), r)
}

// untold reports whether the Work's turns still have something to be told.
func (r workResource) untold() bool {
	return r.Remade || r.MovedFrom != "" || r.behind() && !r.LatestTold || r.Ask == askMade || r.Ask == askFailed
}

// behind reports whether a newer version than the Work's is known.
func (r workResource) behind() bool { return r.Latest != "" && r.Latest != r.Snapshot }

// workEndedInTx is what the runtime does in the transition that ends a
// Work: it runs no further turn, so its saved home, its resource record and
// the topics settled for it go, and its parent is told. Work that isn't
// terminal is left alone. A save or acquisition that comes later is refused
// (recordHomeState, AcquiredResourceInTx), so nothing has to look for records
// left behind.
func workEndedInTx(tx storage.Tx, now time.Time, w domain.Work) error {
	if !w.State.Terminal() {
		return nil
	}
	if err := dropHomeStateInTx(tx, now, w.ID); err != nil {
		return err
	}
	if err := tx.Delete(resourceNamespace, identity(string(w.ID))); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err := dropSettledInTx(tx, w.ID); err != nil {
		return err
	}
	return childEndedInTx(tx, now, w)
}
