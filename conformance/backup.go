package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// The backup destination cases hold an extension.BackupDestination to its
// contract whatever it stores bundles in: a file it puts reads back as the
// same bytes, from any offset, in parts no longer than asked; a bundle is
// listed only once it holds its manifest; putting the same file again
// succeeds, and putting a different one replaces it whole or fails and
// keeps the first, so a destination may be write-once; a put that fails,
// or whose reader ends early, leaves nothing of the file behind; names
// that could escape the bundle are refused; and two targets don't share
// contents. The host authenticates what it fetches, so
// the cases never ask a destination to vouch for a bundle's integrity.
//
// A destination that also prunes (extension.BackupPruner) is held to the
// prune cases as well: Stored names every bundle and part a target holds,
// whole or cut short, each once and dated; Delete removes one file, so a
// bundle whose manifest goes is no longer listed while its other files
// stay; deleting what isn't there is no error; and names that could escape
// the bundle are refused.

// BackupHarness is one destination and a way to name its targets.
type BackupHarness struct {
	Destination extension.BackupDestination
	// Target names a fresh, empty target of the destination: two calls
	// name targets that share nothing.
	Target func(t testing.TB) extension.BackupTarget
}

// BackupFactory returns a fresh harness for one case.
type BackupFactory func(t testing.TB) BackupHarness

// BackupCase is one guarantee of a backup destination.
type BackupCase struct {
	Name  string
	Check func(testing.TB, BackupFactory) error
}

// backupReadChunk is what the cases ask for at a time: the protocol's
// chunk, so a destination served over it is read as the host reads it.
const backupReadChunk = 256 << 10

var backupCtx = context.Background()

func putBackupFile(d extension.BackupDestination, t extension.BackupTarget, bundle, path string, body []byte) error {
	if err := d.Put(backupCtx, t, bundle, extension.BackupFile{Path: path, Size: int64(len(body))}, bytes.NewReader(body)); err != nil {
		return fmt.Errorf("put %s/%s: %w", bundle, path, err)
	}
	return nil
}

// readBackupFile reads a file to its end, a chunk at a time.
func readBackupFile(d extension.BackupDestination, t extension.BackupTarget, bundle, path string) ([]byte, error) {
	var out []byte
	for {
		chunk, eof, err := d.Read(backupCtx, t, bundle, path, int64(len(out)), backupReadChunk)
		if err != nil {
			return out, fmt.Errorf("read %s/%s at %d: %w", bundle, path, len(out), err)
		}
		if len(chunk) > backupReadChunk {
			return out, fmt.Errorf("read %s/%s at %d answered %d bytes; asked for at most %d", bundle, path, len(out), len(chunk), backupReadChunk)
		}
		out = append(out, chunk...)
		if eof {
			return out, nil
		}
		if len(chunk) == 0 {
			return out, fmt.Errorf("read %s/%s at %d answered nothing before the end", bundle, path, len(out))
		}
	}
}

// backupPaths are a bundle's stored paths, by size.
func backupPaths(d extension.BackupDestination, t extension.BackupTarget, bundle string) (map[string]int64, error) {
	files, err := d.Files(backupCtx, t, bundle)
	if err != nil {
		return nil, fmt.Errorf("files of %s: %w", bundle, err)
	}
	out := make(map[string]int64, len(files))
	for _, f := range files {
		out[f.Path] = f.Size
	}
	return out, nil
}

// backupBody is size bytes that differ from offset to offset, so a read
// from the wrong place doesn't match.
func backupBody(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*7+i/251) ^ seed
	}
	return b
}

// failingReader gives n bytes of body, then fails.
type failingReader struct {
	r io.Reader
	n int
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("conformance: the reader failed")
	}
	if len(p) > f.n {
		p = p[:f.n]
	}
	n, err := f.r.Read(p)
	f.n -= n
	return n, err
}

