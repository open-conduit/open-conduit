package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

func issuesProbe(t *testing.T, p gh.Probes) extension.SetupProbe {
	t.Helper()
	for _, x := range p.SetupProbes() {
		if x.Name == "issues" {
			return x
		}
	}
	t.Fatal("no issues probe")
	return extension.SetupProbe{}
}

// The issues probe counts what a new scope's first start would pick up, by
// the rules the route claims by, and gives counts alone. gh and a connection
// answer alike.
func TestIssuesProbe(t *testing.T) {
	fake := githubtest.New("acme/web", "tok")
	defer fake.Close()
	open := func(login, association string, labels ...string) int {
		n := fake.OpenIssue("canary title", "canary body", githubtest.User{Login: login, Type: "User"}, labels...)
		fake.SetAssociation(n, association)
		return n
	}
	open("ann", "OWNER")
	open("ann", "OWNER", "Agent")
	open("mel", "MEMBER", "bug")
	open("col", "COLLABORATOR", "agent")
	for _, skipped := range []string{"backlog", "human", "milestone", "scheduled", "agent-in-progress"} {
		open("ann", "OWNER", "agent", skipped)
	}
	open("eve", "NONE", "agent")
	open("eve", "NONE")
	// A member whose membership GitHub doesn't show, who can push.
	open("pam", "CONTRIBUTOR")
	fake.SetCollaborator("pam", "write")
	// A bot isn't admitted, whatever it may do.
	bot := fake.OpenIssue("canary title", "", githubtest.User{Login: "dep[bot]", Type: "Bot"})
	fake.SetAssociation(bot, "NONE")
	fake.CloseIssue(open("ann", "OWNER"), "completed")
	fake.OpenPull("canary title", "", "feature", "abc", githubtest.User{Login: "ann", Type: "User"})

	viaGh := gh.Probes{Gh: func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) != 2 || args[0] != "api" {
			return nil, fmt.Errorf("unexpected gh %q", args)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fake.URL+"/"+args[1], nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer tok")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, errors.New(res.Status)
		}
		return io.ReadAll(res.Body)
	}}
	viaConnection := gh.Probes{Gh: func(context.Context, ...string) ([]byte, error) {
		t.Error("a run through a connection must not use gh")
		return nil, errors.New("no gh")
	}}
	granted := extension.WithProbeConnection(context.Background(), extension.ProbeConnection{ID: "code", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `"}`),
		Secret: func(context.Context, string) (string, error) { return "tok", nil }})

	for name, by := range map[string]struct {
		p    gh.Probes
		ctx  context.Context
		args map[string]string
	}{
		"gh":         {viaGh, context.Background(), map[string]string{}},
		"connection": {viaConnection, granted, map[string]string{"connection": "code"}},
	} {
		t.Run(name, func(t *testing.T) {
			run := func(repo, require string) (string, error) {
				args := map[string]string{"repo": repo, "require": require}
				for k, v := range by.args {
					args[k] = v
				}
				res, err := issuesProbe(t, by.p).Run(by.ctx, args)
				b, _ := json.Marshal(res)
				if strings.Contains(string(b), "canary") || strings.Contains(string(b), "eve") {
					t.Errorf("the answer holds what someone wrote: %s", b)
				}
				b, _ = json.Marshal(res.Output)
				return string(b), err
			}
			if got, err := run("acme/web", ""); err != nil || got != `{"open":13,"picked_up":5,"left_for_labels":5,"left_for_author":3}` {
				t.Errorf("every issue: %s %v", got, err)
			}
			if got, err := run("acme/web", "agent"); err != nil || got != `{"open":13,"picked_up":2,"left_for_labels":10,"left_for_author":1}` {
				t.Errorf("only those labelled agent: %s %v", got, err)
			}
			if got, err := run("acme/other", ""); err == nil || errors.Is(err, extension.ErrProbeInput) || !strings.Contains(err.Error(), "name") {
				t.Errorf("a repository it can't see: %s %v", got, err)
			}
		})
	}
}

