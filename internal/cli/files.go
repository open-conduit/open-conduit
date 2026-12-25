package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// Generic toolbelt file conventions. Extension operations run in the daemon,
// not in the agent's directory, so the `os` client moves file content for
// them, by reference rather than inline (extension.ToolbeltFiles): an input
// object's `file_path` is sent to the host as a file and replaced by the
// `file` the host answers (with `name`), and an output with FileSchema is
// read from the host and written to its `save_to` path here instead of
// being shown to the agent. A file's size is bounded by the host and by
// the service the operation sends it to, not by one protocol message.

// FileSchema is the toolbelt file result schema.
const FileSchema = extension.FileSchema

// fileTimeout bounds one file's transfer to or from the host, apart from
// the call that names it.
const fileTimeout = 10 * time.Minute

// putFunc sends the file at path to the host under name.
type putFunc func(path, name string) (client.ToolbeltFile, error)

// openFunc reads a file the execution holds from the host.
type openFunc func(id string) (io.ReadCloser, error)

// putFile sends a file to the host through c.
func (t *toolbelt) putFile(path, name string) (out client.ToolbeltFile, err error) {
	err = t.withRecovery(context.Background(), func(c *client.Client) error {
		ctx, cancel := context.WithTimeout(context.Background(), fileTimeout)
		defer cancel()
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("file_path %s is not readable", path)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return fmt.Errorf("file_path %s is not readable", path)
		}
		out, err = c.PutToolbeltFile(ctx, name, mediaType(path, f), f, info.Size())
		return err
	})
	return out, err
}

// openFile reads a file the execution holds from the host through c. The
// returned reader's transfer ends with fileTimeout.
func (t *toolbelt) openFile(id string) (io.ReadCloser, error) {
	var r io.ReadCloser
	err := t.withRecovery(context.Background(), func(c *client.Client) error {
		ctx, cancel := context.WithTimeout(context.Background(), fileTimeout)
		body, err := c.OpenToolbeltFile(ctx, id)
		if err != nil {
			cancel()
			return err
		}
		r = cancelOnClose{body, cancel}
		return nil
	})
	return r, err
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	defer c.cancel()
	return c.ReadCloser.Close()
}

// mediaType is a file's media type by its extension, else by its first
// bytes; f is read from its start and left there.
func mediaType(path string, f *os.File) string {
	if t := mime.TypeByExtension(filepath.Ext(path)); t != "" {
		return t
	}
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	_, _ = f.Seek(0, io.SeekStart)
	return http.DetectContentType(head[:n])
}

// fileInput sends the file an operation's input names as file_path to the
// host (put) and names it as the input's `file` in its place. Anything else
// passes through unchanged.
func fileInput(data json.RawMessage, put putFunc) (json.RawMessage, error) {
	var in map[string]json.RawMessage
	if len(bytes.TrimSpace(data)) == 0 || json.Unmarshal(data, &in) != nil {
		return data, nil
	}
	raw, ok := in["file_path"]
	if !ok {
		return data, nil
	}
	var path string
	if json.Unmarshal(raw, &path) != nil || path == "" {
		return nil, errors.New("file_path must be a path")
	}
	for _, field := range []string{"content_base64", extension.FileField} {
		if _, has := in[field]; has {
			return nil, fmt.Errorf("give file_path or %s, not both", field)
		}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file_path %s is not a readable file", path)
	}
	var name string
	if raw, has := in["name"]; !has || json.Unmarshal(raw, &name) != nil || name == "" {
		name = filepath.Base(path)
		in["name"], _ = json.Marshal(name)
	}
	f, err := put(path, name)
	if err != nil {
		return nil, err
	}
	delete(in, "file_path")
	in[extension.FileField], _ = json.Marshal(f)
	return json.Marshal(in)
}

// fileOutput writes a FileSchema result to its save_to path, reading a file
// the host holds (open) or, from an extension written before files moved
// by reference, the content the result carries inline, and returns what to
// show instead of the content.
func fileOutput(out *client.Payload, open openFunc) (any, error) {
	if out == nil || out.Schema != FileSchema {
		return out, nil
	}
	var f struct {
		Name        string               `json:"name"`
		ContentType string               `json:"content_type"`
		Size        int64                `json:"size"`
		File        *client.ToolbeltFile `json:"file"`
		Base64      string               `json:"base64"`
		SaveTo      string               `json:"save_to"`
	}
	if err := json.Unmarshal(out.Data, &f); err != nil {
		return nil, errors.New("malformed file result")
	}
	if f.File != nil {
		f.Size = f.File.Size
	}
	shown := map[string]any{"name": f.Name, "content_type": f.ContentType, "size": f.Size}
	if f.SaveTo == "" {
		shown["note"] = "pass save_to to save the file"
		return shown, nil
	}
	var content io.Reader
	if f.File != nil {
		r, err := open(f.File.ID)
		if err != nil {
			return nil, fmt.Errorf("cannot read the file from the host: %w", err)
		}
		defer r.Close()
		content = r
	} else {
		b, err := base64.StdEncoding.DecodeString(f.Base64)
		if err != nil {
			return nil, errors.New("malformed file content")
		}
		content = bytes.NewReader(b)
	}
	if dir := filepath.Dir(f.SaveTo); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("cannot create %s", dir)
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.SaveTo), ".os-download-*")
	if err != nil {
		return nil, fmt.Errorf("cannot write %s", f.SaveTo)
	}
	n, err := io.Copy(tmp, content)
	if err != nil && f.File != nil {
		os.Remove(tmp.Name())
		tmp.Close()
		return nil, fmt.Errorf("the file's transfer from the host failed: %w", err)
	}
	if err == nil && f.File != nil && n != f.File.Size {
		err = fmt.Errorf("the host sent %d of the file's %d bytes", n, f.File.Size)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), f.SaveTo)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return nil, fmt.Errorf("cannot write %s: %w", f.SaveTo, err)
	}
	shown["saved"] = f.SaveTo
	return shown, nil
}
