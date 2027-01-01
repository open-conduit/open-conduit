package chatcompletions

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// The files operations hand back (extension.FileSchema). The os client saves
// one where the agent says, to open. A model here has no disk, so it is shown
// what is in the file: text in the call's own result, and an image in a user
// message after the reply's results, because a tool message may hold only text
// (ChatCompletionRequestToolMessage in OpenAI's openapi.yaml).
//
// An image belongs to the attempt, not to the conversation. It goes with each
// request until the turn ends, and is never saved: later turns don't pay for
// it, and neither the store nor the transcript holds it. What is saved is the
// call's result, which says how to see it again, and wasShown's message, which
// says that the model did see it.

const (
	// maxFileText is the most of a text file the model is shown, half from
	// its start and half from its end. It stays in the conversation, as any
	// result does.
	maxFileText = 64 << 10
	// maxImage is the largest image shown: under 5 MB once it is base64, the
	// least that a provider behind these endpoints takes (Amazon Bedrock).
	maxImage = 3584 << 10
	// maxImages bounds the images one request carries, the latest first: under
	// the 20 MB Gemini takes in one request once they are base64.
	maxImages = 4 * maxImage
	// openTimeout bounds one file's transfer from the host.
	openTimeout = 2 * time.Minute
	// saveToField is the input field that says where the os client saves a
	// file, by the toolbelt's convention (extension.FileSchema).
	saveToField = "save_to"
)

// imageTypes are the images every large provider takes. One that doesn't
// refuses the request, which is then made without the image.
var imageTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// showable is what a file must be for the model to see it.
const showable = "you can be shown only UTF-8 text and PNG, JPEG, GIF or WebP images"

// filesNote tells the model what becomes of a file, when an operation it is
// offered can hand one back: the operation's own words may speak of saving it.
var filesNote = fmt.Sprintf("You have no disk. When an operation hands you a file, nothing is saved: you are shown what is in it. You see the text of a text file (the first and last %d KiB of a long one), and a PNG, JPEG, GIF or WebP image of up to %.1f MiB until the turn ends. For any other file you are told that you can't see it, and why.",
	maxFileText>>11, float64(maxImage)/(1<<20))

// saveToHere is what save_to means to a model with no disk. An operation may
// hand its file back only when it is given (github.checks.log).
const saveToHere = "You have no disk, so nothing is saved here and any path is ignored. Leave it out, unless the operation hands back the file only when it is given: then any name will do, and you are shown the file."

// withoutDisk is an operation's parameters with save_to described as it is for
// this executor, and whether it takes one.
func withoutDisk(params json.RawMessage) (json.RawMessage, bool) {
	var schema, properties, field map[string]json.RawMessage
	if json.Unmarshal(params, &schema) != nil || json.Unmarshal(schema["properties"], &properties) != nil || json.Unmarshal(properties[saveToField], &field) != nil || field == nil {
		return params, false
	}
	field["description"], _ = json.Marshal(saveToHere)
	properties[saveToField], _ = json.Marshal(field)
	schema["properties"], _ = json.Marshal(properties)
	out, err := json.Marshal(schema)
	if err != nil {
		return params, false
	}
	return out, true
}

// picture is an image the model is shown.
type picture struct {
	// index is the message that answered the call for it, which it follows.
	index int
	tool  string
	name  string
	size  int
	// url is the image as a data URL.
	url string
	// seen is that a request carrying it has been answered.
	seen bool
}

// show adds an image to those the next requests carry. The oldest go when
// they are too much for one request.
func (s *attemptState) show(p picture) {
	s.pictures = append(s.pictures, p)
	total := 0
	for i := len(s.pictures) - 1; i >= 0; i-- {
		if total += s.pictures[i].size; total > maxImages {
			s.pictures = slices.Clone(s.pictures[i+1:])
			return
		}
	}
}

