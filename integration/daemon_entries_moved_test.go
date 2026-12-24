package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/bitbucket/bitbuckettest"
	"github.com/open-conduit/open-conduit/extensions/jira/jiratest"
	"github.com/open-conduit/open-conduit/extensions/linear/lineartest"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// entriesMoved is the services' URLs for TestDaemonEntriesFollowAnApply.
type entriesMoved struct{ slack, linear, jira, bitbucket, release string }

// config is a generation of the given scopes, each "<scope>=<of>": it has a
// Slack, Linear, Jira, Bitbucket and schedule entry whose namespaces and what
// they read (a channel, a team, a project, jobs) are named after of, so an
// entry moves with everything but its scope. With no "<of>" a scope has no
// entry, and stays because a scope with open Work can't be removed. The jobs
// of "gone" run until the release file exists.
func (m entriesMoved) config(ids ...string) []byte {
	ops := []string{"read_context", "declare_outcome", "slack.reply"}
	done := `os outcome completed --summary fixed --schema core.turn.v1 --data '{"status":"done"}' --request-id done >/dev/null`
	reply := `os call slack.reply --data '{"text":"Looking into it."}' --request-id ack >/dev/null && os outcome handoff --summary replied --request-id done >/dev/null`
	binding := func(name, command string) any {
		return map[string]any{"name": name, "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"command": command, "env": map[string]string{"RELEASE": m.release}}}
	}
	route := func(typ, binding string) any {
		return map[string]any{"name": typ, "handler": typ, "binding": binding, "active_policy": "queue", "config": map[string]any{}}
	}
	scopes := []any{}
	for _, id := range ids {
		id, of, _ := strings.Cut(id, "=")
		job := done
		if of == "gone" {
			job = `while [ ! -e "$RELEASE" ]; do sleep 0.05; done; ` + done
		}
		upper := strings.ToUpper(of)
		entry := func(typ, conn, namespace string, config map[string]any) any {
			config["namespace"], config["scope"], config["webhook_secret"] = namespace, id, "hook"
			e := map[string]any{"name": typ, "type": typ, "secret_names": []string{"hook"}, "config": config}
			if conn != "" {
				e["connection"] = conn
			}
			return e
		}
		slack := map[string]any{"name": "slack", "type": "slack", "connection": "slack", "secret_names": []any{},
			"config": map[string]any{"namespace": "slack/" + of, "scope": id, "team": "T0TEAM", "channels": []string{"C0" + upper}, "bot_user_id": "UBOT"}}
		scope := map[string]any{
			"id": id, "name": id,
			"authorization": map[string]any{"connections": []string{"slack", "linear", "jira", "bitbucket"}, "operations": ops, "read_scopes": []any{}},
			"bindings":      []any{binding("fix", done), binding("reply", reply), binding("job", job)},
			"secret_refs":   map[string]any{"hook": "env:OC_TEST_HOOK_SECRET"},
		}
		scopes = append(scopes, scope)
		if of == "" {
			continue
		}
		scope["routes"] = []any{route("slack", "reply"), route("linear", "fix"), route("jira", "fix"), route("bitbucket", "fix"), route("schedule", "job")}
		scope["extensions"] = []any{slack,
			entry("linear", "linear", "linear/"+of, map[string]any{"teams": []string{upper}, "manage_webhook": true}),
			entry("jira", "jira", "jira/"+of, map[string]any{"projects": []string{upper}, "manage_webhook": true}),
			entry("bitbucket", "bitbucket", "bitbucket/"+of, map[string]any{"repo": "acme/app", "manage_webhook": true,
				"tracker": map[string]any{"namespace": "jira/" + of, "keys": []string{upper}}}),
			entry("schedule", "", "schedule/"+of, map[string]any{"jobs": []any{
				map[string]any{"name": "yearly", "cron": "0 0 1 1 *"},
				map[string]any{"name": "hourly", "every_minutes": 60},
				map[string]any{"name": "poke", "on": map[string]any{"webhook": true}},
			}}),
		}
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"reconcile_seconds": 3600},
		"connections": []any{
			map[string]any{"id": "slack", "type": "slack", "config": map[string]any{"api_url": m.slack}, "secret_refs": map[string]any{"bot_token": "env:OC_TEST_SLACK_BOT_TOKEN", "app_token": "env:OC_TEST_SLACK_APP_TOKEN"}},
			map[string]any{"id": "linear", "type": "linear", "config": map[string]any{"api_url": m.linear}, "secret_refs": map[string]any{"token": "env:OC_TEST_LINEAR_TOKEN"}},
			map[string]any{"id": "jira", "type": "jira", "config": map[string]any{"base_url": m.jira, "email": "me@example.com"}, "secret_refs": map[string]any{"token": "env:OC_TEST_JIRA_TOKEN"}},
			map[string]any{"id": "bitbucket", "type": "bitbucket", "config": map[string]any{"api_url": m.bitbucket, "username": "me@example.com"}, "secret_refs": map[string]any{"token": "env:OC_TEST_BB_TOKEN"}},
		},
		"scopes": scopes})
	return b
}

