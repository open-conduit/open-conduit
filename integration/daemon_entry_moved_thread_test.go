package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// TestDaemonMovedEntryTellsAThreadWaitingOnAPull moves a GitHub entry to
// another scope while a Slack thread's agent waits on a pull request it opened,
// and the Slack entry stays (#1662). The checked config says which Work loses
// its news, the thread's agent is woken to tell the person waiting, once, and
// the thread goes on: its next message still reaches the agent. A scheduled job
// that opened a pull request too has the same in its history and no extra run.
func TestDaemonMovedEntryTellsAThreadWaitingOnAPull(t *testing.T) {
	gh := githubtest.New("octo/widgets", "tok")
	defer gh.Close()
	// The daemon runs on real time. By the fake's own clock, which starts well
	// behind, a pull request opened now would have gone without checks for longer
	// than no_checks_minutes, and a scan would wake its agent to say so.
	gh.Advance(time.Since(gh.Now()))
	slack := slacktest.New("T0TEAM", "xoxb-test")
	defer slack.Close()
	slack.AddAppToken("xapp-test")
	slack.SetClock(time.Now().Add(-time.Minute))
	slack.Join("C0SUPPORT", "UBOB")
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	gh.AddCommit("fix", githubtest.Commit{SHA: "abc1234def"})
	gh.AddCommit("report", githubtest.Commit{SHA: "fed4321cba"})
	thread := slack.Post("C0SUPPORT", "UALICE", "The header wobbles")

	d := newDrill(t)
	out := t.TempDir()
	agent := `set -e
echo "$OS_TRIGGER_TYPE" >> "$OUT/thread"
case "$OS_TRIGGER_TYPE" in
` + domain.TypeSourceUnheard + `)
  os call slack.reply --data '{"text":"I can no longer follow the pull request."}' --request-id lost >/dev/null
  os outcome handoff --summary told --request-id done >/dev/null ;;
*)
  if [ "$(wc -l < "$OUT/thread")" -gt 1 ]; then
    os call slack.reply --data '{"text":"Still here."}' --request-id again >/dev/null
    os outcome handoff --summary replied --request-id done >/dev/null
    exit 0
  fi
  n=$(os call github.pr.create --data '{"title":"Fix the header","body":"It wobbled.","head":"fix"}' --request-id pr | tr -d ' \n' | sed 's/.*"number":\([0-9]*\).*/\1/')
  os call github.wait --data "{\"conditions\":[\"pr:$n:merged\"],\"reason\":\"the fix to merge\"}" --request-id wait >/dev/null ;;
esac
`
	job := `set -e
echo "$OS_TRIGGER_TYPE" >> "$OUT/job"
os call github.pr.create --data '{"title":"The report","body":"Weekly.","head":"report"}' --request-id pr >/dev/null
os outcome completed --summary reported --request-id done >/dev/null
`
	ops := []string{"read_context", "declare_outcome", "wait", "slack.reply", "github.pr.create", "github.wait"}
	binding := func(name, script string) map[string]any {
		return map[string]any{"name": name, "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"command": script, "env": map[string]string{"OUT": out}}}
	}
	const jobs = "schedule/support"
	conf := func(githubIn string) []byte {
		scope := func(id string) map[string]any {
			s := map[string]any{"id": id, "name": id,
				"authorization": map[string]any{"connections": []string{"github", "slack"}, "operations": ops, "read_scopes": []any{}},
				"bindings":      []any{binding("agent", agent), binding("job", job)},
				"routes":        []any{map[string]any{"name": "issues", "handler": "github", "binding": "agent", "active_policy": "queue", "config": map[string]any{}}},
				"extensions":    []any{}}
			if id == githubIn {
				s["extensions"] = []any{map[string]any{"name": "widgets", "type": "github", "connection": "github", "secret_names": []any{},
					"config": map[string]any{"namespace": "github/widgets", "scope": id, "repo": "octo/widgets"}}}
			}
			return s
		}
		support := scope("support")
		support["routes"] = append(support["routes"].([]any),
			map[string]any{"name": "threads", "handler": "slack", "binding": "agent", "active_policy": "queue", "config": map[string]any{}},
			map[string]any{"name": "jobs", "handler": "schedule", "binding": "job", "active_policy": "queue", "config": map[string]any{}})
		support["extensions"] = append(support["extensions"].([]any),
			map[string]any{"name": "helpdesk", "type": "slack", "connection": "slack", "secret_names": []any{}, "config": slackEntry(map[string]any{"claim_from": "all"})},
			map[string]any{"name": "jobs", "type": "schedule", "secret_names": []any{}, "config": map[string]any{"namespace": jobs, "scope": "support", "jobs": []any{map[string]any{"name": "report"}}}})
		b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"reconcile_seconds": 3600, "retry_delays_seconds": []int{}},
			"connections": []any{
				map[string]any{"id": "github", "type": "github", "config": map[string]any{"api_url": gh.URL}, "secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}},
				map[string]any{"id": "slack", "type": "slack", "config": map[string]any{"api_url": slack.URL},
					"secret_refs": map[string]any{"bot_token": "env:OC_TEST_SLACK_BOT_TOKEN", "app_token": "env:OC_TEST_SLACK_APP_TOKEN"}}},
			"scopes": []any{support, scope("code")}})
		return b
	}
	if err := os.WriteFile(d.config, conf("support"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	work := func(kind string) client.Work {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"support"}, "limit": {"200"}})
		if err != nil {
			return client.Work{}
		}
		for _, w := range page.Items {
			if w.Kind == kind {
				return w
			}
		}
		return client.Work{}
	}
	if _, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "support", Type: "schedule.run", DeliveryID: "report-1", CorrelationKey: &client.Key{Source: jobs, ExternalID: sc.JobKey("report")}}, "submit-report-1"); err != nil {
		t.Fatal(err)
	}
	const pulls = 2
	attached := func() int {
		return len(gateEvents(d.c, url.Values{"scope_id": {"support"}, "type": {"github.pull_request.owned"}}))
	}
	d.until("the thread's agent to wait on its pull request, and the job to finish", 60*time.Second, func() bool {
		return work(sl.WorkKind).State == "waiting" && work(sc.WorkKind).State == "ready" && attached() == pulls && len(lines(filepath.Join(out, "job"))) == 1
	})
	// The scan at the start may come before the pull requests or after them, so
	// scan again: what the entry reads of them before it moves is no news.
	s, err := d.c.Scope(ctx, "support")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ReconcileScope(ctx, "support", s.Revision, "before-the-move"); err != nil {
		t.Fatal(err)
	}
	d.until("the pull requests to be read", 60*time.Second, func() bool {
		return len(gateEvents(d.c, url.Values{"scope_id": {"support"}, "type": {"github.pull_request.open"}})) == pulls
	})
	d.settle()
	conversation, report := work(sl.WorkKind), work(sc.WorkKind)

	for text, want := range map[string][]string{string(conf("support")): nil, string(conf("code")): {conversation.ID, report.ID}} {
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(text))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, w := range v.UnheardWork {
			if w.ScopeID != "support" || w.Source != "github/widgets" {
				t.Fatalf("a checked config says %+v", w)
			}
			got = append(got, w.WorkID)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) || len(v.EndsWork) != 0 {
			t.Fatalf("a checked config leaves %v without news and ends %+v, want %v and none", got, v.EndsWork, want)
		}
	}
	file := filepath.Join(d.root, "next.json")
	if err := os.WriteFile(file, conf("code"), 0o600); err != nil {
		t.Fatal(err)
	}
	said, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "config", "apply", file).CombinedOutput()
	if err != nil || !strings.Contains(string(said), "This apply leaves 2 unfinished Work without news it follows") || !strings.Contains(string(said), conversation.ID+" in scope support (no longer hears from github/widgets)") {
		t.Fatalf("config apply: %v\n%s", err, said)
	}
	replies := func() (texts []string) {
		for _, m := range slack.AgentReplies("C0SUPPORT", thread) {
			texts = append(texts, m.Text)
		}
		return texts
	}
	lost := []string{"I can no longer follow the pull request."}
	d.until("the thread to be told", 60*time.Second, func() bool { return slices.Equal(replies(), lost) })

	// A restart tells nobody again, and the thread still hears its people.
	d.kill()
	d.start("")
	slack.SetClock(time.Now().Add(-10 * time.Second))
	slack.Reply("C0SUPPORT", thread, "UALICE", "Thanks, I'll watch it")
	s, err = d.c.Scope(ctx, "support")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ReconcileScope(ctx, "support", s.Revision, "after-the-move"); err != nil {
		t.Fatal(err)
	}
	d.until("the thread's next message answered", 60*time.Second, func() bool { return slices.Equal(replies(), append(slices.Clone(lost), "Still here.")) })
	d.settle()
	if got := lines(filepath.Join(out, "job")); len(got) != 1 {
		t.Fatalf("the job ran for %v, want its one run", got)
	}
	told := map[string]int{}
	for _, e := range gateEvents(d.c, url.Values{"scope_id": {"support"}, "type": {domain.TypeSourceUnheard}}) {
		if !strings.Contains(string(e.Data.Data), `"pr/`) {
			t.Errorf("told of %s", e.Data.Data)
		}
		told[e.WorkID]++
	}
	if fmt.Sprint(told) != fmt.Sprint(map[string]int{conversation.ID: 1, report.ID: 1}) {
		t.Fatalf("told %v, want the thread and the job once each", told)
	}
}
