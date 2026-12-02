package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/open-conduit/open-conduit/domain"
)

// Toolbelt files. A file moves between an execution and an operation by
// reference, never inline: the execution sends its content to the host
// (ToolbeltFiles.PutFile), which holds it as an artifact and answers a
// File, and the call names that File as its input's top-level `file`. The
// toolbelt accepts a call only when the execution sent that file itself,
// and the extension serving the call may read the file's content from the
// host (protocol artifact.read) while it serves that call and not after.
// The other way, an operation hands a file back as a FileSchema output
// naming content it wrote as an artifact, which the execution then reads
// from the host (ToolbeltFiles.OpenFile). So a file's size is bounded by
// what the host stores and what the service the operation talks to takes,
// not by what one protocol message carries.

// FileSchema is the schema of an operation's output that hands the caller
// a file: {name, content_type, size, file, save_to?}, with `file` the File
// the host holds. An output from an extension written before files moved by
// reference carries the content inline as `base64` instead of `file`.
const FileSchema = "open-conduit.toolbelt.file.v1"

// FileField is the top-level input field (and FileSchema output field) that
// names a File.
const FileField = "file"

// File is a file the host holds as an artifact for a toolbelt call: its
// artifact reference and the name it was sent or returned under. Size,
// MediaType and SHA256 are the artifact's, as the host stored it.
type File struct {
	ID        string `json:"id"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Name      string `json:"name,omitempty"`
}

// FileOf is the File of an artifact, under name.
func FileOf(ref domain.ArtifactRef, name string) File {
	return File{ID: ref.ID, Size: ref.Size, MediaType: ref.MediaType, SHA256: ref.SHA256, Name: name}
}

// Ref is f's artifact reference.
func (f File) Ref() domain.ArtifactRef {
	return domain.ArtifactRef{ID: f.ID, Size: f.Size, MediaType: f.MediaType, SHA256: f.SHA256}
}

// NamedFile reads the File the top-level FileField of a JSON object names:
// ok is false when data is not an object or has no such field, and an error
// says the field is not a File.
func NamedFile(data json.RawMessage) (f File, ok bool, err error) {
	var in map[string]json.RawMessage
	if len(bytes.TrimSpace(data)) == 0 || json.Unmarshal(data, &in) != nil {
		return File{}, false, nil
	}
	raw, has := in[FileField]
	if !has || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return File{}, false, nil
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.ID == "" || f.Size < 0 {
		return File{}, false, fmt.Errorf("%w: %s is not a file the host holds", ErrInvalid, FileField)
	}
	return f, true, nil
}

// WithFile is data, a JSON object, with its top-level FileField set to f.
func WithFile(data json.RawMessage, f File) (json.RawMessage, error) {
	in := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &in); err != nil {
			return nil, fmt.Errorf("%w: not an object", ErrInvalid)
		}
	}
	in[FileField], _ = json.Marshal(f)
	return json.Marshal(in)
}

// OutputFile reads the File a FileSchema output names; ok is false for any
// other output, and for one that carries its content inline.
func OutputFile(p domain.Payload) (File, bool, error) {
	if p.Schema != FileSchema {
		return File{}, false, nil
	}
	return NamedFile(p.Data)
}

type callFilesKey struct{}

// WithCallFiles records the files the toolbelt verified a call's caller
// sent, for the host serving the call's handler: it lets the extension
// read them (artifact.read) while it serves the call. Trusted toolbelt code
// sets it; nothing in an input grants a read.
func WithCallFiles(ctx context.Context, files []File) context.Context {
	return context.WithValue(ctx, callFilesKey{}, files)
}

// CallFiles is the files the call a handler is serving names, as the
// toolbelt verified them (WithCallFiles).
func CallFiles(ctx context.Context) []File {
	files, _ := ctx.Value(callFilesKey{}).([]File)
	return files
}

// ToolbeltFiles moves files between an execution and the host, under the
// execution's toolbelt token, as a Toolbelt's calls do.
//
// PutFile stores content as a file the execution holds and answers its
// File: a call by the same execution may name it. It is refused, storing
// nothing, when the token no longer has authority or content exceeds the
// host's bound (ErrFileTooLarge).
//
// OpenFile streams a file the execution holds: one it sent, or one an
// operation it called handed back. Any other ID, including another
// execution's file, is ErrUnauthorized. The reader verifies the content
// against its digest, so only a read to its end proves it.
type ToolbeltFiles interface {
	PutFile(ctx context.Context, token, name, mediaType string, content io.Reader) (File, error)
	OpenFile(ctx context.Context, token, id string) (File, io.ReadCloser, error)
}

// ErrFileTooLarge refuses a file over the host's bound.
var ErrFileTooLarge = fmt.Errorf("%w: file exceeds the host's bound", ErrInvalid)
