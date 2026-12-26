package cli

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// helpEnv has no daemon, token or config: a command that tried to reach
// the daemon would fail rather than print help.
func helpEnv(t *testing.T) Env {
	root := t.TempDir()
	env := map[string]string{"HOME": root, "XDG_STATE_HOME": filepath.Join(root, "state"), "XDG_CONFIG_HOME": filepath.Join(root, "config")}
	return Env{Getenv: func(k string) string { return env[k] }, Cwd: root, Setups: []extension.Setup{&fakeSetup{}}}
}

// Every command's --help prints its usage and exits 0 before contacting
// the daemon, wherever the flag comes.
func TestCommandHelpNeedsNoDaemon(t *testing.T) {
	env := helpEnv(t)
	cmds := map[string]bool{}
	for _, g := range helpGroups {
		for _, e := range g.entries {
			cmds[e.cmd] = true
		}
	}
	for cmd := range cmds {
		for _, args := range [][]string{{cmd, "--help"}, {cmd, "-h"}, {cmd, "list", "--help"}, {cmd, "help"}} {
			var out, errOut bytes.Buffer
			if code := RunOperator("t", "c", args, env, &out, &errOut); code != 0 || out.Len() == 0 || errOut.Len() != 0 {
				t.Errorf("%v: exit %d, out %q, err %q", args, code, out.String(), errOut.String())
			}
		}
	}
	// The negative control: without --help the same command does reach for
	// the daemon and says it is not running.
	var out, errOut bytes.Buffer
	if code := RunOperator("t", "c", []string{"work", "list"}, env, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "no Open Conduit daemon") {
		t.Fatalf("work list without a daemon: %d %q", code, errOut.String())
	}
}

