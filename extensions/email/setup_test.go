package email

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
	"github.com/open-conduit/open-conduit/extensions/email/playbooks"
)

// terminal is an operator who answers each question in turn, and nobody once
// the answers run out.
type terminal struct {
	extension.SetupHost
	t       *testing.T
	answers []string
	choice  int
	asked   []string
	said    strings.Builder
	stored  map[string]string
}

func (h *terminal) Prompt(question string, p extension.Prompt) (string, error) {
	h.asked = append(h.asked, question)
	if len(h.answers) == 0 {
		return "", extension.ErrSetupNoInput
	}
	a := h.answers[0]
	h.answers = h.answers[1:]
	if a == "" {
		a = p.Default
	}
	if strings.Contains(question, "Password") != p.Secret {
		h.t.Errorf("%q is shown as it is typed: %v", question, !p.Secret)
	}
	return a, nil
}
func (h *terminal) Choose(string, []string) (int, error) {
	if h.choice < 0 {
		return 0, extension.ErrSetupNoInput
	}
	return h.choice, nil
}
func (h *terminal) Printf(format string, args ...any) { fmt.Fprintf(&h.said, format, args...) }
func (h *terminal) StoreSecret(name, value string) (string, error) {
	h.stored[name] = value
	return "keyring:" + name, nil
}
func (h *terminal) Cwd() string { return h.t.TempDir() }

// The quick start: an address, its servers, a password that is checked by
// signing in, who is heard; and a config the extension takes as it is.
func TestSetup(t *testing.T) {
	t.Parallel()
	mail, err := emailtest.Start(emailtest.Options{Security: SecurityNone})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mail.Close)
	mail.AddUser(support, password)
	imap, smtp := mail.Addrs()
	h := &terminal{t: t, stored: map[string]string{}, choice: len(providers) + 1,
		answers: []string{"not an address", support, imap, smtp, "wrong-password", password, "", ""}}
	r, err := Setup{}.Setup(context.Background(), h, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.said.String())
	}
	contains(t, "what init says", h.said.String(), "That isn't an email address", "refused the sign-in", "Verified: signed in to 127.0.0.1")
	if h.stored["email-password"] != password {
		t.Fatalf("stored %v", h.stored)
	}
	var conn struct {
		Config json.RawMessage
		Refs   map[string]string `json:"secret_refs"`
	}
	var scope struct {
		Authorization struct{ Operations []string }
		Bindings      []struct {
			Operations []string
			Config     struct{ Playbook string }
		}
		Extensions []struct{ Config json.RawMessage }
	}
	if err := errors.Join(json.Unmarshal(r.Connections[0], &conn), json.Unmarshal(r.Scope, &scope)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseConnection(conn.Config); err != nil || conn.Refs[SecretPassword] != "keyring:email-password" {
		t.Fatalf("connection %s: %v", r.Connections[0], err)
	}
	s, err := ParseExtension(scope.Extensions[0].Config)
	if err != nil || !slices.Equal(s.Addresses, []string{support}) || !slices.Equal(s.Authors, []string{"acme.example"}) {
		t.Fatalf("entry %s: %v", scope.Extensions[0].Config, err)
	}
	// The binding grants what its playbook relies on, and not what shows mail
	// from people nobody admitted.
	b := scope.Bindings[0]
	needs := extension.PlaybookOperations(playbooks.All()[b.Config.Playbook])
	if len(needs) == 0 {
		t.Fatalf("playbook %q", b.Config.Playbook)
	}
	for _, op := range needs {
		if !slices.Contains(b.Operations, op) || !slices.Contains(scope.Authorization.Operations, op) {
			t.Errorf("%s isn't granted", op)
		}
	}
	if slices.Contains(b.Operations, OpList) || slices.Contains(b.Operations, OpRead) {
		t.Error("reading everyone's mail is granted without being asked for")
	}
	if all := string(r.Scope) + string(r.Connections[0]) + strings.Join(r.Summary, "\n") + strings.Join(r.Next, "\n") + h.said.String(); strings.Contains(all, password) {
		t.Error("the password is shown")
	}
}

