package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/protocol"
)

// fakeHost holds the files a test's client sends, as the host would.
type fakeHost struct {
	files map[string][]byte
	names map[string]string
}

func newFakeHost() *fakeHost {
	return &fakeHost{files: map[string][]byte{}, names: map[string]string{}}
}

func (h *fakeHost) put(path, name string) (client.ToolbeltFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return client.ToolbeltFile{}, err
	}
	id := "file-" + name
	h.files[id], h.names[id] = b, name
	return client.ToolbeltFile{ID: id, Size: int64(len(b)), Name: name}, nil
}

func (h *fakeHost) open(id string) (io.ReadCloser, error) {
	b, ok := h.files[id]
	if !ok {
		return nil, errors.New("not held")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func TestCallInputWrapsTheOperationInput(t *testing.T) {
	host := newFakeHost()
	got, err := callInput(json.RawMessage(`{"body":"hi","number":3}`), host.put)
	if err != nil || string(got) != `{"data":{"body":"hi","number":3}}` {
		t.Fatalf("wrap: %s %v", got, err)
	}
	got, err = callInput(json.RawMessage(`{"schema":"s.v1","data":{"x":1}}`), host.put)
	if err != nil || string(got) != `{"data":{"x":1},"schema":"s.v1"}` {
		t.Fatalf("explicit payload: %s %v", got, err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(path, []byte("png!"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = callInput(json.RawMessage(`{"file_path":"`+path+`"}`), host.put)
	var p struct {
		Data struct {
			Name          string              `json:"name"`
			File          client.ToolbeltFile `json:"file"`
			FilePath      string              `json:"file_path"`
			ContentBase64 string              `json:"content_base64"`
		} `json:"data"`
	}
	if err != nil || json.Unmarshal(got, &p) != nil || p.Data.Name != "shot.png" || p.Data.File.ID == "" || p.Data.FilePath != "" || p.Data.ContentBase64 != "" {
		t.Fatalf("file input: %s %v", got, err)
	}
	if string(host.files[p.Data.File.ID]) != "png!" || p.Data.File.Size != 4 {
		t.Fatalf("the file wasn't sent to the host: %+v", p.Data.File)
	}
	for _, both := range []string{`"content_base64":"x"`, `"file":{"id":"x"}`} {
		if _, err = callInput(json.RawMessage(`{"file_path":"`+path+`",`+both+`}`), host.put); err == nil {
			t.Fatalf("both file_path and %s accepted", both)
		}
	}
	if _, err = callInput(json.RawMessage(`{"file_path":"`+filepath.Join(dir, "missing")+`"}`), host.put); err == nil {
		t.Fatal("missing file accepted")
	}
}

// A file far over what one protocol message carries inline goes by
// reference: the call's input names it and stays small (#1047).
func TestFileInputGoesByReference(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "load-run.tar.gz")
	if err := os.WriteFile(big, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, 2*protocol.MaxOperationFileBytes); err != nil {
		t.Fatal(err)
	}
	var sent int64
	got, err := callInput(json.RawMessage(`{"file_path":"`+big+`"}`), func(path, name string) (client.ToolbeltFile, error) {
		info, err := os.Stat(path)
		if err != nil {
			return client.ToolbeltFile{}, err
		}
		sent = info.Size()
		return client.ToolbeltFile{ID: "file-1", Size: sent, Name: name}, nil
	})
	if err != nil || sent != 2*protocol.MaxOperationFileBytes {
		t.Fatalf("a file over the inline bound: %v (sent %d)", err, sent)
	}
	call, _ := json.Marshal(client.ToolCall{Operation: "github.attachment.upload", Input: got})
	if len(call) > 1<<10 {
		t.Fatalf("a call naming a file is %d bytes", len(call))
	}
	refused := errors.New("file_too_large")
	if _, err = callInput(json.RawMessage(`{"file_path":"`+big+`"}`), func(string, string) (client.ToolbeltFile, error) { return client.ToolbeltFile{}, refused }); !errors.Is(err, refused) {
		t.Fatalf("the host's refusal: %v", err)
	}
}

func TestFileOutputSavesDownloads(t *testing.T) {
	host := newFakeHost()
	dir := t.TempDir()
	target := filepath.Join(dir, ".local", "img.png")
	host.files["held"] = []byte("png!")
	data, _ := json.Marshal(map[string]any{"name": "img.png", "content_type": "image/png", "size": 4, "file": client.ToolbeltFile{ID: "held", Size: 4}, "save_to": target})
	shown, err := fileOutput(&client.Payload{Schema: FileSchema, Data: data}, host.open)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "png!" || shown.(map[string]any)["saved"] != target {
		t.Fatalf("saved: %q %v %v", b, err, shown)
	}
	// A transfer short of the file's size leaves nothing at save_to.
	short := filepath.Join(dir, "short.png")
	data, _ = json.Marshal(map[string]any{"name": "img.png", "file": client.ToolbeltFile{ID: "held", Size: 5}, "save_to": short})
	if _, err := fileOutput(&client.Payload{Schema: FileSchema, Data: data}, host.open); err == nil {
		t.Fatal("a short transfer saved")
	}
	if _, err := os.Stat(short); !os.IsNotExist(err) {
		t.Fatalf("a short transfer left %s: %v", short, err)
	}
	// An extension written before files moved by reference sends the
	// content inline.
	inline := filepath.Join(dir, "inline.png")
	data, _ = json.Marshal(map[string]any{"name": "img.png", "content_type": "image/png", "size": 4, "base64": base64.StdEncoding.EncodeToString([]byte("png!")), "save_to": inline})
	if _, err := fileOutput(&client.Payload{Schema: FileSchema, Data: data}, host.open); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(inline); err != nil || string(b) != "png!" {
		t.Fatalf("inline: %q %v", b, err)
	}
	data, _ = json.Marshal(map[string]any{"name": "img.png", "base64": "cG5nIQ=="})
	shown, err = fileOutput(&client.Payload{Schema: FileSchema, Data: data}, host.open)
	if err != nil || shown.(map[string]any)["note"] == nil {
		t.Fatalf("no save_to: %v %v", shown, err)
	}
	other := &client.Payload{Schema: "x", Data: json.RawMessage(`{}`)}
	if shown, _ := fileOutput(other, host.open); shown != other {
		t.Fatal("other output changed")
	}
}
