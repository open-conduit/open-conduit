package chatcompletions_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
	"github.com/open-conduit/open-conduit/storage"
)

var tooLong = answer{status: 400, body: `{"error":{"message":"This model's maximum context length is 8192 tokens"}}`}

// owner words an Event as the extension that owns it would, as owned.
func owner(_ context.Context, e domain.Event) (string, bool) { return owned(e), true }

func owned(e domain.Event) string { return "### In its owner's words: " + string(e.Data.Data) }

// #1177: the model takes a message in, and the next request is refused as too
// long. Core has used the message up, so the conversation started afresh is
// shown it, as is the one after that if the turn still hasn't ended; the
// next turn isn't. What a turn starts on and what it takes in are both told in
// the words of the extension that owns them (#1891).
func TestFreshConversationKeepsInjectedMessages(t *testing.T) {
	gate := make(chan struct{})
	h := newHarness(t,
		answer{body: calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}).body, gate: gate},
		calls([3]string{"c2", "notes_lookup", `{"id":"b"}`}),
		tooLong,
		tooLong,
		calls([3]string{"d", "declare_outcome", `{"kind":"handoff","summary":"halfway"}`}),
		calls(completes))
	first := h.request(nil)
	first.Render = owner
	handle, err := h.e.Run(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	late := event("late", "drill.more", `{"text":"use the blue one"}`)
	if err := h.e.Inject(context.Background(), first.Execution.ID, late); err != nil {
		t.Fatal(err)
	}
	close(gate)
	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resultData(t, res)["reason"] != "context_limit" || len(res.ConsumedInputs) != 1 || res.ConsumedInputs[0] != "late" {
		t.Fatalf("the refused attempt: %s, consumed %v", res.Outcome.Data.Data, res.ConsumedInputs)
	}
	if sent := h.ep.requests()[1].Messages; !strings.HasSuffix(fmt.Sprint(sent[1]["content"]), "## Already waiting\n\n"+owned(first.Inputs[0])) || !strings.HasSuffix(fmt.Sprint(sent[len(sent)-1]["content"]), "end the turn as before.\n\n"+owned(late)) {
		t.Fatalf("not told in its owner's words: %v", sent)
	}
	shown := func(request int) (messages, times int) {
		all := h.ep.requests()[request].Messages
		return len(all), strings.Count(fmt.Sprint(all), "use the blue one")
	}
	for i := range 2 {
		h.run(h.request(nil, first.Inputs...))
		if n, times := shown(3 + i); n != 2 || times != 1 {
			t.Fatalf("fresh conversation %d: %d messages, the injected one shown %d times: %v", i+1, n, times, h.ep.requests()[3+i].Messages)
		}
	}
	h.run(h.request(map[string]any{"handoff_tokens": 1}))
	if _, times := shown(5); times != 0 {
		t.Fatalf("the next turn was shown a message the last one dealt with: %v", h.ep.requests()[5].Messages)
	}
}

// downArtifacts fails its first down tries.
type downArtifacts struct {
	storage.Artifacts
	down int
	got  strings.Builder
}

type downWriter struct{ s *downArtifacts }

func (s *downArtifacts) Create(context.Context, string) (storage.ArtifactWriter, error) {
	if s.down--; s.down >= 0 {
		return nil, errors.New("503")
	}
	return downWriter{s}, nil
}
func (w downWriter) Write(p []byte) (int, error) { return w.s.got.Write(p) }
func (w downWriter) Close() error                { return nil }
func (w downWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	return storage.ArtifactRef{ID: "transcript"}, nil
}

// #1177: what an attempt publishes outlasts a fault that passes, and what can't
// be stored is said to be missing.
func TestTranscriptLostIsSaid(t *testing.T) {
	for down, want := range map[int]struct {
		lost string
		kept int
	}{
		2: {"", 2},
		3: {"the transcript could not be stored: the artifact store failed", 1},
		4: {"the transcript, the activity could not be stored: the artifact store failed", 0},
	} {
		h := newHarness(t, calls(completes))
		art := &downArtifacts{down: down}
		e, err := chatcompletions.New(chatcompletions.Options{Store: h.store, Artifacts: art, PublishRetry: storage.RetryPolicy{Attempts: 3},
			Dial: func(string, string) (chatcompletions.Toolbelt, error) { return h.belt, nil }})
		if err != nil {
			t.Fatal(err)
		}
		h.e = e
		res := h.run(h.request(nil))
		if res.Outcome.Kind != domain.OutcomeCompleted || res.OutputError != want.lost || len(res.Artifacts) != want.kept || strings.Count(art.got.String(), "hello") != want.kept {
			t.Errorf("down %d: %+v, output error %q, artifacts %v", down, res.Outcome, res.OutputError, res.Artifacts)
		}
	}
}

var _ extension.IntakeExecutor = (*chatcompletions.Executor)(nil)
