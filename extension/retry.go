package extension

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
)

// TypeManualRetry is the Event of a person running a stopped Work again, from
// any operator surface, with a ManualRetry payload. The scheduler applies it
// and then gives it to the run it starts as input.
const TypeManualRetry = "core.manual.retry"

// ManualRetry is what a TypeManualRetry Event says to an agent. Reason is the
// person's own words, and empty when they gave none: a client never fills it in
// for them.
type ManualRetry struct {
	Reason string `json:"reason"`
}

// RanAgain tells an agent that a person ran its Work again. Only a Work whose
// last run failed or was cancelled can be.
const RanAgain = "Someone ran this again after its last run failed or was stopped."

// RetryReason is why a person ran the Work again, "" when they didn't say. ok
// is false when e isn't their doing so.
func RetryReason(e domain.Event) (reason string, ok bool) {
	if e.Type != TypeManualRetry || e.Source != ManualSource {
		return "", false
	}
	var p ManualRetry
	_ = json.Unmarshal(e.Data.Data, &p)
	return strings.TrimSpace(p.Reason), true
}

// RenderInputs is the Events a turn is given, in Markdown: each as render has
// it, but for a person's retries, which are the platform's business and not news
// of the task. An agent handed one as an Event writes about it in its answer
// (#1725). However many there are, they are told once, with each reason given,
// where the last one that has a reason came. Without a reason they are told only
// when there is nothing else to say.
func RenderInputs(events []domain.Event, render func(domain.Event) string) string {
	var reasons []string
	last := -1
	for i, e := range events {
		if reason, ok := RetryReason(e); ok && reason != "" {
			last = i
			if said := quoted(reason); !slices.Contains(reasons, said) {
				reasons = append(reasons, said)
			}
		}
	}
	parts := make([]string, 0, len(events))
	for i, e := range events {
		if _, ok := RetryReason(e); !ok {
			parts = append(parts, render(e))
		} else if i == last {
			parts = append(parts, "### "+strings.TrimSuffix(RanAgain, ".")+", and said why\n\n"+strings.Join(reasons, "\n\n"))
		}
	}
	if len(parts) == 0 && len(events) > 0 {
		return RanAgain
	}
	return strings.Join(parts, "\n\n")
}

// lineBreaks are the characters a reader may take for the end of a line,
// besides the newline.
var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// quoted is what a person wrote as a Markdown quotation: every line is marked,
// so none reads as the platform's.
func quoted(text string) string {
	lines := strings.Split(strings.TrimSpace(lineBreaks.Replace(text)), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight("> "+l, " ")
	}
	return strings.Join(lines, "\n")
}
