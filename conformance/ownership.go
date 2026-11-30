package conformance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// The ownership cases prove that an artifact store and an event archive
// record which installation owns their location (#954): a second
// installation given the same location by a copied storage.json is refused
// before it can collect or archive there, and leaves the first's data as it
// was; the first, or a standby of it, still opens; and only a forced
// takeover replaces the claim.

// The installations the cases claim as.
const (
	firstInstallation  = "0123456789abcdef0123456789abcdef"
	secondInstallation = "fedcba9876543210fedcba9876543210"
)

// owned is an open store or archive as the ownership cases use it.
type owned struct {
	io.Closer
	claim storage.OwnedLocation
}

// ownedOpener opens the store or archive at a location.
type ownedOpener func(location string) (owned, error)

func ownedOf(x io.Closer) (owned, error) {
	o, ok := x.(storage.OwnedLocation)
	if !ok {
		_ = x.Close()
		return owned{}, fmt.Errorf("%T doesn't record which installation owns its location (storage.OwnedLocation)", x)
	}
	return owned{Closer: x, claim: o}, nil
}

// claimAs opens location and claims it for installation, closing it again.
func claimAs(open ownedOpener, location string, o storage.Ownership) error {
	x, err := open(location)
	if err != nil {
		return fmt.Errorf("open %s: %w", location, err)
	}
	return errors.Join(x.claim.Claim(ownershipCtx, o), x.Close())
}

var ownershipCtx = context.Background()

// refusesAnother: the first installation's claim holds against a second,
// which CheckOwner reports too, and the first (a standby of it, opening the
// state it shares) is still the owner.
func refusesAnother(open ownedOpener, location string, kept func() error) error {
	if err := claimAs(open, location, storage.Ownership{Installation: firstInstallation}); err != nil {
		return fmt.Errorf("the first claim: %w", err)
	}
	if err := claimAs(open, location, storage.Ownership{Installation: firstInstallation}); err != nil {
		return fmt.Errorf("the same installation claimed again, as a standby would: %w", err)
	}
	if err := claimAs(open, location, storage.Ownership{Installation: secondInstallation}); !errors.Is(err, storage.ErrOwnedElsewhere) {
		return fmt.Errorf("another installation's claim on a claimed location: got %v, want ErrOwnedElsewhere", err)
	}
	if err := kept(); err != nil {
		return fmt.Errorf("after another installation was refused: %w", err)
	}
	x, err := open(location)
	if err != nil {
		return err
	}
	defer x.Close()
	if err := x.claim.CheckOwner(ownershipCtx, secondInstallation); !errors.Is(err, storage.ErrOwnedElsewhere) {
		return fmt.Errorf("CheckOwner for another installation: got %v, want ErrOwnedElsewhere", err)
	}
	if err := x.claim.CheckOwner(ownershipCtx, ""); !errors.Is(err, storage.ErrOwnedElsewhere) {
		return fmt.Errorf("CheckOwner for no installation on a claimed location: got %v, want ErrOwnedElsewhere", err)
	}
	if err := x.claim.CheckOwner(ownershipCtx, firstInstallation); err != nil {
		return fmt.Errorf("CheckOwner for the owner: %w", err)
	}
	if err := x.claim.Claim(ownershipCtx, storage.Ownership{}); !errors.Is(err, storage.ErrInvalid) {
		return fmt.Errorf("a claim naming no installation: got %v, want ErrInvalid", err)
	}
	return nil
}

// takesOver: an unclaimed location checks clean for anyone, and a forced
// takeover makes the second installation the owner, refusing the first.
func takesOver(open ownedOpener, location string) error {
	x, err := open(location)
	if err != nil {
		return err
	}
	err = x.claim.CheckOwner(ownershipCtx, "")
	_ = x.Close()
	if err != nil {
		return fmt.Errorf("CheckOwner on an unclaimed location: %w", err)
	}
	if err := claimAs(open, location, storage.Ownership{Installation: firstInstallation}); err != nil {
		return err
	}
	if err := claimAs(open, location, storage.Ownership{Installation: secondInstallation, TakeOver: true}); err != nil {
		return fmt.Errorf("a forced takeover: %w", err)
	}
	if err := claimAs(open, location, storage.Ownership{Installation: firstInstallation}); !errors.Is(err, storage.ErrOwnedElsewhere) {
		return fmt.Errorf("the former owner after a takeover: got %v, want ErrOwnedElsewhere", err)
	}
	return claimAs(open, location, storage.Ownership{Installation: secondInstallation})
}