// BackupCases are the shared cases a backup destination must pass.
func BackupCases() []BackupCase {
	return []BackupCase{
		{"put_files_read_back_whole", backupRoundTrip},
		{"read_answers_from_the_offset_and_says_where_the_file_ends", backupReadRange},
		{"only_bundles_holding_their_manifest_are_listed", backupListComplete},
		{"an_unknown_bundle_has_no_files", backupUnknownBundle},
		{"putting_a_path_again_keeps_one_whole_file", backupPutAgain},
		{"a_failed_or_short_put_leaves_nothing", backupFailedPut},
		{"names_that_leave_the_bundle_are_refused", backupUnsafeNames},
		{"targets_share_nothing", backupTargetsApart},
	}
}

// BackupPruneCases are the shared cases a backup destination that prunes
// (extension.BackupPruner) must pass as well.
func BackupPruneCases() []BackupCase {
	return []BackupCase{
		{"stored_names_every_bundle_and_part_once", backupStored},
		{"delete_removes_one_file_and_a_bundle_without_its_manifest_is_not_listed", backupDelete},
		{"deleting_what_is_not_there_is_no_error", backupDeleteAbsent},
		{"delete_refuses_names_that_leave_the_bundle", backupDeleteUnsafe},
	}
}

// RunBackup runs BackupCases against harnesses factory makes, and
// BackupPruneCases when its destination is an extension.BackupPruner.
func RunBackup(t *testing.T, factory BackupFactory) {
	t.Helper()
	cases := BackupCases()
	if _, ok := factory(t).Destination.(extension.BackupPruner); ok {
		cases = append(cases, BackupPruneCases()...)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(t, factory); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func pruner(h BackupHarness) (extension.BackupPruner, error) {
	p, ok := h.Destination.(extension.BackupPruner)
	if !ok {
		return nil, errors.New("the destination doesn't prune (extension.BackupPruner)")
	}
	return p, nil
}

// Stored names a complete bundle, one cut short and a shared part alike,
// each once however many files it holds, with the time its files were
// stored; another target's are not among them.
func backupStored(t testing.TB, f BackupFactory) error {
	h := f(t)
	p, err := pruner(h)
	if err != nil {
		return err
	}
	target, other := h.Target(t), h.Target(t)
	for _, put := range [][2]string{{"conduit-1", "conduit.db"}, {"conduit-1", "artifacts/ab/cd"}, {"conduit-1", extension.BackupManifest}, {"conduit-2", "conduit.db"}, {"artifact-object-ab", "content"}} {
		if err := putBackupFile(h.Destination, target, put[0], put[1], []byte("x")); err != nil {
			return err
		}
	}
	if err := putBackupFile(h.Destination, other, "elsewhere", "conduit.db", []byte("x")); err != nil {
		return err
	}
	stored, err := p.Stored(backupCtx, target)
	if err != nil {
		return fmt.Errorf("stored: %w", err)
	}
	var names []string
	for _, s := range stored {
		if s.Modified.IsZero() {
			return fmt.Errorf("stored names %s with no time", s.Name)
		}
		names = append(names, s.Name)
	}
	slices.Sort(names)
	if want := []string{"artifact-object-ab", "conduit-1", "conduit-2"}; !slices.Equal(names, want) {
		return fmt.Errorf("stored names %v; want %v", names, want)
	}
	return nil
}

// Deleting a bundle's manifest takes it out of the list and leaves its
// other files; once they go too it holds nothing and isn't stored.
func backupDelete(t testing.TB, f BackupFactory) error {
	h := f(t)
	p, err := pruner(h)
	if err != nil {
		return err
	}
	target := h.Target(t)
	for _, b := range []string{"conduit-1", "conduit-2"} {
		for _, path := range []string{"conduit.db", extension.BackupManifest} {
			if err := putBackupFile(h.Destination, target, b, path, []byte("x")); err != nil {
				return err
			}
		}
	}
	if err := p.Delete(backupCtx, target, "conduit-1", extension.BackupManifest); err != nil {
		return fmt.Errorf("delete conduit-1/%s: %w", extension.BackupManifest, err)
	}
	names, err := h.Destination.List(backupCtx, target)
	if err != nil {
		return fmt.Errorf("list: %w", err)
	}
	if !slices.Equal(names, []string{"conduit-2"}) {
		return fmt.Errorf("with conduit-1's manifest deleted, list = %v; want [conduit-2]", names)
	}
	stored, err := backupPaths(h.Destination, target, "conduit-1")
	if err != nil {
		return err
	}
	if len(stored) != 1 || stored["conduit.db"] != 1 {
		return fmt.Errorf("with its manifest deleted, conduit-1 holds %v; want only conduit.db", stored)
	}
	if err := p.Delete(backupCtx, target, "conduit-1", "conduit.db"); err != nil {
		return fmt.Errorf("delete conduit-1/conduit.db: %w", err)
	}
	if stored, err = backupPaths(h.Destination, target, "conduit-1"); err != nil || len(stored) != 0 {
		return fmt.Errorf("with every file deleted, conduit-1 holds %v (%v); want nothing", stored, err)
	}
	all, err := p.Stored(backupCtx, target)
	if err != nil {
		return fmt.Errorf("stored: %w", err)
	}
	if len(all) != 1 || all[0].Name != "conduit-2" {
		return fmt.Errorf("with conduit-1 deleted, stored = %v; want only conduit-2", all)
	}
	return nil
}

// A prune cut short runs again, so a file already gone, or one never put,
// deletes without error.
func backupDeleteAbsent(t testing.TB, f BackupFactory) error {
	h := f(t)
	p, err := pruner(h)
	if err != nil {
		return err
	}
	target := h.Target(t)
	if err := putBackupFile(h.Destination, target, "conduit-1", "conduit.db", []byte("x")); err != nil {
		return err
	}
	for range 2 {
		if err := p.Delete(backupCtx, target, "conduit-1", "conduit.db"); err != nil {
			return fmt.Errorf("delete conduit-1/conduit.db: %w", err)
		}
	}
	if err := p.Delete(backupCtx, target, "never-put", extension.BackupManifest); err != nil {
		return fmt.Errorf("delete a file never put: %w; want no error", err)
	}
	return nil
}

// A destination never deletes outside the bundle and path it was given.
func backupDeleteUnsafe(t testing.TB, f BackupFactory) error {
	h := f(t)
	p, err := pruner(h)
	if err != nil {
		return err
	}
	target := h.Target(t)
	if err := putBackupFile(h.Destination, target, "b", "conduit.db", []byte("x")); err != nil {
		return err
	}
	for _, c := range [][2]string{{"..", "conduit.db"}, {"b/c", "conduit.db"}, {"", "conduit.db"}, {"b", "../b/conduit.db"}, {"b", "/abs"}, {"b", "a//b"}, {"b", "a/./b"}, {"b", ""}} {
		if err := p.Delete(backupCtx, target, c[0], c[1]); err == nil {
			return fmt.Errorf("a delete of bundle %q, path %q was accepted", c[0], c[1])
		}
	}
	stored, err := backupPaths(h.Destination, target, "b")
	if err != nil {
		return err
	}
	if len(stored) != 1 {
		return fmt.Errorf("refused deletes left bundle b holding %v; want conduit.db", stored)
	}
	return nil
}

// A bundle's files, a large one across several chunks and an empty one
// among them, read back as the bytes put, and Files lists each with its
// size.
func backupRoundTrip(t testing.TB, f BackupFactory) error {
	h := f(t)
	target := h.Target(t)
	files := map[string][]byte{
		"conduit.db":             backupBody(2*backupReadChunk+1234, 1),
		"artifacts/ab/cd":        []byte("artifact"),
		"artifacts/empty":        {},
		extension.BackupManifest: []byte(`{"files":3}`),
	}
	for _, p := range []string{"conduit.db", "artifacts/ab/cd", "artifacts/empty", extension.BackupManifest} {
		if err := putBackupFile(h.Destination, target, "conduit-1", p, files[p]); err != nil {
			return err
		}
	}
	stored, err := backupPaths(h.Destination, target, "conduit-1")
	if err != nil {
		return err
	}
	if len(stored) != len(files) {
		return fmt.Errorf("files lists %v; want the %d put", stored, len(files))
	}
	for p, body := range files {
		size, ok := stored[p]
		if !ok || size != int64(len(body)) {
			return fmt.Errorf("files lists %s as %d bytes (listed %t); want %d", p, size, ok, len(body))
		}
		got, err := readBackupFile(h.Destination, target, "conduit-1", p)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, body) {
			return fmt.Errorf("%s read back as %d bytes that differ from the %d put", p, len(got), len(body))
		}
	}
	return nil
}

// A read starts at its offset, answers no more than its length, and says
// it reached the end only when it did; a file never put can't be read.
func backupReadRange(t testing.TB, f BackupFactory) error {
	h := f(t)
	target := h.Target(t)
	body := backupBody(1000, 2)
	if err := putBackupFile(h.Destination, target, "b", "conduit.db", body); err != nil {
		return err
	}
	for _, c := range []struct {
		offset int64
		length int
		eof    bool
	}{{100, 50, false}, {0, 999, false}, {950, 100, true}, {990, 10, true}} {
		chunk, eof, err := h.Destination.Read(backupCtx, target, "b", "conduit.db", c.offset, c.length)
		if err != nil {
			return fmt.Errorf("read %d bytes from %d: %w", c.length, c.offset, err)
		}
		end := min(c.offset+int64(c.length), int64(len(body)))
		// A destination may answer less than asked, but only what is there.
		if len(chunk) == 0 || len(chunk) > c.length || !bytes.Equal(chunk, body[c.offset:c.offset+int64(len(chunk))]) {
			return fmt.Errorf("read %d bytes from %d answered %d bytes that aren't the file's from there", c.length, c.offset, len(chunk))
		}
		if eof && c.offset+int64(len(chunk)) < int64(len(body)) {
			return fmt.Errorf("read %d bytes from %d of a %d-byte file answered eof after %d bytes", c.length, c.offset, len(body), len(chunk))
		}
		if c.offset+int64(len(chunk)) == end && eof != c.eof {
			return fmt.Errorf("read %d bytes from %d of a %d-byte file answered eof %t; want %t", c.length, c.offset, len(body), eof, c.eof)
		}
	}
	if _, _, err := h.Destination.Read(backupCtx, target, "b", "missing.db", 0, 10); err == nil {
		return errors.New("a file never put was read")
	}
	return nil
}

// The host puts a bundle's manifest last, so a bundle without one was cut
// short and must not be offered for a restore.
func backupListComplete(t testing.TB, f BackupFactory) error {
	h := f(t)
	target := h.Target(t)
	if err := putBackupFile(h.Destination, target, "partial", "conduit.db", []byte("abc")); err != nil {
		return err
	}
	for _, p := range []string{"conduit.db", extension.BackupManifest} {
		if err := putBackupFile(h.Destination, target, "complete", p, []byte("{}")); err != nil {
			return err
		}
	}
	names, err := h.Destination.List(backupCtx, target)
	if err != nil {
		return fmt.Errorf("list: %w", err)
	}
	if !slices.Equal(names, []string{"complete"}) {
		return fmt.Errorf("list = %v; want only the bundle holding %s, [complete]", names, extension.BackupManifest)
	}
	return nil
}

// The host asks before uploading, so a bundle the destination doesn't
// hold has no files rather than an error.
func backupUnknownBundle(t testing.TB, f BackupFactory) error {
	h := f(t)
	files, err := h.Destination.Files(backupCtx, h.Target(t), "never-put")
	if err != nil {
		return fmt.Errorf("files of a bundle never put: %w; want none", err)
	}
	if len(files) != 0 {
		return fmt.Errorf("a bundle never put has files %v", files)
	}
	return nil
}

// A stored file isn't meant to change, so a destination may be write-once,
// but the host retries a put whose outcome it never learned. Putting the
// same file again succeeds and leaves it; putting a different one either
// replaces it whole or fails and leaves the first. A put that succeeds
// leaves a file of its size, and a path never holds a mix of the two.
func backupPutAgain(t testing.TB, f BackupFactory) error {
	h := f(t)
	target := h.Target(t)
	first, second := []byte("the first, longer content"), []byte("second")
	for range 2 {
		if err := putBackupFile(h.Destination, target, "b", "conduit.db", first); err != nil {
			return fmt.Errorf("putting the same file again: %w", err)
		}
	}
	got, err := readBackupFile(h.Destination, target, "b", "conduit.db")
	if err != nil {
		return err
	}
	if !bytes.Equal(got, first) {
		return fmt.Errorf("after putting the same file again it reads %q; want %q", got, first)
	}
	putErr := putBackupFile(h.Destination, target, "b", "conduit.db", second)
	want := second
	if putErr != nil {
		want = first
	}
	got, err = readBackupFile(h.Destination, target, "b", "conduit.db")
	if err != nil {
		return err
	}
	stored, err := backupPaths(h.Destination, target, "b")
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) || stored["conduit.db"] != int64(len(want)) {
		return fmt.Errorf("after putting a different file (err %v) the path reads %q and is listed as %d bytes; want %q, %d", putErr, got, stored["conduit.db"], want, len(want))
	}
	return nil
}

