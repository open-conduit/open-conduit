package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// askingClaude is daemonClaude with two modes more: ask, in which it asks for its
// workspace through the toolbelt's MCP server unless it has one, and ship, in
// which it commits a change there and pushes it. Each run says where it is and
// what a.txt holds there.
func askingClaude(t *testing.T) string {
	t.Helper()
	const at = "case \"$mode\" in\n"
	if strings.Count(daemonClaude, at) != 1 {
		t.Fatal("the fake claude has changed")
	}
	return strings.Replace(daemonClaude, at, `printf '%s|%s|%s|%s\n' "$session" "$resume" "$(pwd -P)" "$(cat a.txt 2>/dev/null || echo none)" >> "$f/ran"
if [ "$mode" = ask ] && [ ! -e a.txt ] && [ ! -e "$f/asked-$(printf %s "$OS_EXECUTION_ID" | tr / _)" ]; then
  : > "$f/asked-$(printf %s "$OS_EXECUTION_ID" | tr / _)"
  cmd=$(sed -n 's/.*"command": "\(.*\)",*$/\1/p' "$mcp")
  ep=$(sed -n 's/.*"OS_ENDPOINT": "\(.*\)",*$/\1/p' "$mcp")
  tf=$(sed -n 's/.*"OS_TOKEN_FILE": "\(.*\)",*$/\1/p' "$mcp")
  printf '%s\n' \
    '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fake","version":"0"}}}' \
    '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
    '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"call","arguments":{"operation":"resource.acquire"}}}' \
    '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"call","arguments":{"operation":"resource.refresh"}}}' \
    | env OS_ENDPOINT="$ep" OS_TOKEN_FILE="$tf" "$cmd" mcp >> "$f/mcp-out"
fi
if [ "$mode" = ship ]; then
  { echo v2-changed > a.txt && git -c user.name=t -c user.email=t@t commit -qam 'change a' && git push -q -u origin HEAD; } > "$f/shipped" 2>&1 || echo failed >> "$f/shipped"
fi
`+at, 1)
}

// ran is one run of the fake claude: its session, whether it resumed it, where
// it ran and what a.txt held there.
type ran struct{ session, resumed, dir, file string }

type onDemandDrill struct {
	*drill
	t     *testing.T
	other string
	turns int
	heard int
}

// newOnDemandDrill is a daemon whose Claude Code binding has its git workspace
// made on demand, with git's config extended by extra.
func newOnDemandDrill(t *testing.T, extra map[string]any) *onDemandDrill {
	t.Helper()
	d := newDrill(t)
	checkout := workspaceRepo(t, d.root)
	binary := filepath.Join(d.root, "claude")
	if err := os.WriteFile(binary, []byte(askingClaude(t)), 0o755); err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(claudeDrillConfig(d.root, binary), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	binding := scope["bindings"].([]any)[0].(map[string]any)
	ops := []string{"read_context", "declare_outcome", "wait", "resource.acquire", "resource.refresh"}
	scope["authorization"].(map[string]any)["operations"], binding["operations"] = ops, ops
	git := map[string]any{"checkout": checkout}
	for k, v := range extra {
		git[k] = v
	}
	binding["resource"] = map[string]any{"provider": "git", "on_demand": true, "config": git}
	binding["config"].(map[string]any)["playbook"] = "work-issue"
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	return &onDemandDrill{drill: d, t: t, other: filepath.Join(d.root, "other")}
}

func (d *onDemandDrill) mode(mode string) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(d.root, "mode"), []byte(mode), 0o600); err != nil {
		d.t.Fatal(err)
	}
}

// turn runs the Work's next turn to its end, over every run it takes, and
// returns those runs and what they were told.
func (d *onDemandDrill) turn() (runs []ran, told string) {
	d.t.Helper()
	before := len(d.ran())
	d.turns++
	id := "turn-" + strconv.Itoa(d.turns)
	if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: "agent.turn", DeliveryID: id, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-"+id); err != nil {
		d.t.Fatal(err)
	}
	d.until(id+" handed back", 60*time.Second, func() bool {
		w, ok := d.work()
		if !ok {
			return false
		}
		x := d.executions(w.ID)
		return len(x) == d.turns && x[d.turns-1].State == "handoff"
	})
	said := readFile(d.t, filepath.Join(d.root, "stdin"))
	told, d.heard = said[d.heard:], len(said)
	return d.ran()[before:], told
}

func (d *onDemandDrill) ran() (out []ran) {
	d.t.Helper()
	raw, err := os.ReadFile(filepath.Join(d.root, "ran"))
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if f := strings.Split(line, "|"); len(f) == 4 {
			out = append(out, ran{f[0], f[1], f[2], f[3]})
		}
	}
	return out
}

