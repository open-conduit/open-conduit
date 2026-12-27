package backup

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// oldManifestLimit is the largest manifest releases up to v11.4.0 read.
const oldManifestLimit = 16 << 20

func fakeDigest(i int) string { return fmt.Sprintf("%064x", i+1) }

func goodManifest() manifest {
	ref := domain.ArtifactRef{ID: fakeDigest(1), Size: 3, MediaType: "text/plain", SHA256: fakeDigest(2)}
	return manifest{
		Version: 1, Schema: 1, Build: "v1", CreatedAt: archiveNow, DatabaseSHA256: fakeDigest(3),
		Artifacts:       []entry{{ref, ref.SHA256}},
		Omitted:         []domain.ArtifactRef{{ID: fakeDigest(4), Size: 0, MediaType: "text/plain"}},
		SharedArtifacts: []entry{{domain.ArtifactRef{ID: fakeDigest(5), Size: 1, MediaType: "a/b", SHA256: fakeDigest(6)}, fakeDigest(6)}},
		Archive:         &archiveManifest{Records: 1, Through: 2, Segments: []segmentEntry{{fakeDigest(7), 1}}},
	}
}

// A manifest reads the same whichever way it was laid out: releases up to
// v11.4.0 indented it.
func TestManifestReadsBackAsWritten(t *testing.T) {
	want := goodManifest()
	compact, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	indented, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"compact": compact, "indented": append(indented, '\n')} {
		got, err := parseManifest(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		again, err := json.Marshal(got)
		if err != nil || string(again) != string(compact) {
			t.Fatalf("%s read as %s (%v), want %s", name, again, err, compact)
		}
	}
	// An empty Artifacts is written as null.
	if m, err := parseManifest([]byte(fmt.Sprintf(`{"Version":1,"Schema":1,"Build":"v1","CreatedAt":"2026-11-22T12:00:00Z","DatabaseSHA256":%q,"Artifacts":null}`, fakeDigest(1)))); err != nil || m.Artifacts != nil {
		t.Fatalf("null list: %+v, %v", m, err)
	}
}

// What the limit on a whole manifest refused is still refused, and the error
// says which value is wrong.
func TestMalformedManifestIsRefusedByName(t *testing.T) {
	good, err := json.Marshal(goodManifest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseManifest(good); err != nil {
		t.Fatalf("the manifest the cases change is itself refused: %v", err)
	}
	change := func(edit func(*manifest)) string {
		m := goodManifest()
		edit(&m)
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	replace := func(old, with string) string {
		if !strings.Contains(string(good), old) {
			t.Fatalf("the good manifest has no %q", old)
		}
		return strings.Replace(string(good), old, with, 1)
	}
	for name, c := range map[string]struct{ raw, want string }{
		"empty":              {"", "ends before it is complete"},
		"not json":           {"PK\x03\x04", "malformed manifest"},
		"a list":             {"[]", "not a JSON object"},
		"cut short":          {string(good[:len(good)/2]), "ends before it is complete"},
		"trailing data":      {string(good) + "{}", "data follows it"},
		"unknown field":      {replace(`"Version"`, `"FromTheFuture":1,"Version"`), `unknown field "FromTheFuture"`},
		"unknown in entry":   {replace(`{"Ref":`, `{"New":1,"Ref":`), "Artifacts: entry 1"},
		"field twice":        {replace(`"Version":1`, `"Version":1,"Version":1`), `"Version" twice`},
		"list is a string":   {replace(`"Omitted":[`, `"Omitted":"x","Build":[`), "Omitted: it is not a list"},
		"huge entry":         {change(func(m *manifest) { m.Omitted[0].MediaType = strings.Repeat("x", maxManifestValue) }), "Omitted: entry 1: it is over 1048576 bytes"},
		"huge field":         {change(func(m *manifest) { m.Build = strings.Repeat("x", maxManifestValue) }), "Build: it is over 1048576 bytes"},
		"huge gap":           {replace(`"Omitted":[`, `"Omitted":[`+strings.Repeat(" ", maxManifestValue)), "Omitted: entry 1: it is over 1048576 bytes"},
		"negative size":      {change(func(m *manifest) { m.SharedArtifacts[0].Ref.Size = -1 }), "SharedArtifacts: entry 1: artifact \"" + fakeDigest(5) + "\" claims an impossible size of -1 bytes"},
		"largest size":       {change(func(m *manifest) { m.Omitted[0].Size = 1<<63 - 1 }), "Omitted: entry 1: artifact \"" + fakeDigest(4) + "\" claims an impossible size"},
		"size past a number": {replace(`"Size":3`, `"Size":99999999999999999999`), "Artifacts: entry 1"},
		"no artifact":        {change(func(m *manifest) { m.Omitted[0].ID = "" }), "Omitted: entry 1: it names no artifact"},
		"invalid digest":     {change(func(m *manifest) { m.Artifacts[0].SHA256 = "../../x" }), "Artifacts: entry 1: artifact \"" + fakeDigest(1) + "\" has an invalid digest"},
		"incomplete":         {change(func(m *manifest) { m.DatabaseSHA256 = "" }), "unsupported or incomplete manifest"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseManifest([]byte(c.raw))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q in it", err, c.want)
			}
			if len(err.Error()) > 1000 {
				t.Fatalf("the error quotes %d bytes of the manifest", len(err.Error()))
			}
		})
	}
}

