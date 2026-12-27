package chatcompletions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
	"github.com/open-conduit/open-conduit/storage"
)

// keptArtifacts keeps what is published, by ID.
type keptArtifacts struct {
	storage.Artifacts
	mu   sync.Mutex
	kept map[string]string
}

type keptWriter struct {
	bytes.Buffer
	s     *keptArtifacts
	media string
}

func (s *keptArtifacts) Create(_ context.Context, media string) (storage.ArtifactWriter, error) {
	return &keptWriter{s: s, media: media}, nil
}
func (w *keptWriter) Close() error { return nil }
func (w *keptWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	ref := storage.ArtifactRef{ID: fmt.Sprintf("artifact-%d", len(w.s.kept)+1), MediaType: w.media}
	w.s.kept[ref.ID] = w.String()
	return ref, nil
}

// keeps gives the harness's executor an artifact store.
func (h *harness) keeps() *keptArtifacts {
	h.t.Helper()
	art := &keptArtifacts{kept: map[string]string{}}
	e, err := chatcompletions.New(chatcompletions.Options{Store: h.store, Artifacts: art,
		Dial: func(string, string) (chatcompletions.Toolbelt, error) { return h.belt, nil }})
	if err != nil {
		h.t.Fatal(err)
	}
	h.e = e
	return art
}

// conversation is the conversation a result published, which comes after the
// transcript.
func (s *keptArtifacts) conversation(t *testing.T, r extension.Result) string {
	t.Helper()
	d := resultData(t, r)
	if len(r.Artifacts) != 2 || r.Artifacts[0].MediaType != chatcompletions.TranscriptMediaType || r.Artifacts[1].MediaType != extension.ConversationMediaType ||
		d["transcript"] != r.Artifacts[0].ID || d["conversation"] != r.Artifacts[1].ID || r.OutputError != "" {
		t.Fatalf("artifacts %+v, data %v, output error %q", r.Artifacts, d, r.OutputError)
	}
	return s.kept[r.Artifacts[1].ID]
}

// reads are a conversation's lines (extension.ConversationMediaType) in short,
// each message and answer by its first line.
func reads(t *testing.T, conversation string) []string {
	t.Helper()
	first := func(s string) string { s, _, _ = strings.Cut(s, "\n"); return s }
	var out []string
	for _, raw := range strings.Split(strings.TrimSuffix(conversation, "\n"), "\n") {
		var l struct {
			Type, Subtype, Model, Result string
			Message                      struct {
				Content []struct {
					Type, Text, ID, Name, Content string
					Input                         json.RawMessage
					ToolUseID                     string `json:"tool_use_id"`
					IsError                       bool   `json:"is_error"`
				}
			}
		}
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			t.Fatalf("line %q: %v", raw, err)
		}
		switch l.Type {
		case "system":
			out = append(out, l.Subtype+" "+l.Model)
		case "result":
			out = append(out, strings.TrimSpace("ended "+l.Subtype+" "+l.Result))
		}
		for _, b := range l.Message.Content {
			switch b.Type {
			case "text":
				out = append(out, l.Type+": "+first(b.Text))
			case "tool_use":
				out = append(out, fmt.Sprintf("%s calls %s %s", b.ID, b.Name, b.Input))
			case "tool_result":
				out = append(out, fmt.Sprintf("%s gave %s", b.ToolUseID, first(b.Content)))
				if b.IsError {
					out[len(out)-1] += " (failed)"
				}
			}
		}
	}
	return out
}

