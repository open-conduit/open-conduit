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

// TestDaemonSpend (#1801): real turns on a key and on plans are added up by day,
// each said to be the one or the other, for whoever may read their scopes, and
// the figures are the same after the daemon is killed. So is what they used of
// each budget (#1834), a plan's turns at what they would have cost.
func TestDaemonSpend(t *testing.T) {
	d := planDrill(t,
		map[string]any{"unit": "usd", "per": "all", "max": 10},
		map[string]any{"unit": "usd", "per": "all", "period": "month", "max": 20},
		map[string]any{"unit": "usd", "per": "scope", "max": 3},
		map[string]any{"unit": "tokens", "per": "work", "scope": "codex", "max": 1000})
	ctx := context.Background()
	priced := strings.Replace(limitClaude, `"result":"ok","session_id":"%s","num_turns":1,"total_cost_usd":0,`, `"result":"ok","session_id":"%s","num_turns":1,"total_cost_usd":0.25,`, 1)
	priced = strings.Replace(priced, `"modelUsage":{}`, `"modelUsage":{"claude-x":{"inputTokens":1000,"outputTokens":200}}`, 1)
	if err := os.WriteFile(filepath.Join(d.root, "claude"), []byte(priced), 0o755); err != nil {
		t.Fatal(err)
	}
	// Both of Codex's lines are the turn's own only if written after it started.
	at := time.Now().Add(time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	d.set("rollout", fmt.Sprintf(`{"timestamp":%[1]q,"type":"turn_context","payload":{"model":"gpt-drill"}}
{"timestamp":%[1]q,"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"limit_id":"codex","primary":{"used_percent":18.0,"window_minutes":300,"resets_at":%[2]d},"secondary":null}}}`, at, d.reset.Unix()))
	d.turn("key", "claude", "api")
	d.turn("plan", "claude", "plan")
	d.turn("plan-again", "claude", "plan")
	d.turn("codex", "codex", "agent")

	// A test that runs over midnight has turns on both days.
	from, to := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly), time.Now().UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	said := func(c *client.Client) string {
		t.Helper()
		u, err := c.Usage(ctx, from, to)
		if err != nil {
			t.Fatal(err)
		}
		turns := map[string]int{}
		var order []string
		for _, x := range u.Days {
			_, priced := x.Amounts["usd"]
			k := fmt.Sprintf("%s/%s %s %s priced=%v", x.ScopeID, x.Binding, x.Attribution["model"], x.Attribution["billing"], priced)
			if turns[k] == 0 {
				order = append(order, k)
			}
			turns[k] += x.Turns
		}
		for i, k := range order {
			order[i] = fmt.Sprintf("%s x%d", k, turns[k])
		}
		return strings.Join(order, "\n")
	}
	const claude = "claude/api claude-x metered priced=true x1\nclaude/plan claude-x plan priced=true x2"
	const codex = "codex/agent gpt-drill plan priced=false x1"
	if got := said(d.c); got != claude+"\n"+codex {
		t.Fatalf("the turns:\n%s\nwant\n%s\n%s", got, claude, codex)
	}
	budgets := func(c *client.Client) string {
		t.Helper()
		u, err := c.Usage(ctx, from, to)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, b := range u.Budgets {
			line := strings.TrimSpace(b.Unit + "/" + b.Per + " " + b.Period)
			if b.Period == "month" {
				// What it has used is left out: the month may end during the test.
				if at, err := time.Parse(time.RFC3339, b.ResetsAt); err != nil || at.Day() != 1 || !at.After(time.Now()) {
					t.Errorf("a month's budget resets at %q", b.ResetsAt)
				}
				b.Counts = nil
			}
			for _, n := range b.Counts {
				line += fmt.Sprintf(" %s=%g", n.ScopeID, n.Used)
			}
			if b.Withheld {
				line += " withheld"
			}
			out = append(out, line)
		}
		return strings.Join(out, "\n")
	}
	const spent = "usd/all =0.75\nusd/all month\nusd/scope claude=0.75\ntokens/work"
	d.until("the turns charged to the budgets", 30*time.Second, func() bool { return budgets(d.c) == spent })
	shown := map[string]string{
		"claude": "usd/all withheld\nusd/all month withheld\nusd/scope claude=0.75",
		"codex":  "usd/all withheld\nusd/all month withheld\nusd/scope\ntokens/work",
		"nosy":   "usd/all withheld\nusd/all month withheld\nusd/scope",
	}
	for scope, want := range map[string]string{"claude": claude, "codex": codex, "nosy": ""} {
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
		if got := budgets(c); got != shown[scope] {
			t.Errorf("who may read %s is shown the budgets\n%s\nwant\n%s", scope, got, shown[scope])
		}
	}
	for _, q := range [][2]string{{"2026-12-02", "2026-12-01"}, {"2024-01-01", "2026-12-01"}, {"today", "2026-12-01"}} {
		if _, err := d.c.Usage(ctx, q[0], q[1]); err == nil || !strings.Contains(err.Error(), "invalid_filter") {
			t.Errorf("from %s to %s: %v", q[0], q[1], err)
		}
	}

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := cli.RunOperator("v", "c", append([]string{"--data-dir", d.state}, args...), cli.Env{Getenv: func(string) string { return "" }, Cwd: d.root}, &out, &errOut); code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, errOut.String())
		}
		return out.String()
	}
	for _, args := range [][]string{{"spend"}, {"spend", "--months", "2"}} {
		got := run(args...)
		if !regexp.MustCompile(`(?m)^MODEL +TURNS +INPUT +CACHED +OUTPUT +PAY AS YOU GO +PLAN, AT API PRICES$`).MatchString(got) || !regexp.MustCompile(`(?m)^claude-x +3 .*\$0\.25 +\$0\.50$`).MatchString(got) || !regexp.MustCompile(`(?m)^gpt-drill +1 .*–$`).MatchString(got) || !strings.Contains(got, "Nobody is charged for a turn on a plan") {
			t.Errorf("%v printed\n%s", args, got)
		}
		if !regexp.MustCompile(`(?m)^\$10\.00 +never +every scope +\$0\.75 +7%$`).MatchString(got) || !regexp.MustCompile(`(?m)^\$20\.00 per month +\d{4}-\d\d-01 00:00 UTC +every scope `).MatchString(got) || !strings.Contains(got, "isn't a bill") {
			t.Errorf("%v printed no budgets, or others\n%s", args, got)
		}
	}
	var printed client.UsageReport
	if err := json.Unmarshal([]byte(run("spend", "--json")), &printed); err != nil || len(printed.Days) < 3 {
		t.Errorf("spend --json printed %+v (%v)", printed, err)
	}

	d.kill()
	d.start("")
	if got := said(d.c); got != claude+"\n"+codex {
		t.Fatalf("after a restart:\n%s", got)
	}
	if got := budgets(d.c); got != spent {
		t.Fatalf("the budgets after a restart:\n%s", got)
	}
}