// endless gives the same bytes for ever, counting them.
type endless struct {
	fill string
	read int64
}

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = e.fill[int(e.read)%len(e.fill)]
		e.read++
	}
	return len(p), nil
}

// A file with no end is refused after a bounded read, wherever in a manifest
// it goes on: what a hostile bundle costs doesn't follow the size it claims.
func TestEndlessManifestIsRefusedEarly(t *testing.T) {
	for name, c := range map[string]struct{ head, fill string }{
		"nothing but zeros": {"", "\x00"},
		"space":             {"", " "},
		"space in a list":   {`{"Omitted":[`, "\n"},
		"one entry":         {`{"Omitted":[{"ID":"`, "a"},
		"one field":         {`{"Build":"`, "a"},
		"a field's name":    {`{"`, "a"},
		"nested lists":      {`{"Omitted":[`, "["},
		"empty entries":     {`{"Omitted":[{}`, ",{}"},
		"after the end":     {string(must(json.Marshal(goodManifest()))), " "},
	} {
		t.Run(name, func(t *testing.T) {
			tail := &endless{fill: c.fill}
			if _, err := decodeManifest(io.MultiReader(strings.NewReader(c.head), tail)); err == nil {
				t.Fatal("accepted")
			}
			if tail.read > 2*maxManifestValue {
				t.Fatalf("read %d bytes before refusing it", tail.read)
			}
		})
	}
	// A sparse file claims a size it doesn't hold.
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 1<<40); err != nil {
		t.Skipf("no sparse files here: %v", err)
	}
	if _, _, err := readManifestBytes(path); err == nil {
		t.Fatal("accepted a terabyte of nothing")
	}
}

func must(raw []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return raw
}