// A file becomes visible only once all of it is stored: neither a put
// whose reader fails part way nor one whose reader ends before the file's
// size leaves the file, and a manifest put that way leaves the bundle
// unlisted.
func backupFailedPut(t testing.TB, f BackupFactory) error {
	h := f(t)
	target := h.Target(t)
	if err := putBackupFile(h.Destination, target, "b", "conduit.db", []byte("db")); err != nil {
		return err
	}
	body := backupBody(backupReadChunk+100, 3)
	failing := &failingReader{r: bytes.NewReader(body), n: backupReadChunk + 10}
	if err := h.Destination.Put(backupCtx, target, "b", extension.BackupFile{Path: extension.BackupManifest, Size: int64(len(body))}, failing); err == nil {
		return errors.New("a put whose reader failed succeeded")
	}
	short := bytes.NewReader(body[:len(body)/2])
	if err := h.Destination.Put(backupCtx, target, "b", extension.BackupFile{Path: "artifacts/short", Size: int64(len(body))}, short); err == nil {
		return errors.New("a put whose reader ended before the file's size succeeded")
	}
	stored, err := backupPaths(h.Destination, target, "b")
	if err != nil {
		return err
	}
	if len(stored) != 1 || stored["conduit.db"] != 2 {
		return fmt.Errorf("after two failed puts the bundle holds %v; want only conduit.db", stored)
	}
	names, err := h.Destination.List(backupCtx, target)
	if err != nil {
		return fmt.Errorf("list: %w", err)
	}
	if len(names) != 0 {
		return fmt.Errorf("a bundle whose manifest put failed is listed: %v", names)
	}
	return nil
}

