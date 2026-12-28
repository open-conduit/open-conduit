package antigravity_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestConversationIsGivenItsPlaybookOnce (#1986): the playbook stays in a conversation,
// so a turn gives it only when the conversation may not have it as it is now.
func TestConversationIsGivenItsPlaybookOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	plugin := filepath.Join(f.fake, "plugin")
	env := map[string]string{}
	extra := map[string]any{"playbook": "work-issue", "plugin_dir": plugin}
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
	turn := func(what string, given bool) {
		t.Helper()
		n++
		run(t, e, request("work-p", "exec-p-"+strconv.Itoa(n), f.config(extra, env)))
		want := "ARGUMENTS: 42"
		if given {
			want = book + "\n\n" + want
		}
		if in := f.read("stdin-" + strconv.Itoa(n)); !strings.HasPrefix(in, want) {
			t.Fatalf("%s: the turn was told\n%s\nwant it to start\n%s", what, in, want)
		}
	}
	replace("Fix what the issue asks.")
	turn("a conversation's first turn", true)
	turn("a later one", false)
	e = f.executor()
	turn("one after a restart", false)

	replace("Fix it, and add a test.")
	turn("the playbook changed", true)
	turn("after it was given", false)

	// the CLI never took in the turn that gave it, so the next gives it again.
	replace("Fix it, add a test and say so.")
	env["FAKE_RESUMED_DIES"] = "early"
	turn("the CLI failed before it read it", true)
	delete(env, "FAKE_RESUMED_DIES")
	turn("the turn after that", true)
	turn("after it was given again", false)

	f.set("context", "1000")
	turn("the conversation grew", false)
	f.set("context", "800")
	turn("it read a little less", false)
	// The CLI doesn't say that it compacted a conversation: the next model call
	// reads much less than the last one left.
	f.set("context", "300")
	turn("the turn it was compacted in", false)
	turn("the CLI compacted it", true)
	turn("after it was given once more", false)
}
