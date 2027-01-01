package chatcompletions_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const (
	png  = "\x89PNG\r\n\x1a\n0000IHDR"
	jpeg = "\xff\xd8\xff\xe0 a photo"
)

// file has the toolbelt hand content back from files.get, by reference.
func (b *fakeToolbelt) file(id, name, declared string, content []byte) {
	if b.files == nil {
		b.files, b.outputs = map[string][]byte{}, map[string]*client.Payload{}
		b.guide.Granted = append(b.guide.Granted, "files.get")
		b.guide.Operations = append(b.guide.Operations, client.OperationDoc{Name: "files.get", Summary: "Get a file.",
			Input: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"save_to":{"type":"string","description":"the path the os client saves the file to"}},"required":["id"]}`)})
	}
	b.files["held-"+id] = content
	data, _ := json.Marshal(map[string]any{"name": name, "content_type": declared, "save_to": "/tmp/" + name, "size": len(content),
		"file": client.ToolbeltFile{ID: "held-" + id, Size: int64(len(content))}})
	b.outputs[id] = &client.Payload{Schema: extension.FileSchema, Data: data}
}

func get(id string) [3]string {
	return [3]string{"get-" + id, "files_get", `{"id":"` + id + `","save_to":"/tmp/x"}`}
}

// images are the data URLs a request carries, each with the role of its message
// and that of the message before it.
func images(r request) (urls, roles []string) {
	for i, m := range r.Messages {
		parts, _ := m["content"].([]any)
		for _, p := range parts {
			if u, ok := p.(map[string]any)["image_url"].(map[string]any); ok {
				urls = append(urls, u["url"].(string))
				roles = append(roles, fmt.Sprintf("%v after %v", m["role"], r.Messages[i-1]["role"]))
			}
		}
	}
	return urls, roles
}

// result is what the request says the call id returned.
func result(t *testing.T, r request, id string) string {
	t.Helper()
	for _, m := range r.Messages {
		if m["tool_call_id"] == id {
			return m["content"].(string)
		}
	}
	t.Fatalf("no result for %s: %v", id, r.Messages)
	return ""
}

func dataURL(kind, content string) string {
	return "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString([]byte(content))
}

// TestImagesAreShownForTheTurn: an image an operation hands back is in every
// later request of the turn, after all the results of the reply that asked for
// it, and in none of the next turn's. Nothing of it is stored.
func TestImagesAreShownForTheTurn(t *testing.T) {
	h := newHarness(t,
		calls(get("shot"), get("photo"), [3]string{"n", "notes_lookup", `{"id":"a"}`}),
		calls([3]string{"n2", "notes_lookup", `{"id":"b"}`}),
		calls([3]string{"w", "wait", `{"match":{"types":["drill.more"]}}`}),
		calls(completes))
	h.belt.file("shot", "shot.png", "image/png", []byte(png))
	// Its content says what it is, whatever its name and sender do.
	h.belt.file("photo", "photo.png", "image/png", []byte(jpeg))
	h.run(h.request(nil))
	h.run(h.request(nil))
	got := h.ep.requests()
	want := []string{dataURL("image/png", png), dataURL("image/jpeg", jpeg)}
	for n, shown := range map[int]bool{0: false, 1: true, 2: true, 3: false} {
		urls, roles := images(got[n])
		if !shown && len(urls) > 0 {
			t.Errorf("request %d carries %d images", n, len(urls))
		} else if shown && (strings.Join(urls, " ") != strings.Join(want, " ") || roles[0] != "user after tool") {
			t.Errorf("request %d carries %v, %v", n, urls, roles)
		}
	}
	if said := result(t, got[3], "get-shot"); !strings.Contains(said, "call files_get again") || strings.Contains(said, "/tmp") {
		t.Errorf("a later turn reads %s", said)
	}
	// The next turn is told, before what the model said on seeing them, that it
	// was shown each: once, however many requests carried it.
	for _, name := range []string{"shot.png", "photo.png"} {
		if at := told(got[3], "named \""+name+"\". What you said of it while it was shown, you read from it"); len(at) != 1 || got[3].Messages[at[0]+1]["role"] != "assistant" || got[3].Messages[at[0]-1]["role"] != "tool" {
			t.Errorf("a later turn is told at %v that it was shown %s: %v", at, name, got[3].Messages)
		}
	}
	for k, v := range h.store.kv {
		if bytes.Contains(v, []byte(base64.StdEncoding.EncodeToString([]byte(png))[:12])) {
			t.Errorf("%s holds the image", k)
		}
	}
	// What the model is told of save_to is true with no disk.
	system := got[0].Messages[0]["content"].(string)
	var params string
	for _, tool := range got[0].Tools {
		if tool.Function.Name == "files_get" {
			params = string(tool.Function.Parameters)
		}
	}
	if !strings.Contains(system, "You have no disk") || !strings.Contains(params, "nothing is saved") || strings.Contains(params, "os client") || !strings.Contains(params, `"required":["id"]`) {
		t.Errorf("the model is told %s\n%s", system, params)
	}
}

// told are the places of the request's user messages that say text.
func told(r request, text string) (at []int) {
	for i, m := range r.Messages {
		if said, ok := m["content"].(string); ok && m["role"] == "user" && strings.Contains(said, text) {
			at = append(at, i)
		}
	}
	return at
}

// TestOnlyAnImageSeenIsSaidToBe (#1969): the model is told that it was shown an
// image only once a request that carried it was answered.
func TestOnlyAnImageSeenIsSaidToBe(t *testing.T) {
	const shown = "You were shown the image"
	limited := answer{status: 429, body: `{"error":{"message":"slow down"}}`}
	refused := answer{status: 404, body: `{"error":{"message":"No endpoints found that support image input"}}`}
	parks := calls([3]string{"w", "wait", `{"match":{"types":["drill.more"]}}`})
	for name, script := range map[string][]answer{
		"never opened":                  {calls(get("gone")), parks, calls(completes)},
		"the provider refused it":       {calls(get("shot")), refused, parks, calls(completes)},
		"the attempt ended before that": {calls(get("shot")), limited, calls(completes)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, script...)
			h.belt.file("shot", "shot.png", "image/png", []byte(png))
			h.belt.file("gone", "gone.png", "image/png", []byte(png))
			delete(h.belt.files, "held-gone")
			h.run(h.request(nil))
			h.run(h.request(nil))
			got := h.ep.requests()
			if len(got) != len(script) {
				t.Fatalf("%d requests, want %d", len(got), len(script))
			}
			if at := told(got[len(got)-1], shown); len(at) > 0 {
				t.Errorf("told that it was shown an image it never saw: %v", got[len(got)-1].Messages)
			}
		})
	}
	// Text held back beside an image is held back once, as it is without one.
	ends := calls(get("shot"), [3]string{"w", "wait", `{"match":{"types":["drill.more"]}}`})
	ends.body = strings.Replace(ends.body, `"content":null`, `"content":"It says Print failed."`, 1)
	h := newHarness(t, ends, ends)
	h.belt.file("shot", "shot.png", "image/png", []byte(png))
	if res := h.run(h.request(nil)); res.Outcome.Kind != domain.OutcomeHandoff || len(h.ep.requests()) != 2 {
		t.Errorf("%d requests, outcome %+v", len(h.ep.requests()), res.Outcome)
	}
}

// TestFilesAsText: text is in the call's result, the middle of a long one left
// out, and any other file is said to be unseen, with the reason.
func TestFilesAsText(t *testing.T) {
	long := "first line\n" + strings.Repeat("0123456789\n", 20_000) + "last line"
	for name, c := range map[string]struct {
		content  string
		declared string
		want     []string
		not      string
	}{
		"text":        {"one\ntwo <three>", "text/plain", []string{`"text":"one\ntwo <three>"`}, "unreadable"},
		"long text":   {long, "text/plain", []string{"first line", "last line", "bytes left out here", "its first 32 KiB and its last 32 KiB"}, "unreadable"},
		"pdf":         {"%PDF-1.7 abc", "application/pdf", []string{"unreadable", "it is application/pdf"}, "%PDF"},
		"heic":        {"\x00\x00\x00\x18ftypheic", "image/heic", []string{"unreadable", "it is image/heic"}, "ftyp"},
		"binary tail": {strings.Repeat("a", 600) + "\x00\x01", "text/plain", []string{"unreadable", "binary data"}, "aaa"},
		"large image": {png + strings.Repeat("a", 4<<20), "image/png", []string{"unreadable", "it is 4.0 MiB, and you can be shown an image of up to 3.5 MiB"}, "aaa"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, calls(get("f")), calls(completes))
			h.belt.file("f", "it", c.declared, []byte(c.content))
			h.run(h.request(nil))
			r := h.ep.requests()[1]
			said := result(t, r, "get-f")
			for _, w := range c.want {
				if !strings.Contains(said, w) {
					t.Errorf("no %q in %.600s", w, said)
				}
			}
			if urls, _ := images(r); strings.Contains(said, c.not) || strings.Contains(said, "/tmp") || len(said) > 80<<10 || len(urls) > 0 {
				t.Errorf("%d images, and it reads %d bytes: %.600s", len(urls), len(said), said)
			}
		})
	}
	// One the host can't give, and one handed back inline.
	h := newHarness(t, calls(get("gone"), get("inline")), calls(completes))
	h.belt.file("gone", "a.log", "text/plain", []byte("x"))
	delete(h.belt.files, "held-gone")
	h.belt.outputs["inline"] = &client.Payload{Schema: extension.FileSchema, Data: json.RawMessage(`{"name":"b.log","base64":"aW5saW5l"}`)}
	h.run(h.request(nil))
	r := h.ep.requests()[1]
	if gone, inline := result(t, r, "get-gone"), result(t, r, "get-inline"); !strings.Contains(gone, "could not be read from the host") || !strings.Contains(inline, `"text":"inline"`) {
		t.Errorf("%s\n%s", gone, inline)
	}
}

// TestRefusedImage: a request refused with an image in it is made again
// without, in the same attempt. If that is answered the model is told it can't
// see the image, and why; if not, the refusal wasn't the image's.
func TestRefusedImage(t *testing.T) {
	noImages := answer{status: 404, body: `{"error":{"message":"No endpoints found that support image input"}}`}
	serverError := answer{status: 500, body: noImages.body}
	parks := calls([3]string{"w", "wait", `{"match":{"types":["drill.more"]}}`})
	for name, refusals := range map[string][]answer{
		"no endpoint": {noImages},
		"bad request": {{status: 400, body: noImages.body}},
		"moderation":  {{status: 403, body: noImages.body}},
		// It may pass, so it is tried again with the image first.
		"server error": {serverError, serverError},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, slices.Concat([]answer{calls(get("shot"))}, refusals, []answer{parks, calls(completes)})...)
			h.belt.file("shot", "shot.png", "image/png", []byte(png))
			if res := h.run(h.request(nil)); res.Outcome.Kind != domain.OutcomeHandoff {
				t.Fatalf("outcome: %+v", res.Outcome)
			}
			h.run(h.request(nil))
			got, last := h.ep.requests(), len(refusals)
			before, _ := images(got[last])
			after, _ := images(got[last+1])
			if len(before) != 1 || len(after) != 0 {
				t.Fatalf("%d images, then %d", len(before), len(after))
			}
			for _, n := range []int{last + 1, last + 2} {
				if said := fmt.Sprint(got[n].Messages); !strings.Contains(said, `You can't see "shot.png"`) || !strings.Contains(said, "No endpoints found that support image input") {
					t.Errorf("request %d doesn't say the image was refused: %s", n, said)
				}
			}
		})
	}
	// A server error that passes isn't blamed on the image, which stays.
	h := newHarness(t, calls(get("shot")), serverError, parks)
	h.belt.file("shot", "shot.png", "image/png", []byte(png))
	h.run(h.request(nil))
	if urls, _ := images(h.ep.requests()[2]); len(urls) != 1 || strings.Contains(fmt.Sprint(h.ep.requests()[2].Messages), "You can't see") {
		t.Errorf("a passing server error cost the model the image")
	}
	h = newHarness(t, calls(get("shot")), noImages, noImages, calls(completes))
	h.belt.file("shot", "shot.png", "image/png", []byte(png))
	if d := resultData(t, h.run(h.request(nil))); d["reason"] != "not_found" {
		t.Fatalf("reason: %v", d["reason"])
	}
	h.run(h.request(nil))
	if said := fmt.Sprint(h.ep.requests()[3].Messages); strings.Contains(said, "You can't see") {
		t.Errorf("a refusal that had nothing to do with the image is blamed on it: %s", said)
	}
	// A limit isn't about the image, so it isn't asked about twice.
	h = newHarness(t, calls(get("shot")), answer{status: 429, body: `{"error":{"message":"slow down"}}`})
	h.belt.file("shot", "shot.png", "image/png", []byte(png))
	if d := resultData(t, h.run(h.request(nil))); d["reason"] != "rate_limit" || len(h.ep.requests()) != 2 {
		t.Fatalf("reason %v after %d requests", d["reason"], len(h.ep.requests()))
	}
}

// TestImagesInOneRequestAreBounded: the oldest go when a turn opens more than
// one request can carry.
func TestImagesInOneRequestAreBounded(t *testing.T) {
	script := []answer{}
	h := newHarness(t)
	for i := range 5 {
		id := fmt.Sprint(i)
		h.belt.file(id, id+".png", "image/png", append([]byte(png+id), make([]byte, 3<<20)...))
		script = append(script, calls(get(id)))
	}
	h.ep.script = append(script, calls(completes))
	h.run(h.request(nil))
	urls, _ := images(h.ep.requests()[5])
	if first := dataURL("image/png", png+"1")[:40]; len(urls) != 4 || !strings.HasPrefix(urls[0], first) {
		t.Fatalf("%d images", len(urls))
	}
}

func (b *fakeToolbelt) OpenToolbeltFile(_ context.Context, id string) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	content, ok := b.files[id]
	if !ok {
		return nil, &client.Error{Status: 403, Code: "unauthorized", Message: "not a file this execution holds"}
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}
