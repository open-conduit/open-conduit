package slack_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// recordsStore holds the extension's own records, and refuses every other read as
// the host refuses a scope the extension has no entry in.
type recordsStore struct {
	storage.Store
	kv map[string][]byte
}

type recordsTx struct {
	storage.Tx
	kv map[string][]byte
}

func (s recordsStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	return fn(recordsTx{kv: s.kv})
}

func (t recordsTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.kv[ns+"|"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}
func (t recordsTx) Put(ns, key string, v []byte) error           { t.kv[ns+"|"+key] = v; return nil }
func (t recordsTx) List(string, string) ([]storage.Entry, error) { return nil, nil }
func (t recordsTx) ListWorks() ([]domain.Work, error)            { return nil, nil }
func (t recordsTx) QueryWorks(storage.WorkQuery) ([]domain.Work, error) {
	return nil, protocol.Errorf(protocol.CodeUnauthorized, "scope is not configured for this extension")
}

// Each configure leaves registered the entries it names, and no other. The
// socket of one that was removed or moved is closed, the moved one has its
// own, and an entry named as before keeps the connection it has. Doctor says
// why the host refused a pass, and forgets it with the entry (#1286).
func TestRegisteredEntriesFollowTheConfig(t *testing.T) {
	fake := slacktest.New(team, "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	x := slack.New()
	defer x.Stop()
	var code string
	if err := x.Start(context.Background(), inproc.Host{Store: recordsStore{kv: map[string][]byte{}}, Report: func(c string) { code = c },
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{slack.SecretBotToken: "xoxb-test", slack.SecretAppToken: "xapp-test"}, nil
		}}); err != nil {
		t.Fatal(err)
	}
	conn := &protocol.ConnectionEntry{ID: "app", Type: slack.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `"}`), Secrets: []string{slack.SecretBotToken, slack.SecretAppToken}}
	at := func(scope, name, namespace, more string) protocol.ConfigEntry {
		return protocol.ConfigEntry{ScopeID: scope, Type: slack.Type, Name: name, Connection: conn,
			Config: json.RawMessage(`{"namespace":"` + namespace + `","scope":"` + scope + `","team":"` + team + `","channels":["` + chanA + `"],"bot_user_id":"UBOT"` + more + `}`)}
	}
	a := at("eng", "a", "slack/a", "")
	unconnected := at("eng", "broken", "slack/broken", "")
	unconnected.Connection = nil
	more := at("ops", "b", "slack/b", "")
	more.Config = json.RawMessage(strings.Replace(string(more.Config), `"channels":["`, `"channels":["`+chanB+`","`, 1))
	moved := at("ops", "b", "slack/b", "")
	moved.Connection = &protocol.ConnectionEntry{ID: "other", Type: slack.Type, Config: conn.Config, Secrets: conn.Secrets}
	for _, step := range []struct {
		name           string
		entries        []protocol.ConfigEntry
		want           string
		open, connects int
		kept           int // the entries whose registration, and last pass, stand
		code           string
	}{
		{"two entries and one that can't register", []protocol.ConfigEntry{a, at("web", "b", "slack/b", ""), unconnected}, "slack/eng/a=slack/a slack/web/b=slack/b", 2, 2, 0, "slack_connection_required"},
		{"moved to another scope", []protocol.ConfigEntry{a, at("ops", "b", "slack/b", "")}, "slack/eng/a=slack/a slack/ops/b=slack/b", 2, 3, 1, ""},
		{"changed in place", []protocol.ConfigEntry{a, at("ops", "b", "slack/b", `,"history_hours":48`)}, "slack/eng/a=slack/a slack/ops/b=slack/b", 2, 3, 2, "restart_required"},
		{"given another channel", []protocol.ConfigEntry{a, more}, "slack/eng/a=slack/a slack/ops/b=slack/b", 2, 3, 2, ""},
		{"given another connection", []protocol.ConfigEntry{a, moved}, "slack/eng/a=slack/a slack/ops/b=slack/b", 2, 3, 2, "restart_required"},
		{"one removed", []protocol.ConfigEntry{a}, "slack/eng/a=slack/a", 1, 3, 1, ""},
		{"added back", []protocol.ConfigEntry{a, at("ops", "b", "slack/b", "")}, "slack/eng/a=slack/a slack/ops/b=slack/b", 2, 4, 1, ""},
		{"every one removed", nil, "", 0, 4, 0, ""},
	} {
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: step.entries})
		// The last pass's refusals follow the registration's code.
		if got := strings.Trim(strings.ReplaceAll(code, "unauthorized", ""), ","); got != step.code {
			t.Fatalf("%s: reported %q, want %q", step.name, code, step.code)
		}
		// Doctor names the entry that waits for a restart (#1663).
		c := x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
		restart, items := step.code == inproc.CodeRestartRequired, strings.Join(c.Items, "\n")
		if restart && c.Status != inproc.CheckWarn || restart != strings.Contains(items, "slack/b: restart_required: the running entry slack/ops/b ") || strings.Contains(items, "slack/a: restart_required") {
			t.Fatalf("%s: doctor %+v, want a restart asked for: %v", step.name, c, restart)
		}
		if n := refused(x); n != step.kept {
			t.Fatalf("%s: doctor shows %d refusals before the next pass, want %d", step.name, n, step.kept)
		}
		var got []string
		for _, s := range x.Sources() {
			got = append(got, s.Name+"="+s.Source.Namespace)
		}
		if strings.Join(got, " ") != step.want {
			t.Fatalf("%s: registered %v, want %s", step.name, got, step.want)
		}
		tasks := x.Tasks()
		if _, err := tasks[0].Plan(context.Background()); err != nil {
			t.Fatal(err)
		}
		until(t, step.name+": its sockets", func() bool { return fake.SocketConnects() == step.connects && fake.SocketsOpen() == step.open })
		if _, err := tasks[1].Plan(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := refused(x); n != len(got) {
			t.Fatalf("%s: doctor says why the host refused %d of %d entries' passes", step.name, n, len(got))
		}
	}
}

// refused is how many entries doctor shows a pass the host refused for, with
// the host's answer.
func refused(x *slack.Extension) int {
	c := x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
	return strings.Count(strings.Join(c.Items, "\n"), "replies unauthorized (protocol: unauthorized: scope is not configured for this extension);")
}
