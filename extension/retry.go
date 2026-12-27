package extension

import (
	"context"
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

// TypeRetryDue is the Event of the host trying Work again by itself, once the
// wait after a failed run is over. Its source is RetrySource, which no
// extension or execution can emit from. The run it starts is given it as input.
const (
	TypeRetryDue = "core.retry.due"
	RetrySource  = "core.retry"
)

// RanAgain tells an agent that a person ran its Work again. Only a Work whose
// last run failed or was cancelled can be.
const RanAgain = "Someone ran this again after its last run failed or was stopped."

// TriedAgain tells an agent that the host tried its Work again by itself.
const TriedAgain = "This was tried again automatically after its last run failed."

// RetryNote tells an agent of the retries among events in one plain sentence,
// "" when there are none. A person's is told rather than the host's own.
func RetryNote(events ...domain.Event) string {
	note := ""
	for _, e := range events {
		if _, ok := RetryReason(e); ok {
			return RanAgain
		}
		if e.Type == TypeRetryDue && e.Source == RetrySource {
			note = TriedAgain
		}
	}
	return note
}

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

// RenderInputs is the Events a turn is given, in Markdown: each as RenderEvent
// has it, asking own first, but for retries, a person's or the host's own, which are the platform's
// business and not news of the task. An agent handed one as an Event writes about
// it in its answer (#1725, #1757). However many there are, they are told once,
// with each reason a person gave, where the last one that has a reason came.
// Without a reason they are told only when there is nothing else to say.
func RenderInputs(ctx context.Context, own RenderFunc, events []domain.Event) string {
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
		if RetryNote(e) == "" {
			parts = append(parts, RenderEvent(ctx, own, e))
		} else if i == last {
			parts = append(parts, "### "+strings.TrimSuffix(RanAgain, ".")+", and said why\n\n"+strings.Join(reasons, "\n\n"))
		}
	}
	if len(parts) == 0 {
		return RetryNote(events...)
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
