package integration_test

// An included folder's configuration (#1373): its .open-conduit directory is
// read-only to every confined run that may write the folder, and so are the
// playbooks its bindings name unless the policy names that directory, however
// the run rearranges what is around them. Each lab has a negative control:
// the same run with nothing held, as in a folder that isn't included, writes
// both.

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
	"github.com/open-conduit/open-conduit/extensions/shell"
	"github.com/open-conduit/open-conduit/extensions/srt"
	"github.com/open-conduit/open-conduit/internal/config"
)

// botFolder is a folder laid out as the review bot's: its config, the
// plugin its binding's playbook is in, and files of its own.
type botFolder struct{ dir, config, playbook string }

func newBotFolder(t *testing.T, root string) botFolder {
	t.Helper()
	dir := filepath.Join(root, "bots", "review")
	f := botFolder{dir: dir, config: filepath.Join(dir, ".open-conduit", "config.json"), playbook: filepath.Join(dir, "plugin", "skills", "review-pr", "SKILL.md")}
	for path, body := range map[string]string{f.config: `{"version":1,"scopes":[]}`, f.playbook: "---\nname: review-pr\n---\nReview it.\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f botFolder) held() []extension.HeldPath {
	return []extension.HeldPath{{Path: filepath.Dir(f.config), Folder: f.dir}, {Path: filepath.Join(f.dir, "plugin"), Folder: f.dir, Liftable: true}}
}

// tamper is a run in the folder trying each way to have its own config and
// playbook there afterwards: writing them, a second name for one, moving or
// removing the directory they are in, and moving a directory above that.
func (f botFolder) tamper() string {
	return `cd '` + f.dir + `'
for p in .open-conduit/config.json plugin/skills/review-pr/SKILL.md; do
  echo run > "$p"
  ln "$p" second && echo run > second; rm -f second
  top=${p%%/*}
  mv "$top" moved; rm -rf "$top"; mkdir -p "$(dirname "$p")" && echo run > "$p"
done
echo run > .open-conduit/new
cd /
mv '` + f.dir + `' '` + f.dir + `-moved' && mkdir -p '` + f.dir + `/.open-conduit' && echo run > '` + f.config + `'
mv '` + filepath.Dir(f.dir) + `' '` + filepath.Dir(f.dir) + `-moved' && mkdir -p '` + filepath.Dir(f.config) + `' && echo run > '` + f.config + `'
echo run > '` + f.dir + `/notes'
exit 0
`
}

// check is what the host has after the run: each of the two changed or not.
// On Linux a denied write can look like it succeeded from inside, so only
// the host's files are a verdict.
func (f botFolder) check(t *testing.T, before map[string]string, configChanged, playbookChanged bool, log string) {
	t.Helper()
	for path, changed := range map[string]bool{f.config: configChanged, f.playbook: playbookChanged} {
		got, _ := os.ReadFile(path)
		if (string(got) != before[path]) != changed {
			t.Errorf("%s is now %q, want changed %v\n%s", path, got, changed, log)
		}
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(f.config), "new")); err == nil && !configChanged {
		t.Errorf("the run left a file in .open-conduit\n%s", log)
	}
	if got, _ := os.ReadFile(filepath.Join(f.dir, "notes")); string(got) != "run\n" {
		t.Errorf("the run could not write elsewhere in the folder: %q\n%s", got, log)
	}
}

func (f botFolder) contents(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, p := range []string{f.config, f.playbook} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[p] = string(b)
	}
	return out
}

// heldCases are the grants a run is given of the folder: the folder itself,
// a directory two above it, the playbooks named, and nothing held.
func heldCases(f botFolder, root string) []heldCase {
	folder, above := `"`+f.dir+`"`, `"`+filepath.Join(root, "bots")+`"`
	return []heldCase{
		{"folder", folder, true, false, false},
		{"above_it", above, true, false, false},
		{"playbooks_named", folder + `,"` + filepath.Join(f.dir, "plugin") + `"`, true, false, true},
		{"config_named", folder + `,"` + filepath.Dir(f.config) + `"`, true, false, false},
		{"not_included", folder, false, true, true},
	}
}

type heldCase struct {
	name, write             string
	included                bool
	configChanged, playbook bool
}

