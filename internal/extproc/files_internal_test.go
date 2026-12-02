package extproc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// memArtifacts is storage.Artifacts in memory, checking content against
// its ref as a store does.
type memArtifacts struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemArtifacts() *memArtifacts { return &memArtifacts{data: map[string][]byte{}} }

type memWriter struct {
	a         *memArtifacts
	mediaType string
	buf       bytes.Buffer
}

func (w *memWriter) Write(b []byte) (int, error) { return w.buf.Write(b) }
func (w *memWriter) Close() error                { return nil }
func (w *memWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	w.a.mu.Lock()
	defer w.a.mu.Unlock()
	sum := sha256.Sum256(w.buf.Bytes())
	ref := storage.ArtifactRef{ID: fmt.Sprintf("artifact/%d", len(w.a.data)), Size: int64(w.buf.Len()), MediaType: w.mediaType, SHA256: hex.EncodeToString(sum[:])}
	w.a.data[ref.ID+"\x00"+ref.MediaType+"\x00"+ref.SHA256] = bytes.Clone(w.buf.Bytes())
	return ref, nil
}

func (a *memArtifacts) Create(_ context.Context, mediaType string) (storage.ArtifactWriter, error) {
	return &memWriter{a: a, mediaType: mediaType}, nil
}

func (a *memArtifacts) Open(_ context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, b := range a.data {
		if id, _, _ := bytes.Cut([]byte(key), []byte("\x00")); string(id) == ref.ID {
			if int64(len(b)) != ref.Size || key != ref.ID+"\x00"+ref.MediaType+"\x00"+ref.SHA256 && ref.SHA256 != "" {
				return nil, storage.ErrInvalid
			}
			return io.NopCloser(bytes.NewReader(b)), nil
		}
	}
	return nil, storage.ErrNotFound
}

func (a *memArtifacts) Delete(context.Context, storage.ArtifactRef) error { return nil }

func filesManifest() protocol.Manifest {
	return protocol.Manifest{Protocol: []int{1}, Name: "uploader", Version: "1", Command: []string{"./uploader"},
		Provides: protocol.Provides{Operations: []protocol.OperationDecl{{Name: "uploader.send", Kind: protocol.OperationHandler, Summary: "Send a file."}}}}
}

// filesHost is an extension's view of s over a pipe: its SDK artifacts.
func filesHost(t *testing.T, s *Service) *sdk.Artifacts {
	t.Helper()
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	ext := jsonrpc.NewConn(er, ew, func(context.Context, string, json.RawMessage) (any, error) {
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, "none")
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	return sdk.NewArtifacts(sdk.NewHost(ext))
}

func put(t *testing.T, store storage.Artifacts, content []byte) domain.ArtifactRef {
	t.Helper()
	w, err := store.Create(context.Background(), "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(content); err != nil {
		t.Fatal(err)
	}
	ref, err := w.Commit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// An extension reads a file only while it serves a call that names it, in
// chunks, through to the store's digest check; any other content, or the
// same file once the call has ended, is refused (#1047).
func TestArtifactReadOnlyWhileServingTheCall(t *testing.T) {
	store := newMemArtifacts()
	s, err := NewService(filesManifest(), Deps{Now: time.Now, Artifacts: store})
	if err != nil {
		t.Fatal(err)
	}
	ext := filesHost(t, s)
	ctx := context.Background()
	content := bytes.Repeat([]byte("0123456789"), protocol.MaxChunkBytes/4)
	named := put(t, store, content)
	other := put(t, store, []byte("someone else's"))

	read := func(ref domain.ArtifactRef) ([]byte, error) {
		r, err := ext.Open(ctx, ref)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(r)
	}
	refused := func(why string, ref domain.ArtifactRef) {
		t.Helper()
		if _, err := read(ref); !errors.Is(err, extension.ErrUnauthorized) {
			t.Fatalf("%s: %v", why, err)
		}
	}
	refused("before the call", named)

	end := s.grantReads(extension.CallFiles(extension.WithCallFiles(ctx, []extension.File{extension.FileOf(named, "run.tar.gz")})))
	if got, err := read(named); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the named file: %d of %d bytes, %v", len(got), len(content), err)
	}
	// Read again from its start, as a retry would.
	if got, err := read(named); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the named file again: %d bytes, %v", len(got), err)
	}
	refused("content the call doesn't name", other)
	forged := named
	forged.Size--
	if _, err := read(forged); err == nil {
		t.Fatal("a ref that doesn't match the named file was read")
	}
	end()
	refused("after the call", named)
	if n := s.Refused(); n == 0 {
		t.Fatal("refusals weren't counted")
	}
}

// An operation hands back only content its extension wrote: a file it
// committed comes back as the host stored it, and any other is refused.
func TestHandedFileIsOneTheExtensionWrote(t *testing.T) {
	store := newMemArtifacts()
	s, err := NewService(filesManifest(), Deps{Now: time.Now, Artifacts: store})
	if err != nil {
		t.Fatal(err)
	}
	ext := filesHost(t, s)
	ctx := context.Background()
	w, err := ext.Create(ctx, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("a log")); err != nil {
		t.Fatal(err)
	}
	wrote, err := w.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	output := func(f extension.File) domain.Payload {
		data, _ := json.Marshal(map[string]any{"name": f.Name, "file": f, "save_to": "job.log"})
		return domain.Payload{Schema: extension.FileSchema, Data: data}
	}
	claimed := extension.FileOf(wrote, "job.log")
	claimed.Size = 1 << 20
	out, err := s.handedFile(output(claimed))
	if err != nil {
		t.Fatal(err)
	}
	if f, ok, err := extension.OutputFile(out); err != nil || !ok || f.Ref() != wrote || f.Name != "job.log" {
		t.Fatalf("handed back: %+v %v %v", f, ok, err)
	}
	// Each file is handed back once, and content the extension never wrote
	// not at all.
	if _, err := s.handedFile(output(claimed)); err == nil {
		t.Fatal("a file handed back twice")
	}
	if _, err := s.handedFile(output(extension.FileOf(put(t, store, []byte("not its own")), "x"))); err == nil {
		t.Fatal("content the extension didn't write was handed back")
	}
	plain := domain.Payload{Schema: "uploader.v1", Data: json.RawMessage(`{"file":"not a file result"}`)}
	if out, err := s.handedFile(plain); err != nil || string(out.Data) != string(plain.Data) {
		t.Fatalf("another output: %s %v", out.Data, err)
	}
}
