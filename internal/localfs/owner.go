package localfs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// OwnerFile is the name of the ownership marker a local artifact store or
// event archive keeps in its directory (storage.OwnedLocation): the
// installation that claimed the directory.
const OwnerFile = "open-conduit-owner.json"

// ownerMarker is an OwnerFile.
type ownerMarker struct {
	Installation string    `json:"installation"`
	ClaimedAt    time.Time `json:"claimed_at"`
}

// ReadOwner is the installation whose marker dir holds, "" when it holds
// none. A marker that can't be read is an error, never no claim.
func ReadOwner(dir string) (string, error) {
	return readOwner(filepath.Join(dir, OwnerFile))
}

func readOwner(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var m ownerMarker
	if err := json.Unmarshal(raw, &m); err != nil || m.Installation == "" {
		return "", fmt.Errorf("the ownership marker %s is unreadable", path)
	}
	return m.Installation, nil
}

// WriteOwner makes installation dir's owner, replacing any marker
// atomically, and syncs it to disk.
func WriteOwner(dir, installation string, now time.Time) error {
	raw, err := json.Marshal(ownerMarker{Installation: installation, ClaimedAt: now.UTC()})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+OwnerFile+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(append(raw, '\n')); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(dir, OwnerFile)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// NestedOwner is the first marker naming another installation than
// installation in a directory holding dir or one within it, and the
// directory it is in; "" when there is none. within is whether to look
// inside dir too, which reads the tree but for the directories directly
// in dir that skip names (a store's own content, which can be large): a
// claim does it only on first use, since a location claimed later inside
// an owned one finds the owner above it.
func NestedOwner(dir, installation string, within bool, skip ...string) (holder, where string, err error) {
	for up := filepath.Dir(dir); ; up = filepath.Dir(up) {
		switch h, err := readOwner(filepath.Join(up, OwnerFile)); {
		case errors.Is(err, fs.ErrPermission):
		case err != nil:
			return "", "", err
		case h != "" && h != installation:
			return h, up, nil
		}
		if next := filepath.Dir(up); next == up {
			break
		}
	}
	if !within {
		return "", "", nil
	}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || holder != "" {
			return err
		}
		if d.IsDir() && filepath.Dir(path) == dir && slices.Contains(skip, d.Name()) {
			return filepath.SkipDir
		}
		if d.IsDir() || d.Name() != OwnerFile || filepath.Dir(path) == dir {
			return nil
		}
		h, err := readOwner(path)
		if err == nil && h != "" && h != installation {
			holder, where = h, filepath.Dir(path)
			return filepath.SkipAll
		}
		return err
	})
	return holder, where, err
}
