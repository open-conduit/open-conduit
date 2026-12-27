package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// grantLab is a Slack thread's Work in scope eng, the tools over the
// scope's entries (none unless entries names them) and a GitHub App
// connection `github` its binding may act as, or `github-other`, another App's.
type grantLab struct {
	fake  *githubtest.Server
	kv    *kvStore
	tools *gh.Tools
	work  domain.Work
	ops   map[string]extension.Operation
	opts  gh.ToolsOptions
}

// as is the lab with another Work calling, its caches empty.
func (l *grantLab) as(t *testing.T, work domain.Work) *grantLab {
	t.Helper()
	if l.kv == nil {
		l.kv = &kvStore{kv: map[string][]byte{}}
	}
	l.kv.work = work
	l.opts.Store = l.kv
	tools, err := gh.NewTools(l.opts)
	if err != nil {
		t.Fatal(err)
	}
	out := &grantLab{fake: l.fake, kv: l.kv, tools: tools, work: work, ops: map[string]extension.Operation{}, opts: l.opts}
	for _, o := range tools.Registration().Operations {
		out.ops[o.Name] = o
	}
	return out
}

func newGrantLab(t *testing.T, entries ...string) *grantLab {
	t.Helper()
	return newGrantLabWith(t, false, entries...)
}

// newGrantLabWith is newGrantLab under a daemon that may be a dry run.
func newGrantLabWith(t *testing.T, dryRun bool, entries ...string) *grantLab {
	t.Helper()
	fake := githubtest.New(repo, "pat")
	t.Cleanup(fake.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("42", &key.PublicKey)
	fake.AddApp("44", &key.PublicKey)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	secrets := func(_ context.Context, name string) (string, error) {
		if name == gh.SecretToken {
			return "pat", nil
		}
		return pemText, nil
	}
	to, _ := url.Parse(fake.URL)
	httpc := &http.Client{Transport: apiOnly{to}}
	conns := map[string]string{
		"github":       `{"auth":"app","app_id":"42","git":"bot"}`,
		"github-other": `{"auth":"app","app_id":"44","git":"bot"}`,
		"github-ghe":   `{"api_url":"https://ghe.example/api/v3","auth":"app","app_id":"42"}`,
		"slack":        `{}`,
	}
	writers := gh.NewWriters(func(scope domain.ID, id string) (json.RawMessage, gh.SecretFunc, bool) {
		c, ok := conns[id]
		return json.RawMessage(c), secrets, ok && id != "slack" && scope == "eng"
	}, fake.Now)
	writers.UseHTTP(httpc)
	var sources []gh.Source
	for _, r := range entries {
		cfg, _ := gh.ParseConnection([]byte(conns["github"]))
		client, err := gh.NewClient(cfg, secrets, gh.ClientOptions{HTTP: httpc, Now: fake.Now})
		if err != nil {
			t.Fatal(err)
		}
		s, err := gh.ParseExtension([]byte(`{"namespace":"github/github.com/`+r+`","scope":"eng","repo":"`+r+`"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, gh.Source{Settings: s, Connection: "github", Client: client})
	}
	work := domain.Work{ID: "work/thread", Kind: "slack.conversation", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: "slack/T1", ExternalID: "C1/1.0"}}}
	return (&grantLab{fake: fake, opts: gh.ToolsOptions{Sources: func() []gh.Source { return sources }, DryRun: dryRun, Now: fake.Now, Writers: writers}}).as(t, work)
}

// binding is the calling execution's binding: the connection it names and
// the repository its git resource clones ("" for no resource).
type binding struct{ connection, repository string }

func (b binding) authority(work domain.ID, exec domain.ID) extension.Authority {
	a := extension.Authority{ScopeID: "eng", WorkID: work, ExecutionID: exec, Connection: b.connection, Operations: []string{gh.OpPRCreate, gh.OpGitCredential}}
	if b.repository != "" {
		a.Resource = &extension.BindingResource{Provider: "git", Config: json.RawMessage(`{"repository":"` + b.repository + `","mode":"clone"}`)}
	}
	return a
}

func (l *grantLab) call(t *testing.T, b binding, op, in string) (map[string]any, error) {
	t.Helper()
	return l.callAs(t, b.authority(l.work.ID, "x/1"), op, in)
}

func (l *grantLab) callAs(t *testing.T, a extension.Authority, op, in string) (map[string]any, error) {
	t.Helper()
	o, ok := l.ops[op]
	if !ok {
		t.Fatalf("no operation %s", op)
	}
	out, err := o.Handler(context.Background(), a, domain.Payload{Data: json.RawMessage(in)})
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(out.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m, nil
}

func refusedWith(err error, code string) bool {
	var op *extension.OperationError
	return errors.As(err, &op) && op.Code == code
}

// TestBindingGrantsRepository: a binding that names a `github` connection
// and a git resource on that connection's host may use the resource's
// repository with no `github` entry in its scope (#1101): git's credential
// for it alone, the run's bot identity and transport, github.context and
// a PR from a branch. Negative controls: the same Work without the resource,
// with a repository on another host, with a connection that isn't a GitHub
// one, or naming a repository the App isn't installed on, gets nothing.
func TestBindingGrantsRepository(t *testing.T) {
	l := newGrantLab(t)
	web := binding{"github", "https://github.com/octo/widgets.git"}

	out, err := l.call(t, web, gh.OpGitCredential, `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`)
	if err != nil {
		t.Fatal(err)
	}
	pass, _ := out["password"].(string)
	if scope, ok := l.fake.Scope(pass); !ok || !slices.Equal(scope.Repositories, []string{"widgets"}) {
		t.Fatalf("minted for %+v (valid %v), want widgets alone", scope, ok)
	}
	if out, err := l.call(t, web, gh.OpGitCredential, `{"protocol":"https","host":"github.com","path":"octo/other.git"}`); err != nil || out["password"] != nil {
		t.Fatalf("another repository's path: %v %v, want no credential", out, err)
	}
	// The scp form names the same repository.
	if out, err := l.call(t, binding{"github", "git@github.com:octo/widgets.git"}, gh.OpGitCredential, `{"protocol":"https","host":"github.com"}`); err != nil || out["password"] == nil {
		t.Fatalf("scp-style repository: %v %v", out, err)
	}

	env, err := l.tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1"}, Connection: web.connection, Resource: web.authority(l.work.ID, "x/1").Resource})
	_, login, _ := githubtest.AppBot("42")
	if err != nil || env["GIT_AUTHOR_NAME"] != login || env["GIT_CONFIG_VALUE_3"] != "!os git-remote" {
		t.Fatalf("run environment %v %v, want the App's bot through the git transport", env, err)
	}

	ctxOut, err := l.call(t, web, gh.OpContext, `{}`)
	if err != nil || ctxOut["repo"] != repo {
		t.Fatalf("context %v %v, want repo %s", ctxOut, err, repo)
	}
	pr, err := l.call(t, web, gh.OpPRCreate, `{"title":"Answer","body":"From Slack.","head":"answer"}`)
	if err != nil || pr["state"] != "open" || pr["repo"] != repo {
		t.Fatalf("pr.create %v %v", pr, err)
	}
	if note, _ := pr["note"].(string); !strings.Contains(note, "won't reach you") {
		t.Errorf("note %q, want it to say the PR's news won't arrive", pr["note"])
	}
	if _, err := l.call(t, web, gh.OpPRCreate, `{"title":"x","body":"y","head":"b","repo":"octo/other"}`); !refusedWith(err, "unregistered_repo") {
		t.Errorf("a PR in a repository the binding doesn't grant: %v", err)
	}

	for name, b := range map[string]binding{
		"no resource":      {"github", ""},
		"another host":     {"github", "https://gitlab.com/octo/widgets.git"},
		"another GitHub":   {"github-ghe", "https://github.com/octo/widgets.git"},
		"not a github one": {"slack", "https://github.com/octo/widgets.git"},
		"no connection":    {"", "https://github.com/octo/widgets.git"},
	} {
		if _, err := l.call(t, b, gh.OpGitCredential, `{"protocol":"https","host":"github.com"}`); !refusedWith(err, "no_repository") {
			t.Errorf("%s: credential %v, want no_repository", name, err)
		}
		env, err := l.tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/2"}, Connection: b.connection, Resource: b.authority(l.work.ID, "x/2").Resource})
		if err != nil || len(env) != 0 {
			t.Errorf("%s: run environment %v %v, want none", name, env, err)
		}
	}
	// Nothing brings the granted repository's events, so a wait on its PRs
	// or issues is refused with why, not parked on news that can't come.
	for _, cond := range []string{"pr:1:merged", "issue:2:closed"} {
		in := `{"conditions":["` + cond + `"],"reason":"r"}`
		if _, err := l.ops[gh.OpWait].Wait(context.Background(), web.authority(l.work.ID, "x/1"), domain.Payload{Data: json.RawMessage(in)}); !refusedWith(err, "not_registered") {
			t.Errorf("wait on %s: %v, want not_registered", cond, err)
		}
	}
	if out, err := l.call(t, binding{"github", "https://github.com/octo/private.git"}, gh.OpGitCredential, `{"protocol":"https","host":"github.com"}`); err == nil {
		t.Errorf("a repository the App isn't installed on got %v", out)
	}
}

// TestBindingGrantBesideEntries: a scope with an entry behaves as before
// when its binding grants another repository: with no repo named, the
// entry's; the binding's only when named, and anything else is still
// unregistered.
func TestBindingGrantBesideEntries(t *testing.T) {
	l := newGrantLab(t, repo)
	other := binding{"github", "https://github.com/octo/gadgets.git"}
	if out, err := l.call(t, other, gh.OpContext, `{}`); err != nil || out["repo"] != repo {
		t.Fatalf("context %v %v, want the entry's %s", out, err, repo)
	}
	if _, err := l.call(t, other, gh.OpPRCreate, `{"title":"x","body":"y","head":"b","repo":"octo/elsewhere"}`); !refusedWith(err, "unregistered_repo") {
		t.Errorf("an unregistered repository: %v", err)
	}
	// Named, the binding's repository is in the allowed set (the fake
	// serves only octo/widgets, so GitHub, not the tools, refuses it).
	if _, err := l.call(t, other, gh.OpPRCreate, `{"title":"x","body":"y","head":"b","repo":"octo/gadgets"}`); err == nil || refusedWith(err, "unregistered_repo") {
		t.Errorf("the binding's repository by name: %v", err)
	}
}

// TestBindingGrantDryRun: a daemon dry run reaches a repository that only
// the binding grants, which has no entry to carry it: a write reports
// dry_run and none reaches GitHub.
func TestBindingGrantDryRun(t *testing.T) {
	l := newGrantLabWith(t, true)
	out, err := l.call(t, binding{"github", "https://github.com/octo/widgets.git"}, gh.OpPRCreate, `{"title":"Answer","body":"From Slack.","head":"answer"}`)
	if err != nil || out["state"] != "dry_run" {
		t.Fatalf("pr.create in a dry run: %v %v", out, err)
	}
	for _, w := range l.fake.Writes() {
		// Signing in as the App is a POST too, and changes nothing.
		if !strings.HasSuffix(w.Path, "/access_tokens") {
			t.Errorf("a dry run wrote: %+v", w)
		}
	}
}
