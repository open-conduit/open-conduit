package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli"
)

// planCodex is a fake Codex whose session file gets the lines in rollout.
const planCodex = `#!/bin/sh
case "$1" in --version) echo "codex-cli 0.177.1"; exit 0 ;; esac
cat > /dev/null
echo '{"type":"thread.started","thread_id":"thread-1"}'
echo '{"type":"turn.started"}'
day="$CODEX_HOME/sessions/2026/12/25"
mkdir -p "$day"
cat "$FAKE_DIR/rollout" >> "$day/rollout-2026-12-25T00-00-00-thread-1.jsonl"
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"state\":\"finished\",\"summary\":\"done\",\"handoff\":\"\",\"report\":\"\"}"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}'
`

// planDrill is a daemon whose one team, claude, has an agent on a Claude plan
// and one on an API key, and whose other, codex, has one on a Codex login. Two
// teams under claude inherit its agents: same as they are, and own with a plan
// of its own behind the secret's name. budgets are its settings.budgets. A job in each of ops, which reads
// claude's scope, and nosy, which reads no other, asks for the plans.
func planDrill(t *testing.T, budgets ...map[string]any) *limitDrill {
	t.Helper()
	d := &limitDrill{drill: newDrill(t), reset: time.Now().Add(50 * time.Hour).Truncate(time.Second)}
	claude, codex := filepath.Join(d.root, "claude"), filepath.Join(d.root, "codex")
	for path, script := range map[string]string{claude: limitClaude, codex: planCodex} {
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ops := []string{"read_context", "declare_outcome", "plan.usage"}
	agent := func(name, executor string, secrets map[string]string, config map[string]any) map[string]any {
		names := []string{}
		for s := range secrets {
			names = append(names, s)
		}
		config["playbook"], config["secret_env"] = "-", secrets
		return map[string]any{"name": name, "executor": executor, "requires": map[string]any{"toolbelt": "mcp"}, "operations": []string{"read_context", "declare_outcome"}, "secret_names": names, "config": config}
	}
	env := map[string]string{"FAKE_DIR": d.root, "CLAUDE_CONFIG_DIR": filepath.Join(d.root, "claude-config"), "CODEX_HOME": filepath.Join(d.root, "codex-home")}
	ask := func(id string) map[string]any {
		return map[string]any{"name": "ask", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []string{},
			"config": map[string]any{"command": "os call plan.usage > \"$OUT\"\nos outcome completed --summary asked --request-id done > /dev/null\n", "env": map[string]string{"OUT": filepath.Join(d.root, "asked-"+id)}}}
	}
	scope := func(id string, reads []string, refs map[string]any, bindings ...map[string]any) map[string]any {
		return map[string]any{"id": id, "name": id, "authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": reads}, "bindings": append([]map[string]any{}, bindings...), "routes": []any{}, "secret_refs": refs}
	}
	under := func(parent string, scope map[string]any) map[string]any { scope["parent"] = parent; return scope }
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{}, "secret_store": map[string]any{"scheme": "file"}, "budgets": append([]map[string]any{}, budgets...)}, "connections": []any{},
		"scopes": []any{
			scope("claude", []string{}, map[string]any{"claude-plan": "stored:claude-plan", "claude-key": "stored:claude-key"},
				agent("plan", "claude-code", map[string]string{"claude-plan": "CLAUDE_CODE_OAUTH_TOKEN"}, map[string]any{"binary": claude, "env": env}),
				agent("api", "claude-code", map[string]string{"claude-key": "ANTHROPIC_API_KEY"}, map[string]any{"binary": claude, "env": env})),
			under("claude", scope("same", []string{}, map[string]any{})),
			under("claude", scope("own", []string{}, map[string]any{"claude-plan": "stored:own-plan"})),
			scope("codex", []string{}, map[string]any{}, agent("agent", "codex", map[string]string{}, map[string]any{"binary": codex, "env": env})),
			scope("ops", []string{"claude"}, map[string]any{}, ask("ops")),
			scope("nosy", []string{}, map[string]any{}, ask("nosy")),
		},
	})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	d.secret("claude-plan", "plan-one")
	d.secret("claude-key", "key-one")
	d.secret("own-plan", "plan-own")
	return d
}

