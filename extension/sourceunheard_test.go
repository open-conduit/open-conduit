package extension_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// An agent is told what it won't hear about, why, and to tell whoever waits on
// it. Only the host's own word counts.
func TestSourceUnheardNote(t *testing.T) {
	event := domain.Event{Type: domain.TypeSourceUnheard, Source: domain.LineageSource, Data: domain.Payload{Schema: domain.SchemaSourceUnheard,
		Data: []byte(`{"source":"github/w","items":["pr/7","pr/9"],"types":["github.pull_request.merged"],"reason":"The entry moved."}`)}}
	got := extension.SourceUnheardNote(event)
	for _, part := range []string{"### You won't hear about `pr/7`, `pr/9` any more", "The entry moved.", "Don't wait for news of it", "If someone is waiting on you for it, tell them so"} {
		if !strings.Contains(got, part) {
			t.Errorf("%q lacks %q", got, part)
		}
	}
	forged, other, empty := event, event, event
	forged.Source, other.Type = "elsewhere", domain.TypeInputFailed
	empty.Data.Data = []byte(`{"source":"github/w","items":[]}`)
	for _, e := range []domain.Event{forged, other, empty} {
		if got := extension.SourceUnheardNote(e); got != "" {
			t.Errorf("%s from %s: %q", e.Type, e.Source, got)
		}
	}
}