func wantReads(t *testing.T, conversation string, want ...string) {
	t.Helper()
	if got := reads(t, conversation); !slices.Equal(got, want) {
		t.Errorf("the conversation reads\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// saying is a reply with text beside its calls.
func saying(s string, a answer) answer {
	b, _ := json.Marshal(s)
	a.body = strings.Replace(a.body, `"content":null`, `"content":`+string(b), 1)
	return a
}

// TestConversationIsWhatTheAttemptDid (#1517): beside its transcript, an
// attempt publishes what its agent was told, said and called, live and once it
// has ended, in the form the web view shows as activity. A call reads as the
// toolbelt's, by its operation. A wake shows its own turn and not the ones
// before it, though the transcript has them all.
func TestConversationIsWhatTheAttemptDid(t *testing.T) {
	gate := make(chan struct{})
	second := calls([3]string{"c1", "wait", `{"match":{"types":["drill.more"]},"description":"more"}`}, [3]string{"c2", "read_context", ``})
	second.gate = gate
	h := newHarness(t,
		saying("Looking.", calls([3]string{"c1", "notes_lookup", `{"id":"a","n":12345678901234567890}`}, [3]string{"c2", "nope", `{"x":1}`}, [3]string{"c3", "github_issue_comment", `{"body":`})),
		second,
		calls([3]string{"c1", "declare_outcome", `{"kind":"completed","summary":"done"}`}))
	art := h.keeps()
	r := h.request(map[string]any{"args": "Go."})
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	<-h.ep.seen // the second request waits on the gate, after the results were saved
	out, err := h.e.Live(context.Background(), r.Execution.ID, 0)
	if err != nil || len(out) != 2 || out[1].Name != "conversation" || out[1].MediaType != extension.ConversationMediaType || out[1].Size != int64(len(out[1].Content)) {
		t.Fatalf("live: %+v %v", out, err)
	}
	first := []string{
		"init fake-model",
		"user: Go.",
		"assistant: Looking.",
		`1/c1 calls mcp__open-conduit__call {"operation":"notes.lookup","input":{"id":"a","n":12345678901234567890}}`,
		`1/c2 calls nope {"x":1}`,
		`1/c3 calls mcp__open-conduit__call {"operation":"github.issue.comment","input":"{\"body\":"}`,
		`1/c1 gave {"note":"note a"}`,
		`1/c2 gave error: there is no tool called "nope" (failed)`,
		`1/c3 gave error: the arguments are not a JSON object (unexpected end of JSON input); call it again with valid JSON arguments (failed)`,
	}
	wantReads(t, string(out[1].Content), first...)
	close(gate)
	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ended := art.conversation(t, res)
	if !strings.HasPrefix(ended, string(out[1].Content)) {
		t.Errorf("a line shown live was not final:\n%s\nthen\n%s", out[1].Content, ended)
	}
	wantReads(t, ended, append(first,
		`5/c1 calls mcp__open-conduit__wait {"description":"more","match":{"types":["drill.more"]}}`,
		`5/c2 calls mcp__open-conduit__read_context {}`,
		`5/c1 gave {"id":"wait/1","work_id":"","execution_id":"","state":"","match":{"keys":null,"types":null},"after_sequence":"","revision":""}`,
		"5/c2 gave not run: your turn ended with wait before this call (failed)",
		"ended success")...)

	if handle, err = h.e.Resume(context.Background(), h.request(map[string]any{"args": "Go."}, event("more", "drill.more", `{}`)), domain.Payload{}); err != nil {
		t.Fatal(err)
	}
	if res, err = handle.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantReads(t, art.conversation(t, res),
		"init fake-model",
		"user: Go. events",
		`9/c1 calls mcp__open-conduit__declare_outcome {"kind":"completed","summary":"done"}`,
		`9/c1 gave {"declared":"ok"}`,
		"ended success")
	if whole := art.kept[res.Artifacts[0].ID]; !strings.Contains(whole, "Looking.") {
		t.Errorf("the transcript lost the turn before:\n%s", whole)
	}
}

// TestConversationOfATurnCarriedOn: an attempt that carries a turn on shows
// what it did itself. A call the last one left unanswered is shown with the
// answer this one gave it. The attempt that failed says how and why.
func TestConversationOfATurnCarriedOn(t *testing.T) {
	h := newHarness(t,
		saying("Looking.", calls([3]string{"c1", "notes_lookup", `{"id":"a"}`})),
		calls(completes))
	art := h.keeps()
	h.belt.block = make(chan struct{})
	h.belt.entered = make(chan struct{}, 1)
	r := h.request(map[string]any{"args": "Go."})
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-h.belt.entered
	if err := h.e.Interrupt(context.Background(), r.Execution.ID); err != nil {
		t.Fatal(err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const lookup = `1/c1 calls mcp__open-conduit__call {"operation":"notes.lookup","input":{"id":"a"}}`
	wantReads(t, art.conversation(t, res), "init fake-model", "user: Go.", "assistant: Looking.", lookup, "ended interrupted The turn was interrupted")

	h.belt.block = nil
	wantReads(t, art.conversation(t, h.run(h.request(map[string]any{"args": "Go."}, r.Inputs...))),
		"init fake-model",
		lookup,
		"1/c1 gave unknown: your last attempt ended while this call was in progress, so it may or may not have taken effect. Check (for example by reading what it would have changed) before making it again.",
		`3/d calls mcp__open-conduit__declare_outcome {"kind":"completed","summary":"done"}`,
		`3/d gave {"declared":"ok"}`,
		"ended success")
}
