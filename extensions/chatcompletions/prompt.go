package chatcompletions

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// How a turn starts: a Work's first, one more on the events since the
// last, or a fresh conversation from the last turn's note.
const (
	kindStart    = "start"
	kindEvents   = "events"
	kindHandoff  = "handoff"
	kindContinue = "continue"
)

// Why a handoff turn left its conversation: the last turn's last request
// carried more than handoff_tokens of prompt, or the endpoint refused the
// conversation as longer than the model's context.
const (
	handoffSize    = "size"
	handoffContext = "context"
)

// body composes the arguments and body of a turn as the other executors
// do, so a playbook reads the same message whichever agent runs it.
func body(kind, args, note, events string) (string, string) {
	switch kind {
	case kindStart:
		if events == "" {
			return args, ""
		}
		return args, "## Already waiting\n\n" + events
	case kindHandoff:
		return strings.TrimSpace(args + " handoff"), "## Handoff from your last session\n\n" + strings.TrimSpace(note) + "\n\n## Since your last turn\n\n" + events
	}
	return strings.TrimSpace(args + " events"), "## Since your last turn\n\n" + events
}

// prompt is the turn's message: the playbook's own text first, then its
// arguments, where a skill invocation would put them, then the body.
func prompt(playbookText, args, body string) string {
	if playbookText == "" {
		return strings.TrimSpace(args + "\n\n" + body)
	}
	text := playbookText + "\n\nARGUMENTS: " + args
	if body != "" {
		text += "\n\n" + body
	}
	return text
}

// interjection is the message for Events injected while a turn ran,
// folded in between rounds.
func interjection(events []domain.Event) string {
	return "## Arrived during this turn\n\nThis came in while you were working. Take it into account now, as you would the events at the start of a turn, then carry on and end the turn as before.\n\n" + RenderEvents(events)
}

// readPlaybook reads <pluginDir>/skills/<playbook>/SKILL.md without its
// frontmatter. Empty for no playbook.
func readPlaybook(pluginDir, playbook string) (string, error) {
	if playbook == "" || playbook == "-" {
		return "", nil
	}
	data, err := os.ReadFile(filepath.Join(pluginDir, "skills", playbook, "SKILL.md"))
	if err != nil {
		return "", err
	}
	return stripFrontmatter(string(data)), nil
}

func stripFrontmatter(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if strings.HasPrefix(text, "---\n") {
		if i := strings.Index(text[4:], "\n---\n"); i >= 0 {
			text = text[4+i+5:]
		}
	}
	return strings.TrimSpace(text)
}

// RenderEvents is the generic renderer, which knows no service schema.
func RenderEvents(events []domain.Event) string {
	return extension.RenderInputs(events, extension.RenderEvent)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
