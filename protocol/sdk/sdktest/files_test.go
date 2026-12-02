package sdktest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// An operation reads the file its call names from the host (artifact.read),
// only while it serves the call, and hands a file back by writing it as an
// artifact (#1047).
func TestOperationFilesByReference(t *testing.T) {
	var later func() error
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "uploader", Version: "1.0.0", Command: []string{"uploader"}, Provides: protocol.Provides{
		Operations: []protocol.OperationDecl{{Name: "uploader.send", Kind: protocol.OperationHandler, Summary: "Send a file."}, {Name: "uploader.fetch", Kind: protocol.OperationHandler, Summary: "Fetch a file."}}}}
	ext := &sdk.Extension{Manifest: m, Operations: []extension.Operation{
		{Name: "uploader.send", Handler: func(ctx context.Context, _ extension.Authority, in domain.Payload) (domain.Payload, error) {
			f, _, err := extension.NamedFile(in.Data)
			if err != nil {
				return domain.Payload{}, err
			}
			arts := sdk.NewArtifacts(sdk.HostFrom(ctx))
			r, err := arts.Open(ctx, f.Ref())
			if err != nil {
				return domain.Payload{}, err
			}
			content, err := io.ReadAll(r)
			if err != nil {
				return domain.Payload{}, err
			}
			later = func() error { _, err := arts.Open(context.Background(), f.Ref()); return err }
			out, _ := json.Marshal(map[string]int{"size": len(content)})
			return domain.Payload{Schema: "uploader.v1", Data: out}, nil
		}},
		{Name: "uploader.fetch", Handler: func(ctx context.Context, _ extension.Authority, _ domain.Payload) (domain.Payload, error) {
			ref, err := sdk.HostFrom(ctx).Artifact(ctx, "text/plain", []byte("a job's log"))
			if err != nil {
				return domain.Payload{}, err
			}
			out, _ := json.Marshal(map[string]any{"name": "job.log", "file": extension.FileOf(ref, "job.log"), "save_to": "job.log"})
			return domain.Payload{Schema: extension.FileSchema, Data: out}, nil
		}},
	}}
	h := sdktest.New(t, ext)
	ctx := context.Background()
	content := bytes.Repeat([]byte("x"), 2*protocol.MaxChunkBytes+7)
	file := h.File("run.tar.gz", "application/gzip", content)
	input, _ := json.Marshal(map[string]any{"file": file})
	out, err := h.Operation(ctx, "uploader.send", domain.Payload{Data: input})
	if err != nil || string(out.Output.Data) != `{"size":524295}` {
		t.Fatalf("send: %s %v", out.Output.Data, err)
	}
	if err := later(); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("the file read after its call: %v", err)
	}
	forged, _ := json.Marshal(map[string]any{"file": extension.File{ID: "forged", Size: 3}})
	if _, err := h.Operation(ctx, "uploader.send", domain.Payload{Data: forged}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("a file the caller didn't send: %v", err)
	}
	fetched, err := h.Operation(ctx, "uploader.fetch", domain.Payload{Data: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	handed, ok, err := extension.OutputFile(fetched.Output)
	if err != nil || !ok {
		t.Fatalf("handed back: %v %v", ok, err)
	}
	if got, ok := h.FileData(handed); !ok || string(got) != "a job's log" {
		t.Fatalf("the file handed back: %q %v", got, ok)
	}
}
