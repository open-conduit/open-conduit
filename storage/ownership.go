package storage

import (
	"context"
	"errors"
	"fmt"
)

// ErrOwnedElsewhere is a location another installation has claimed: an
// artifact store or event archive whose marker names a different
// installation, or an artifact location nested inside (or holding) one
// that does. Opening it to collect or archive would delete or interleave
// that installation's data, so the host refuses to use it.
var ErrOwnedElsewhere = errors.New("the location belongs to another installation")

// ErrOwnershipUnsupported is a store or archive that can't record which
// installation owns its location: a provider built before ownership
// markers. The host uses it and says so in doctor.
var ErrOwnershipUnsupported = errors.New("the location can't record which installation owns it")

// Ownership is an installation claiming the location it opened.
type Ownership struct {
	// Installation is the claiming installation's ID: the random ID it
	// made on its first start and keeps in its coordination state, so a
	// standby that takes over the state, or a restore of a bundle of it,
	// is the same installation.
	Installation string
	// TakeOver replaces another installation's claim on this very location
	// rather than refusing it: a restore the operator forced. A nested
	// location's claim is never replaced.
	TakeOver bool
}

// OwnedLocation is an open ArtifactStore or EventArchive that records which
// installation owns its location, in a marker kept at the location itself,
// written on first use and checked on every claim. Opening one changes
// nothing that another installation could own (an S3 store sweeps up after
// dead writers only once claimed), so the host claims a location before it
// collects, archives into or imports into it.
type OwnedLocation interface {
	// Claim makes o.Installation the location's owner. It is nil when the
	// location is unclaimed (it writes the marker) or already claimed by
	// o.Installation. It is ErrOwnedElsewhere, with a message naming the
	// conflict, when another installation has claimed the location
	// (unless o.TakeOver, which replaces that claim) or, for a backend
	// whose locations nest (an S3 prefix, a directory), a location that
	// holds this one or lies within it. An empty Installation is
	// ErrInvalid.
	Claim(ctx context.Context, o Ownership) error
	// CheckOwner is Claim without writing: nil when the location is
	// unclaimed or claimed by installation, ErrOwnedElsewhere otherwise.
	// An empty installation is refused by any claim.
	CheckOwner(ctx context.Context, installation string) error
}

// ClaimOf decides a claim on the location where names, which holder (""
// for none) has claimed: write is whether the backend must write o's
// marker. Backends share it, so every one answers a claim alike.
func ClaimOf(where, holder string, o Ownership) (write bool, err error) {
	switch {
	case o.Installation == "":
		return false, fmt.Errorf("a claim on %s names no installation: %w", where, ErrInvalid)
	case holder == "":
		return true, nil
	case holder == o.Installation:
		return false, nil
	case o.TakeOver:
		return true, nil
	}
	return false, OwnedBy(where, holder)
}

// CheckOf is CheckOwner's answer for the location where names, which
// holder has claimed.
func CheckOf(where, holder, installation string) error {
	if holder == "" || holder == installation {
		return nil
	}
	return OwnedBy(where, holder)
}

// OwnedBy is ErrOwnedElsewhere for the location where names, claimed by
// installation holder.
func OwnedBy(where, holder string) error {
	return fmt.Errorf("%s is claimed by installation %s: %w", where, holder, ErrOwnedElsewhere)
}
