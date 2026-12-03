package conformance_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

// backupDefects are the negative controls' defects.
type backupDefects struct {
	corrupting, listingPartial, eager, trusting, shared bool
	// The prune side's defects.
	storingComplete, deletingBundle, strictDelete, deletingUnsafe bool
	// writeOnce keeps a path it holds: no defect, the other way the
	// contract allows. refusingRetry is write-once but refuses the same
	// file again; keepingSilently keeps what it holds and reports a
	// different file stored.
	writeOnce, refusingRetry, keepingSilently bool
}

// refDestination is a reference backup destination in memory, keyed by
// target name.
type refDestination struct {
	backupDefects
	mu       sync.Mutex
	files    map[string][]byte
	modified map[string]time.Time
}

func (d *refDestination) target(t extension.BackupTarget) string {
	if d.shared {
		return ""
	}
	return t.Name
}

func (d *refDestination) key(t extension.BackupTarget, bundle, path string) string {
	return d.target(t) + "\x00" + bundle + "\x00" + path
}

func (d *refDestination) Put(_ context.Context, t extension.BackupTarget, bundle string, f extension.BackupFile, r io.Reader) error {
	if !d.trusting && (!extension.ValidBackupBundle(bundle) || !extension.ValidBackupPath(f.Path)) {
		return errors.New("unsafe name")
	}
	body := make([]byte, f.Size)
	n, err := io.ReadFull(r, body)
	if err != nil {
		if d.eager {
			d.mu.Lock()
			d.files[d.key(t, bundle, f.Path)] = body[:n]
			d.mu.Unlock()
		}
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	k := d.key(t, bundle, f.Path)
	if held, ok := d.files[k]; ok && (d.writeOnce || d.refusingRetry || d.keepingSilently) {
		if d.keepingSilently || (d.writeOnce && bytes.Equal(held, body)) {
			return nil
		}
		return errors.New("a different file is held there")
	}
	d.files[k] = body
	d.modified[k] = time.Now()
	return nil
}

func (d *refDestination) Stored(_ context.Context, t extension.BackupTarget) ([]extension.BackupStored, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	newest := map[string]time.Time{}
	for k := range d.files {
		rest, ok := strings.CutPrefix(k, d.target(t)+"\x00")
		if !ok {
			continue
		}
		bundle, path, _ := strings.Cut(rest, "\x00")
		if d.storingComplete && path != extension.BackupManifest {
			continue
		}
		if at := d.modified[k]; at.After(newest[bundle]) {
			newest[bundle] = at
		}
	}
	out := make([]extension.BackupStored, 0, len(newest))
	for name, at := range newest {
		out = append(out, extension.BackupStored{Name: name, Modified: at})
	}
	return out, nil
}

func (d *refDestination) Delete(_ context.Context, t extension.BackupTarget, bundle, path string) error {
	if !d.deletingUnsafe && (!extension.ValidBackupBundle(bundle) || !extension.ValidBackupPath(path)) {
		return errors.New("unsafe name")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.files[d.key(t, bundle, path)]; !ok && d.strictDelete {
		return errors.New("not found")
	}
	for k := range d.files {
		if k == d.key(t, bundle, path) || (d.deletingBundle && strings.HasPrefix(k, d.key(t, bundle, ""))) {
			delete(d.files, k)
		}
	}
	return nil
}

func (d *refDestination) List(_ context.Context, t extension.BackupTarget) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	seen := map[string]bool{}
	for k := range d.files {
		rest, ok := strings.CutPrefix(k, d.target(t)+"\x00")
		if !ok {
			continue
		}
		bundle, path, _ := strings.Cut(rest, "\x00")
		if d.listingPartial || path == extension.BackupManifest {
			seen[bundle] = true
		}
	}
	out := make([]string, 0, len(seen))
	for b := range seen {
		out = append(out, b)
	}
	sort.Strings(out)
	return out, nil
}

func (d *refDestination) Files(_ context.Context, t extension.BackupTarget, bundle string) ([]extension.BackupFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	prefix := d.key(t, bundle, "")
	var out []extension.BackupFile
	for k, v := range d.files {
		if path, ok := strings.CutPrefix(k, prefix); ok {
			out = append(out, extension.BackupFile{Path: path, Size: int64(len(v))})
		}
	}
	return out, nil
}

func (d *refDestination) Read(_ context.Context, t extension.BackupTarget, bundle, path string, offset int64, length int) ([]byte, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	body, ok := d.files[d.key(t, bundle, path)]
	if !ok {
		return nil, false, errors.New("not found")
	}
	if offset > int64(len(body)) {
		return nil, true, nil
	}
	end := min(offset+int64(length), int64(len(body)))
	out := append([]byte(nil), body[offset:end]...)
	if d.corrupting && len(out) > 0 {
		out[0] ^= 0xff
	}
	return out, end == int64(len(body)), nil
}

func refBackup(defects backupDefects) conformance.BackupFactory {
	return func(t testing.TB) conformance.BackupHarness {
		d := &refDestination{backupDefects: defects, files: map[string][]byte{}, modified: map[string]time.Time{}}
		var n atomic.Int64
		return conformance.BackupHarness{Destination: d, Target: func(testing.TB) extension.BackupTarget {
			return extension.BackupTarget{Name: fmt.Sprintf("target-%d", n.Add(1))}
		}}
	}
}

func TestBackupReference(t *testing.T) {
	conformance.RunBackup(t, refBackup(backupDefects{}))
}

// A write-once destination keeps the contract too.
func TestBackupReferenceWriteOnce(t *testing.T) {
	conformance.RunBackup(t, refBackup(backupDefects{writeOnce: true}))
}

// Each weakened destination fails the case its defect breaks.
func TestWeakenedBackupDestinationsAreRejected(t *testing.T) {
	for _, c := range []struct {
		name  string
		d     backupDefects
		fails string
	}{
		{"corrupting", backupDefects{corrupting: true}, "put_files_read_back_whole"},
		{"listing_partial", backupDefects{listingPartial: true}, "only_bundles_holding_their_manifest_are_listed"},
		{"eager", backupDefects{eager: true}, "a_failed_or_short_put_leaves_nothing"},
		{"trusting", backupDefects{trusting: true}, "names_that_leave_the_bundle_are_refused"},
		{"shared", backupDefects{shared: true}, "targets_share_nothing"},
		{"storing_complete", backupDefects{storingComplete: true}, "stored_names_every_bundle_and_part_once"},
		{"deleting_bundle", backupDefects{deletingBundle: true}, "delete_removes_one_file_and_a_bundle_without_its_manifest_is_not_listed"},
		{"strict_delete", backupDefects{strictDelete: true}, "deleting_what_is_not_there_is_no_error"},
		{"deleting_unsafe", backupDefects{deletingUnsafe: true}, "delete_refuses_names_that_leave_the_bundle"},
		{"refusing_retry", backupDefects{refusingRetry: true}, "putting_a_path_again_keeps_one_whole_file"},
		{"keeping_silently", backupDefects{keepingSilently: true}, "putting_a_path_again_keeps_one_whole_file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			matched := false
			for _, bc := range append(conformance.BackupCases(), conformance.BackupPruneCases()...) {
				if bc.Name != c.fails {
					continue
				}
				matched = true
				if err := bc.Check(t, refBackup(c.d)); err == nil {
					t.Errorf("the %s destination passed %s", c.name, c.fails)
				}
			}
			if !matched {
				t.Errorf("no case is named %s", c.fails)
			}
		})
	}
}
