package cli

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// helpEntry is one command's lines in the help: cmd is the command word they
// belong to, about the few words `open-conduit --help` lists it by (empty
// when another group's entry is enough) and text its usage and notes, which
// `open-conduit COMMAND --help` prints.
type helpEntry struct {
	cmd, about, text string
}

// helpGroup is one heading of the global help.
type helpGroup struct {
	title   string
	entries []helpEntry
}

// firstRun is what someone who has just installed Open Conduit reads first:
// the commands from nothing to an agent at work, in the order to run them.
const firstRun = `Open Conduit runs coding agents on your issues, pull requests and chats.

First run:
  open-conduit try                  watch an agent do one small task first
  open-conduit init --with claude   Claude Code sets it up with you (or codex)
  open-conduit init github          or add a GitHub repository yourself
  open-conduit service install      run the daemon in the background
  open-conduit doctor               check the setup, and say what to fix
  open-conduit claim 12             start an agent on issue 12
  open-conduit tui                  watch it work (or open-conduit web)
`

// docsURL is the documentation site.
const docsURL = "https://open-conduit.github.io/open-conduit/"

// operatorHelp is `open-conduit --help`: the first run, then every command
// in two columns under its group.
var operatorHelp = func() string {
	var b strings.Builder
	b.WriteString(firstRun)
	for _, g := range helpGroups {
		var cells []string
		for _, e := range g.entries {
			if e.about != "" {
				cells = append(cells, fmt.Sprintf("  %-11s  %-24s", e.cmd, e.about))
			}
		}
		fmt.Fprintf(&b, "\n%s:\n", g.title)
		rows := (len(cells) + 1) / 2
		for i := range rows {
			line := cells[i]
			if i+rows < len(cells) {
				line += cells[i+rows]
			}
			b.WriteString(strings.TrimRight(line, " ") + "\n")
		}
	}
	b.WriteString("\nMore: open-conduit COMMAND --help, " + docsURL + "\n")
	return b.String()
}()

// commandHelp is `open-conduit COMMAND --help`, or "" for a command the
// help does not list.
func commandHelp(cmd string) string {
	var texts []string
	for _, g := range helpGroups {
		for _, e := range g.entries {
			if e.cmd == cmd && e.text != "" {
				texts = append(texts, strings.TrimPrefix(e.text, "\n"))
			}
		}
	}
	if len(texts) == 0 {
		return ""
	}
	return "Usage of open-conduit " + cmd + ":\n\n" + strings.Join(texts, "") + helpFooter
}

// commandNames are the commands the help lists, in its order.
func commandNames() []string {
	var out []string
	for _, g := range HelpGroups() {
		out = append(out, g.Commands...)
	}
	return out
}

// guesses are the commands people try first that go by another name here.
var guesses = map[string]string{
	"status": "health or service status",
	"start":  "service start, or serve",
	"stop":   "service stop",
	"run":    "serve, or runs list",
	"daemon": "serve, or service install",
	"log":    "runs log ID",
	"logs":   "runs log ID",
	"list":   "work list",
	"ps":     "work list, or runs list",
	"setup":  "init",
	"login":  "init, or secret set NAME",
	"update": "upgrade",
	"ui":     "tui, or web",
}

// unknownCommand answers a command that doesn't exist with the ones it might
// have meant, else with the everyday ones. It never repeats what was typed: a
// mistaken invocation could contain a credential.
func unknownCommand(errOut io.Writer, typed string) int {
	typed = strings.ToLower(typed)
	try := guesses[typed]
	if try == "" {
		var near []string
		for _, name := range commandNames() {
			if len(typed) >= 3 && strings.HasPrefix(name, typed) || editDistance(typed, name) <= min(2, len(name)/3) {
				near = append(near, name)
			}
		}
		try = strings.Join(near, " or ")
	}
	if try == "" {
		fmt.Fprintln(errOut, "open-conduit: unknown command; open-conduit --help lists them all")
		fmt.Fprintln(errOut, "The everyday ones: init, serve, service, doctor, claim, work, runs, tui, web")
		return 2
	}
	fmt.Fprintf(errOut, "open-conduit: unknown command; try %s (open-conduit --help lists them all)\n", try)
	return 2
}

// editDistance is how many letters must be added, dropped or changed to turn
// a into b.
func editDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		prev := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := prev
			if a[i] != b[j] {
				cost++
			}
			prev = row[j+1]
			row[j+1] = min(cost, row[j]+1, prev+1)
		}
	}
	return row[len(b)]
}

// wrapHelp lays text out in lines of at most width columns, the first after
// lead and the rest after indent. It never breaks inside square brackets or
// just after a flag, so a flag stays with its value.
func wrapHelp(lead, indent, text string, width int) string {
	var words []string
	depth := 0
	for _, w := range strings.Fields(text) {
		if n := len(words); depth > 0 || n > 0 && strings.HasPrefix(words[n-1], "--") && !strings.Contains(words[n-1], " ") {
			words[n-1] += " " + w
		} else {
			words = append(words, w)
		}
		depth = max(0, depth+strings.Count(w, "[")-strings.Count(w, "]"))
	}
	var b strings.Builder
	line := lead
	for i, w := range words {
		switch {
		case i == 0:
			line += w
		case utf8.RuneCountInString(line)+1+utf8.RuneCountInString(w) > width:
			b.WriteString(line + "\n")
			line = indent + w
		default:
			line += " " + w
		}
	}
	b.WriteString(strings.TrimRight(line, " ") + "\n")
	return b.String()
}

// needsSubcommand are the commands that do nothing alone, so a bare one
// prints its help.
var needsSubcommand = map[string]bool{"scopes": true, "work": true, "events": true, "executions": true, "waits": true, "artifacts": true, "config": true, "auth": true, "runs": true, "secret": true, "actions": true, "backup": true, "state": true, "container": true, "profile": true}

// helpRequested reports whether args ask for help: --help, -h or -help
// anywhere before a "--", or a leading "help".
func helpRequested(args []string) bool {
	if len(args) > 0 && args[0] == "help" {
		return true
	}
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "--help", "-h", "-help":
			return true
		}
	}
	return false
}

// printHelp writes cmd's help for `open-conduit COMMAND --help`; commands
// with a fuller help of their own print that.
func (o *operator) printHelp(w io.Writer, cmd string, args []string) {
	switch cmd {
	case "service":
		fmt.Fprint(w, serviceHelp)
	case "dev":
		fmt.Fprint(w, devHelp)
	case "try":
		fmt.Fprint(w, tryHelp)
	case "extension":
		fmt.Fprint(w, extensionHelp)
	case "upgrade":
		fmt.Fprint(w, upgradeHelp)
	case "init":
		o.initHelp(w, args)
	default:
		fmt.Fprint(w, commandHelp(cmd))
	}
}

// HelpGroup is one heading of the global help and the commands under it,
// in the order `open-conduit --help` lists them. A command listed under
// several headings belongs to the first.
type HelpGroup struct {
	Title    string
	Commands []string
}

// HelpGroups lists the commands the help documents, for the generated CLI
// reference page (site/src/content/docs/reference/cli.md): each command's
// text is what `open-conduit COMMAND --help` prints.
func HelpGroups() []HelpGroup {
	seen := map[string]bool{}
	var out []HelpGroup
	for _, g := range helpGroups {
		hg := HelpGroup{Title: g.title}
		for _, e := range g.entries {
			if !seen[e.cmd] {
				seen[e.cmd] = true
				hg.Commands = append(hg.Commands, e.cmd)
			}
		}
		out = append(out, hg)
	}
	return out
}
