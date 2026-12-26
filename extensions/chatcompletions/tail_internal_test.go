package chatcompletions

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// TestTailIsCutBetweenCharacters (#1180): a live or stored conversation's
// tail never starts partway through a character, and its Size is the whole's.
func TestTailIsCutBetweenCharacters(t *testing.T) {
	for tail, want := range map[int64]string{0: "aé€z", 3: "z", 4: "€z", 7: "aé€z"} {
		if out := tailed("transcript", TranscriptMediaType, []byte("aé€z"), tail); string(out.Content) != want || out.Size != 7 {
			t.Errorf("tail %d: %q of %d, want %q", tail, out.Content, out.Size, want)
		}
	}
}

// An agent is told in words that an event for its Work never reached it.
func TestRenderInputFailed(t *testing.T) {
	got := RenderEvents([]domain.Event{{Type: domain.TypeInputFailed, Source: domain.LineageSource, Data: domain.Payload{Schema: domain.SchemaInputFailed, Data: []byte(`{"type":"core.work.child.ended","sequence":12,"reason":"handler_failed"}`)}}})
	if !strings.Contains(got, "An event didn't reach you: `core.work.child.ended`") || strings.Contains(got, "{") {
		t.Errorf("rendered as %q", got)
	}
}
