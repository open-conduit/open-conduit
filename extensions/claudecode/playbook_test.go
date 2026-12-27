package claudecode_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/claudecode"
)

// TestSessionIsGivenItsPlaybookOnce (#1952): a session has its playbook in its
// system prompt, so no message repeats it, and a turn gives it as a skill
// exactly when the session may not have it as it is now. Every launch still
// names the current one, which is what claude goes on with once it has
// compacted the conversation.
func TestSessionIsGivenItsPlaybookOnce(t *testing.T) {
	const skill, given = "/open-conduit:work-issue 12", "ARGUMENTS: 12"
	h := newHarness(t)
	h.mode("review")
	plugin := filepath.Join(h.root, "plugin")
	write := func(text string) {
		t.Helper()
		dir := filepath.Join(plugin, "skills", "work-issue")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: work-issue\ndescription: Work.\n---\n\n"+text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e := h.executorWith(func(o *claudecode.Options) { o.PluginDir = plugin })
	broker := &recordingBroker{}
	n, book := 0, ""
	turn := func(what string, config map[string]any, want string) {
		t.Helper()
		n++
		r, _ := h.request("work/1", "exec-"+strconv.Itoa(n), 1, config)
		r.Context.Sandbox = broker
		h.run(e, r)
		prompts := h.prompts()
		if got := prompts[len(prompts)-1]; !strings.HasPrefix(got, want) || !strings.Contains(got, "please fix") || strings.Contains(got, book) {
			t.Fatalf("%s: prompt %q, want prefix %q", what, got, want)
		}
		system, err := os.ReadFile(filepath.Join(h.fake, "system"))
		if err != nil || !strings.Contains(string(system), book) {
			t.Fatalf("%s: system prompt %q %v, want %q", what, system, err, book)
		}
		if needs := broker.needs[len(broker.needs)-1]; !slices.ContainsFunc(needs.Read, func(p string) bool { return filepath.Base(p) == "playbook.md" }) {
			t.Fatalf("%s: a sandboxed claude can't read its playbook: %v", what, needs.Read)
		}
	}
	replace := func(text string) { book = text; write(text) }

	replace("Fix what the issue asks.")
	turn("a session's first turn", nil, given+"\n\n## Already waiting")
	turn("a later one", nil, given+" events\n\n## Since your last turn")

	replace("Fix it, and add a test.")
	turn("the playbook changed", nil, skill+" events")
	turn("after it was given", nil, given+" events")

	// claude never read the turn that gave it, so the next gives it again.
	replace("Fix it, add a test and say so.")
	dies := filepath.Join(h.root, "dies")
	if err := os.WriteFile(dies, []byte("#!/bin/sh\necho '{\"type\":\"system\",\"subtype\":\"init\"}'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, _ := h.request("work/1", "exec-dies", 1, map[string]any{"binary": dies})
	r.Context.Sandbox = broker
	h.run(e, r)
	turn("claude died before it read it", nil, skill+" events")
	turn("after it was given again", nil, given+" events")

	if _, err := e.Attach(context.Background(), "work/1"); err != nil {
		t.Fatal(err)
	}
	turn("someone attached", nil, skill+" events")
	turn("after that", nil, given+" events")

	h.store.edit(t, "work/1", func(rec map[string]any) { delete(rec, "playbook") })
	turn("a session an earlier version started", nil, skill+" events")
	turn("after that too", nil, given+" events")

	h.clock.Advance(2 * time.Hour)
	turn("a fresh session", nil, given+" handoff\n\n## Handoff from your last session")
}
