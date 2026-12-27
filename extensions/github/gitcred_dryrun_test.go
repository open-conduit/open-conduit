package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
)

// pushesRefused reports whether env's git config sends pushes to host to the
// dry run's helper.
func pushesRefused(env map[string]string, host string) bool {
	config := map[string]string{}
	for k, v := range env {
		if n, ok := strings.CutPrefix(k, "GIT_CONFIG_KEY_"); ok {
			config[v] = env["GIT_CONFIG_VALUE_"+n]
		}
	}
	return config["url.open-conduit-dry-run::https://"+host+"/.pushInsteadOf"] == "https://"+host+"/" && config["alias.remote-open-conduit-dry-run"] == gh.DryRunPushHelper
}

// TestDryRunRefusesPushes: with the daemon in a dry run, or only the entry,
// the extension has git's pushes refused whoever git signs in as: with a
// token it mints, by telling the host (push_refused); otherwise in the run's
// git config. With neither in a dry run it does no such thing.
func TestDryRunRefusesPushes(t *testing.T) {
	app, token := `"auth":"app","app_id":"42","git":"bot"`, `"auth":"token"`
	for _, c := range []struct {
		name, conn, entry string
		daemon, want      bool
	}{
		{"App, daemon", app, "", true, true},
		{"App, entry", app, `,"projection":{"dry_run":true}`, false, true},
		{"App, live", app, "", false, false},
		{"token, daemon", token, "", true, true},
		{"token, entry", token, `,"projection":{"dry_run":true}`, false, true},
		{"token, live", token, "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake, secrets := dryRunGitHub(t)
			to, _ := url.Parse(fake.URL)
			x := gh.New()
			work := domain.Work{ID: "work/3", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: gh.IssueKey(3, "")}}}
			if err := x.Start(context.Background(), inproc.Host{Store: &kvStore{kv: map[string][]byte{}, work: work}, Now: fake.Now, DryRun: c.daemon,
				Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) { return secrets, nil }}); err != nil {
				t.Fatal(err)
			}
			conn := &protocol.ConnectionEntry{ID: "github", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `",` + c.conn + `}`), Secrets: slices.Sorted(maps.Keys(secrets))}
			x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: conn,
				Config: json.RawMessage(`{"namespace":"` + ns + `","scope":"eng","repo":"` + repo + `"` + c.entry + `}`)}}})
			env, err := x.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: work.ID, ExecutionID: "x/1"}})
			if err != nil {
				t.Fatal(err)
			}
			if c.conn != app {
				if got := pushesRefused(env, to.Host); got != c.want {
					t.Errorf("the run's git config refuses pushes: %v, want %v (%v)", got, c.want, env)
				}
				return
			}
			ops := x.Registration().Operations
			i := slices.IndexFunc(ops, func(o extension.Operation) bool { return o.Name == gh.OpGitCredential })
			// Twice: the second answer is the token kept from the first.
			for range 2 {
				out, err := ops[i].Handler(context.Background(), extension.Authority{ScopeID: "eng", WorkID: work.ID, ExecutionID: "x/1"}, domain.Payload{Data: json.RawMessage(`{"protocol":"https","host":"` + to.Host + `"}`)})
				if err != nil {
					t.Fatal(err)
				}
				var cred struct {
					Password    string
					PushRefused string `json:"push_refused"`
				}
				if err := json.Unmarshal(out.Data, &cred); err != nil || cred.Password == "" || (cred.PushRefused != "") != c.want {
					t.Errorf("credential %+v (%v), want one to fetch with, its pushes refused: %v", cred, err, c.want)
				}
			}
		})
	}
}

// TestDryRunRefusesPushesWithoutOneRepository: Work that is for none of its
// scope's several repositories has pushes refused when all of them are in a
// dry run, and not when one is live.
func TestDryRunRefusesPushesWithoutOneRepository(t *testing.T) {
	thread := domain.Work{ID: "work/thread", Kind: "slack.conversation", ScopeID: "eng"}
	for _, c := range []struct {
		name string
		dry  []bool
		want bool
	}{
		{"all in a dry run", []bool{true, true}, true},
		{"the last live", []bool{true, false}, false},
		{"the first live", []bool{false, true}, false},
	} {
		cfg, err := gh.ParseConnection([]byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		client, err := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "pat", nil }, gh.ClientOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var sources []gh.Source
		for i, name := range []string{"octo/widgets", "octo/gadgets"} {
			s, err := gh.ParseExtension([]byte(`{"namespace":"github/github.com/`+name+`","scope":"eng","repo":"`+name+`"}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			s.Projection.DryRun = c.dry[i]
			sources = append(sources, gh.Source{Settings: s, Connection: "github", Client: client})
		}
		tools, err := gh.NewTools(gh.ToolsOptions{Store: workStore{w: thread}, Sources: func() []gh.Source { return sources }})
		if err != nil {
			t.Fatal(err)
		}
		env, err := tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: thread.ID, ExecutionID: "x/1"}})
		if err != nil || pushesRefused(env, "github.com") != c.want {
			t.Errorf("%s: %v %v, want pushes refused: %v", c.name, env, err, c.want)
		}
	}
}

// dryRunGitHub is a GitHub with App 42, and the secrets a connection signs
// in to it with, as the App or with a token.
func dryRunGitHub(t *testing.T) (*githubtest.Server, map[string]string) {
	t.Helper()
	fake := githubtest.New(repo, "pat")
	t.Cleanup(fake.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("42", &key.PublicKey)
	return fake, map[string]string{gh.SecretToken: "pat",
		"app_private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
}