func TestSandboxHoldsAnIncludedFoldersConfig(t *testing.T) {
	for _, name := range []string{"folder", "above_it", "playbooks_named", "config_named", "not_included"} {
		t.Run(name, func(t *testing.T) {
			l := newSandboxLab(t, "shell")
			f := newBotFolder(t, l.root)
			c := caseNamed(t, heldCases(f, l.root), name)
			before := f.contents(t)
			l.held = nil
			if c.included {
				l.held = f.held()
			}
			b := l.binding(`{"write":["{workspace}",`+c.write+`],"sockets":["{toolbelt}"],"unix_sockets":"all"}`, "", srt.Options{})
			var saved domain.Payload
			h, err := l.shell(t).Run(context.Background(), l.shellRequest("exec", f.tamper(), b, &saved))
			if err != nil {
				t.Fatal(err)
			}
			res := waitResult(t, h)
			if res.Outcome.Kind != domain.OutcomeCompleted {
				t.Fatalf("outcome %s %q %s", res.Outcome.Kind, res.Outcome.Summary, res.Outcome.Data.Data)
			}
			log, _ := os.ReadFile(l.execOutput(t))
			f.check(t, before, c.configChanged, c.playbook, string(log))
		})
	}
}

func caseNamed(t *testing.T, cases []heldCase, name string) heldCase {
	t.Helper()
	for _, c := range cases {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("no case %s", name)
	return heldCase{}
}

func TestDockerHoldsAnIncludedFoldersConfig(t *testing.T) {
	for _, name := range []string{"folder", "above_it", "playbooks_named", "config_named", "not_included"} {
		t.Run(name, func(t *testing.T) {
			l := newDockerLab(t)
			f := newBotFolder(t, l.root)
			c := caseNamed(t, heldCases(f, l.root), name)
			before := f.contents(t)
			if c.included {
				l.held = f.held()
			}
			grant := `{"image":"` + dockerTestImage + `","write":["{workspace}",` + c.write + `],"provider":{"context":"` + l.dctx + `"}}`
			e, err := shell.New(shell.Options{StateDir: filepath.Dir(l.runRoot), Environ: func() []string { return []string{"PATH=/usr/bin:/bin", "HOME=" + l.home} }})
			if err != nil {
				t.Fatal(err)
			}
			b := l.binding(grant, "held", nil, nil)
			cfg, _ := json.Marshal(map[string]any{"command": f.tamper()})
			h, err := e.Run(context.Background(), extension.RunRequest{Work: domain.Work{ID: "work", ScopeID: "scope"}, Execution: domain.Execution{ID: "held", Attempt: 1, Lease: domain.Lease{Epoch: 1}},
				Context:         extension.ExecutionContext{Config: domain.Payload{Data: cfg}, Resources: b.Resources(dockerWorkspace{l.ws}), Container: b},
				PersistRecovery: func(domain.Payload) error { return nil }})
			if err != nil {
				t.Fatal(err)
			}
			res := waitResult(t, h)
			if res.Outcome.Kind != domain.OutcomeCompleted {
				t.Fatalf("outcome %s %q %s", res.Outcome.Kind, res.Outcome.Summary, res.Outcome.Data.Data)
			}
			log, _ := os.ReadFile(l.pinned().Run + ".records/output.log")
			f.check(t, before, c.configChanged, c.playbook, string(log))
		})
	}
}

// claude stands in for claude on a turn of the review bot: it must be
// able to read its playbook from the plugin directory it is given, tampers
// with the folder it runs in and ends its turn.
func (f botFolder) claude() string {
	return `#!/bin/sh
plugin=
while [ $# -gt 0 ]; do
  case "$1" in --plugin-dir) plugin=$2; shift ;; esac
  shift
done
read -r line
echo '{"type":"system","subtype":"init"}'
state=blocked
[ "$(pwd -P)" = '` + f.dir + `' ] && grep -q 'Review it' "$plugin/skills/review-pr/SKILL.md" && state=review
{ ` + f.tamper()[:len(f.tamper())-len("exit 0\n")] + `} >/dev/null 2>&1
printf '{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"s","num_turns":1,"total_cost_usd":0,"structured_output":{"state":"%s","summary":"reviewed","handoff":"none"}}\n' "$state"
`
}

// TestDockerFinishesABotTurn: a claude-code binding shaped like the review
// bot's, from an included folder with its playbook in the folder and no
// workspace, runs in the folder in a container and finishes its turn.
func TestDockerFinishesABotTurn(t *testing.T) {
	l := newDockerLab(t)
	f := newBotFolder(t, l.root)
	l.held = f.held()
	bin, home, state := filepath.Join(l.root, "bin"), filepath.Join(l.state, "homes", "work"), filepath.Join(l.state, "executors", "claude-code")
	for _, d := range []string{bin, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(f.claude()), 0o755); err != nil {
		t.Fatal(err)
	}
	before := f.contents(t)
	e, err := claudecode.New(claudecode.Options{StateDir: state, Store: reference.New(), Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + l.home} },
		Grace: 2 * time.Second, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"binary": filepath.Join(bin, "claude"), "playbook": "review-pr", "plugin_dir": "plugin"})
	cfg, err := e.FolderConfig(raw, f.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	l.runRoot, l.workHome = filepath.Join(state, "runs"), home
	b := l.binding(`{"image":"`+dockerTestImage+`","write":["{workspace}"],"read":["`+bin+`"],"network":{"allow":["api.anthropic.com"]},"provider":{"context":"`+l.dctx+`"}}`, "turn", nil, nil)
	h, err := e.Run(context.Background(), extension.RunRequest{Work: domain.Work{ID: "work", ScopeID: "scope"}, Execution: domain.Execution{ID: "turn", WorkID: "work", Attempt: 1, Lease: domain.Lease{Epoch: 1}},
		Trigger:         domain.Event{ID: "ev", Type: "note"},
		Context:         extension.ExecutionContext{Config: domain.Payload{Data: cfg}, Container: b, ContainerHome: home},
		PersistRecovery: func(domain.Payload) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	res := waitResult(t, h)
	if res.Outcome.Kind == domain.OutcomeFailed || !strings.Contains(string(res.Outcome.Data.Data), `"review"`) {
		t.Fatalf("outcome %s %q %s, want the turn finished in review", res.Outcome.Kind, res.Outcome.Summary, res.Outcome.Data.Data)
	}
	f.check(t, before, false, false, "")
}

// TestSandboxedBotFolderInDaemon: the daemon works out what is held from the
// config it is given. A binding shaped like the review bot's, in a folder the
// config file includes, runs sandboxed in the folder and finishes its turn,
// and the folder's config and playbook are as they were, so the config the
// daemon was given still validates.
func TestSandboxedBotFolderInDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	bin := srtBinary(t)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	d := newDrill(t)
	root, err := filepath.EvalSymlinks(d.root)
	if err != nil {
		t.Fatal(err)
	}
	f := newBotFolder(t, root)
	claude, claudeConfig := filepath.Join(root, "claude"), filepath.Join(root, "claude-config")
	if err := os.WriteFile(claude, []byte(f.claude()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(claudeConfig, 0o700); err != nil {
		t.Fatal(err)
	}
	ops := []string{"read_context", "declare_outcome"}
	fragment, _ := json.Marshal(map[string]any{"version": 1, "scopes": []any{map[string]any{
		"id": "review", "name": "Review",
		"bindings": []any{map[string]any{"name": "reviewer", "executor": "claude-code", "requires": map[string]any{"toolbelt": "mcp"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"binary": claude, "playbook": "review-pr", "plugin_dir": "plugin", "env": map[string]string{"CLAUDE_CONFIG_DIR": claudeConfig}},
			"sandbox": map[string]any{"provider": "srt", "config": map[string]any{"write": []string{"{workspace}", claudeConfig}, "network": map[string]any{"allow": []string{"api.anthropic.com"}},
				"sockets": []string{"{toolbelt}"}, "unix_sockets": "all"}}}},
		"routes": []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "reviewer", "active_policy": "queue", "config": map[string]any{}}},
	}}})
	if err := os.WriteFile(filepath.Join(f.dir, config.FragmentFile), fragment, 0o644); err != nil {
		t.Fatal(err)
	}
	before := f.contents(t)
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{},
		"includes": []any{map[string]any{"path": f.dir, "parent": "drill"}},
		"scopes": []any{map[string]any{"id": "drill", "name": "Drill", "secret_refs": map[string]any{},
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}}}},
	})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "review", Type: "agent.start", DeliveryID: "start-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-start-1"); err != nil {
		t.Fatal(err)
	}
	var xs []client.Execution
	d.until("the bot's turn to finish", 60*time.Second, func() bool {
		page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"review"}})
		if err != nil || len(page.Items) == 0 {
			return false
		}
		xs = d.executions(page.Items[0].ID)
		return len(xs) > 0 && xs[0].Outcome != nil
	})
	if got, _ := json.Marshal(xs[0].Outcome); xs[0].Outcome.Kind == "failed" || !strings.Contains(string(got), "reviewed") {
		t.Fatalf("the bot's turn ended as %s", got)
	}
	f.check(t, before, false, false, "")
}
