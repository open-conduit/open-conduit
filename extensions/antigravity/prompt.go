package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// turnKind is how a turn starts: a Work's first, or one more on the
// events since the last.
type turnKind string

const (
	kindStart   turnKind = "start"
	kindEvents  turnKind = "events"
	kindHandoff turnKind = "handoff"
)

// Why a handoff turn left its thread: the last turn ended with more than
// handoff_tokens of context, or more than handoff_minutes ago, or its
// session is no longer in the CLI's home.
const (
	handoffSize    = "size"
	handoffCold    = "cold"
	handoffMissing = "missing"
)

// noNote stands in for the note of a session whose last turn left nothing
// pending, and no note.
const noNote = "(Your last session finished what it had to do and left no note.)"

// body composes the arguments and body of a turn, as Claude Code's do, so
// a playbook reads the same message whichever agent runs it. A handoff
// turn starts a new thread on the last turn's note.
func body(kind turnKind, args, note, events string) (string, string) {
	switch kind {
	case kindStart:
		if events == "" {
			return args, ""
		}
		return args, "## Already waiting\n\n" + events
	case kindHandoff:
		if strings.TrimSpace(note) == "" {
			note = noNote
		}
		return strings.TrimSpace(args + " handoff"), "## Handoff from your last session\n\n" + strings.TrimSpace(note) + "\n\n## Since your last turn\n\n" + events
	}
	return strings.TrimSpace(args + " events"), "## Since your last turn\n\n" + events
}

// cutOffNote tells a turn that resumes its thread that the turn before it
// failed with taken in the thread, which core presents to no later attempt; ""
// when it didn't. The retry's own Event says nothing of them, so without this
// an agent may well take them for dealt with (#1572). A turn that its time
// limit ended has a note of its own (extension.RenderEvent).
func cutOffNote(taken, inputs []domain.Event) string {
	if len(taken) == 0 || slices.ContainsFunc(inputs, func(e domain.Event) bool { return e.Type == domain.TypeExecutionTimeout }) {
		return ""
	}
	return "## Your last turn was cut off\n\n" +
		"It failed before it was done, and nobody will send you its message again. " +
		"Look back at that message in this session, whatever the reply after it says. " +
		"Do what it still needs, and carry on from anything you had already done."
}

// prompt is the turn's message. The CLI has no plugin skills to start a
// turn on, so the playbook's own text comes first, then its arguments,
// exactly where a skill invocation would put them, then the body. A thread is
// given it once (heldText); after that a turn has only its arguments and body.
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

// textDigest identifies a text a thread was given (heldText), "" for none.
func textDigest(text string) string {
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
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

// AdditionsDir is where a project keeps additions to a playbook in its
// checkout, <dir>/<playbook>.md, as for Claude Code.
const AdditionsDir = ".open-conduit/playbooks"

// maxAdditions is the most of a project's additions a turn is given.
const maxAdditions = 128 << 10

// projectAdditions reads a project's additions to a playbook from the
// turn's working directory; empty when it has none.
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
	return stripFrontmatter(string(data))
}

// additionsFile is a playbook's additions, relative to the checkout.
func additionsFile(playbook string) string {
	return filepath.ToSlash(filepath.Join(AdditionsDir, playbook+".md"))
}

// instructionFiles are what the CLI reads a project's instructions from as it
// starts in the project's root.
var instructionFiles = []string{"AGENTS.md", "GEMINI.md"}

// bringInstructions puts the project's instructions in dir, where a run that
// has no workspace yet starts, so the CLI reads them there as it would in one.
// They are as they are at the version the Work is at, and take the place of
// what an earlier run was given, which stays when they couldn't be read.
func bringInstructions(ctx context.Context, resources extension.ResourceBroker, dir string) (files map[string]string, unread bool, err error) {
	res, err := resources.Acquire(ctx, extension.ResourceRequest{Files: instructionFiles})
	if err != nil || res.Unread {
		return nil, res.Unread, err
	}
	return res.Files, false, extension.WriteWorkspaceFiles(dir, instructionFiles, res.Files)
}

// siteAdditions are a playbook's additions as the provider read them from
// a workspace at a site (extension.Resource.Files), which the host can't
// read itself.
func siteAdditions(files map[string]string, playbook string) string {
	if playbook == "" || playbook == "-" {
		return ""
	}
	return stripFrontmatter(files[additionsFile(playbook)])
}

// withAdditions adds a project's additions to a turn's body.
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

// interjectionHeader starts the follow-up turn's message for Events injected
// while a turn ran, before the events.
const interjectionHeader = "## Arrived during this turn\n\nThis came in while you were working. Take it into account now, as you would the events at the start of a turn, then end the turn again with your status.\n\n"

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
