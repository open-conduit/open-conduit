package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// fileNamespace holds the files each execution holds (extension.ToolbeltFiles):
// one it sent, or one an operation it called handed back. A record names
// its execution, so SweepToolbelt drops it once that execution has
// finished. Until then the record is a reference to the file's content
// that collection respects (fileRefNamespace), however long the execution
// waits; once it is dropped, the content, which no attempt references, is
// collected after ArtifactGrace like any other unattached content.
const fileNamespace = "core.toolbelt.files"

// fileRefNamespace indexes fileNamespace by artifact: one key per record,
// fileRefKey, so CollectArtifacts and its claim can ask whether any
// execution still holds an artifact's content (toolbeltHeldInTx).
const fileRefNamespace = fileNamespace + ".ref"

// fileRefKey is the fileRefNamespace key of execution's hold on artifact.
// Every hold on artifact shares the prefix fileRefPrefix(artifact).
func fileRefKey(artifact string, execution domain.ID) string {
	return fileRefPrefix(artifact) + identity(string(execution))
}

func fileRefPrefix(artifact string) string { return identity(artifact) + "/" }

// toolbeltHeldInTx reports whether some execution holds artifact's content
// as a toolbelt file, so collection leaves it.
func toolbeltHeldInTx(tx storage.Tx, artifact string) (bool, error) {
	rows, err := tx.List(fileRefNamespace, fileRefPrefix(artifact))
	return len(rows) > 0, err
}

// contentHeldInTx reports whether something other than an attempt's artifacts
// holds artifact's content: a toolbelt file or a Work's saved home.
func contentHeldInTx(tx storage.Tx, artifact string) (bool, error) {
	held, err := toolbeltHeldInTx(tx, artifact)
	if err != nil || held {
		return held, err
	}
	return homeHeldInTx(tx, artifact)
}

// DefaultMaxFileBytes bounds a file an execution sends when
// ToolbeltOptions.MaxFileBytes is zero: room for a load run's archive or a
// video, while a runaway write can't fill the host's disk. What the
// service an operation sends it to takes is that operation's own bound.
const DefaultMaxFileBytes = 1 << 30

// maxFileName bounds a file's name, which is only a label.
const maxFileName = 255

// The toolbelt.operation of a file's transfer in toolbelt.called and
// toolbelt.rejected records. Neither can be an extension's operation,
// which is always <registration>.<name>.
const (
	putFileRecord  = "put_file"
	openFileRecord = "open_file"
)

type toolbeltFile struct {
	Execution domain.ID
	File      extension.File
	At        time.Time
}

func fileKey(execution domain.ID, id string) string { return identity(string(execution), id) }

var _ extension.ToolbeltFiles = (*Toolbelt)(nil)

// PutFile stores content as a file the token's execution holds
// (extension.ToolbeltFiles). The token's authority is checked before the
// content is read and again, under the lease fence, when the file is
// recorded; content beyond MaxFileBytes is refused with
// extension.ErrFileTooLarge and nothing is kept.
func (t *Toolbelt) PutFile(ctx context.Context, token, name, mediaType string, content io.Reader) (out extension.File, err error) {
	record, err := t.load(ctx, token)
	if err != nil {
		return out, err
	}
	began := t.now()
	defer func() {
		t.options.CutOffs.answered(ctx, record.Authority.ExecutionID, putFileRecord, began, t.now(), err)
	}()
	if t.options.Observer != nil {
		defer func() { t.observeCall(ctx, record, putFileRecord, "", "", err) }()
	}
	defer func() { err = t.recoveringRefusal(ctx, record, err) }()
	if t.options.Artifacts == nil {
		return out, fmt.Errorf("%w: this host keeps no files", extension.ErrUnsupported)
	}
	name = fileName(name)
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	digest := TokenDigest(token)
	ref := record.Authority.Lease
	if err = storage.View(ctx, t.store, t.now(), func(tx storage.Tx) error {
		_, _, _, _, e := t.authorizedInTx(tx, digest)
		return e
	}); err != nil {
		return out, err
	}
	w, err := t.options.Artifacts.Create(ctx, mediaType)
	if err != nil {
		return out, err
	}
	n, err := io.Copy(w, io.LimitReader(content, t.options.MaxFileBytes+1))
	if err == nil && n > t.options.MaxFileBytes {
		err = fmt.Errorf("%w: a file goes up to %d MiB", extension.ErrFileTooLarge, t.options.MaxFileBytes>>20)
	}
	if err != nil {
		_ = w.Close()
		return out, err
	}
	stored, err := w.Commit(ctx)
	if err != nil {
		return out, err
	}
	execution := record.Authority.ExecutionID
	sent := extension.FileOf(stored, name)
	same, recorded := false, false
	err = t.store.Transact(ctx, storage.Guard{Now: t.now(), Lease: &ref}, func(tx storage.Tx) error {
		out, same, recorded = sent, false, false
		if _, _, _, _, e := t.authorizedInTx(tx, digest); e != nil {
			return e
		}
		// The same content sent again under the same name is the file
		// already held, so a call retried with its request ID, whose
		// client sends its file again, names the same file as the first.
		var id string
		switch e := getJSON(tx, fileNamespace+".content", contentKey(execution, sent), &id); {
		case e == nil:
			held, e := heldFileInTx(tx, execution, id)
			if e == nil {
				out, same = held, true
				return nil
			}
			if !errors.Is(e, storage.ErrNotFound) {
				return e
			}
		case !errors.Is(e, storage.ErrNotFound):
			return e
		}
		if e := putJSON(tx, fileNamespace+".content", contentKey(execution, sent), sent.ID); e != nil {
			return e
		}
		if e := t.holdFileInTx(tx, execution, sent); e != nil {
			return e
		}
		recorded = true
		return nil
	})
	// An error once the record was written may come from a commit that took
	// effect all the same (storage.ErrTransient alone says it didn't), so
	// the record may name the content: it stays, and if nothing names it,
	// collection takes it.
	unclear := err != nil && recorded && !errors.Is(err, storage.ErrTransient)
	if (err != nil || same) && !unclear {
		// Nothing names the content, so it goes now rather than at the
		// next collection.
		_ = t.options.Artifacts.Delete(context.WithoutCancel(ctx), stored)
	}
	if err != nil {
		return extension.File{}, err
	}
	return out, nil
}

