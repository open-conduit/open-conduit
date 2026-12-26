package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
// session is no longer in codex's home.
const (
	handoffSize    = "size"
	handoffCold    = "cold"
	handoffMissing = "missing"
)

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
		return strings.TrimSpace(args + " handoff"), "## Handoff from your last session\n\n" + strings.TrimSpace(note) + "\n\n## Since your last turn\n\n" + events
	}
	return strings.TrimSpace(args + " events"), "## Since your last turn\n\n" + events
}

// cutOffNote tells a turn that resumes its thread that the turn before it
// failed with taken in the thread, which core presents to no later attempt; ""
// when it didn't. The retry's own Event says nothing of them, so without this
// an agent may well take them for dealt with (#1572). A turn that its time
// limit ended has a note of its own (renderTurnLimit).
func cutOffNote(taken, inputs []domain.Event) string {
	if len(taken) == 0 || slices.ContainsFunc(inputs, func(e domain.Event) bool { return e.Type == domain.TypeExecutionTimeout }) {
		return ""
	}
	return "## Your last turn was cut off\n\n" +
		"It failed before it was done, and nobody will send you its message again. " +
		"Look back at that message in this session, whatever the reply after it says. " +
		"Do what it still needs, and carry on from anything you had already done."
}

// prompt is the turn's message. Codex has no plugin skills to start a
// turn on, so the playbook's own text comes first, then its arguments,
// exactly where a skill invocation would put them, then the body.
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

// instructionFiles are what codex reads a project's instructions from as it
// starts in the project's root, but for a name its own config adds.
var instructionFiles = []string{"AGENTS.override.md", "AGENTS.md"}

// bringInstructions puts the project's instructions in dir, where a run that
// has no workspace yet starts, so codex reads them there as it would in one.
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

// interjection is the follow-up turn's message for Events injected while
// a turn ran.
func interjection(events []domain.Event) string {
	return interjectionHeader + RenderEvents(events)
}

// interjectionHeader starts a follow-up turn's message, before the events.
const interjectionHeader = "## Arrived during this turn\n\nThis came in while you were working. Take it into account now, as you would the events at the start of a turn, then end the turn again with your status.\n\n"

// RenderEvents is the generic renderer: it knows no service schema and
// reads the common fields many payloads carry (author, kind, number, path,
// line, state, url, title, body or text) and otherwise shows the rest of
// the payload as compact JSON.
func RenderEvents(events []domain.Event) string {
	parts := make([]string, 0, len(events))
	for _, e := range events {
		parts = append(parts, renderEvent(e))
	}
	return strings.Join(parts, "\n\n")
}

func renderEvent(e domain.Event) string {
	switch e.Type {
	case domain.TypeExecutionTimeout:
		return renderTurnLimit(e)
	case domain.TypeResourceAsked:
		// How that went is told with the workspace (extension.Resource.AskNote).
		return "### You asked for your workspace"
	case domain.TypeResourceSettled:
		if note := extension.SettledNote(e); note != "" {
			return note
		}
	case domain.TypeInputFailed:
		if note := extension.InputFailedNote(e); note != "" {
			return note
		}
	}
	var m map[string]any
	_ = json.Unmarshal(e.Data.Data, &m)
	shown := map[string]bool{}
	str := func(k string) string {
		v := ""
		switch x := m[k].(type) {
		case string:
			v = strings.TrimSpace(x)
		case float64:
			if x != 0 {
				v = fmt.Sprintf("%v", x)
			}
		}
		if v != "" {
			shown[k] = true
		}
		return v
	}
	head := "### " + e.Type
	if kind := str("kind"); kind != "" {
		head += " (" + kind + ")"
	}
	if n := str("number"); n != "" {
		head += " #" + n
	}
	if path := str("path"); path != "" {
		head += " at " + path
		if line := str("line"); line != "" {
			head += ":" + line
		}
	}
	if author := str("author"); author != "" {
		head += " by " + author
	}
	at := e.OccurredAt
	if at.IsZero() {
		at = e.ReceivedAt
	}
	if !at.IsZero() {
		head += " (" + at.UTC().Format(time.RFC3339) + ")"
	}
	lines := []string{head}
	if state := str("state"); state != "" {
		lines = append(lines, "State: "+state)
	}
	if title := str("title"); title != "" {
		lines = append(lines, "Title: "+title)
	}
	if url := str("url"); url != "" {
		lines = append(lines, url)
	}
	text := str("body")
	if text == "" {
		text = str("text")
	}
	if text == "" {
		text = unshown(e.Data.Data, shown)
	}
	out := strings.Join(lines, "\n")
	if text != "" {
		out += "\n\n" + text
	}
	return out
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

// renderTurnLimit tells the agent its last turn was cut off at its time
// limit, so it can pick up where it left off.
func renderTurnLimit(e domain.Event) string {
	var p domain.ExecutionTimeout
	_ = json.Unmarshal(e.Data.Data, &p)
	limit := "its time limit"
	if p.TimeoutSeconds > 0 {
		limit += " of " + spell(time.Duration(p.TimeoutSeconds)*time.Second)
	}
	return "### Your last turn ended at its time limit\nYour last turn ran for " + limit + " and was stopped partway through, perhaps in the middle of a command. Nothing failed. See where it got to (the workspace, anything it had started) and carry on from there."
}

// spell is a time limit in words: "1 hour", "90 minutes", "45s".
func spell(d time.Duration) string {
	unit := func(n int64, word string) string {
		if n == 1 {
			return "1 " + word
		}
		return fmt.Sprintf("%d %ss", n, word)
	}
	switch {
	case d%time.Hour == 0:
		return unit(int64(d/time.Hour), "hour")
	case d%time.Minute == 0:
		return unit(int64(d/time.Minute), "minute")
	}
	return d.String()
}

// payloadClip is the most of a payload's remaining JSON a turn shows.
const payloadClip = 2000

// unshown is the rest of a payload without a body or text, beyond the fields
// renderEvent has already worded (shown), as compact JSON with each value's
// exact bytes, so an Event whose schema no renderer knows still reaches the
// turn with its data (#574). A common field the heading couldn't word (an
// object author, a line without a path) stays in. A payload that isn't an
// object is shown as it is. Either is clipped, and says so. It is empty when
// nothing is left.
func unshown(raw []byte, shown map[string]bool) string {
	if t := strings.TrimSpace(string(raw)); t == "" || t == "null" {
		return ""
	}
	text := string(raw)
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil {
		for k := range shown {
			delete(fields, k)
		}
		if len(fields) == 0 {
			return ""
		}
		var rest strings.Builder
		enc := json.NewEncoder(&rest)
		enc.SetEscapeHTML(false)
		if enc.Encode(fields) != nil {
			return ""
		}
		text = strings.TrimSpace(rest.String())
	}
	if len(text) <= payloadClip {
		return text
	}
	return truncate(text, payloadClip) + fmt.Sprintf("\n\n(clipped: the payload has %d bytes)", len(text))
}
