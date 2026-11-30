package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// A restore claims a named artifact location for the bundle's installation
// before importing there (#954): a new location is claimed, one another
// installation has claimed is refused unless taken over, and a bundle from
// before installation IDs claims nothing and is refused any claimed one.
func TestRestoreClaimsANamedLocation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const mine, theirs = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, err := artifacts.Open(filepath.Join(root, "live-artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	if err := db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error { return tx.Put("fixture", "installation", []byte(mine)) }); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "backup")
	if err := Create(ctx, bundle, nil, sqlite.Name, db, files, "test-build", kvRetention()); err != nil {
		t.Fatal(err)
	}
	installation := func(id string) func(storage.Tx) (string, error) {
		return func(tx storage.Tx) (string, error) {
			if id != "" {
				raw, err := tx.Get("fixture", "installation")
				return string(raw), err
			}
			return "", nil
		}
	}
	claimed := func(name, by string) string {
		location := filepath.Join(root, name)
		s, err := artifacts.Backend.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if by != "" {
			if err := s.(storage.OwnedLocation).Claim(ctx, storage.Ownership{Installation: by}); err != nil {
				t.Fatal(err)
			}
		}
		return location
	}
	owner := func(location string) string {
		h, err := localfs.ReadOwner(location)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	restore := func(name, location string, id string, takeOver bool) error {
		return Restore(ctx, bundle, filepath.Join(root, name), Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend, ArtifactLocation: location, Installation: installation(id), TakeOver: takeOver}, nil)
	}

	fresh := claimed("fresh", "")
	if err := restore("into-fresh", fresh, mine, false); err != nil {
		t.Fatal(err)
	}
	if got := owner(fresh); got != mine {
		t.Fatalf("a new location restored into is claimed by %q, want the bundle's installation", got)
	}

	theirsAt := claimed("theirs", theirs)
	err = restore("over-theirs", theirsAt, mine, false)
	if !errors.Is(err, storage.ErrOwnedElsewhere) || !strings.Contains(err.Error(), "--take-over-storage") || !strings.Contains(err.Error(), theirs) {
		t.Fatalf("restore over another installation's location: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "over-theirs")); !os.IsNotExist(err) {
		t.Fatalf("a refused restore published a directory: %v", err)
	}
	if got := owner(theirsAt); got != theirs {
		t.Fatalf("a refused restore left the location claimed by %q", got)
	}
	if err := restore("taken-over", theirsAt, mine, true); err != nil {
		t.Fatalf("a forced takeover: %v", err)
	}
	if got := owner(theirsAt); got != mine {
		t.Fatalf("after a takeover the location is claimed by %q", got)
	}

	// A bundle without an installation ID.
	if err := restore("old-over-theirs", claimed("theirs-again", theirs), "", false); !errors.Is(err, storage.ErrOwnedElsewhere) {
		t.Fatalf("an old bundle over another installation's location: %v", err)
	}
	if err := restore("old-taking-over", claimed("theirs-once-more", theirs), "", true); !errors.Is(err, storage.ErrOwnedElsewhere) || !strings.Contains(err.Error(), "predates installation IDs") {
		t.Fatalf("an old bundle taking over: %v", err)
	}
	unclaimed := claimed("unclaimed", "")
	if err := restore("old-into-fresh", unclaimed, "", false); err != nil {
		t.Fatal(err)
	}
	if got := owner(unclaimed); got != "" {
		t.Fatalf("an old bundle claimed %q", got)
	}
}