// TestBundleWithALargeManifest is #1888: a bundle that lists more artifacts
// than fit a 16 MiB manifest, indented as releases up to v11.4.0 wrote it,
// passes the check and restores.
func TestBundleWithALargeManifest(t *testing.T) {
	ctx := context.Background()
	s := newArchiveState(t)
	kept := s.attach(t, "live", "content the bundle holds")
	bundle := s.scheduled(t, t.TempDir(), "bundle")
	path := filepath.Join(bundle, "manifest.json")
	m, err := readManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	// Expired content is listed and not held, so it costs the test no files.
	// As many entries as the install in the issue had, with a long media type
	// to make up the size.
	const entries = 62_000
	mediaType := "text/plain; note=" + strings.Repeat("x", 900)
	for i := range entries {
		m.Omitted = append(m.Omitted, domain.ArtifactRef{ID: fakeDigest(i), Size: int64(i), MediaType: mediaType, SHA256: fakeDigest(i)})
	}
	indented, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(indented) < 64<<20 {
		t.Fatalf("the manifest is %d bytes, too few to show anything", len(indented))
	}
	key, pub := signingKey(t)
	if err := errors.Join(os.WriteFile(path, indented, 0o600), writeSignature(bundle, indented, key)); err != nil {
		t.Fatal(err)
	}
	trust := Trust{Keys: []ed25519.PublicKey{pub}}
	t.Run("check", func(t *testing.T) {
		t.Parallel()
		if err := Restore(ctx, bundle, filepath.Join(t.TempDir(), "checked"), trust, archiveNow, nil, lookup, Target{CheckOnly: true}, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("restore", func(t *testing.T) {
		t.Parallel()
		destination := filepath.Join(t.TempDir(), "restored")
		target := Target{Artifacts: artifacts.Backend, EventArchive: sqlite.ArchiveBackend}
		if err := Restore(ctx, bundle, destination, trust, archiveNow, nil, lookup, target, nil); err != nil {
			t.Fatal(err)
		}
		if got := restoredArtifact(t, destination, kept); got != "content the bundle holds" {
			t.Fatalf("restored %q", got)
		}
	})
}

// The memory a manifest takes to read follows the entries it holds.
func TestManifestMemoryFollowsItsEntries(t *testing.T) {
	m := goodManifest()
	const entries = 50_000
	for i := range entries {
		m.SharedArtifacts = append(m.SharedArtifacts, entry{domain.ArtifactRef{ID: fakeDigest(i), Size: 1, MediaType: "text/plain", SHA256: fakeDigest(i)}, fakeDigest(i)})
	}
	raw := must(json.Marshal(m))
	if len(raw) > oldManifestLimit {
		t.Fatalf("%d entries take %d bytes, more than an older release reads", entries, len(raw))
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := parseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if held := int64(after.HeapAlloc) - int64(before.HeapAlloc); held > 4*int64(len(raw)) {
		t.Fatalf("a manifest of %d bytes is held in %d", len(raw), held)
	}
	runtime.KeepAlive(got)
	runtime.KeepAlive(raw)
}

// unreadable is a backend whose snapshots can be taken and not read.
type unreadable struct {
	storage.Backend
	err error
}

func (b unreadable) ReadSnapshot(context.Context, string, time.Time, func(storage.Tx) error) error {
	return b.err
}

// A bundle that can't be read back is never published, whichever way it is
// made, and leaves nothing behind.
func TestBundleThatCannotBeReadBackIsNotPublished(t *testing.T) {
	ctx := context.Background()
	s := newArchiveState(t)
	s.attach(t, "live", "content")
	broken := errors.New("a fault only a read finds")
	parent := t.TempDir()
	back := ReadBack{Backends: func(string) (storage.Backend, error) { return unreadable{sqlite.Backend, broken}, nil }}
	for name, create := range map[string]func(path string, back ReadBack) error{
		"carried": func(path string, back ReadBack) error {
			return CreateWithArchive(ctx, path, nil, DefaultBackend, s.db, s.files, s.archive, "v1", kvRetention(), back)
		},
		"scheduled": func(path string, back ReadBack) error {
			return CreateScheduled(ctx, path, nil, DefaultBackend, s.db, s.files, s.archive, "v1", kvRetention(), back)
		},
	} {
		path := filepath.Join(parent, name)
		if err := create(path, back); !errors.Is(err, ErrUnreadable) || !errors.Is(err, broken) {
			t.Fatalf("%s: got %v", name, err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was published: %v", name, err)
		}
		if left, err := filepath.Glob(filepath.Join(parent, ".conduit-snapshot-*")); err != nil || len(left) != 0 {
			t.Fatalf("%s left %v (%v)", name, left, err)
		}
		if err := create(path, ReadBack{}); err != nil {
			t.Fatalf("%s, with nothing wrong: %v", name, err)
		}
	}
	if left, err := filepath.Glob(filepath.Join(parent, ".conduit-snapshot-*")); err != nil || len(left) != 0 {
		t.Fatalf("reading back left %v (%v)", left, err)
	}
}
