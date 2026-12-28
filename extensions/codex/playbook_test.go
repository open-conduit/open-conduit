package codex_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestThreadIsGivenItsPlaybookOnce (#1986): the playbook and the project's
// additions to it stay in a thread, so a turn gives them only when the thread
// may not have them as they are now.
func TestThreadIsGivenItsPlaybookOnce(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	plugin := filepath.Join(f.fake, "plugin")
	home := filepath.Join(f.fake, "home")
	env := map[string]string{"CODEX_HOME": home}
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
	add("- Post a start comment.")
	turn("a thread's first turn", true, true)
	turn("a later one", false, false)
	e = f.executor()
	turn("one after a restart", false, false)

	replace("Fix it, and add a test.")
	turn("the playbook changed", true, false)
	turn("after it was given", false, false)
	add("- Post no start comment.")
	turn("the additions changed", false, true)
	turn("after they were given", false, false)

	// codex never took in the turn that gave it, so the next gives it again.
	replace("Fix it, add a test and say so.")
	env["FAKE_FAIL_RESUMED"] = "early"
	turn("codex failed before it read it", true, false)
	delete(env, "FAKE_FAIL_RESUMED")
	turn("the turn after that", true, false)
	turn("after it was given again", false, false)

	said(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"\"compacted\""}]}}`)
	turn("someone wrote the word", false, false)
	said(`{"type":"compacted","payload":{"message":"a summary"}}`)
	turn("codex compacted the thread", true, true)
	turn("after it was given once more", false, false)

	// Nothing says whether a codex that keeps its sessions elsewhere has
	// compacted one.
	delete(env, "CODEX_HOME")
	g := newFixture(t)
	f, e, n = g, g.executor(), 0
	turn("a first turn with no session file", true, true)
	turn("a later one with none", true, true)
}
