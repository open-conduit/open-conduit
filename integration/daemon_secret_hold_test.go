package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// waitsFor waits for id to be held for the secret name, by a hold other than
// not, and returns it.
func (d *drill) waitsFor(id, name, not string) client.Hold {
	d.t.Helper()
	var h client.Hold
	d.until(id+" held for "+name, 60*time.Second, func() bool {
		w, err := d.c.Work(context.Background(), id)
		if err != nil || w.State != "ready" || w.Hold == nil || w.Hold.Kind != client.HoldSecret || w.Hold.EventID == not {
			return false
		}
		h = *w.Hold
		return true
	})
	if h.Reason != "Waiting for the secret `"+name+"` to be stored." {
		d.t.Fatalf("%s: %q, want it to name %s", id, h.Reason, name)
	}
	return h
}

func (d *drill) runsOf(id string) []client.Run {
	d.t.Helper()
	runs, err := d.c.Runs(context.Background(), url.Values{"work_id": {id}})
	if err != nil {
		d.t.Fatal(err)
	}
	return runs.Items
}

func (d *drill) ends(id string) {
	d.t.Helper()
	d.until(id+" completed", 60*time.Second, func() bool {
		w, err := d.c.Work(context.Background(), id)
		return err == nil && w.State == "completed"
	})
}

func (d *drill) putSecret(name, value string) {
	d.t.Helper()
	if _, err := d.c.SetSecret(context.Background(), name, value, "file"); err != nil {
		d.t.Fatal(err)
	}
}

