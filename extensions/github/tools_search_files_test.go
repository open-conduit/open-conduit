package github

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"testing"
)

// An archive with more text than is kept is read to its end all the same,
// and one that is larger than a search reads, as sent or unpacked, fails
// rather than pass for the whole repository.
func TestReadArchiveIsBounded(t *testing.T) {
	noise := make([]byte, 20<<10)
	_, _ = rand.Read(noise)
	var sent bytes.Buffer
	zip := gzip.NewWriter(&sent)
	files := tar.NewWriter(zip)
	for _, f := range []struct{ name, text string }{{"r/a.txt", hex.EncodeToString(noise)}, {"r/zeros.txt", string(bytes.Repeat([]byte("0"), 1<<20))}, {"r/b.txt", "last"}} {
		_ = files.WriteHeader(&tar.Header{Name: f.name, Size: int64(len(f.text)), Mode: 0o644, Typeflag: tar.TypeReg})
		_, _ = files.Write([]byte(f.text))
	}
	_ = files.Close()
	_ = zip.Close()

	const roomy = 16 << 20
	for _, tc := range []struct {
		name    string
		limit   archiveLimits
		partial bool
		err     error
	}{
		{"within every bound", archiveLimits{roomy, roomy, roomy}, false, nil},
		{"more text than is kept", archiveLimits{roomy, roomy, 10 << 10}, true, nil},
		{"larger as sent", archiveLimits{10 << 10, roomy, roomy}, false, errArchiveTooLarge},
		{"larger unpacked", archiveLimits{roomy, 1 << 20, roomy}, false, errArchiveTooLarge},
	} {
		var visited []string
		out, _, err := readArchive(bytes.NewReader(sent.Bytes()), tc.limit, func(path string, _ []byte) { visited = append(visited, path) })
		if !errors.Is(err, tc.err) || out.partial != tc.partial {
			t.Fatalf("%s: partial %v, %v", tc.name, out.partial, err)
		}
		if err != nil {
			continue
		}
		if !slices.Equal(visited, []string{"a.txt", "zeros.txt", "b.txt"}) || out.partial != (len(out.files) == 0) {
			t.Fatalf("%s: read %q, kept %d", tc.name, visited, len(out.files))
		}
	}
}
