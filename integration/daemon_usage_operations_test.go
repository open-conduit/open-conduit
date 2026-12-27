package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// spendClaude is a fake Claude Code whose turns cost what its key's cost file
// says, fail while its key is in broken, and keep the message they started with.
// As the real one does, it gives the totals of the session so far.
var spendClaude = strings.NewReplacer(
	`IFS= read -r line`, `IFS= read -r line
printf '%s\n' "$line" > "$f/asked-$who"
echo turn >> "$f/turns-$session"
n=$(wc -l < "$f/turns-$session" | tr -d ' ')
cost=$(awk "BEGIN { print $n * $(cat "$f/cost-$who") }")
used='"total_cost_usd":'$cost',"modelUsage":{"claude-x":{"inputTokens":'$((n*1000))',"outputTokens":'$((n*200))'}}'
if grep -qx "$who" "$f/broken" 2>/dev/null; then
  echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"a secret the agent read","session_id":"'"$session"'","num_turns":1,'"$used"'}'
  exit 1
fi`,
	`"total_cost_usd":0,"structured_output"`, `'"$used"',"structured_output"`,
	`"summary":"done"`, `"summary":"a secret the agent read"`,
	`,"modelUsage":{}`, ``,
).Replace(limitClaude)

// answeredUsage is as much of the two operations' answers as the test reads.
type answeredUsage struct {
	Schema string
	Data   struct {
		client.UsageReport
		Scopes []string          `json:"scopes"`
		Note   string            `json:"note"`
		Works  int               `json:"work_count"`
		Ran    int               `json:"run_count"`
		Models []client.UsageUse `json:"models"`
		Title  string            `json:"title"`
		Runs   []struct {
			RunID   string            `json:"run_id"`
			WorkID  string            `json:"work_id"`
			ScopeID string            `json:"scope_id"`
			State   string            `json:"state"`
			Reason  string            `json:"reason"`
			Trigger string            `json:"trigger"`
			Uses    []client.UsageUse `json:"uses"`
			Turns   []struct {
				Turn        int                `json:"turn"`
				WokenBy     string             `json:"woken_by"`
				Attribution map[string]string  `json:"attribution"`
				Amounts     map[string]float64 `json:"amounts"`
			} `json:"turns"`
		} `json:"runs"`
	}
}