// turn runs Work on a binding until it completes.
func (d *limitDrill) turn(name, scope, binding string) {
	d.t.Helper()
	w, err := d.c.CreateWork(context.Background(), client.WorkRequest{ScopeID: scope, Kind: "drill.work", Binding: binding}, "turn-"+name)
	if err != nil {
		d.t.Fatal(err)
	}
	d.until(name+" completed", 30*time.Second, func() bool {
		got, err := d.c.Work(context.Background(), w.Work.ID)
		return err == nil && got.State == "completed"
	})
}

func planSaid(p client.PlanUsage) string {
	var out []string
	for _, a := range p.Accounts {
		s := a.Account + " (" + a.Agent + ")"
		for _, b := range a.Bindings {
			s += " " + b.ScopeID + "/" + b.Name
		}
		for _, w := range a.Windows {
			s += " | " + w.ID + " " + w.Name
			if w.UsedPercent != nil {
				s += fmt.Sprintf(" %v%%", *w.UsedPercent)
			}
			if w.ResetsAt != "" {
				s += " resets " + w.ResetsAt
			}
			if w.LengthSeconds != 0 {
				s += fmt.Sprintf(" of %ds", w.LengthSeconds)
			}
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

// TestPlanUsage (#1405): what turns on a plan are told of it is kept for the
// account they signed in with, and read by a person, a program and an agent,
// each of the scopes they may read and no other.
func TestPlanUsage(t *testing.T) {
	d := planDrill(t)
	ctx := context.Background()
	resets, at := d.reset.Unix(), d.reset.UTC().Format(time.RFC3339Nano)
	said := func(c *client.Client) string {
		t.Helper()
		p, err := c.PlanUsage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return planSaid(p)
	}
	event := func(info string) { d.set("figures-plan-one", `{"type":"rate_limit_event","rate_limit_info":`+info+`}`) }

	// An API key's turn is told of no plan, nor is a plan's by an old Claude.
	d.turn("key", "claude", "api")
	d.turn("untold", "claude", "plan")
	if got, err := d.c.PlanUsage(ctx); err != nil || got.Accounts == nil || len(got.Accounts) != 0 {
		t.Fatalf("with no figures: %+v (%v), want an empty list", got, err)
	}

	event(fmt.Sprintf(`{"status":"allowed","unifiedWindows":{"seven_day":{"utilization":0.62,"resetsAt":%[1]d}},"usageScopes":{"others":{"264d05e766ec":{"utilization":0.47,"resets_at":%[1]d}}}}`, resets))
	d.turn("told", "claude", "plan")
	plan := func(week string) string {
		return "claude-plan (Claude Code) claude/plan | seven_day week " + week + " resets " + at + " of 604800s | 264d05e766ec another limit on this plan 47% resets " + at
	}
	if got := said(d.c); got != plan("62%") {
		t.Fatalf("after a turn on the plan:\n got %s\nwant %s", got, plan("62%"))
	}

	// A turn that fails was told too; figures nobody can read cost no turn.
	event(fmt.Sprintf(`{"unifiedWindows":{"seven_day":{"utilization":0.63,"resetsAt":%[1]d}},"usageScopes":{"others":{"264d05e766ec":{"utilization":0.47,"resets_at":%[1]d}}}}`, resets))
	d.set("broken", "plan-one")
	failed, err := d.c.CreateWork(ctx, client.WorkRequest{ScopeID: "claude", Kind: "drill.work", Binding: "plan"}, "failed")
	if err != nil {
		t.Fatal(err)
	}
	d.until("the failed turn's figures", 30*time.Second, func() bool { return said(d.c) == plan("63%") })
	if w := d.get(failed.Work.ID); w.State == "completed" {
		t.Fatalf("the turn that was to fail is %s", w.State)
	}
	d.set("broken", "nobody")
	event(`{"unifiedWindows":{"seven_day":{"utilization":"lots","resetsAt":{}},"five_hour":9},"usageScopes":[]}`)
	d.turn("odd", "claude", "plan")
	if got := said(d.c); got != plan("63%") {
		t.Fatalf("after figures nobody can read:\n got %s\nwant %s", got, plan("63%"))
	}

	// A team that inherits the agent is on its account, unless the secret is
	// another there: that account is shown too, with the team's own agent.
	d.turn("inherited", "same", "plan")
	if got := said(d.c); got != plan("63%") {
		t.Fatalf("an inherited agent on the same account:\n got %s\nwant %s", got, plan("63%"))
	}
	d.set("figures-plan-own", fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.07,"resetsAt":%d}}}}`, resets))
	d.turn("overridden", "own", "plan")
	own := "claude-plan (Claude Code) own/plan | five_hour 5 hours 7% resets " + at + " of 18000s"
	if got := said(d.c); got != plan("63%")+"\n"+own {
		t.Fatalf("an inherited agent on an account of its own:\n got %s\nwant %s\n%s", got, plan("63%"), own)
	}
	d.secret("own-plan", "plan-one")
	if got := said(d.c); got != plan("63%") {
		t.Fatalf("once that team is on the first account:\n got %s\nwant %s", got, plan("63%"))
	}
	d.secret("own-plan", "plan-elsewhere")

	// Codex's, from its session file: first with no figures, then with them.
	line := func(limits string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":%s}}`, time.Now().Add(time.Minute).UTC().Format("2006-01-02T15:04:05.000Z"), limits)
	}
	d.set("rollout", line("null"))
	d.turn("codex-untold", "codex", "agent")
	if got := said(d.c); got != plan("63%") {
		t.Fatalf("a Codex turn with no figures:\n%s", got)
	}
	d.set("rollout", line(fmt.Sprintf(`{"limit_id":"codex","primary":{"used_percent":18.0,"window_minutes":300,"resets_at":%d},"secondary":null}`, resets)))
	d.turn("codex-told", "codex", "agent")
	codex := "Codex login (Codex) codex/agent | primary 5 hours 18% resets " + at + " of 18000s"
	if got := said(d.c); got != codex+"\n"+plan("63%") && got != plan("63%")+"\n"+codex {
		t.Fatalf("both accounts:\n%s", got)
	}

	// Someone who may read one team's scope sees its account alone.
	for scope, want := range map[string]string{"claude": plan("63%"), "codex": codex, "nosy": ""} {
		issued, err := d.c.IssueOperator(ctx, client.OperatorRequest{Name: "vera-" + scope, Grants: []client.Grant{{Scope: scope, Role: "view"}}})
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New("unix://"+filepath.Join(d.state, "management.sock"), issued.Token)
		if err != nil {
			t.Fatal(err)
		}
		if got := said(c); got != want {
			t.Errorf("who may read %s sees\n%s\nwant\n%s", scope, got, want)
		}
	}
	// So does an agent: its own scope, and those it may read.
	for scope, want := range map[string]string{"ops": plan("63%"), "nosy": ""} {
		d.turn("ask-"+scope, scope, "ask")
		var out struct {
			Schema string
			Data   client.PlanUsage
		}
		raw := readFile(t, filepath.Join(d.root, "asked-"+scope))
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Schema != "core.plan.usage.v1" || planSaid(out.Data) != want {
			t.Errorf("an agent in %s is answered %s (%v)\nwant %s", scope, raw, err, want)
		}
	}

	// The CLI's line, and its --json.
	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := cli.RunOperator("v", "c", append([]string{"--data-dir", d.state}, args...), cli.Env{Getenv: func(string) string { return "" }, Cwd: d.root}, &out, &errOut); code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, errOut.String())
		}
		return out.String()
	}
	if got := run("plan-usage"); !regexp.MustCompile(`(?m)^claude-plan   week 63%, resets \w{3} \d\d:\d\d   another limit on this plan 47%, resets \w{3} \d\d:\d\d   read (just now|1 minute ago|\d minutes ago)\n  Claude Code: claude/plan$`).MatchString(got) {
		t.Errorf("plan-usage printed\n%s", got)
	}
	var printed client.PlanUsage
	if err := json.Unmarshal([]byte(run("plan-usage", "--json")), &printed); err != nil || !strings.Contains(planSaid(printed), plan("63%")) {
		t.Errorf("plan-usage --json printed %+v (%v)", printed, err)
	}

	// A reading outlives the daemon, and goes with its credential.
	d.kill()
	d.start("")
	if got := said(d.c); !strings.Contains(got, plan("63%")) {
		t.Fatalf("after a restart:\n%s", got)
	}
	d.secret("claude-plan", "plan-two")
	if got := said(d.c); got != codex {
		t.Fatalf("after its credential was replaced:\n%s\nwant\n%s", got, codex)
	}
}
