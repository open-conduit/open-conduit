package antigravity_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestConversationIsGivenItsPlaybookOnce (#1986): the playbook and the project's
// additions to it stay in a conversation, so a turn gives them only when the
// conversation may not have them as they are now.
func TestConversationIsGivenItsPlaybookOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	plugin := filepath.Join(f.fake, "plugin")
	env := map[string]string{}
	folder := filepath.Join(f.fake, "project")
	extra := map[string]any{"playbook": "work-issue", "plugin_dir": plugin, "dir": folder}
	additions := ""
	add := func(text string) {
		t.Helper()
		additions = text
		dir := filepath.Join(folder, ".open-conduit", "playbooks")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "work-issue.md"), []byte(text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	book := ""
	replace := func(text string) {
		t.Helper()
		book = text
		dir := filepath.Join(plugin, "skills", "work-issue")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: work-issue\n---\n\n"+text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	turn := func(what string, given, added bool) {
		t.Helper()
		n++
		run(t, e, request("work-p", "exec-p-"+strconv.Itoa(n), f.config(extra, env)))
		want := "ARGUMENTS: 42"
		if given {
			want = book + "\n\n" + want
		}
		in := f.read("stdin-" + strconv.Itoa(n))
		if !strings.HasPrefix(in, want) {
			t.Fatalf("%s: the turn was told\n%s\nwant it to start\n%s", what, in, want)
		}
		if strings.Contains(in, "## This project's additions to the playbook") != added || added && !strings.Contains(in, additions) {
			t.Fatalf("%s: the turn was told\n%s\nwant the additions: %v", what, in, added)
		}
	}
	replace("Fix what the issue asks.")
	add("- Post a start comment.")
	turn("a conversation's first turn", true, true)
	turn("a later one", false, false)
	e = f.executor()
	turn("one after a restart", false, false)

	replace("Fix it, and add a test.")
	turn("the playbook changed", true, false)
	turn("after it was given", false, false)
	add("- Post no start comment.")
	turn("the additions changed", false, true)
	turn("after they were given", false, false)

	// the CLI never took in the turn that gave it, so the next gives it again.
	replace("Fix it, add a test and say so.")
	env["FAKE_RESUMED_DIES"] = "early"
	turn("the CLI failed before it read it", true, false)
	delete(env, "FAKE_RESUMED_DIES")
	turn("the turn after that", true, false)
	turn("after it was given again", false, false)

	f.set("context", "1000")
	turn("the conversation grew", false, false)
	f.set("context", "800")
	turn("it read a little less", false, false)
	// The CLI doesn't say that it compacted a conversation: the next model call
	// reads much less than the last one left.
	f.set("context", "300")
	turn("the turn it was compacted in", false, false)
	turn("the CLI compacted it", true, true)
	turn("after it was given once more", false, false)
}
