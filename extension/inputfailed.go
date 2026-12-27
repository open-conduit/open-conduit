package extension

import (
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
)

// InputFailedNote tells an agent, in Markdown, that an Event for its Work was
// given up on, from the domain.TypeInputFailed Event that says so. It is empty
// for any other.
func InputFailedNote(e domain.Event) string {
	f, ok := domain.InputFailedOf(e)
	if !ok || f.Type == "" {
		return ""
	}
	note := fmt.Sprintf("### An event didn't reach you: `%s`\n\nEvent %d was for this Work, but the route that decides who gets it failed (`%s`), so it was given up on. What it said isn't known here. Don't wait for it: it won't come unless an operator sends it again.", f.Type, f.Sequence, f.Reason)
	switch f.Type {
	case domain.TypeChildEnded:
		note += " Work you handed to another agent has ended, and this was its answer."
	case domain.TypeChildReported:
		note += " It was an answer from Work you handed to another agent."
	case domain.TypeChildFailed:
		note += " Work you handed to another agent has failed, and this said why."
	}
	return note
}
