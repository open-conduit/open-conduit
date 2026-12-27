package extension_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// An agent is told which Event failed and why, in words, and for news of a child
// what that means. Only the host's own word counts.
func TestInputFailedNote(t *testing.T) {
	event := func(typ string) domain.Event {
		return domain.Event{Type: domain.TypeInputFailed, Source: domain.LineageSource, Data: domain.Payload{Schema: domain.SchemaInputFailed, Data: []byte(`{"type":"` + typ + `","sequence":12,"reason":"handler_failed"}`)}}
	}
	for typ, want := range map[string]string{
		domain.TypeChildEnded:    "Work you handed to another agent has ended",
		domain.TypeChildReported: "an answer from Work you handed to another agent",
		domain.TypeChildFailed:   "Work you handed to another agent has failed",
		"github.comment.human":   "Don't wait for it",
	} {
		got := extension.InputFailedNote(event(typ))
		for _, part := range []string{"### An event didn't reach you: `" + typ + "`", "Event 12", "`handler_failed`", want} {
			if !strings.Contains(got, part) {
				t.Errorf("%s: %q lacks %q", typ, got, part)
			}
		}
	}
	forged, other := event("a"), event("a")
	forged.Source, other.Type = "elsewhere", domain.TypeChildEnded
	for _, e := range []domain.Event{forged, other, event("")} {
		if got := extension.InputFailedNote(e); got != "" {
			t.Errorf("%s from %s: %q", e.Type, e.Source, got)
		}
	}
}