func TestCommandHelpContent(t *testing.T) {
	env := helpEnv(t)
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := RunOperator("t", "c", args, env, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	// config's help lists the local subcommands and says which need the daemon.
	if _, out, _ := run("config", "--help"); !strings.Contains(out, "config check") || !strings.Contains(out, "config set") || !strings.Contains(out, "config edit") || !strings.Contains(out, "(no daemon needed)") || !strings.Contains(out, "(needs the daemon") {
		t.Errorf("config --help:\n%s", out)
	}
	// work --help gathers its observe and control lines and nothing else.
	if _, out, _ := run("work", "--help"); !strings.Contains(out, "work list") || !strings.Contains(out, "work cancel") || strings.Contains(out, "events emit") {
		t.Errorf("work --help:\n%s", out)
	}
	// init TYPE --help is that setup's usage.
	if code, out, _ := run("init", "fake", "--help"); code != 0 || !strings.Contains(out, "open-conduit init fake --repo NAME") {
		t.Errorf("init fake --help: %d\n%s", code, out)
	}
	// A bare command that needs a subcommand prints its help as a usage error.
	if code, _, errOut := run("events"); code != 2 || !strings.Contains(errOut, "events list") {
		t.Errorf("events: %d %s", code, errOut)
	}
	// Without flags to explain, it still says what init's own do; with them,
	// it explains each.
	if _, out, _ := run("init", "fake", "--help"); !strings.Contains(out, "--dry-run") || strings.Contains(out, "Flags every type takes") {
		t.Errorf("init fake --help:\n%s", out)
	}
	env.Setups = []extension.Setup{&fakeSetup{flags: []extension.SetupFlag{
		{Name: "repo", Value: "NAME", Summary: "the repository, " + strings.Repeat("in words ", 12)},
		{Name: "holds", Summary: "hold issues"}}}}
	if _, out, _ := run("init", "fake", "--help"); !strings.Contains(out, "\n  --repo NAME             the repository, in words") || !strings.Contains(out, "\n  --holds                 hold issues\n") || !strings.Contains(out, "Flags every type takes") {
		t.Errorf("init fake --help:\n%s", out)
	} else if w := widest(out); w > initWidth {
		t.Errorf("init fake --help is %d columns wide:\n%s", w, out)
	}
	// help COMMAND is COMMAND --help, and help flags the flags before one.
	_, want, _ := run("work", "--help")
	if code, out, _ := run("help", "work"); code != 0 || out != want {
		t.Errorf("help work: %d\n%s", code, out)
	}
	if code, out, _ := run("help", "flags"); code != 0 || !strings.Contains(out, "OPEN_CONDUIT_ENDPOINT") {
		t.Errorf("help flags: %d\n%s", code, out)
	}
	if code, _, errOut := run("--nope"); code != 2 || !strings.Contains(errOut, "help flags") || strings.Contains(errOut, "nope") {
		t.Errorf("an unknown global flag: %d %s", code, errOut)
	}
}

func widest(text string) int {
	n := 0
	for _, l := range strings.Split(text, "\n") {
		n = max(n, utf8.RuneCountInString(l))
	}
	return n
}

// The first screen stays one screen, and no command's help has a line too
// wide to read, however many flags are added. The first screen lists every
// command, under the headings, and starts with a first run that works.
func TestHelpFitsTheScreen(t *testing.T) {
	env := helpEnv(t)
	run := func(args ...string) string {
		var out, errOut bytes.Buffer
		if code := RunOperator("t", "c", args, env, &out, &errOut); code != 0 {
			t.Fatalf("%v: %d %s", args, code, errOut.String())
		}
		return out.String()
	}
	screen := run()
	if screen != run("--help") || screen != run("help") {
		t.Error("open-conduit, open-conduit help and open-conduit --help differ")
	}
	if n := strings.Count(screen, "\n"); n > helpScreen {
		t.Errorf("open-conduit --help is %d lines, more than %d", n, helpScreen)
	}
	if n := widest(screen); n > 80 {
		t.Errorf("open-conduit --help is %d columns wide, more than 80", n)
	}
	for _, g := range helpGroups {
		if !strings.Contains(screen, "\n"+g.title+":\n") {
			t.Errorf("open-conduit --help has no %s group", g.title)
		}
		for _, e := range g.entries {
			if n := utf8.RuneCountInString(e.about); n > 24 {
				t.Errorf("%s's description is %d characters, too wide for its column: %q", e.cmd, n, e.about)
			}
		}
	}
	names := commandNames()
	for _, cmd := range names {
		if !strings.Contains(screen, "  "+cmd+" ") {
			t.Errorf("open-conduit --help doesn't list %s", cmd)
		}
		if n := widest(run(cmd, "--help")); n > helpWidth {
			t.Errorf("open-conduit %s --help is %d columns wide, more than %d", cmd, n, helpWidth)
		}
	}
	if n := widest(run("help", "flags")); n > helpWidth {
		t.Errorf("open-conduit help flags is %d columns wide, more than %d", n, helpWidth)
	}
	at := 0
	for _, step := range []string{"init", "service", "doctor", "claim", "tui"} {
		i := strings.Index(firstRun[at:], "\n  open-conduit "+step+" ")
		if i < 0 {
			t.Fatalf("the first run has no %s, or has it out of order:\n%s", step, firstRun)
		}
		at += i
	}
}

// An unknown command is answered with the real one, or the everyday ones,
// and never with what was typed.
func TestUnknownCommand(t *testing.T) {
	env := helpEnv(t)
	for typed, want := range map[string]string{
		"status": "service status", "start": "service start", "logs": "runs log ID",
		"srve": "try serve ", "Doctr": "try doctor ", "conf": "try config ", "plan": "try plan-usage ",
		"ghp_hunter2hunter2": "The everyday ones: init", "": "The everyday ones: init", "x": "The everyday ones: init",
	} {
		var out, errOut bytes.Buffer
		if code := RunOperator("t", "c", []string{typed, "hunter3"}, env, &out, &errOut); code != 2 || out.Len() != 0 || !strings.Contains(errOut.String(), want) {
			t.Errorf("%q: %d %q, want %q", typed, code, errOut.String(), want)
		}
		if strings.Contains(errOut.String(), "hunter") || strings.Count(errOut.String(), "\n") > 2 || widest(errOut.String()) > helpWidth {
			t.Errorf("%q echoes what was typed, or takes more than two lines: %q", typed, errOut.String())
		}
	}
	// A guess names commands that exist.
	names := commandNames()
	for typed, guess := range guesses {
		if slices.Contains(names, typed) {
			t.Errorf("%s is a command: it needs no guess", typed)
		}
		for _, g := range strings.Split(strings.ReplaceAll(guess, ", or ", " or "), " or ") {
			if cmd, _, _ := strings.Cut(g, " "); !slices.Contains(names, cmd) {
				t.Errorf("%s points to %q, which isn't a command", typed, g)
			}
		}
	}
}

func TestListTable(t *testing.T) {
	var out bytes.Buffer
	o := &operator{out: &out, errOut: &out}
	page := client.Page[client.Work]{Items: []client.Work{
		{ID: "work/1", State: "ready", Kind: "github.issue", ScopeID: "eng", Display: &client.Display{Title: "Fix\nthe   thing"}, UpdatedAt: "2026-11-02T01:00:00Z"},
		{ID: "work/2", State: "waiting", Kind: "manual", ScopeID: "ops"},
	}, NextCursor: "c2"}
	if code := o.table(page, workColumns); code != 0 {
		t.Fatal(code)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "ID") || !strings.Contains(lines[0], "TITLE") || !strings.Contains(lines[1], "Fix the thing") || !strings.Contains(lines[2], "-") || lines[3] != "next cursor: c2" {
		t.Fatalf("table:\n%s", out.String())
	}
	// Columns line up: every row's STATE starts where the header's does.
	at := strings.Index(lines[0], "STATE")
	if strings.Index(lines[1], "ready") != at || strings.Index(lines[2], "waiting") != at {
		t.Fatalf("columns misaligned:\n%s", out.String())
	}
	out.Reset()
	o.table([]client.Action{}, actionColumns)
	if out.String() != "none\n" {
		t.Fatalf("empty list: %q", out.String())
	}
}

// --scope and --scope-id are the same flag on every command.
func TestScopeAlias(t *testing.T) {
	for _, names := range [][]string{{"scope-id"}, {"scope"}} {
		for _, arg := range []string{"--scope", "--scope-id"} {
			f := newFlags("x", names...)
			if _, err := f.parse([]string{arg, "eng"}); err != nil || f.get(names[0]) != "eng" {
				t.Errorf("%v with %s: %v %q", names, arg, err, f.get(names[0]))
			}
		}
	}
}