// TestMissingSecretHoldsWorkUntilItIsStored (#1823): on a daemon whose secrets
// aren't stored yet, Work from a GitHub issue and from POST /v1/work each waits
// for the one it needs, across a restart, with no failed run. Storing one
// starts only what waits for it, on what it was sent, and so does a config
// change that names one that is there. Work that needs no
// missing secret runs meanwhile, and one that fails to resolve any other way
// spends its retries as before. The issue says what it waits for once, and
// nothing shown or kept has a reference or a value.
func TestMissingSecretHoldsWorkUntilItIsStored(t *testing.T) {
	ctx := context.Background()
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	issue := fake.OpenIssue("Header wobbles", "", githubtest.User{Login: "alice", Type: "User"})
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	binding := func(name string, secrets ...string) map[string]any {
		env, command := map[string]string{}, "true"
		for _, s := range secrets {
			env[s], command = "NEEDED", `test -n "$NEEDED"`
		}
		return map[string]any{"name": name, "executor": "shell", "operations": []string{}, "secret_names": append([]string{}, secrets...),
			"config": map[string]any{"command": command, "secret_env": env}}
	}
	cfg, err := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}, "secret_store": map[string]any{"scheme": "file"}},
		"connections": []any{map[string]any{"id": "github", "type": "github", "config": map[string]any{"api_url": fake.URL}, "secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}}},
		"scopes": []any{map[string]any{
			"id": "app", "name": "App",
			"authorization": map[string]any{"connections": []string{"github"}, "operations": []string{}, "read_scopes": []any{}},
			"secret_refs":   map[string]any{"model": "stored:ref-of-model", "deploy": "file:ref-of-deploy", "broken": "cmd:false # ref-of-broken", "late": "env:OC_TEST_REF_OF_LATE"},
			"bindings":      []any{binding("run", "model"), binding("ship", "deploy"), binding("free"), binding("broken", "broken"), binding("later", "late")},
			"routes":        []any{map[string]any{"name": "issues", "handler": "github", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{map[string]any{"name": "entry", "type": "github", "connection": "github", "secret_names": []any{},
				"config": map[string]any{"scope": "app", "namespace": "github/octo/widgets", "repo": "octo/widgets"}}},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	d := newDrill(t)
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	create := func(name string) client.WorkCreated {
		t.Helper()
		w, err := d.c.CreateWork(ctx, client.WorkRequest{ScopeID: "app", Kind: "drill.work", Binding: name}, "create-"+name)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	ship := create("ship")
	free, broken, later := create("free").Work.ID, create("broken").Work.ID, create("later").Work.ID
	var fromIssue string
	d.until("the issue's Work", 60*time.Second, func() bool {
		works, err := d.c.Works(ctx, url.Values{"scope_id": {"app"}})
		if err != nil {
			return false
		}
		for _, w := range works.Items {
			if len(w.CorrelationKeys) > 0 && w.CorrelationKeys[0].Source == "github/octo/widgets" {
				fromIssue = w.ID
			}
		}
		return fromIssue != ""
	})
	first := d.waitsFor(fromIssue, "model", "")
	d.waitsFor(ship.Work.ID, "deploy", "")
	d.ends(free)
	d.until("the other failure's retries spent", 60*time.Second, func() bool {
		runs := d.runsOf(broken)
		return len(runs) == 2 && slices.ContainsFunc(runs, func(r client.Run) bool { return r.Retry != nil && r.Retry.Exhausted })
	})
	if w, err := d.c.Work(ctx, broken); err != nil || w.Hold != nil {
		t.Fatalf("a secret whose command failed held its Work: %+v (%v)", w.Hold, err)
	}

	told := func() (out []string) {
		for _, c := range withoutFinishedNotice(fake.Comments(issue)) {
			text, signed := strings.CutSuffix(strings.Split(c.Body, "\n\n<!--")[0], byConduit)
			if !signed {
				t.Errorf("the daemon's comment isn't signed as its own: %q", c.Body)
			}
			out = append(out, text)
		}
		return out
	}
	want := []string{"Waiting for the secret `model` to be stored." + gh.WaitingNotice}
	d.until("the issue saying what it waits for", 60*time.Second, func() bool { return len(told()) > 0 })
	w, err := d.c.Work(ctx, fromIssue)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.c.ReleaseWork(ctx, fromIssue, w.Revision, "try now", "release-1"); err != nil {
		t.Fatal(err)
	}
	d.waitsFor(fromIssue, "model", first.EventID)
	d.kill()
	d.start("")
	d.settle()
	d.waitsFor(fromIssue, "model", "")
	d.waitsFor(ship.Work.ID, "deploy", "")

	d.putSecret("ref-of-model", "value-of-model")
	d.until("the issue's run", 60*time.Second, func() bool {
		runs := d.runsOf(fromIssue)
		return slices.ContainsFunc(runs, func(r client.Run) bool { return r.State == "completed" || r.State == "handoff" })
	})
	d.settle()
	d.waitsFor(ship.Work.ID, "deploy", "")
	d.waitsFor(later, "late", "")
	// A config change that gives a binding a secret that is there starts it too.
	next := bytes.Replace(cfg, []byte("env:OC_TEST_REF_OF_LATE"), []byte("stored:ref-of-model"), 1)
	v, err := d.c.ValidateConfig(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "late"); err != nil {
		t.Fatal(err)
	}
	d.ends(later)
	d.waitsFor(ship.Work.ID, "deploy", "")
	d.putSecret("ref-of-deploy", "value-of-deploy")
	d.ends(ship.Work.ID)
	for _, id := range []string{fromIssue, ship.Work.ID, later} {
		for _, r := range d.runsOf(id) {
			if r.State == "failed" || r.Retry != nil || r.State == "cancelled" != r.NoSecret() {
				t.Errorf("%s: run %s is %s (%s), retry %+v", id, r.ID, r.State, r.LaunchState, r.Retry)
			}
			if r.State == "completed" && id == ship.Work.ID && (r.Trigger == nil || r.Trigger.ID != ship.EventID) {
				t.Errorf("%s ran on %+v, want what it was created with, %s", id, r.Trigger, ship.EventID)
			}
		}
	}
	if got := told(); !slices.Equal(got, want) {
		t.Errorf("the issue says %q, want %q", got, want)
	}

	// What is shown and logged, and then what is kept.
	var seen strings.Builder
	for _, id := range []string{fromIssue, ship.Work.ID, later, broken} {
		events, err := d.c.Events(ctx, url.Values{"work_id": {id}})
		if err != nil {
			t.Fatal(err)
		}
		types := []string{}
		for _, e := range events.Items {
			types = append(types, e.Type)
		}
		if held := slices.Contains(types, domain.EventSecretHeld) && slices.Contains(types, domain.EventSecretReleased); held != (id != broken) {
			t.Errorf("%s has the Events %v", id, types)
		}
		for _, v := range []any{first, events, d.runsOf(id)} {
			b, _ := json.Marshal(v)
			seen.Write(b)
		}
	}
	d.kill()
	log, err := os.ReadFile(d.log.Name())
	if err != nil {
		t.Fatal(err)
	}
	seen.Write(log)
	for _, secret := range []string{"ref-of-", "REF_OF_", "value-of-"} {
		if i := strings.Index(seen.String(), secret); i >= 0 {
			t.Errorf("shown or logged: …%s…", seen.String()[max(0, i-80):min(seen.Len(), i+40)])
		}
	}
	for _, name := range []string{"conduit.db", "conduit.db-wal"} {
		if b, _ := os.ReadFile(filepath.Join(d.state, name)); strings.Contains(string(b), "value-of-") {
			t.Errorf("%s holds a value", name)
		}
	}
}

// TestDaemonSlackMissingSecret: a thread whose agent has no key stored gets the
// entry's words for that once, across a restart, and its answer once the key is
// stored, with nobody writing again.
func TestDaemonSlackMissingSecret(t *testing.T) {
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join("C0SUPPORT", "UBOB")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	var cfg map[string]any
	_ = json.Unmarshal(slackDaemonConfigWith(fake.URL, map[string]any{"claim_from": "all",
		"failure_replies": map[string]any{"enabled": true, "text": "It broke.", "reasons": map[string]any{"secret_unavailable": "Connect a model first."}}}), &cfg)
	cfg["settings"].(map[string]any)["secret_store"] = map[string]any{"scheme": "file"}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["secret_refs"] = map[string]any{"model": "stored:model"}
	b := scope["bindings"].([]any)[0].(map[string]any)
	b["secret_names"] = []string{"model"}
	b["config"].(map[string]any)["secret_env"] = map[string]string{"model": "MODEL_KEY"}
	raw, _ := json.Marshal(cfg)
	d := newDrill(t)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	root := fake.Post("C0SUPPORT", "UALICE", "The VPN drops every hour")
	told := func() (out []string) {
		for _, m := range fake.AgentReplies("C0SUPPORT", root) {
			out = append(out, m.Text)
		}
		return out
	}
	d.start("")
	d.until("the thread told", 60*time.Second, func() bool { return len(told()) > 0 })
	d.kill()
	d.start("")
	d.until("socket reconnected", 30*time.Second, func() bool { return fake.SocketConnects() >= 2 && fake.SocketsOpen() == 1 })
	d.settle()
	if got := told(); !slices.Equal(got, []string{"Connect a model first."}) {
		t.Fatalf("told %q, want the entry's words once", got)
	}
	d.putSecret("model", "key-one")
	d.until("the answer", 60*time.Second, func() bool { return len(told()) > 1 })
	d.settle()
	if got := told(); !slices.Equal(got, []string{"Connect a model first.", "Looking into it."}) {
		t.Fatalf("told %q, want the answer after the one reply", got)
	}
}
