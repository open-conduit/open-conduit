package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A state directory's artifact store and event archive each carry a marker
// naming the installation that owns them (storage.OwnedLocation, #954), so
// a storage.json copied to a second installation can't point it at the
// first's store, where its collection would delete the first's artifacts
// as orphans, or at its archive, where their Events would interleave. The
// installation is the random ID made on its first start and kept in its
// coordination state (containerHostRecord), so a standby taking over the
// state, or a restore of a bundle of it, is the same installation.

// ownershipName is doctor's check of the markers.
const ownershipName = "storage_ownership"

// installationIn is the installation's ID as tx holds it, "" when the state
// was never started by a release that made one (a bundle from before).
func installationIn(tx storage.Tx) (string, error) {
	raw, err := tx.Get(containerHostNamespace, containerHostKey)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var r containerHostRecord
	if err := json.Unmarshal(raw, &r); err != nil || !validContainerHost(r.Host) {
		return "", fmt.Errorf("the stored installation ID is unreadable")
	}
	return r.Host, nil
}

// ownedStorage is a state directory's artifact store and event archive as
// the ownership markers see them.
type ownedStorage struct {
	what     string
	location any
}

// claimStorage claims each location for installation before anything
// collects or archives there. One whose backend keeps no marker (a provider
// from before markers) is named in the answer, for doctor; one another
// installation owns is the error, naming the conflict.
func claimStorage(ctx context.Context, o storage.Ownership, locations ...ownedStorage) (unmarked []string, err error) {
	for _, l := range locations {
		owned, ok := l.location.(storage.OwnedLocation)
		if !ok {
			unmarked = append(unmarked, l.what)
			continue
		}
		switch err := owned.Claim(ctx, o); {
		case errors.Is(err, storage.ErrOwnershipUnsupported):
			unmarked = append(unmarked, l.what)
		case errors.Is(err, storage.ErrOwnedElsewhere):
			return unmarked, fmt.Errorf("%s: %w: another installation uses it (a storage.json copied from it names the same location?); give this one its own location, or restore with --take-over-storage to take this one over", l.what, err)
		case err != nil:
			return unmarked, fmt.Errorf("%s: claiming its location: %w", l.what, err)
		}
	}
	return unmarked, nil
}

// ownershipCheck is doctor's account of the markers: each location checked
// again (a forced restore elsewhere may have taken one over since), and
// those whose backend keeps none named.
func ownershipCheck(ctx context.Context, installation string, locations ...ownedStorage) runtime.Check {
	check := runtime.Check{Name: ownershipName, Status: runtime.CheckOK, Code: "claimed"}
	if installation == "" {
		check.Status, check.Code, check.Detail = runtime.CheckInfo, "unclaimed", "the state has no installation ID yet; the daemon makes one and claims its storage on its first start"
		return check
	}
	var claimed, unmarked []string
	for _, l := range locations {
		if l.location == nil {
			continue
		}
		owned, ok := l.location.(storage.OwnedLocation)
		var err error
		if ok {
			err = owned.CheckOwner(ctx, installation)
		}
		switch {
		case !ok, errors.Is(err, storage.ErrOwnershipUnsupported):
			unmarked = append(unmarked, l.what)
		case errors.Is(err, storage.ErrOwnedElsewhere):
			check.Status, check.Code = runtime.CheckFail, "owned_elsewhere"
			check.Items = append(check.Items, fmt.Sprintf("%s: %v", l.what, err))
		case err != nil:
			if check.Status == runtime.CheckOK {
				check.Status, check.Code = runtime.CheckWarn, "unchecked"
			}
			check.Items = append(check.Items, fmt.Sprintf("%s: can't read its ownership marker: %v", l.what, err))
		default:
			claimed = append(claimed, l.what)
		}
	}
	switch {
	case check.Status == runtime.CheckFail:
		check.Detail = "another installation has claimed this installation's storage: give each installation its own locations"
	case len(unmarked) > 0 && check.Status == runtime.CheckOK:
		check.Status, check.Code = runtime.CheckWarn, "unmarked"
		check.Detail = fmt.Sprintf("the %s can't record which installation owns it, so nothing stops another installation using it: upgrade its provider", strings.Join(unmarked, " and "))
	case check.Status == runtime.CheckOK:
		verb := "is"
		if len(claimed) > 1 {
			verb = "are"
		}
		check.Detail = fmt.Sprintf("the %s %s claimed by installation %s", strings.Join(claimed, " and "), verb, installation)
	}
	return check
}

// ownershipCheck is the running daemon's.
func (d *daemon) ownershipCheck(ctx context.Context) runtime.Check {
	return ownershipCheck(ctx, d.containerHost(), ownedStorage{"artifact store", d.artifacts}, ownedStorage{"event archive", d.events})
}

// OwnershipCheck is doctor's check of a stopped instance's storage
// markers. It holds the directory's lock while it reads and changes
// nothing; ok is false when it can't run (a daemon holds the directory, or
// there is no state yet), and doctor leaves it out.
func OwnershipCheck(ctx context.Context, stateDir string) (check runtime.Check, ok bool) {
	lock, err := locked(stateDir)
	if err != nil {
		return check, false
	}
	defer lock.Close()
	c, err := coordinationOf(stateDir)
	if err != nil {
		return check, false
	}
	store, err := c.backend.Inspect(ctx, c.location)
	if err != nil {
		return check, false
	}
	defer store.Close()
	return stateOwnership(ctx, stateDir, store), true
}

// stateOwnership is OwnershipCheck for a caller holding the lock, over its
// inspection of the state.
func stateOwnership(ctx context.Context, stateDir string, state storage.Viewer) runtime.Check {
	var installation string
	if err := state.View(ctx, func(tx storage.Tx) error {
		var err error
		installation, err = installationIn(tx)
		return err
	}); err != nil {
		return runtime.Check{Name: ownershipName, Status: runtime.CheckWarn, Code: "unchecked", Detail: err.Error()}
	}
	check := runtime.Check{Name: ownershipName, Status: runtime.CheckWarn, Code: "unchecked"}
	_, files, err := openArtifacts(ctx, stateDir)
	if err != nil {
		check.Detail = "the artifact store can't be opened: " + err.Error()
		return check
	}
	defer files.Close()
	events, closeEvents, err := openEventArchive(ctx, stateDir)
	if err != nil {
		check.Detail = "the event archive can't be opened: " + err.Error()
		return check
	}
	defer closeEvents()
	locations := []ownedStorage{{"artifact store", files}}
	if events != nil {
		locations = append(locations, ownedStorage{"event archive", events})
	}
	return ownershipCheck(ctx, installation, locations...)
}
