package claudecode_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestSessionIsGivenAdditionsOnce (#1986): a project's additions to a playbook
// stay in a session, so a turn gives them only when the session may not have
// them as they are now.
func TestSessionIsGivenAdditionsOnce(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	folder := filepath.Join(h.root, "project")
	file := filepath.Join(folder, ".open-conduit", "playbooks", "work-issue.md")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	text := ""
	replace := func(to string) {
		t.Helper()
		text = to
		if err := os.WriteFile(file, []byte(to+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	turn := func(what string, given bool, config map[string]any) {
		t.Helper()
		n++
		if config == nil {
			config = map[string]any{}
		}
		config["dir"] = folder
		r, _ := h.request("work/1", "exec-"+strconv.Itoa(n), 1, config)
		h.run(e, r)
		if config["binary"] != nil {
			return
		}
		prompts := h.prompts()
		got := prompts[len(prompts)-1]
		if !strings.Contains(got, "please fix") || strings.Contains(got, "## This project's additions to the playbook") != given || given && !strings.Contains(got, text) {
			t.Fatalf("%s: prompt %q, given %v", what, got, given)
		}
	}

	replace("- Post a start comment.")
	turn("a session's first turn", true, nil)
	turn("a later one", false, nil)

	replace("- Post a short start comment.")
	turn("they changed", true, nil)
	turn("after they were given", false, nil)

	// claude never read the turn that gave them, so the next gives them again.
	replace("- Post no start comment.")
	dies := filepath.Join(h.root, "dies")
	if err := os.WriteFile(dies, []byte("#!/bin/sh\necho '{\"type\":\"system\",\"subtype\":\"init\"}'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	turn("claude dies before it reads them", true, map[string]any{"binary": dies})
	turn("the turn after that", true, nil)
	turn("after they were given again", false, nil)

	compacts := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_PLAN": `{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"auto","pre_tokens":590000}}`}}
	turn("claude compacts the conversation", false, compacts)
	turn("the turn after that", true, nil)
	turn("after they were given once more", false, nil)

	if _, err := e.Attach(context.Background(), "work/1"); err != nil {
		t.Fatal(err)
	}
	turn("someone attached", true, nil)
	turn("after that", false, nil)

	h.clock.Advance(2 * time.Hour)
	turn("a fresh session", true, nil)
	turn("after its first turn", false, nil)
}
