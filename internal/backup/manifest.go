package backup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Reading a manifest. It lists every artifact the state refers to, expired
// ones included, so it grows for as long as an install is used and no size is
// too large for an honest one. A limit on the whole of it (16 MiB, up to
// v11.4.0) is one a busy install reaches, and its backups are then unreadable.
//
// The bundle may still be whatever someone wrote, and is read before its
// signature can be checked, so what is bounded is what each byte of it can
// cost. It is read a value at a time, each of limited size and checked as it
// is read: a file that isn't a manifest is refused at its first wrong value,
// however large it is or says it is, and one that is costs memory in
// proportion to the entries it really holds.

// maxManifestValue is the most one value of a manifest may take: a list's
// entry, or a field that isn't a list. An entry is a few hundred bytes, and a
// media type, its only free text, is at most a few thousand.
const maxManifestValue = 1 << 20

var errManifestValueSize = fmt.Errorf("it is over %d bytes, larger than any value a manifest holds", maxManifestValue)

func readManifest(path string) (manifest, error) {
	return readManifestFile(path, nil)
}

// readManifestBytes reads a manifest and the exact bytes it was parsed from,
// which are what a signature covers.
func readManifestBytes(path string) (manifest, []byte, error) {
	var raw bytes.Buffer
	m, err := readManifestFile(path, &raw)
	if err != nil {
		return manifest{}, nil, err
	}
	return m, raw.Bytes(), nil
}

// readManifestFile reads the manifest at path, copying what it reads to raw
// when that is set.
func readManifestFile(path string, raw io.Writer) (manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return manifest{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return manifest{}, err
	}
	if !info.Mode().IsRegular() {
		return manifest{}, errors.New("backup: the manifest is not a regular file")
	}
	if raw == nil {
		return decodeManifest(f)
	}
	return decodeManifest(io.TeeReader(f, raw))
}

// parseManifest reads a manifest's bytes.
func parseManifest(raw []byte) (manifest, error) {
	return decodeManifest(bytes.NewReader(raw))
}

// decodeManifest reads a manifest to the end of r, refusing one this binary
// can't fully understand. Its errors name the value that is wrong.
func decodeManifest(r io.Reader) (manifest, error) {
	in := &manifestReader{r: r}
	in.d = json.NewDecoder(in)
	in.d.DisallowUnknownFields()
	m, err := in.manifest()
	if err != nil {
		return manifest{}, fmt.Errorf("backup: malformed manifest: %w", err)
	}
	if m.Version != 1 || m.Schema != 1 || m.CreatedAt.IsZero() || len(m.DatabaseSHA256) != 64 {
		return manifest{}, errors.New("backup: unsupported or incomplete manifest")
	}
	return m, nil
}

// manifestReader feeds a decoder, which holds a whole value in memory before
// it decodes it, no more than one value may take.
type manifestReader struct {
	r io.Reader
	d *json.Decoder
	// read is how many bytes d has been given, and until how many it may be
	// given before it finishes the value it is on.
	read, until int64
}

func (r *manifestReader) Read(p []byte) (int, error) {
	left := r.until - r.read
	if left <= 0 {
		return 0, errManifestValueSize
	}
	if int64(len(p)) > left {
		p = p[:left]
	}
	n, err := r.r.Read(p)
	r.read += int64(n)
	return n, err
}

// begin allows the decoder one more value. Every read of it begins one, and
// the space before a value counts towards it.
func (r *manifestReader) begin() { r.until = r.d.InputOffset() + maxManifestValue }

func (r *manifestReader) token() (json.Token, error) {
	r.begin()
	t, err := r.d.Token()
	return t, cutShort(err)
}

func (r *manifestReader) value(v any) error {
	r.begin()
	return cutShort(r.d.Decode(v))
}

// more reports whether the object or list being read has another value. An
// error reading ahead shows in the next token or value.
func (r *manifestReader) more() bool {
	r.begin()
	return r.d.More()
}

// cutShort is a decoder's error for input that ends inside the manifest.
func cutShort(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("it ends before it is complete")
	}
	return err
}

func (r *manifestReader) manifest() (m manifest, err error) {
	open, err := r.token()
	if err != nil {
		return m, err
	}
	if open != json.Delim('{') {
		return m, errors.New("it is not a JSON object")
	}
	seen := map[string]bool{}
	for r.more() {
		t, err := r.token()
		if err != nil {
			return m, err
		}
		name, _ := t.(string)
		if seen[name] {
			return m, fmt.Errorf("it has the field %.64q twice", name)
		}
		seen[name] = true
		switch name {
		case "Version":
			err = r.value(&m.Version)
		case "Backend":
			err = r.value(&m.Backend)
		case "Schema":
			err = r.value(&m.Schema)
		case "Build":
			err = r.value(&m.Build)
		case "CreatedAt":
			err = r.value(&m.CreatedAt)
		case "DatabaseSHA256":
			err = r.value(&m.DatabaseSHA256)
		case "Archive":
			// Its segments are merged as they accumulate, so they stay few
			// however long the history is (compactSegments).
			err = r.value(&m.Archive)
		case "Artifacts":
			m.Artifacts, err = readList(r, checkEntry)
		case "SharedArtifacts":
			m.SharedArtifacts, err = readList(r, checkEntry)
		case "Omitted":
			m.Omitted, err = readList(r, checkRef)
		default:
			return m, fmt.Errorf("unknown field %.64q", name)
		}
		if err != nil {
			return m, fmt.Errorf("%s: %w", name, err)
		}
	}
	if _, err := r.token(); err != nil {
		return m, err
	}
	r.begin()
	if _, err := r.d.Token(); !errors.Is(err, io.EOF) {
		return m, errors.New("data follows it")
	}
	return m, nil
}

// readList reads one of a manifest's lists, checking each entry as it is
// read, so a list costs no more than its good entries before a bad one.
func readList[T any](r *manifestReader, check func(T) error) ([]T, error) {
	switch t, err := r.token(); {
	case err != nil:
		return nil, err
	case t == nil:
		return nil, nil // an empty list is written as null
	case t != json.Delim('['):
		return nil, errors.New("it is not a list")
	}
	var out []T
	for r.more() {
		var v T
		err := r.value(&v)
		if err == nil {
			err = check(v)
		}
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", len(out)+1, err)
		}
		out = append(out, v)
	}
	_, err := r.token()
	return out, err
}

func checkEntry(e entry) error {
	if err := checkRef(e.Ref); err != nil {
		return err
	}
	if !storage.ValidDigest(e.SHA256) {
		return fmt.Errorf("artifact %.80q has an invalid digest %.80q: %w", e.Ref.ID, e.SHA256, storage.ErrInvalid)
	}
	return nil
}

func checkRef(ref domain.ArtifactRef) error {
	if ref.ID == "" {
		return fmt.Errorf("it names no artifact: %w", storage.ErrInvalid)
	}
	// The largest number is one no content has: a store reads a byte past
	// the size to tell that the content ends there.
	if ref.Size < 0 || ref.Size == math.MaxInt64 {
		return fmt.Errorf("artifact %.80q claims an impossible size of %d bytes: %w", ref.ID, ref.Size, storage.ErrInvalid)
	}
	return nil
}