// TestDaemonUsageOperations (#1934): a scheduled review of what cost the most
// starts on its playbook with where to send the report, and reads what its scope
// and those it was granted used, and nothing of another's: the totals, the
// dearest Work and runs, and one Work turn by turn, failed runs and all, with no
// word an agent wrote. What the review itself cost is in what the next one reads.
func TestDaemonUsageOperations(t *testing.T) {
	d := &limitDrill{drill: newDrill(t)}
	claude := filepath.Join(d.root, "claude")
	if err := os.WriteFile(claude, []byte(spendClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	read := []string{"read_context", "declare_outcome", "usage.report", "usage.work"}
	env := map[string]string{"FAKE_DIR": d.root, "CLAUDE_CONFIG_DIR": filepath.Join(d.root, "claude-config")}
	agent := func(name, secret, playbook string, ops []string) map[string]any {
		return map[string]any{"name": name, "executor": "claude-code", "requires": map[string]any{"toolbelt": "mcp"}, "operations": ops, "secret_names": []string{secret},
			"config": map[string]any{"binary": claude, "env": env, "secret_env": map[string]string{secret: "ANTHROPIC_API_KEY"}, "playbook": playbook, "args": "comment on issue 57"}}
	}
	// ask answers what its scope's agents are answered, call by call.
	ask := map[string]any{"name": "ask", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": read, "secret_names": []string{},
		"config": map[string]any{"command": `while IFS= read -r op && IFS= read -r input; do os call "$op" --data "$input" >> "$FAKE_DIR/answers" 2>&1 || true; echo >> "$FAKE_DIR/answers"; done < "$FAKE_DIR/calls"
os outcome completed --summary asked --request-id done > /dev/null`, "env": map[string]string{"FAKE_DIR": d.root}}}
	scope := func(id string, reads []string, refs map[string]any, ops []string, more map[string]any, bindings ...map[string]any) map[string]any {
		s := map[string]any{"id": id, "name": id, "authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": reads}, "bindings": bindings, "routes": []any{}, "secret_refs": refs}
		for k, v := range more {
			s[k] = v
		}
		return s
	}
	job := map[string]any{
		"extensions": []any{map[string]any{"name": "jobs", "type": "schedule", "secret_names": []any{}, "config": map[string]any{"namespace": "schedule/ops", "scope": "ops", "jobs": []any{map[string]any{"name": "review-spend"}}}}},
		"routes":     []any{map[string]any{"name": "review", "handler": "schedule", "binding": "review", "active_policy": "queue", "config": map[string]any{"jobs": []string{"review-spend"}}}},
	}
	ordinary := []string{"read_context", "declare_outcome"}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}, "secret_store": map[string]any{"scheme": "file"}, "budgets": []any{map[string]any{"unit": "usd", "per": "all", "max": 100}, map[string]any{"unit": "turns", "per": "person", "scope": "ops", "max": 100}}}, "connections": []any{},
		"scopes": []any{
			scope("eng", []string{}, map[string]any{"eng-key": "stored:eng-key"}, ordinary, nil, agent("agent", "eng-key", "-", ordinary)),
			scope("hr", []string{}, map[string]any{"hr-key": "stored:hr-key"}, ordinary, nil, agent("agent", "hr-key", "-", ordinary)),
			scope("ops", []string{"eng"}, map[string]any{"ops-key": "stored:ops-key"}, read, job, agent("review", "ops-key", "review-spend", read), ask),
			scope("nosy", []string{}, map[string]any{}, read, nil, ask),
		},
	})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	for _, s := range []string{"eng", "hr", "ops"} {
		d.secret(s+"-key", "key-"+s)
	}
	d.set("cost-key-eng", "0.5")
	d.set("cost-key-hr", "8")
	d.set("cost-key-ops", "0.25")
	ctx := context.Background()
	n := 0
	asked := func(scope string, calls ...string) []answeredUsage {
		t.Helper()
		n++
		d.set("calls", strings.Join(calls, "\n")+"\n")
		_ = os.Remove(filepath.Join(d.root, "answers"))
		d.turn(fmt.Sprintf("ask-%d", n), scope, "ask")
		raw := readFile(t, filepath.Join(d.root, "answers"))
		if strings.Contains(raw, "a secret the agent read") {
			t.Errorf("an answer has what an agent wrote:\n%s", raw)
		}
		if strings.Contains(raw, "operator:") {
			t.Errorf("an answer says who asked for Work:\n%s", raw)
		}
		var out []answeredUsage
		dec := json.NewDecoder(strings.NewReader(raw))
		for range len(calls) / 2 {
			var a answeredUsage
			if err := dec.Decode(&a); err != nil {
				t.Fatalf("%v answered\n%s\n(%v)", calls, raw, err)
			}
			out = append(out, a)
		}
		return out
	}

	// Nothing is used yet, and the answer says so.
	if got := asked("ops", "usage.report", "{}")[0].Data; got.Note == "" || len(got.Models)+len(got.Work)+len(got.Runs) != 0 || !slices.Equal(got.Scopes, []string{"eng", "ops"}) {
		t.Fatalf("with no use: %+v", got)
	}

	// One Work fails and is tried again; another costs less; hr's costs the most.
	// A test that runs over midnight has turns on both days.
	from, to := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly), time.Now().UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	d.set("broken", "key-eng")
	dear, err := d.c.CreateWork(ctx, client.WorkRequest{ScopeID: "eng", Kind: "drill.work", Binding: "agent", Context: &client.Payload{Schema: "drill.v1", Data: json.RawMessage(`{"title":"Fix the header"}`)}}, "dear")
	if err != nil {
		t.Fatal(err)
	}
	d.until("the dear Work's second failure", 30*time.Second, func() bool {
		u, err := d.c.UsageTop(ctx, from, to, 10)
		return err == nil && len(u.Runs) == 2 && !slices.ContainsFunc(u.Runs, func(r client.UsageRun) bool { return r.State != "failed" })
	})
	d.set("broken", "nobody")
	d.set("cost-key-eng", "0.125")
	d.turn("cheap", "eng", "agent")
	d.turn("private", "hr", "agent")
	private, err := d.c.UsageTop(ctx, from, to, 1)
	if err != nil || len(private.Work) != 1 || private.Work[0].ScopeID != "hr" {
		t.Fatalf("the dearest of all is %+v (%v)", private.Work, err)
	}

	// The review is a job's run, on its playbook, told where the report goes.
	if _, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "schedule.run", DeliveryID: "review-1", CorrelationKey: &client.Key{Source: "schedule/ops", ExternalID: "job/review-spend"}}, "review-1"); err != nil {
		t.Fatal(err)
	}
	d.until("the review's own cost", 30*time.Second, func() bool {
		u, err := d.c.UsageTop(ctx, from, to, 10)
		return err == nil && slices.ContainsFunc(u.Runs, func(r client.UsageRun) bool { return r.ScopeID == "ops" })
	})
	if got := readFile(t, filepath.Join(d.root, "asked-key-ops")); !strings.Contains(got, "/open-conduit:review-spend comment on issue 57") {
		t.Errorf("the review started with\n%s", got)
	}

	days := fmt.Sprintf(`"from":%q,"to":%q`, from, to)
	got := asked("ops",
		"usage.report", "{"+days+"}",
		"usage.report", "{"+days+`,"scope":"eng","top":1,"by_day":true}`,
		"usage.work", "{"+days+`,"work":"`+dear.Work.ID+`"}`)
	whole, eng, opened := got[0], got[1], got[2]
	cost := func(u client.UsageUse) string {
		return fmt.Sprintf("%s x%d $%v", u.Attribution["model"], u.Turns, u.Amounts["usd"])
	}
	if whole.Schema != "core.usage.report.v1" || len(whole.Data.Models) != 1 || cost(whole.Data.Models[0]) != "claude-x x4 $1.375" || whole.Data.Note != "" || len(whole.Data.Days) != 0 {
		t.Errorf("the whole of it: %+v", whole)
	}
	var works []string
	for _, w := range whole.Data.Work {
		works = append(works, fmt.Sprintf("%s %q in %d: %s", w.ScopeID, w.Title, w.Runs, cost(w.Uses[0])))
	}
	if want := []string{`eng "Fix the header" in 2: claude-x x2 $1`, `ops "review-spend" in 1: claude-x x1 $0.25`, `eng "" in 1: claude-x x1 $0.125`}; !slices.Equal(works, want) {
		t.Errorf("the dearest Work, the review among it:\n%s\nwant\n%s", strings.Join(works, "\n"), strings.Join(want, "\n"))
	}
	if len(whole.Data.Budgets) != 1 || !whole.Data.Budgets[0].Withheld {
		t.Errorf("a budget that counts scopes the agent may not read: %+v", whole.Data.Budgets)
	}
	// The budget on each person (#1933) in its own scope isn't among them, though
	// it has counted somebody.
	if u, err := d.c.UsagePerson(ctx, "operator:local"); err != nil || len(u.Budgets) != 1 || len(u.Budgets[0].Counts) != 1 || u.Budgets[0].Counts[0].Used == 0 {
		t.Errorf("the person's own budget: %+v (%v)", u.Budgets, err)
	}
	if !slices.Equal(eng.Data.Scopes, []string{"eng"}) || len(eng.Data.Work) != 1 || len(eng.Data.Runs) != 1 || eng.Data.Works != 2 || eng.Data.Ran != 3 || eng.Data.Runs[0].WorkID != dear.Work.ID || cost(eng.Data.Models[0]) != "claude-x x3 $1.125" || len(eng.Data.Days) == 0 {
		t.Errorf("one scope: %+v", eng)
	}
	if opened.Schema != "core.usage.work.v1" || opened.Data.Title != "Fix the header" || len(opened.Data.Runs) != 2 {
		t.Fatalf("the Work: %+v", opened)
	}
	for _, r := range opened.Data.Runs {
		if r.State != "failed" || r.Reason == "" || r.Trigger == "" || len(r.Turns) != 1 || r.Turns[0].WokenBy == "" || r.Turns[0].Amounts["usd"] != 0.5 || r.Turns[0].Amounts["output_tokens"] != 200 || r.Turns[0].Attribution["model"] != "claude-x" || cost(r.Uses[0]) != "claude-x x1 $0.5" {
			t.Errorf("a run of it: %+v", r)
		}
	}
	if one := asked("ops", "usage.work", "{"+days+`,"work":"`+dear.Work.ID+`","run":"`+opened.Data.Runs[1].RunID+`"}`)[0]; len(one.Data.Runs) != 1 || one.Data.Runs[0].RunID != opened.Data.Runs[1].RunID {
		t.Errorf("one run: %+v", one)
	}

	// Neither a scope nor a Work it wasn't granted is read, nor said to exist.
	refused := func(scope, op, input, code string) string {
		t.Helper()
		n++
		d.set("calls", op+"\n"+input+"\n")
		_ = os.Remove(filepath.Join(d.root, "answers"))
		d.turn(fmt.Sprintf("ask-%d", n), scope, "ask")
		raw := readFile(t, filepath.Join(d.root, "answers"))
		if !strings.Contains(raw, code) {
			t.Errorf("%s %s in %s answered %s, want %s", op, input, scope, raw, code)
		}
		return raw
	}
	refused("ops", "usage.report", `{"scope":"hr"}`, "scope_not_granted")
	there := refused("ops", "usage.work", "{"+days+`,"work":"`+private.Work[0].WorkID+`"}`, "no_such_work")
	if absent := refused("ops", "usage.work", "{"+days+`,"work":"work/none"}`, "no_such_work"); absent != there {
		t.Errorf("Work it may not read is refused with %s and Work that isn't there with %s", there, absent)
	}
	for _, input := range []string{`{"top":16}`, `{"from":"yesterday"}`, `{"from":"2026-12-02","to":"2026-12-01"}`, `{"days":7}`} {
		refused("ops", "usage.report", input, "invalid_input")
	}
	refused("ops", "usage.work", `{}`, "invalid_input")
	if got := asked("nosy", "usage.report", "{"+days+"}")[0].Data; got.Note == "" || len(got.Models)+len(got.Work)+len(got.Runs) != 0 || !slices.Equal(got.Scopes, []string{"nosy"}) {
		t.Errorf("an agent granted no other scope reads %+v", got)
	}
}
