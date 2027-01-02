package email

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/playbooks"
	"github.com/open-conduit/open-conduit/protocol"
)

// Every wrong field is named in one refusal, where it is.
func TestConfigRefusals(t *testing.T) {
	t.Parallel()
	entry := func(change string) string {
		m := map[string]any{"namespace": "email/a", "scope": "desk", "addresses": []string{support}, "admit": map[string]any{"authors": []string{"acme.example"}}}
		var c map[string]any
		if err := json.Unmarshal([]byte(change), &c); err != nil {
			t.Fatal(err)
		}
		for k, v := range c {
			if m[k] = v; v == nil {
				delete(m, k)
			}
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	const imap, smtp = `"imap":{"host":"imap.example.com"}`, `"smtp":{"host":"smtp.example.com"}`
	for _, c := range []struct {
		name     string
		validate func(json.RawMessage) error
		config   string
		want     string // the paths refused, "" for none
	}{
		{"an entry", asEntry, entry(`{}`), ""},
		{"nobody admitted", asEntry, entry(`{"admit":null}`), "/admit/authors"},
		{"an empty list", asEntry, entry(`{"admit":{"authors":[]}}`), "/admit/authors"},
		{"wrong authors", asEntry, entry(`{"admit":{"authors":["ok@example.com","@example.com","*.example.com"]}}`), "/admit/authors/1 /admit/authors/2"},
		{"no addresses", asEntry, entry(`{"addresses":[]}`), "/addresses"},
		{"wrong addresses", asEntry, entry(`{"addresses":["a@b.example","nonsense","A@b.example"]}`), "/addresses/1 /addresses/2"},
		{"out of range", asEntry, entry(`{"daily_limit":-1,"history_hours":9999,"reconcile_seconds":-5}`), "/daily_limit /history_hours /reconcile_seconds"},
		{"failure replies", asEntry, entry(`{"failure_replies":{"enabled":true,"text":"Sorry","reasons":{"no_credit":"Top up"}}}`), ""},
		{"failure replies nobody is sent", asEntry, entry(`{"failure_replies":{"text":"Sorry"}}`), "/failure_replies"},
		{"wrong failure replies", asEntry, entry(`{"failure_replies":{"enabled":true,"text":" ","reasons":{"Bad key!":"x","auth":""}}}`), "/failure_replies/text /failure_replies/reasons/Bad key! /failure_replies/reasons/auth"},
		{"somebody to write to", asEntry, entry(`{"send":[{"binding":"review","to":["ana@example.com"]}]}`), ""},
		{"wrong senders", asEntry, entry(`{"send":[{"binding":"review","to":["example.com"]},{"binding":"review","to":["a@b.example"]},{"binding":"No","to":[]}]}`), "/send/0/to/0 /send/1/binding /send/2/binding /send/2/to"},
		{"several at once", asEntry, entry(`{"namespace":"core.x","scope":"No","authentication_results":"a b"}`), "/namespace /scope /authentication_results"},

		{"a mailbox", asConnection, `{"username":"a",` + imap + `,` + smtp + `}`, ""},
		{"a platform", asConnection, `{"platform":{"url":"https://mail.example.com/v1/"}}`, ""},
		{"nothing", asConnection, `{}`, "/username /imap /smtp"},
		{"both", asConnection, `{"platform":{"url":"https://mail.example.com"},` + imap + `}`, "/platform"},
		{"a platform in the clear", asConnection, `{"platform":{"url":"http://mail.example.com"}}`, "/platform/url"},
		{"a password in the clear", asConnection, `{"username":"a","imap":{"host":"imap.example.com","security":"none"},` + smtp + `}`, "/imap/security"},
		{"a URL for a host", asConnection, `{"username":"a","imap":{"host":"imaps://imap.example.com"},` + smtp + `}`, "/imap/host"},

		{"a route", ValidateRoute, `{"addresses":["support@acme.example"]}`, ""},
		{"a route to nonsense", ValidateRoute, `{"addresses":["support"]}`, "/addresses/0"},
	} {
		err := c.validate(json.RawMessage(c.config))
		var paths []string
		var ce *extension.ConfigError
		if errors.As(err, &ce) {
			for _, f := range ce.Diagnostics {
				paths = append(paths, f.Path)
			}
		} else if err != nil {
			t.Errorf("%s: %v names no field", c.name, err)
		}
		if got := strings.Join(paths, " "); got != c.want {
			t.Errorf("%s: refused %q, want %q", c.name, got, c.want)
		}
	}
	if asEntry(json.RawMessage(entry(`{"adress":"x"}`))) == nil {
		t.Error("a misspelt field is taken")
	}
}

func asEntry(c json.RawMessage) error      { return ValidateExtension(c, nil) }
func asConnection(c json.RawMessage) error { return ValidateConnection(c) }

// Each field of the config is described to the operator, and none that isn't
// there.
func TestFieldsAreTheConfigs(t *testing.T) {
	t.Parallel()
	keys := func(v any) map[string]bool {
		b, _ := json.Marshal(v)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		out := map[string]bool{}
		for k := range m {
			out[k] = true
		}
		return out
	}
	yes := true
	entry := keys(ExtensionConfig{Admit: &Admit{}, AuthenticationResults: "x", DailyLimit: 1, Acknowledge: &AcknowledgeConfig{}, ReplyAll: &yes, FailureReplies: &FailureRepliesConfig{}, HistoryHours: 1, ReconcileSeconds: 1, Send: []SendGrant{{}}, Read: &[]ReadGrant{}})
	conn := keys(ConnectionConfig{Username: "x", IMAP: &IMAPConfig{}, SMTP: &ServerConfig{}, Platform: &PlatformConfig{}})
	conn[SecretPassword], conn[SecretSigning] = true, true
	for _, f := range entryFields() {
		if !entry[f.Name] {
			t.Errorf("%s isn't a field of an entry", f.Name)
		}
		delete(entry, f.Name)
	}
	for _, f := range connectionFields() {
		if !conn[f.Name] {
			t.Errorf("%s isn't a field of a connection", f.Name)
		}
		delete(conn, f.Name)
	}
	route := keys(RouteConfig{Addresses: []string{"x"}})
	types := New().Types()
	for _, f := range types[slices.IndexFunc(types, func(c inproc.ConfigType) bool { return c.Kind == protocol.ValidateRoute })].Fields {
		if !route[f.Name] {
			t.Errorf("%s isn't a field of a route", f.Name)
		}
		delete(route, f.Name)
	}
	if len(entry)+len(conn)+len(route) > 0 {
		t.Errorf("not described: %v %v %v", entry, conn, route)
	}
}

// The playbook names no operation there isn't, and gives the wait the
// extension does.
func TestPlaybook(t *testing.T) {
	t.Parallel()
	text := playbooks.All()[playbooks.Thread]
	if !strings.HasPrefix(text, "---\nname: "+playbooks.Thread+"\n") {
		t.Fatal("no playbook")
	}
	for _, op := range Operations() {
		if !strings.Contains(text, "`"+op+"`") {
			t.Errorf("the playbook doesn't mention %s", op)
		}
	}
	contains(t, "the playbook", text, fmt.Sprintf(`{"match": {"types": [%q]}, "timeout_seconds": %d}`, TypeMessageHuman, ThreadWaitSeconds))
}