// refusesNested: a location inside a claimed one, and one holding a claimed
// one, are refused to another installation, whichever was claimed first,
// and a takeover doesn't reach past the location it names.
func refusesNested(open ownedOpener, outer, inner string) error {
	if err := claimAs(open, outer, storage.Ownership{Installation: firstInstallation}); err != nil {
		return err
	}
	for _, takeOver := range []bool{false, true} {
		if err := claimAs(open, inner, storage.Ownership{Installation: secondInstallation, TakeOver: takeOver}); !errors.Is(err, storage.ErrOwnedElsewhere) {
			return fmt.Errorf("a location inside another installation's (take over %v): got %v, want ErrOwnedElsewhere", takeOver, err)
		}
	}
	return nil
}

func refusesHolding(open ownedOpener, outer, inner string) error {
	if err := claimAs(open, inner, storage.Ownership{Installation: secondInstallation}); err != nil {
		return err
	}
	if err := claimAs(open, outer, storage.Ownership{Installation: firstInstallation}); !errors.Is(err, storage.ErrOwnedElsewhere) {
		return fmt.Errorf("a location holding another installation's: got %v, want ErrOwnedElsewhere", err)
	}
	return nil
}

func (h ArtifactHarness) opener() ownedOpener {
	return func(location string) (owned, error) {
		s, err := h.Backend.Open(artifactCtx, location)
		if err != nil {
			return owned{}, err
		}
		return ownedOf(s)
	}
}

// artifactRefusesAnotherInstallation: two installations given one location
// (a copied storage.json): the second is refused, and the first's content
// is all still there.
func artifactRefusesAnotherInstallation(t *testing.T, h ArtifactHarness) error {
	location := h.Location(t, t.TempDir())
	s, err := h.Backend.Open(artifactCtx, location)
	if err != nil {
		return err
	}
	ref, err := publishArtifact(s, "text/plain", "the first installation's")
	if err == nil {
		err = s.Close()
	}
	if err != nil {
		_ = s.Close()
		return err
	}
	return refusesAnother(h.opener(), location, func() error {
		s, err := h.Backend.Open(artifactCtx, location)
		if err != nil {
			return err
		}
		defer s.Close()
		if got, err := readArtifact(s, ref); err != nil || got != "the first installation's" {
			return fmt.Errorf("the first installation's content reads %q, %v", got, err)
		}
		return nil
	})
}

func artifactTakeOver(t *testing.T, h ArtifactHarness) error {
	return takesOver(h.opener(), h.Location(t, t.TempDir()))
}

func artifactRefusesNested(t *testing.T, h ArtifactHarness) error {
	if h.Nested == nil {
		t.Skip("the backend's locations don't nest")
	}
	outer := h.Location(t, t.TempDir())
	if err := refusesNested(h.opener(), outer, h.Nested(outer)); err != nil {
		return err
	}
	outer = h.Location(t, t.TempDir())
	return refusesHolding(h.opener(), outer, h.Nested(outer))
}

func (h EventArchiveHarness) opener() ownedOpener {
	return func(location string) (owned, error) {
		a, err := h.Backend.Open(archiveCtx, location)
		if err != nil {
			return owned{}, err
		}
		return ownedOf(a)
	}
}

// archiveRefusesAnotherInstallation: two installations given one archive:
// the second is refused, and the first's Events are all still there.
func archiveRefusesAnotherInstallation(t *testing.T, h EventArchiveHarness) error {
	location := h.Location(t, t.TempDir())
	a, err := h.Backend.Open(archiveCtx, location)
	if err != nil {
		return err
	}
	want := []domain.AcceptedEvent{archived("first", 1, archiveMonth)}
	if err = a.PutEvents(archiveCtx, want); err != nil {
		_ = a.Close()
		return err
	}
	if err = a.Close(); err != nil {
		return err
	}
	return refusesAnother(h.opener(), location, func() error {
		a, err := h.Backend.Open(archiveCtx, location)
		if err != nil {
			return err
		}
		defer a.Close()
		got, err := a.Events(archiveCtx, 0, 0)
		if err != nil || len(got) != 1 || got[0].Event.ID != "first" {
			return fmt.Errorf("the first installation's Events are %v, %v", archiveIDs(got), err)
		}
		return nil
	})
}

func archiveTakeOver(t *testing.T, h EventArchiveHarness) error {
	return takesOver(h.opener(), h.Location(t, t.TempDir()))
}