// TestDaemonEntriesFollowAnApply applies one generation that removes a scope's
// Slack, Linear, Jira, Bitbucket and schedule entries, and moves another
// scope's five to a new scope under their own namespaces. The host refuses a
// package a scope without an entry of its own, so an entry kept there would
// fail every pass until a restart. Without one, doctor no longer
// lists the removed entries, and each moved one works in its new scope
// (#1286).
func TestDaemonEntriesFollowAnApply(t *testing.T) {
	slack := slacktest.New("T0TEAM", "xoxb-test")
	defer slack.Close()
	slack.AddAppToken("xapp-test")
	slack.SetClock(time.Now().Add(-time.Minute))
	slack.Join("C0OLD", "UBOB")
	slack.Join("C0GONE", "UBOB")
	linear := lineartest.New("lin_api_t", "OLD", "GONE")
	defer linear.Close()
	jira := jiratest.New("me@example.com", "jt")
	defer jira.Close()
	bitbucket := bitbuckettest.New("acme/app", "me@example.com", "bt")
	defer bitbucket.Close()
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	t.Setenv("OC_TEST_LINEAR_TOKEN", "lin_api_t")
	t.Setenv("OC_TEST_JIRA_TOKEN", "jt")
	t.Setenv("OC_TEST_BB_TOKEN", "bt")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	d := newDrill(t)
	m := entriesMoved{slack: slack.URL, linear: linear.URL(), jira: jira.Server.URL, bitbucket: bitbucket.URL(), release: filepath.Join(d.root, "release")}
	if err := os.WriteFile(d.config, m.config("gone=gone", "old=old"), 0o600); err != nil {
		t.Fatal(err)
	}
	const public = "https://hooks.example.test"
	d.extra = []string{"--webhook-addr", "127.0.0.1:0", "--public-url", public}
	d.start("")
	ctx := context.Background()
	doctor := func(name string) (client.Check, string) {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return client.Check{}, ""
		}
		c := check(r, name)
		return c, strings.Join(c.Items, "\n")
	}
	works := func(scope, kind string) []client.Work {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {scope}, "limit": {"200"}})
		if err != nil {
			return nil
		}
		var out []client.Work
		for _, w := range page.Items {
			if w.Kind == kind {
				out = append(out, w)
			}
		}
		return out
	}
	hooks := func(scopes ...string) bool {
		for typ, got := range map[string][]string{"linear": linear.HookURLs(), "jira": jira.HookURLs(), "bitbucket": bitbucket.HookURLs()} {
			var want []string
			for _, s := range scopes {
				want = append(want, public+"/"+typ+"/"+s+"/"+typ)
			}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				return false
			}
		}
		return true
	}
	var addr string
	d.until("every entry reconciled, its socket open and its webhook made", 30*time.Second, func() bool {
		c, _ := doctor("webhooks")
		if m := listenerAddr.FindStringSubmatch(c.Detail); m != nil {
			addr = m[1]
		}
		_, lag := doctor("reconcile_lag")
		return addr != "" && strings.Count(lag, ": reconciled") >= 8 && slack.SocketsOpen() == 2 && hooks("gone", "old")
	})
	d.until("the hourly jobs' first runs, the removed scope's still going", 30*time.Second, func() bool {
		gone, old := works("gone", sc.WorkKind), works("old", sc.WorkKind)
		return len(gone) == 1 && gone[0].State == "running" && len(old) == 1 && old[0].State == "ready"
	})

	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := m.config("gone", "old", "new=old")
	v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "follow"); err != nil {
		t.Fatal(err)
	}
	// The removed entry's run ends after the apply: the host takes no Event
	// of the package's in that scope, and what the extension can't announce
	// must not hold up what it can.
	if err := os.WriteFile(m.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.until("each moved entry's webhook at its new path, and one socket", 30*time.Second, func() bool {
		return hooks("gone", "new") && slack.SocketConnects() == 3 && slack.SocketsOpen() == 1
	})

	linear.AddIssue("OLD", 1, "Header wobbles", "Todo")
	jira.AddIssue("OLD-1", "Fix login", "To Do")
	bitbucket.AddPR(1, "OLD-1 fix login", "agent/issue/OLD-1", "abc1234def")
	s, err := d.c.Scope(ctx, "new")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.c.ReconcileScope(ctx, "new", s.Revision, "after-the-move"); err != nil {
		t.Fatal(err)
	}

	t.Run("slack", func(t *testing.T) {
		slack.SetClock(time.Now())
		ts := slack.Post("C0OLD", "UALICE", "The VPN drops every hour")
		if slack.SocketSend(slack.MessageEvent("C0OLD", ts)) == "" {
			t.Fatal("no socket open")
		}
		d.until("the reply from the new scope", 30*time.Second, func() bool {
			return len(works("new", "slack.conversation")) == 1 && len(slack.AgentReplies("C0OLD", ts)) == 1
		})
	})
	t.Run("linear", func(t *testing.T) {
		d.until("the issue's Work and labels", 30*time.Second, func() bool {
			labels, _, _ := linear.Snapshot("OLD-1")
			return len(works("new", "linear.issue")) == 1 && equal(labels, "agent-in-progress", "might-be-done")
		})
	})
	t.Run("jira", func(t *testing.T) {
		d.until("the issue's Work and labels", 30*time.Second, func() bool {
			labels, _, _ := jira.Snapshot("OLD-1")
			return len(works("new", "jira.issue")) == 1 && equal(labels, "agent-in-progress", "might-be-done")
		})
	})
	t.Run("bitbucket", func(t *testing.T) {
		d.until("the pull request's Event", 30*time.Second, func() bool {
			for _, e := range gateEvents(d.c, url.Values{"scope_id": {"new"}}) {
				if e.Source == "bitbucket/old" {
					return true
				}
			}
			return false
		})
	})
	t.Run("schedule", func(t *testing.T) {
		res, err := http.Post("http://"+addr+"/schedule/new/schedule/poke/"+sc.Token("hook-secret", "schedule/old", "poke"), "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusAccepted {
			t.Fatalf("the moved job's webhook: %d", res.StatusCode)
		}
		d.until("the job's run, and the news that it ended", 30*time.Second, func() bool {
			for _, e := range gateEvents(d.c, url.Values{"scope_id": {"new"}}) {
				if e.Type == sc.TypeRunCompleted {
					return true
				}
			}
			return false
		})
	})

	// A pass covers every entry a package holds, so once the moved ones have
	// written, one still held for a scope that is gone has had its turn.
	d.settle()
	for _, typ := range []string{"slack", "linear", "jira", "bitbucket", "schedule"} {
		c, items := doctor(typ)
		if strings.Contains(items, typ+"/gone") {
			t.Errorf("doctor lists an entry the config no longer names:\n%s", items)
		}
		want := "ok"
		if typ == "schedule" {
			// The hourly job ran before the move, so its Work is the old
			// scope's, which doctor says; the yearly one hadn't.
			want = "job_work_in_other_scope"
			if !strings.Contains(items, "schedule/old: job hourly: never runs here, because its Work is in scope old") || !strings.Contains(items, "schedule/old: job yearly: next ") {
				t.Errorf("doctor after the move:\n%s", items)
			}
		}
		if c.Code != want {
			t.Errorf("doctor's %s check after the apply: %s %s\n%s", typ, c.Status, c.Code, items)
		}
	}
}