// A provider init knows needs no server names, and flags alone are enough.
func TestSetupOfAKnownProvider(t *testing.T) {
	t.Parallel()
	h := &terminal{t: t, choice: -1}
	r, err := Setup{}.Setup(context.Background(), h, []string{"--address", "Desk@Acme.example", "--provider", "gmail", "--password", "env:MAIL_PASSWORD", "--admit", "acme.example, ana@customer.example"})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, "the connection", string(r.Connections[0]), `"host":"imap.gmail.com"`, `"port":993`, `"host":"smtp.gmail.com"`, `"port":465`, `"password":"env:MAIL_PASSWORD"`, `"username":"desk@acme.example"`)
	contains(t, "the scope", string(r.Scope), `"authentication_results":"mx.google.com"`, `"authors":["acme.example","ana@customer.example"]`)
	for _, p := range providers {
		c, _, err := askServers(h, setupFlags{provider: p.name}, support)
		if err != nil {
			t.Errorf("%s: %v", p.name, err)
		} else if c.IMAP.Security == SecurityNone || c.SMTP.Security == SecurityNone {
			t.Errorf("%s isn't encrypted: %+v", p.name, c)
		} else if want := map[bool]string{true: "support", false: support}[p.name == "icloud"]; c.IMAP.Username != want || c.Username != support {
			t.Errorf("%s signs in to IMAP as %s, want %s", p.name, c.IMAP.Username, want)
		}
	}
}

// Google shows an app password in four groups, and a copy keeps the spaces, which
// a web page may make no-break ones.
func TestSetupTakesAnAppPasswordAsGoogleShowsIt(t *testing.T) {
	t.Parallel()
	mail, err := emailtest.Start(emailtest.Options{Security: SecurityNone})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mail.Close)
	mail.AddUser(support, "abcdefghijklmnop")
	imap, smtp := mail.Addrs()
	for _, pasted := range []string{"abcd efgh ijkl mnop", " abcd\u00a0efgh\u00a0ijkl\u00a0mnop\n", "abcdefghijklmnop"} {
		h := &terminal{t: t, stored: map[string]string{}, choice: -1, answers: []string{pasted}}
		if _, err := (Setup{}).Setup(context.Background(), h, []string{"--address", support, "--imap", imap, "--smtp", smtp, "--admit", "acme.example"}); err != nil {
			t.Errorf("%q: %v\n%s", pasted, err, h.said.String())
		} else if h.stored["email-password"] != "abcdefghijklmnop" {
			t.Errorf("%q is stored as %q", pasted, h.stored["email-password"])
		}
	}
}

// Google refuses some accounts an app password, so init says so, how to tell and
// what to do instead before it asks for one.
func TestSetupSaysGoogleMayRefuseAnAppPassword(t *testing.T) {
	t.Parallel()
	h := &terminal{t: t, stored: map[string]string{}, choice: -1, answers: []string{"me@gmail.com"}}
	_, err := Setup{}.Setup(context.Background(), h, nil)
	if !errors.Is(err, extension.ErrSetupUsage) || len(h.asked) != 2 || !strings.HasPrefix(h.asked[1], "Password for ") {
		t.Fatalf("asked %q: %v", h.asked, err)
	}
	contains(t, "what init says before the password", h.said.String(), "https://myaccount.google.com/apppasswords", "2-Step Verification", "add a phone", "may be refused", "another provider")
	if len(h.stored) != 0 {
		t.Errorf("stored %v", h.stored)
	}
}

func TestSetupRefusals(t *testing.T) {
	t.Parallel()
	all := []string{"--address", support, "--provider", "gmail", "--password", "env:X", "--admit", "acme.example"}
	without := func(flag string) []string {
		i := slices.Index(all, flag)
		return slices.Concat(all[:i], all[i+2:])
	}
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no address":                {without("--address"), "--address"},
		"no provider":               {without("--provider"), "--provider"},
		"no password":               {without("--password"), "--password"},
		"nobody admitted":           {without("--admit"), "--admit"},
		"a password":                {append(without("--password"), "--password", "hunter2"), "never a password"},
		"an unknown provider":       {append(without("--provider"), "--provider", "aol"), "gmail"},
		"one server of two":         {append(without("--provider"), "--imap", "imap.example.com"), "--smtp"},
		"an address of Microsoft's": {append(slices.Concat(without("--address"))[2:], "--address", "me@outlook.com"), "Microsoft"},
		"admitting nonsense":        {append(without("--admit"), "--admit", "a@b@c"), "--admit"},
	} {
		_, err := Setup{}.Setup(context.Background(), &terminal{t: t, choice: -1}, c.args)
		if !errors.Is(err, extension.ErrSetupUsage) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal that says %q", name, err, c.want)
		}
	}
	// Everybody with an address at a public provider isn't who anyone means.
	h := &terminal{t: t, answers: []string{"", "ana@customer.example"}}
	if got, err := askAuthors(h, "me@gmail.com"); err != nil || !slices.Equal(got, []string{"ana@customer.example"}) || len(h.asked) != 2 {
		t.Errorf("admitted %v %v after %d questions", got, err, len(h.asked))
	}
}
