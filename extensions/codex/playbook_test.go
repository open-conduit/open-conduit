package codex_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestThreadIsGivenItsPlaybookOnce (#1986): the playbook stays in a thread, so a
// turn gives it only when the thread may not have it as it is now.
func TestThreadIsGivenItsPlaybookOnce(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	plugin := filepath.Join(f.fake, "plugin")
	home := filepath.Join(f.fake, "home")
	env := map[string]string{"CODEX_HOME": home}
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
	// said adds a line to codex's own file for the thread.
	said := func(line string) {
		t.Helper()
		files, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*.jsonl"))
		if len(files) != 1 {
			t.Fatalf("session files %v", files)
		}
		file, err := os.OpenFile(files[0], os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}

	replace("Fix what the issue asks.")
	turn("a thread's first turn", true)
	turn("a later one", false)
	e = f.executor()
	turn("one after a restart", false)

	replace("Fix it, and add a test.")
	turn("the playbook changed", true)
	turn("after it was given", false)

	// codex never took in the turn that gave it, so the next gives it again.
	replace("Fix it, add a test and say so.")
	env["FAKE_FAIL_RESUMED"] = "early"
	turn("codex failed before it read it", true)
	delete(env, "FAKE_FAIL_RESUMED")
	turn("the turn after that", true)
	turn("after it was given again", false)

	said(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"\"compacted\""}]}}`)
	turn("someone wrote the word", false)
	said(`{"type":"compacted","payload":{"message":"a summary"}}`)
	turn("codex compacted the thread", true)
	turn("after it was given once more", false)

	// Nothing says whether a codex that keeps its sessions elsewhere has
	// compacted one.
	delete(env, "CODEX_HOME")
	g := newFixture(t)
	f, e, n = g, g.executor(), 0
	turn("a first turn with no session file", true)
	turn("a later one with none", true)
}