// showFile is what the model reads of a file tool handed back, and the image to
// show it when the file is one. It is never told that the file was saved.
func showFile(ctx context.Context, tb Toolbelt, tool string, data json.RawMessage) (map[string]any, *picture) {
	var f struct {
		Name        string               `json:"name"`
		ContentType string               `json:"content_type"`
		Size        int64                `json:"size"`
		File        *client.ToolbeltFile `json:"file"`
		Base64      string               `json:"base64"`
	}
	unseen := func(why string) map[string]any {
		return map[string]any{"name": f.Name, "content_type": f.ContentType, "size": f.Size,
			"unreadable": "You can't see what is in this file, and it wasn't saved: " + why + ". Never guess what it holds. If the task turns on it, say that you can't see it and why."}
	}
	if json.Unmarshal(data, &f) != nil {
		return unseen("the operation's answer could not be read"), nil
	}
	var content io.Reader
	if f.File != nil {
		f.Size = f.File.Size
		ctx, cancel := context.WithTimeout(ctx, openTimeout)
		defer cancel()
		r, err := tb.OpenToolbeltFile(ctx, f.File.ID)
		if err != nil {
			return unseen("it could not be read from the host (" + toolError(err) + ")"), nil
		}
		defer r.Close()
		content = r
	} else {
		// From an extension written before files moved by reference.
		b, err := base64.StdEncoding.DecodeString(f.Base64)
		if err != nil {
			return unseen("the operation's answer could not be read"), nil
		}
		f.Size, content = int64(len(b)), bytes.NewReader(b)
	}
	const cutShort = "its transfer from the host was cut short; call the operation again"
	head := make([]byte, 512)
	n, err := io.ReadFull(content, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return unseen(cutShort), nil
	}
	// The type is taken from the content: a provider refuses an image that
	// isn't what its data URL says, and a name or a sender can be wrong.
	head = head[:n]
	kind := http.DetectContentType(head)
	content = io.MultiReader(bytes.NewReader(head), content)
	switch {
	case slices.Contains(imageTypes, kind):
		if f.Size > maxImage {
			return unseen(fmt.Sprintf("it is %.1f MiB, and you can be shown an image of up to %.1f MiB", float64(f.Size)/(1<<20), float64(maxImage)/(1<<20))), nil
		}
		b, err := io.ReadAll(io.LimitReader(content, maxImage+1))
		if err != nil || int64(len(b)) != f.Size {
			return unseen(cutShort), nil
		}
		return map[string]any{"name": f.Name, "content_type": kind, "size": f.Size,
				"note": "You are shown this image in a message after this one, until this turn ends. If there is no image there, call " + tool + " again to see it. Never guess what it shows."},
			&picture{tool: tool, name: f.Name, size: len(b), url: "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(b)}
	case strings.HasPrefix(kind, "text/") && !strings.Contains(kind, "utf-16"):
		text, left, err := readText(content)
		if err != nil {
			return unseen(cutShort), nil
		}
		if strings.ContainsRune(text, 0) {
			return unseen("it has binary data in it, and " + showable), nil
		}
		shown := map[string]any{"name": f.Name, "content_type": f.ContentType, "size": f.Size, "text": text}
		if left > 0 {
			shown["note"] = fmt.Sprintf("The file is too long to show whole: this is its first %d KiB and its last %d KiB.", maxFileText>>11, maxFileText>>11)
		}
		return shown, nil
	}
	if f.ContentType != "" && kind == "application/octet-stream" {
		kind = f.ContentType
	}
	return unseen("it is " + kind + ", and " + showable), nil
}

// readText is r's text, and how many bytes of it were left out of the middle
// to keep to maxFileText.
func readText(r io.Reader) (string, int64, error) {
	start, err := io.ReadAll(io.LimitReader(r, maxFileText/2))
	if err != nil {
		return "", 0, err
	}
	var end lastBytes
	if _, err := io.Copy(&end, r); err != nil {
		return "", 0, err
	}
	left := end.written - int64(len(end.kept))
	if left > 0 {
		start = append(start, fmt.Sprintf("\n\n[%d bytes left out here]\n\n", left)...)
	}
	return strings.ToValidUTF8(string(append(start, end.kept...)), "\uFFFD"), left, nil
}

// lastBytes keeps the last maxFileText/2 bytes written to it.
type lastBytes struct {
	kept    []byte
	written int64
}

func (w *lastBytes) Write(p []byte) (int, error) {
	w.written += int64(len(p))
	w.kept = append(w.kept, p...)
	if over := len(w.kept) - maxFileText/2; over > 0 {
		w.kept = append(w.kept[:0], w.kept[over:]...)
	}
	return len(p), nil
}

// imageMessage is a user message that shows images, as a request carries it.
type imageMessage struct {
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

// wire is a request's messages: the system message, then the conversation, with
// each image after the results of the reply that asked for it, since nothing
// may come between those.
func wire(system string, messages []Message, pictures []picture) []any {
	out := make([]any, 0, len(messages)+2)
	if system != "" {
		out = append(out, Message{Role: "system", Content: system})
	}
	for i, m := range messages {
		out = append(out, m)
		if i+1 < len(messages) && messages[i+1].Role == "tool" {
			continue
		}
		var parts []contentPart
		for ; len(pictures) > 0 && pictures[0].index <= i; pictures = pictures[1:] {
			p := pictures[0]
			// The name is whoever sent the file's to choose, so it is quoted.
			parts = append(parts, contentPart{Type: "text", Text: fmt.Sprintf("The image %s handed back, named %q. Nobody sent this as a message.", p.tool, truncate(p.name, 200))},
				contentPart{Type: "image_url", ImageURL: &imageURL{URL: p.url}})
		}
		if len(parts) > 0 {
			out = append(out, imageMessage{Role: "user", Content: parts})
		}
	}
	return out
}

// wasShownPrefix starts the message wasShown writes.
const wasShownPrefix = "You were shown the image "

// wasShown is the message that stays in the conversation where the model was
// first shown images, "" when it has seen them all before. Without it, a later
// turn finds only calls whose images aren't there, and a model that can't open
// one again takes its own reading of it for a guess (#1969). Words in the call's
// result don't prevent that, and couldn't be relied on: they are written before
// anyone knows whether the provider takes the image.
func (s *attemptState) wasShown() string {
	var said []string
	for i := range s.pictures {
		p := &s.pictures[i]
		if p.seen {
			continue
		}
		p.seen = true
		said = append(said, fmt.Sprintf(wasShownPrefix+"%s handed back here, named %q. What you said of it while it was shown, you read from it. An image is shown only until the turn ends: once it is gone, call %s again if you need to see it again. If that fails, what you read from it still stands. Nobody sent this as a message.",
			p.tool, truncate(p.name, 200), p.tool))
	}
	return strings.Join(said, "\n\n")
}

// maybeImages reports a refusal that the images in the request may have caused.
// Providers say that a model takes no images, or not this one, in too many ways
// to know them by: OpenRouter as an unknown endpoint (404), others as a bad
// request, a server error or, for moderation, a 403.
func (e *requestError) maybeImages() bool {
	switch e.Reason {
	case failRequest, failNotFound, failContext:
		return true
	case failAuth:
		return e.Status == http.StatusForbidden
	case failProvider:
		return e.Status != 0
	}
	return false
}

// imagesRefused tells the model that the provider took its request only without
// the images.
func imagesRefused(pictures []picture, why *requestError) string {
	var names []string
	for _, p := range pictures {
		names = append(names, fmt.Sprintf("%q", truncate(p.name, 200)))
	}
	return fmt.Sprintf("You can't see %s: your model's provider refused the request with it, and took the same request without. It said: %q. Calling for it again is unlikely to help, unless that says otherwise. Never guess what it shows. If the task turns on it, say that you can't see it and why.",
		strings.Join(names, ", "), truncate(modelprovider.Redact(why.Detail), 300))
}