func TestIssuesProbeRefusesWhatIsNoRepository(t *testing.T) {
	p := issuesProbe(t, gh.Probes{Gh: func(_ context.Context, args ...string) ([]byte, error) {
		t.Errorf("ran gh %q", args)
		return nil, errors.New("no gh")
	}})
	for _, args := range []map[string]string{{}, {"repo": "web"}, {"repo": "../web"}, {"repo": "acme/.."}, {"repo": "acme/web/pulls"}, {"repo": "acme/web?x=1"}, {"repo": "acme/web", "require": "a,b"}} {
		if _, err := p.Run(context.Background(), args); !errors.Is(err, extension.ErrProbeInput) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// A repository with more issues than the probe reads is counted as far as it
// got, and the answer says so.
func TestIssuesProbeStopsEarly(t *testing.T) {
	one := `{"number":1,"user":{"login":"ann","type":"User"},"author_association":"OWNER","state":"open"}`
	full := []byte("[" + strings.Repeat(one+",", 99) + one + "]")
	pages := 0
	p := issuesProbe(t, gh.Probes{Gh: func(context.Context, ...string) ([]byte, error) {
		pages++
		return full, nil
	}})
	res, err := p.Run(context.Background(), map[string]string{"repo": "acme/web"})
	b, _ := json.Marshal(res.Output)
	if err != nil || pages != 10 || string(b) != `{"open":1000,"picked_up":1000,"left_for_labels":0,"left_for_author":0,"truncated":true}` {
		t.Fatalf("%d pages: %s %v", pages, b, err)
	}

	// Many strangers: no more than 20 are asked about, and the rest might
	// have been let in.
	var strangers []string
	for i := range 21 {
		strangers = append(strangers, fmt.Sprintf(`{"number":%d,"user":{"login":"s%d","type":"User"},"author_association":"NONE","state":"open"}`, i+1, i))
	}
	asked := 0
	p = issuesProbe(t, gh.Probes{Gh: func(_ context.Context, args ...string) ([]byte, error) {
		if strings.Contains(args[1], "/collaborators/") {
			asked++
			return []byte(`{"permission":"read"}`), nil
		}
		return []byte("[" + strings.Join(strangers, ",") + "]"), nil
	}})
	res, err = p.Run(context.Background(), map[string]string{"repo": "acme/web"})
	b, _ = json.Marshal(res.Output)
	if err != nil || asked != 20 || string(b) != `{"open":21,"picked_up":0,"left_for_labels":0,"left_for_author":21,"truncated":true}` {
		t.Fatalf("asked %d: %s %v", asked, b, err)
	}

	// A probe that is stopped answers nothing.
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	p = issuesProbe(t, gh.Probes{Gh: func(ctx context.Context, _ ...string) ([]byte, error) { return nil, ctx.Err() }})
	if res, err = p.Run(stopped, map[string]string{"repo": "acme/web"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped: %+v %v", res, err)
	}
}

// Issues the connection's own bot App filed are picked up, as its agents'
// follow-ups are, and no other bot's.
func TestIssuesProbeCountsTheConnectionsOwnBot(t *testing.T) {
	fake := githubtest.New("acme/web", "tok")
	defer fake.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	fake.AddApp("7", &key.PublicKey)
	_, own, _ := githubtest.AppBot("7")
	for _, login := range []string{own, own, "dep[bot]"} {
		n := fake.OpenIssue("canary", "", githubtest.User{Login: login, Type: "Bot"})
		fake.SetAssociation(n, "NONE")
	}
	for config, want := range map[string]string{
		`"bot_app_id":"7"`: `{"open":3,"picked_up":2,"left_for_labels":0,"left_for_author":1}`,
		`"auth":"token"`:   `{"open":3,"picked_up":0,"left_for_labels":0,"left_for_author":3}`,
	} {
		ctx := extension.WithProbeConnection(context.Background(), extension.ProbeConnection{ID: "code", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `",` + config + `}`),
			Secret: func(_ context.Context, name string) (string, error) {
				return map[string]string{gh.SecretToken: "tok", gh.SecretBotPrivateKey: pemText}[name], nil
			}})
		res, err := issuesProbe(t, gh.Probes{}).Run(ctx, map[string]string{"repo": "acme/web", "connection": "code"})
		if b, _ := json.Marshal(res.Output); err != nil || string(b) != want {
			t.Errorf("with %s: %s %v, want %s", config, b, err, want)
		}
	}
}