// A destination never stores outside the bundle and path it was given.
func backupUnsafeNames(t testing.TB, f BackupFactory) error {
	h := f(t)
	target := h.Target(t)
	for _, c := range [][2]string{{"..", "conduit.db"}, {"b/c", "conduit.db"}, {"", "conduit.db"}, {"b", "../other"}, {"b", "/abs"}, {"b", "a//b"}, {"b", "a/./b"}, {"b", ""}} {
		err := h.Destination.Put(backupCtx, target, c[0], extension.BackupFile{Path: c[1], Size: 1}, bytes.NewReader([]byte("x")))
		if err == nil {
			return fmt.Errorf("a put to bundle %q, path %q was accepted", c[0], c[1])
		}
	}
	names, err := h.Destination.List(backupCtx, target)
	if err != nil {
		return fmt.Errorf("list: %w", err)
	}
	if len(names) != 0 {
		return fmt.Errorf("refused puts left bundles %v", names)
	}
	return nil
}

func backupTargetsApart(t testing.TB, f BackupFactory) error {
	h := f(t)
	a, b := h.Target(t), h.Target(t)
	for _, p := range []string{"conduit.db", extension.BackupManifest} {
		if err := putBackupFile(h.Destination, a, "conduit-1", p, []byte("{}")); err != nil {
			return err
		}
	}
	names, err := h.Destination.List(backupCtx, b)
	if err != nil {
		return fmt.Errorf("list another target: %w", err)
	}
	files, err := h.Destination.Files(backupCtx, b, "conduit-1")
	if err != nil {
		return fmt.Errorf("files of another target: %w", err)
	}
	if len(names) != 0 || len(files) != 0 {
		return fmt.Errorf("another target lists %v and files %v of what was put to the first", names, files)
	}
	return nil
}