// contentKey is the key of the file execution holds with f's content, type
// and name.
func contentKey(execution domain.ID, f extension.File) string {
	return identity(string(execution), f.SHA256, strconv.FormatInt(f.Size, 10), f.MediaType, f.Name)
}

// OpenFile streams a file the token's execution holds
// (extension.ToolbeltFiles). Any other ID is ErrUnauthorized, whether it
// names no content or another execution's.
func (t *Toolbelt) OpenFile(ctx context.Context, token, id string) (out extension.File, r io.ReadCloser, err error) {
	record, err := t.load(ctx, token)
	if err != nil {
		return out, nil, err
	}
	began := t.now()
	defer func() {
		t.options.CutOffs.answered(ctx, record.Authority.ExecutionID, openFileRecord, began, t.now(), err)
	}()
	if t.options.Observer != nil {
		defer func() { t.observeCall(ctx, record, openFileRecord, "", "", err) }()
	}
	defer func() { err = t.recoveringRefusal(ctx, record, err) }()
	if t.options.Artifacts == nil {
		return out, nil, fmt.Errorf("%w: this host keeps no files", extension.ErrUnsupported)
	}
	digest := TokenDigest(token)
	err = storage.View(ctx, t.store, t.now(), func(tx storage.Tx) error {
		if _, _, _, _, e := t.authorizedInTx(tx, digest); e != nil {
			return e
		}
		var e error
		out, e = heldFileInTx(tx, record.Authority.ExecutionID, id)
		return e
	})
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			err = unauthorized(RefusalNotGranted)
		}
		return extension.File{}, nil, err
	}
	r, err = t.options.Artifacts.Open(ctx, out.Ref())
	if err != nil {
		return extension.File{}, nil, err
	}
	return out, r, nil
}

// heldFileInTx is the file execution holds under id, or storage.ErrNotFound.
func heldFileInTx(tx storage.Tx, execution domain.ID, id string) (extension.File, error) {
	var held toolbeltFile
	if id == "" {
		return extension.File{}, storage.ErrNotFound
	}
	if err := getJSON(tx, fileNamespace, fileKey(execution, id), &held); err != nil {
		return extension.File{}, err
	}
	if held.Execution != execution {
		return extension.File{}, storage.ErrNotFound
	}
	return held.File, nil
}

// holdFileInTx records that execution holds f.
func (t *Toolbelt) holdFileInTx(tx storage.Tx, execution domain.ID, f extension.File) error {
	if err := putJSON(tx, fileNamespace, fileKey(execution, f.ID), toolbeltFile{Execution: execution, File: f, At: t.now()}); err != nil {
		return err
	}
	return tx.Put(fileRefNamespace, fileRefKey(f.ID, execution), []byte("{}"))
}

// fileName is name as a label: its last path element, without control
// characters, at most maxFileName bytes.
func fileName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, path.Base(strings.ReplaceAll(name, "\\", "/")))
	if name == "." || name == "/" {
		return ""
	}
	for len(name) > maxFileName {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

// inputFileInline is input with the file it names inlined as
// content_base64, for an operation whose input schema takes the file that
// way (inlinesFile): an extension written before files moved by reference.
// The content then crosses in one protocol message, so it is at most
// protocol.MaxOperationFileBytes.
func (t *Toolbelt) inputFileInline(ctx context.Context, data json.RawMessage, f extension.File) (json.RawMessage, error) {
	if f.Size > protocol.MaxOperationFileBytes {
		return nil, &extension.OperationError{Code: "file_too_large", Message: fmt.Sprintf("this operation takes a file of up to %d MiB inline; the file is %.1f MiB", protocol.MaxOperationFileBytes>>20, float64(f.Size)/(1<<20))}
	}
	r, err := t.options.Artifacts.Open(ctx, f.Ref())
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(io.LimitReader(r, protocol.MaxOperationFileBytes+1))
	if err = errors.Join(err, r.Close()); err != nil {
		return nil, err
	}
	in := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, extension.ErrInvalid
	}
	delete(in, extension.FileField)
	in["content_base64"], _ = json.Marshal(base64.StdEncoding.EncodeToString(content))
	if _, has := in["name"]; !has && f.Name != "" {
		in["name"], _ = json.Marshal(f.Name)
	}
	return json.Marshal(in)
}

// inlinesFile reports whether an operation's input schema takes a file
// inline: it declares content_base64 and no file.
func inlinesFile(schema json.RawMessage) bool {
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if len(bytes.TrimSpace(schema)) == 0 || json.Unmarshal(schema, &s) != nil {
		return false
	}
	_, byRef := s.Properties[extension.FileField]
	_, inline := s.Properties["content_base64"]
	return inline && !byRef
}