// settled is how each ask for the workspace went in the turns so far, as the
// telemetry has it.
func (d *onDemandDrill) settled() string {
	d.t.Helper()
	d.handedBack(d.turns)
	var out []string
	for _, r := range d.recordsNamed("resource.settled", "") {
		out = append(out, strings.TrimSpace(r.Attributes["resource.result"]+" "+r.Attributes["resource.code"]))
	}
	return strings.Join(out, ", ")
}

// TestDaemonMakesAWorkspaceOnDemand: a turn that needs no files starts without
// a workspace and leaves none behind. One that asks for it parks, and goes on
// in the same session in a workspace at the version its Work has been reading,
// though the repository has moved on since. Later turns start there, and can
// commit and push from it.
func TestDaemonMakesAWorkspaceOnDemand(t *testing.T) {
	d := newOnDemandDrill(t, nil)
	first := gitCmd(t, d.other, "rev-parse", "HEAD")
	const none, ready = "You have no workspace yet", "Your workspace is ready"

	d.mode("review")
	runs, told := d.turn()
	if len(runs) != 1 || runs[0].file != "none" || !strings.Contains(told, none) || !strings.Contains(told, "`"+first+"`") {
		t.Fatalf("the first turn ran as %+v and was told:\n%s", runs, told)
	}
	session, private := runs[0].session, runs[0].dir
	made := func() []string {
		dirs, err := filepath.Glob(filepath.Join(d.state, "resources", "git", "workspaces", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return dirs
	}
	if left := made(); len(left) > 0 {
		t.Fatalf("a turn that asked for nothing left %q", left)
	}

	newer := push(t, d.other, "v3")
	d.mode("ask")
	runs, told = d.turn()
	if len(runs) != 2 || runs[0] != (ran{session, "1", private, "none"}) {
		t.Fatalf("the turn that asked ran as %+v, want it to start in %s and once more", runs, private)
	}
	if got := runs[1]; got.session != session || got.resumed != "1" || got.dir == private || got.file != "v2" {
		t.Fatalf("it went on as %+v, want session %s resumed in a workspace at v2", got, session)
	}
	if !strings.Contains(told, ready) || !strings.Contains(told, "/"+filepath.Base(runs[1].dir)+"`") || strings.Contains(told, none) || strings.Contains(told, "is at another version") {
		t.Fatalf("it was told:\n%s", told)
	}
	if !strings.Contains(told, "There is a newer version upstream than your Work is at") || !strings.Contains(told, "`"+newer+"`") {
		t.Errorf("it wasn't told of %s:\n%s", newer, told)
	}
	if at := gitCmd(t, runs[1].dir, "rev-parse", "HEAD"); at != first {
		t.Errorf("the workspace was made at %s, want %s", at, first)
	}
	workspace := runs[1].dir
	if dirs := made(); len(dirs) != 1 || filepath.Base(dirs[0]) != filepath.Base(workspace) {
		t.Errorf("the workspaces are %q, want %s", dirs, workspace)
	}
	if out := readFile(t, filepath.Join(d.root, "mcp-out")); !strings.Contains(out, "End your turn now") || !strings.Contains(out, "authority_released") {
		t.Errorf("the ask was answered with:\n%s", out)
	}

	runs, told = d.turn()
	if len(runs) != 1 || runs[0] != (ran{session, "1", workspace, "v2"}) || strings.Contains(told, ready) {
		t.Fatalf("the next turn ran as %+v and was told:\n%s", runs, told)
	}

	d.mode("ship")
	d.turn()
	if out := readFile(t, filepath.Join(d.root, "shipped")); out != "" {
		t.Fatalf("it couldn't commit and push from its workspace: %s", out)
	}
	branch := gitCmd(t, workspace, "rev-parse", "--abbrev-ref", "HEAD")
	origin := filepath.Join(d.root, "origin.git")
	if got := gitCmd(t, origin, "show", branch+":a.txt"); got != "v2-changed" || gitCmd(t, origin, "rev-parse", branch+"~1") != first {
		t.Errorf("branch %s was pushed with %q in a.txt, on another commit than %s", branch, got, first)
	}
	if got := d.settled(); got != "made" {
		t.Errorf("the asks were settled as %q", got)
	}
}

// TestDaemonGivesInstructionsBeforeAWorkspace: a turn with no workspace starts
// among the project's instructions, and its session is given its additions to
// the playbook once, as they are at the version its Work is reading, though both
// have changed since. In the workspace it has the project's own.
func TestDaemonGivesInstructionsBeforeAWorkspace(t *testing.T) {
	d := newOnDemandDrill(t, nil)
	commit := func(say string) {
		t.Helper()
		for name, text := range map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": say, ".claude/rules/go.md": say, ".open-conduit/playbooks/work-issue.md": "Additions, " + say} {
			path := filepath.Join(d.other, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitCmd(t, d.other, "add", ".")
		gitCmd(t, d.other, "commit", "-qm", say)
		gitCmd(t, d.other, "push", "-q", "origin", "HEAD:main")
	}
	commit("as they were")
	d.mode("review")
	for turn := 1; turn <= 2; turn++ {
		runs, told := d.turn()
		// Read at the newer version, they would have changed, and be given again.
		if len(runs) != 1 || runs[0].file != "none" || strings.Contains(told, "Additions, as they were") != (turn == 1) || strings.Contains(told, "Additions, changed since") {
			t.Fatalf("turn %d ran as %+v and was told:\n%s", turn, runs, told)
		}
		if first := strings.Contains(told, "You have been given the project's own instructions"); first != (turn == 1) {
			t.Errorf("turn %d was told:\n%s", turn, told)
		}
		for name, want := range map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "as they were", ".claude/rules/go.md": "as they were"} {
			if got := readFile(t, filepath.Join(runs[0].dir, name)); got != want {
				t.Errorf("turn %d started with %q in %s, want %q", turn, got, name, want)
			}
		}
		if _, err := os.Stat(filepath.Join(runs[0].dir, "b.txt")); err == nil {
			t.Errorf("turn %d was given the project's other files", turn)
		}
		commit("changed since turn " + strconv.Itoa(turn))
	}
	d.mode("ask")
	runs, told := d.turn()
	if len(runs) != 2 || runs[1].file != "v2" || strings.Contains(told, "changed since") || readFile(t, filepath.Join(runs[1].dir, "AGENTS.md")) != "as they were" {
		t.Fatalf("the turn that asked ran as %+v and was told:\n%s", runs, told)
	}
}

// TestDaemonAnswersAFailedAsk: a workspace that can't be made is an answer to
// the agent that asked, which goes on where it was, and not a failed attempt.
// It may ask again, and gets it once what was wrong is put right.
func TestDaemonAnswersAFailedAsk(t *testing.T) {
	fixed := filepath.Join(t.TempDir(), "fixed")
	d := newOnDemandDrill(t, map[string]any{"setup": "[ -e '" + fixed + "' ] || { echo no such toolchain; exit 1; }"})
	d.mode("ask")
	runs, told := d.turn()
	if len(runs) != 2 || runs[1].file != "none" || runs[1].dir != runs[0].dir || runs[1].resumed != "1" {
		t.Fatalf("the turn ran as %+v, want it to go on where it was", runs)
	}
	if !strings.Contains(told, "Your workspace couldn't be made") || !strings.Contains(told, "no such toolchain") {
		t.Fatalf("it was told:\n%s", told)
	}
	if err := os.WriteFile(fixed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runs, told = d.turn()
	if len(runs) != 2 || runs[0].file != "none" || runs[1].file != "v2" || strings.Contains(told, "couldn't be made") || !strings.Contains(told, "Your workspace is ready") {
		t.Fatalf("asked again, it ran as %+v and was told:\n%s", runs, told)
	}
	if got := d.settled(); got != "failed setup_failed, made" {
		t.Errorf("the asks were settled as %q", got)
	}
}

// TestDaemonRefusesAnAskItCantGrant: a run whose binding gives it no resource,
// or gave it one at launch, is refused by the host and goes on.
func TestDaemonRefusesAnAskItCantGrant(t *testing.T) {
	d := newDrill(t)
	checkout := workspaceRepo(t, d.root)
	ops := []string{"declare_outcome", "resource.acquire"}
	scope := func(id string, resource map[string]any) map[string]any {
		binding := map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"command": "os call resource.acquire > \"$OUT.out\" 2> \"$OUT.err\"\nos outcome completed --summary asked --request-id done > /dev/null\n", "env": map[string]string{"OUT": filepath.Join(d.root, id)}}}
		if resource != nil {
			binding["resource"] = resource
		}
		return map[string]any{"id": id, "name": id, "authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{binding}, "secret_refs": map[string]any{},
			"routes": []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": map[string]any{}}}}
	}
	raw, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{}}, "connections": []any{},
		"scopes": []any{scope("none", nil), scope("launched", map[string]any{"provider": "git", "config": map[string]any{"checkout": checkout, "mode": "work"}})}})
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	for id, want := range map[string]string{"none": "no_resource", "launched": "already_made"} {
		if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: id, Type: "agent.turn", DeliveryID: id, CorrelationKey: &client.Key{Source: "drill", ExternalID: id}}, "submit-"+id); err != nil {
			t.Fatal(err)
		}
		d.until(id+" refused", 60*time.Second, func() bool {
			raw, _ := os.ReadFile(filepath.Join(d.root, id+".err"))
			return strings.Contains(string(raw), want)
		})
	}
}
