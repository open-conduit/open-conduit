package slack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/protocol"
)

// listing is a Slack extension with one entry, helpdesk in the support scope,
// and what it logs.
type listing struct {
	t      *testing.T
	fake   *slacktest.Server
	x      *slack.Extension
	log    *bytes.Buffer
	secret string // what the connection's bot_token resolves to now
}

func newListing(t *testing.T) *listing {
	l := &listing{t: t, fake: slacktest.New(team, "xoxb-test"), x: slack.New(), log: &bytes.Buffer{}, secret: "xoxb-test"}
	t.Cleanup(l.fake.Close)
	t.Cleanup(l.x.Stop)
	if err := l.x.Start(context.Background(), inproc.Host{Store: recordsStore{kv: map[string][]byte{}}, Log: slog.New(slog.NewTextHandler(l.log, nil)),
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{slack.SecretBotToken: l.secret}, nil
		}}); err != nil {
		t.Fatal(err)
	}
	l.x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "support", Type: slack.Type, Name: "helpdesk",
		Connection: &protocol.ConnectionEntry{ID: "app", Type: slack.Type, Config: json.RawMessage(`{"api_url":"` + l.fake.URL + `"}`), Secrets: []string{slack.SecretBotToken}},
		Config:     json.RawMessage(`{"namespace":"slack/support","scope":"support","team":"` + team + `","channels":["` + chanA + `"],"bot_user_id":"UBOT","receiver":"none"}`)}}})
	return l
}

func (l *listing) ask() (extension.ChoiceList, error) {
	return l.x.Choices(context.Background(), extension.ChoiceQuery{Scope: "support", Type: slack.Type, Entry: "helpdesk", Field: "channels"})
}

// Every channel the bot is in is listed, asked of Slack each time, and no
// other conversation is. More than one answer holds is said to be more.
func TestChoicesAreTheChannelsTheBotIsIn(t *testing.T) {
	l := newListing(t)
	if got, err := l.ask(); err != nil || len(got.Items) != 0 || got.Truncated {
		t.Fatalf("a bot in no channel: %+v %v", got, err)
	}
	l.fake.AddMember("C0JOINED", "new-customers")
	l.fake.AddMember("G0CLOSED", "leads")
	l.fake.AddMember("D0ALICE", alice)
	got, err := l.ask()
	if want := "[{C0JOINED new-customers false} {G0CLOSED leads true}]"; err != nil || fmt.Sprint(got.Items) != want || got.Truncated {
		t.Fatalf("listed %+v %v, want %s", got, err, want)
	}
	for i := range 1000 {
		l.fake.AddMember(fmt.Sprintf("C1%04d", i), fmt.Sprintf("room-%d", i))
	}
	if got, err := l.ask(); err != nil || len(got.Items) != 1000 || !got.Truncated || got.Validate() != nil {
		t.Fatalf("a bot in 1002 channels: %d listed, truncated %v, %v", len(got.Items), got.Truncated, err)
	}
	l.fake.RemoveMember("C0JOINED")
	l.fake.RemoveMember("G0CLOSED")
	if got, err := l.ask(); err != nil || len(got.Items) != 1000 || got.Truncated {
		t.Fatalf("a bot in 1000 channels: %d listed, truncated %v, %v", len(got.Items), got.Truncated, err)
	}
}

// A listing Slack didn't give is an error that says why, never an empty list,
// and neither it nor the log carries the token.
func TestChoicesSayWhySlackGaveNone(t *testing.T) {
	for _, c := range []struct {
		name, code, says string
		arrange          func(*listing)
	}{
		{"a refusal", "slack_missing_scope", "refused", func(l *listing) { l.fake.SetScopes([]string{"chat:write"}) }},
		{"a refused token", "credential", "bot token", func(l *listing) { l.fake.RevokeToken("xoxb-test") }},
		{"no token", "credential", "bot token", func(l *listing) { l.secret = "" }},
		{"a rate limit", "rate_limited", "try again after", func(l *listing) { l.fake.RateLimit("users.conversations", 30, 1) }},
		{"no Slack", "slack_unreachable", "couldn't be reached", func(l *listing) { l.fake.Close() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newListing(t)
			l.fake.AddMember("C0JOINED", "new-customers")
			c.arrange(l)
			got, err := l.ask()
			var refusal *extension.OperationError
			if !errors.As(err, &refusal) || refusal.Code != c.code || !strings.Contains(refusal.Message, c.says) || len(got.Items) != 0 {
				t.Fatalf("answered %+v %v, want %s", got, err, c.code)
			}
			if !strings.Contains(l.log.String(), c.code) {
				t.Errorf("the log doesn't say %s:\n%s", c.code, l.log)
			}
			if strings.Contains(err.Error()+l.log.String(), "xoxb") {
				t.Errorf("the token is in the error or the log: %v\n%s", err, l.log)
			}
		})
	}
}

// An entry that isn't registered says so, and no other field is answered.
func TestChoicesAreOfARegisteredEntrysChannels(t *testing.T) {
	l := newListing(t)
	var refusal *extension.OperationError
	if _, err := l.x.Choices(context.Background(), extension.ChoiceQuery{Scope: "support", Type: slack.Type, Entry: "other", Field: "channels"}); !errors.As(err, &refusal) || refusal.Code != "slack_not_registered" {
		t.Errorf("an entry it doesn't have: %v", err)
	}
	if _, err := l.x.Choices(context.Background(), extension.ChoiceQuery{Scope: "support", Type: slack.Type, Entry: "helpdesk", Field: "team"}); !errors.Is(err, extension.ErrUnsupported) {
		t.Errorf("a field it can't list: %v", err)
	}
	if n := l.fake.Calls("users.conversations"); n != 0 {
		t.Errorf("Slack was asked %d times", n)
	}
}
