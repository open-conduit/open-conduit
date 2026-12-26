package claudecode

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// PluginName is the plugin the playbooks are loaded as, and so the prefix of
// their skills: a turn starts with /open-conduit:<playbook> <args>.
const PluginName = "open-conduit"

// Renderer turns accepted Events into the markdown a turn reads. The default
// is RenderEvents; an extension that owns a payload schema may supply a
// richer one through Options.
type Renderer func([]domain.Event) string

var firstNumber = regexp.MustCompile(`\d+`)

// expand fills the playbook's argument template: {key} is the
// Work's first correlation key other than its lineage key (domain.SubjectKey), {number} the first number in it (the key when
// it has none) and {work} the Work ID.
func expand(template string, w domain.Work) string {
	key := ""
	if k, ok := domain.SubjectKey(w.CorrelationKeys); ok {
		key = k.ExternalID
	}
	return fill(template, key, w.ID)
}

func fill(template, key string, work domain.ID) string {
	number := firstNumber.FindString(key)
	if number == "" {
		number = key
	}
	return strings.NewReplacer("{key}", key, "{number}", number, "{work}", string(work)).Replace(template)
}

// branch is the workspace branch w asks for. Its {key} is the item w is on
// (extension.ItemOf), so all Work on one item shares the branch.
func (c Config) branch(w domain.Work) string { return fill(c.Branch, extension.ItemOf(w), w.ID) }

// turnKind is how a turn starts: a session's first, a handoff to a fresh
// session, or one more turn on events since the last.
type turnKind string

const (
	kindStart   turnKind = "start"
	kindEvents  turnKind = "events"
	kindHandoff turnKind = "handoff"
)

// body composes the args and body of a turn.
func body(kind turnKind, args, note string, events string) (string, string) {
	switch kind {
	case kindHandoff:
		return strings.TrimSpace(args + " handoff"), "## Handoff from your last session\n\n" + strings.TrimSpace(note) + "\n\n## Since your last turn\n\n" + events
	case kindStart:
		if events == "" {
			return args, ""
		}
		return args, "## Already waiting\n\n" + events
	}
	return strings.TrimSpace(args + " events"), "## Since your last turn\n\n" + events
}

// cutOffNote tells a turn that resumes its session that the turn before it
// failed with taken in the session, which core presents to no later attempt;
// "" when it didn't. The retry's own Event says nothing of them, and claude
// closes a message left without an answer with a "No response requested." of
// its own, so without this an agent may well take them for dealt with (#1572).
// A turn that its time limit ended has a note of its own (renderTurnLimit).
func cutOffNote(taken, inputs []domain.Event) string {
	if len(taken) == 0 || slices.ContainsFunc(inputs, func(e domain.Event) bool { return e.Type == domain.TypeExecutionTimeout }) {
		return ""
	}
	return "## Your last turn was cut off\n\n" +
		"It failed before it was done, and nobody will send you its message again. " +
		"Look back at that message in this session, whatever the reply after it says. " +
		"Do what it still needs, and carry on from anything you had already done."
}

// prompt is the first user message: the playbook skill with its arguments,
// then the body.
func prompt(playbook, args, body string) string {
	if playbook == "-" || playbook == "" {
		return strings.TrimSpace(args + "\n\n" + body)
	}
	text := "/" + PluginName + ":" + playbook
	if args != "" {
		text += " " + args
	}
	if body != "" {
		text += "\n\n" + body
	}
	return text
}

// dryRunPrompt wraps a turn's prompt for a dry run: the agent
// is told to do nothing and call no tools.
func dryRunPrompt(text string, structured bool) string {
	end := "End with a one-line summary."
	if structured {
		end = `End with state=review and summary="dry run".`
	}
	return "This is an Open Conduit dry run: do nothing and call no tools. The real prompt would have been:\n\n" + text + "\n\n" + end
}

// interjection is an Event handed to a turn that is already running.
func interjection(render Renderer, e domain.Event) string {
	return "## Arrived during this turn\n\nThis came in while you were working. Take it into account now, in this turn, as you would the events at the start of one.\n\n" + render([]domain.Event{e})
}

// RenderEvents is the generic renderer, which knows no service schema.
func RenderEvents(events []domain.Event) string {
	return extension.RenderInputs(events, renderEvent)
}

// renderEvent is extension.RenderEvent, and tells a turn that ran out of time
// of the tasks only this executor has.
func renderEvent(e domain.Event) string {
	out := extension.RenderEvent(e)
	if e.Type == domain.TypeExecutionTimeout {
		out += " If your toolbelt lists `" + OpTaskStart + "`, run a single step that takes long as a task, which outlives the turn."
	}
	return out
}

// AdditionsDir is where a project keeps additions to a playbook, in its
// checkout: <dir>/<playbook>.md.
const AdditionsDir = ".open-conduit/playbooks"

// maxAdditions is the most of a project's additions a turn is given.
const maxAdditions = 128 << 10

// projectAdditions reads a project's additions to a playbook from the turn's
// working directory, without any frontmatter; empty when it has none. They
// only ever add to the built-in playbook, never replace it.
func projectAdditions(root, playbook string) string {
	if playbook == "" || playbook == "-" || root == "" {
		return ""
	}
	name := additionsFile(playbook)
	data, err := extension.ReadWorkspaceFile(root, name, maxAdditions)
	if errors.Is(err, extension.ErrFileTooLarge) {
		return fmt.Sprintf("(Not loaded: %s is over the limit of %d KiB.)", name, maxAdditions>>10)
	}
	if err != nil {
		return ""
	}
	return parseAdditions(string(data))
}

// additionsFile is a playbook's additions, relative to the checkout.
func additionsFile(playbook string) string {
	return filepath.ToSlash(filepath.Join(AdditionsDir, playbook+".md"))
}

// siteAdditions are a playbook's additions as the provider read them from
// a workspace at a site (extension.Resource.Files), which the host can't
// read itself.
func siteAdditions(files map[string]string, playbook string) string {
	if playbook == "" || playbook == "-" {
		return ""
	}
	data, ok := files[additionsFile(playbook)]
	if !ok {
		return ""
	}
	return parseAdditions(data)
}

// parseAdditions drops an additions file's frontmatter.
func parseAdditions(data string) string {
	text := strings.ReplaceAll(data, "\r\n", "\n")
	if strings.HasPrefix(text, "---\n") {
		if i := strings.Index(text[4:], "\n---\n"); i >= 0 {
			text = text[4+i+5:]
		}
	}
	return strings.TrimSpace(text)
}

// withAdditions adds a project's additions to a turn's message.
func withAdditions(body, extra string) string {
	if extra == "" {
		return body
	}
	add := "## This project's additions to the playbook\n\nFollow these as well as the playbook. They add to its steps and never replace them.\n\n" + extra
	if body == "" {
		return add
	}
	return body + "\n\n" + add
}
