package claudecode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// PluginName is the plugin the playbooks are loaded as, and so the prefix of
// their skills. A turn whose session doesn't have its playbook yet starts with
// /open-conduit:<playbook> <args> (systemPlaybook).
const PluginName = "open-conduit"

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

// noNote stands in for the note of a session whose last turn left nothing
// pending, and no note.
const noNote = "(Your last session finished what it had to do and left no note.)"

// body composes the args and body of a turn.
func body(kind turnKind, args, note string, events string) (string, string) {
	switch kind {
	case kindHandoff:
		if strings.TrimSpace(note) == "" {
			note = noNote
		}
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

// playbookFile is the playbook a segment appends to claude's system prompt, in
// its run directory.
const playbookFile = "playbook.md"

var (
	// skillSyntax is what claude fills in or runs as it loads a skill.
	skillSyntax = regexp.MustCompile("\\$ARGUMENTS|\\$\\d|\\$\\{CLAUDE_|!`|```!")
	// skillField is a field of a skill's frontmatter.
	skillField = regexp.MustCompile(`(?m)^([A-Za-z_-]+):`)
	// plainFields are the fields that change nothing about a turn the skill
	// is loaded in: claude's own that don't, and the host's operations.
	plainFields = []string{"name", "description", "operations", "when_to_use", "argument-hint", "disable-model-invocation", "user-invocable", "license", "metadata", "version"}
)

// systemPlaybook is the binding's playbook as the end of claude's system
// prompt, where a session has it once, whole, for good. In a message it would
// be there again for each turn that gave it, and compacting the conversation
// leaves at most its first 5,000 tokens, or none of it when an earlier process
// gave it (#1952).
//
// Empty when the turn must give it as a skill instead: claude itself has to
// fill the skill in or apply its settings, the binding's own arguments set the
// system prompt (claude takes one file, and older versions no file beside
// text), or it can't be read here.
func systemPlaybook(cfg Config) string {
	if cfg.Playbook == "" || cfg.Playbook == "-" || cfg.PluginDir == "" || slices.ContainsFunc(cfg.ExtraArgs, func(arg string) bool {
		return strings.HasPrefix(arg, "--system-prompt") || strings.HasPrefix(arg, "--append-system-prompt")
	}) {
		return ""
	}
	dir := filepath.Join(cfg.PluginDir, "skills", cfg.Playbook)
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		return ""
	}
	fields, text := splitFrontmatter(string(data))
	if text = strings.TrimSpace(text); text == "" || skillSyntax.MatchString(text) {
		return ""
	}
	for _, field := range skillField.FindAllStringSubmatch(fields, -1) {
		if !slices.Contains(plainFields, field[1]) {
			return ""
		}
	}
	return "# Your playbook\n\n" +
		"You work to this playbook, the skill " + PluginName + ":" + cfg.Playbook + ", for the whole of this conversation. It is loaded already, so don't invoke it. " +
		"Each turn's message gives its arguments, then what has happened.\n\n" +
		"Base directory for this skill: " + dir + "\n\n" + text + "\n"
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
func interjection(ctx context.Context, own extension.RenderFunc, e domain.Event) string {
	return "## Arrived during this turn\n\nThis came in while you were working. Take it into account now, in this turn, as you would the events at the start of one.\n\n" + extension.RenderInputs(ctx, own, []domain.Event{e})
}

// withTasks is own, and tells a turn that ran out of time of the tasks only this
// executor has.
func withTasks(own extension.RenderFunc) extension.RenderFunc {
	return func(ctx context.Context, e domain.Event) (string, bool) {
		if e.Type == domain.TypeExecutionTimeout {
			return extension.RenderEvent(ctx, own, e) + " If your toolbelt lists `" + OpTaskStart + "`, run a single step that takes long as a task, which outlives the turn.", true
		}
		if own == nil {
			return "", false
		}
		return own(ctx, e)
	}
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
	_, text := splitFrontmatter(data)
	return strings.TrimSpace(text)
}

// splitFrontmatter is a Markdown file's frontmatter, "" without one, and the
// text after it.
func splitFrontmatter(data string) (fields, text string) {
	text = strings.ReplaceAll(data, "\r\n", "\n")
	if strings.HasPrefix(text, "---\n") {
		if i := strings.Index(text[4:], "\n---\n"); i >= 0 {
			return text[4 : 4+i], text[4+i+5:]
		}
	}
	return "", text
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
