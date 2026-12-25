package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// TestDaemonListsTheChannelsASlackBotIsIn asks the daemon which channels an
// entry's bot is in, as someone who may view the entry's scope (#1452). Each
// read is what Slack has then: a channel the bot joined after the daemon
// started is there by name though the entry doesn't watch it, a renamed one
// has its new name, and one the bot left is gone. Someone with no role on the
// scope is refused, a listing Slack didn't give is an error that says why, and
// the bot's token is in no answer, error or log.
func TestDaemonListsTheChannelsASlackBotIsIn(t *testing.T) {
	const token = "xoxb-choices-secret"
	fake := slacktest.New("T0TEAM", token)
	defer fake.Close()
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", token)
	t.Setenv("OC_TEST_SLACK_SIGNING", "signing-secret")
	d := newDrill(t)
	if err := os.WriteFile(d.config, slackChannelsConfig(fake.URL, d.root, time.Now().Add(-time.Hour), []string{"C0STAY"}, nil, []string{"C0OPS"}, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	as := func(name, scope string) *client.Client {
		t.Helper()
		issued, err := d.c.IssueOperator(ctx, client.OperatorRequest{Name: name, Grants: []client.Grant{{Scope: scope, Role: "view"}}})
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New("unix://"+filepath.Join(d.state, "management.sock"), issued.Token)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	vera, otto := as("vera", "support"), as("otto", "ops")
	var said bytes.Buffer // every answer and error
	read := func(c *client.Client, entry, field string) (client.Choices, error) {
		got, err := c.Choices(ctx, "support", "slack", entry, field)
		b, _ := json.Marshal(got)
		fmt.Fprintf(&said, "%s %v\n", b, err)
		return got, err
	}
	lists := func(what, want string) {
		t.Helper()
		if got, err := read(vera, "helpdesk", "channels"); err != nil || fmt.Sprint(got.Items) != want || got.Truncated {
			t.Fatalf("%s: listed %+v %v, want %s", what, got, err, want)
		}
	}
	refused := func(what string, c *client.Client, entry, field string, status int, code string) {
		t.Helper()
		got, err := read(c, entry, field)
		var e *client.Error
		if !errors.As(err, &e) || e.Status != status || e.Code != code || len(got.Items) != 0 {
			t.Fatalf("%s: answered %+v %v, want %d %s", what, got, err, status, code)
		}
	}
	d.until("the Slack entry to be set up", 30*time.Second, func() bool {
		_, err := vera.Choices(ctx, "support", "slack", "helpdesk", "channels")
		return err == nil
	})
	before, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}

	lists("a bot in no channel", "[]")
	fake.AddMember("C0STAY", "support")
	fake.AddMember("C0NEW", "new-customers")
	fake.AddMember("G0LEADS", "leads")
	lists("channels joined since the start", "[{C0NEW new-customers false} {C0STAY support false} {G0LEADS leads true}]")
	fake.AddMember("C0NEW", "customers")
	lists("a renamed channel", "[{C0NEW customers false} {C0STAY support false} {G0LEADS leads true}]")
	fake.RemoveMember("C0STAY")
	lists("a channel the bot left, though the entry watches it", "[{C0NEW customers false} {G0LEADS leads true}]")

	refused("someone with no role on the scope", otto, "helpdesk", "channels", 403, "forbidden_scope")
	refused("an entry there isn't", vera, "other", "channels", 404, "not_found")
	refused("a field that can't be listed", vera, "helpdesk", "team", 404, "not_found")

	for i := range 6 {
		fake.AddMember(fmt.Sprintf("C1MORE%d", i), fmt.Sprintf("more-%d", i))
	}
	fake.SetListLimit(1)
	if got, err := read(vera, "helpdesk", "channels"); err != nil || len(got.Items) != 5 || !got.Truncated {
		t.Fatalf("more channels than an answer holds: %+v %v", got, err)
	}
	fake.SetListLimit(0)

	fake.SetScopes([]string{"chat:write"})
	refused("a refusal from Slack", vera, "helpdesk", "channels", 502, "slack_missing_scope")
	fake.SetScopes(nil)
	after, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.Generation != before.Generation || d.starts != 1 {
		t.Errorf("reading changed the config from generation %s to %s, over %d starts", before.Generation, after.Generation, d.starts)
	}
	if page, err := d.c.Works(ctx, url.Values{}); err != nil || len(page.Items) != 0 {
		t.Errorf("reading started Work: %+v %v", page.Items, err)
	}
	fake.Close()
	refused("no Slack to ask", vera, "helpdesk", "channels", 502, "slack_unreachable")

	// The last thing asked for: once the log has it, it has all before it.
	d.until("the last refusal in the log", 30*time.Second, func() bool {
		return d.extensionLogged("slack", "slack channels not listed.*slack_unreachable")
	})
	logs, err := filepath.Glob(filepath.Join(d.state, "logs", "extensions", "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range append(logs, filepath.Join(d.root, "daemon.log")) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		said.Write(b)
	}
	// The control: the failures are in what is searched.
	if !bytes.Contains(said.Bytes(), []byte("slack channels not listed")) || !bytes.Contains(said.Bytes(), []byte("slack_missing_scope")) {
		t.Errorf("the log doesn't say Slack refused:\n%s", said.Bytes())
	}
	if bytes.Contains(said.Bytes(), []byte(token)) {
		t.Error("the bot token is in an answer, an error or a log")
	}
}
