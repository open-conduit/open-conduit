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
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/storage"
)

// workStore serves one Work to the tools' binding, and its scope as the config
// has it now when scope is set.
type workStore struct {
	w     domain.Work
	scope *domain.Scope
}

type workTx struct {
	storage.Tx
	workStore
}

func (s workStore) Transact(_ context.Context, _ storage.Guard, f func(storage.Tx) error) error {
	return f(workTx{workStore: s})
}

func (t workTx) Scope(id domain.ID) (domain.Scope, error) {
	if t.scope == nil || id != t.scope.ID {
		return domain.Scope{}, storage.ErrNotFound
	}
	return *t.scope, nil
}

func (t workTx) Work(id domain.ID) (domain.Work, error) {
	if id != t.w.ID {
		return domain.Work{}, storage.ErrNotFound
	}
	return t.w, nil
}

// apiOnly sends every request for github.com and api.github.com to the
// fake, so the client has github.com's real hosts. Any other host (a
// broker) is left as it is.
type apiOnly struct{ to *url.URL }

func (a apiOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "github.com" || r.URL.Host == "api.github.com" {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = a.to.Scheme, a.to.Host
	}
	return http.DefaultTransport.RoundTrip(r)
}

// brokerURL in a lab's auth is replaced by the URL of a broker that holds
// App 42's key and serves the daemon team-a on the lab's repository
// (installation 77), which then signs with a key GitHub doesn't know.
const brokerURL = "{broker}"

// gitCredLab is a GitHub App connection, the tools over it and a Work on
// issue 3 of octo/widgets.
func gitCredLab(t *testing.T, auth string) (*githubtest.Server, *gh.Tools, credCall) {
	t.Helper()
	return gitCredLabWith(t, auth, nil)
}

// gitCredLabWith is gitCredLab with the further connections (ID to
// config) the scope's bindings may name, all signing in with the same key.
func gitCredLabWith(t *testing.T, auth string, conns map[string]string) (*githubtest.Server, *gh.Tools, credCall) {
	t.Helper()
	work := domain.Work{ID: "work/3", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: gh.IssueKey(3, "")}}}
	return gitCredLabFor(t, auth, conns, work)
}

// gitCredLabFor is gitCredLabWith for work, in a scope that also registers
// the repositories extra names (owner/name).
func gitCredLabFor(t *testing.T, auth string, conns map[string]string, work domain.Work, extra ...string) (*githubtest.Server, *gh.Tools, credCall) {
	t.Helper()
	fake := githubtest.New(repo, "pat")
	t.Cleanup(fake.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("42", &key.PublicKey)
	fake.AddApp("43", &key.PublicKey)
	fake.AddApp("44", &key.PublicKey)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if strings.Contains(auth, brokerURL) {
		broker, daemonPEM := brokerFor(t, fake, "42", key, "team-a", []string{repo}, []int64{77})
		auth, pemText = strings.ReplaceAll(auth, brokerURL, broker.URL), daemonPEM
	}
	cfg, err := gh.ParseConnection([]byte(auth))
	if err != nil {
		t.Fatal(err)
	}
	to, _ := url.Parse(fake.URL)
	secrets := func(_ context.Context, name string) (string, error) {
		if name == gh.SecretToken {
			return "pat", nil
		}
		return pemText, nil
	}
	client, err := gh.NewClient(cfg, secrets, gh.ClientOptions{HTTP: &http.Client{Transport: apiOnly{to}}, Now: fake.Now, Sleep: func(_ context.Context, d time.Duration) error { fake.Advance(d); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	s, err := gh.ParseExtension([]byte(`{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	sources := []gh.Source{{Settings: s, Connection: "github", Client: client}}
	for _, r := range extra {
		x, err := gh.ParseExtension([]byte(`{"namespace":"github/github.com/`+r+`","scope":"eng","repo":"`+r+`"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, gh.Source{Settings: x, Connection: "github", Client: client})
	}
	writers := gh.NewWriters(func(scope domain.ID, id string) (json.RawMessage, gh.SecretFunc, bool) {
		c, ok := conns[id]
		return json.RawMessage(c), secrets, ok && scope == "eng"
	}, fake.Now)
	scope := &domain.Scope{ID: "eng"}
	tools, err := gh.NewTools(gh.ToolsOptions{Store: workStore{work, scope}, Sources: func() []gh.Source { return sources }, Now: fake.Now, Writers: writers})
	if err != nil {
		t.Fatal(err)
	}
	var op extension.Operation
	for _, o := range tools.Registration().Operations {
		if o.Name == gh.OpGitCredential {
			op = o
		}
	}
	call := credCall{op: op, work: work.ID, scope: scope}
	return fake, tools, call
}

// credCall calls github.git.credential as an execution of the Work, whose
// binding names connection.
type credCall struct {
	op         extension.Operation
	work       domain.ID
	connection string
	ops        []string
	scope      *domain.Scope
}

// lists applies a config in which the entry for entry (owner/name) has
// read_repos repos, and the scope no other entry.
func (c credCall) lists(entry string, repos ...string) {
	type x = map[string]any
	c.scope.Config.Data, _ = json.Marshal(x{"extensions": []x{{"type": gh.Type, "config": x{"namespace": "github/github.com/" + entry, "scope": "eng", "repo": entry, "read_repos": repos}}}})
}

func (c credCall) as(connection string) credCall {
	c.connection = connection
	return c
}

// granted is the call made by an execution granted ops.
func (c credCall) granted(ops ...string) credCall {
	c.ops = ops
	return c
}

func (c credCall) run(ctx context.Context, exec domain.ID, in string) (domain.Payload, error) {
	return c.op.Handler(ctx, extension.Authority{ScopeID: "eng", WorkID: c.work, ExecutionID: exec, Connection: c.connection, Operations: c.ops}, domain.Payload{Data: json.RawMessage(in)})
}

func (c credCall) do(exec domain.ID, in string) (domain.Payload, error) {
	return c.run(context.Background(), exec, in)
}

func (c credCall) withRequestID(exec domain.ID, in string) (domain.Payload, error) {
	return c.run(extension.WithCallRequestID(context.Background(), "retry-1"), exec, in)
}

type credential struct {
	Username, Password string
	ExpiresAt          string `json:"expires_at"`
	URL                string
	PushRefused        string `json:"push_refused"`
	NoCredential       string `json:"no_credential"`
}

func credentialOf(t *testing.T, p domain.Payload) credential {
	t.Helper()
	var c credential
	if err := json.Unmarshal(p.Data, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestGitCredentialServesOnlyGit: github.git.credential declares that it
// serves git.credential, so the host answers only git's credential helper's
// call of it and refuses the agent's own (MCP call, os call) with
// capability_only before any gate: without the declaration, a direct call
// would be gated as any other and, once approved, hand the token to the
// model.
func TestGitCredentialServesOnlyGit(t *testing.T) {
	_, _, call := gitCredLab(t, `{"auth":"app","app_id":"42"}`)
	if call.op.Name != gh.OpGitCredential || call.op.Serves != extension.CapabilityGitCredential {
		t.Fatalf("%s serves %q, want %q", call.op.Name, call.op.Serves, extension.CapabilityGitCredential)
	}
}

// TestGitCredential: git's credential for the Work's repository is an App
// installation token minted for that one repository with contents: write,
// handed out again while it lasts, and only for https on github.com. The
// host revokes every token an execution was given once its segment ends,
// or in the sweep if it missed that end.
func TestGitCredential(t *testing.T) {
	fake, tools, call := gitCredLab(t, `{"auth":"app","app_id":"42"}`)
	out, err := call.do("x/1", `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`)
	if err != nil {
		t.Fatal(err)
	}
	c := credentialOf(t, out)
	if c.Username != "x-access-token" || !strings.HasPrefix(c.Password, "ghs_") || c.ExpiresAt == "" {
		t.Fatalf("credential %+v", c)
	}
	scope, ok := fake.Scope(c.Password)
	if !ok || !slices.Equal(scope.Repositories, []string{"widgets"}) || len(scope.Permissions) != 1 || scope.Permissions["contents"] != "write" {
		t.Fatalf("minted for %+v (valid %v), want widgets with contents: write only", scope, ok)
	}
	// Asked again (git's fetch, then its push), the same token.
	again, _ := call.do("x/1", `{"protocol":"https","host":"github.com"}`)
	if credentialOf(t, again).Password != c.Password || fake.InstallationTokensIssued() != 1 {
		t.Fatalf("minted %d tokens for one execution", fake.InstallationTokensIssued())
	}
	// Another execution gets its own.
	other, _ := call.do("x/2", `{"protocol":"https","host":"github.com"}`)
	if o := credentialOf(t, other).Password; o == "" || o == c.Password {
		t.Fatalf("x/2 got %q", o)
	}
	// Any other URL gets no credential: plain http, another host, another
	// repository's path.
	for _, in := range []string{
		`{"protocol":"http","host":"github.com"}`,
		`{"protocol":"https","host":"gist.github.com"}`,
		`{"protocol":"https","host":"evil.example","path":"octo/widgets.git"}`,
		`{"protocol":"https","host":"github.com","path":"octo/other.git"}`,
	} {
		out, err := call.do("x/1", in)
		if err != nil || credentialOf(t, out).Password != "" {
			t.Errorf("%s: %s %v, want no credential", in, out.Data, err)
		}
	}
	if _, err := call.do("x/1", `{"protocol":"https","host":"github.com","user":"me"}`); err == nil {
		t.Error("unknown input accepted")
	}
	// A call with a request ID would keep the token for replay.
	var op *extension.OperationError
	if _, err := call.withRequestID("x/1", `{"protocol":"https","host":"github.com"}`); !errors.As(err, &op) || op.Code != "request_id_refused" {
		t.Errorf("a call with a request ID: %v", err)
	}
	if err := tools.RevokeGitTokens(context.Background(), "x/1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.Scope(c.Password); ok {
		t.Fatal("the execution's token still works once its segment ended")
	}
	if _, ok := fake.Scope(credentialOf(t, other).Password); !ok {
		t.Fatal("revoking x/1's tokens revoked x/2's")
	}
	// The sweep revokes what's left of executions that aren't running.
	if err := tools.SweepGitTokens(context.Background(), func(ids []domain.ID) (map[domain.ID]bool, error) {
		return map[domain.ID]bool{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.Scope(credentialOf(t, other).Password); ok {
		t.Fatal("the sweep left an ended execution's token working")
	}
	// The next segment of x/1 gets a new token.
	next, _ := call.do("x/1", `{"protocol":"https","host":"github.com"}`)
	if p := credentialOf(t, next).Password; p == "" || p == c.Password {
		t.Fatalf("next segment got %q", p)
	}
	// A sweep that can't tell what is running revokes nothing.
	if err := tools.SweepGitTokens(context.Background(), func([]domain.ID) (map[domain.ID]bool, error) { return nil, errors.New("down") }); err == nil {
		t.Fatal("a failed listing was taken as nothing running")
	}
	if _, ok := fake.Scope(credentialOf(t, next).Password); !ok {
		t.Fatal("a failed listing revoked a token")
	}
}

// TestGitCredentialBrokered: through a broker that holds the App's key,
// git's credential is still minted for the one repository with only the
// granted operations' permissions, and revoked once the segment ends
// (#742).
func TestGitCredentialBrokered(t *testing.T) {
	fake, tools, call := gitCredLab(t, `{"auth":"app","app_id":"team-a","app_api_url":"`+brokerURL+`","git":"bot"}`)
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "workflows": "write"})
	out, err := call.granted(gh.OpPRCreate).do("x/1", `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`)
	if err != nil {
		t.Fatal(err)
	}
	c := credentialOf(t, out)
	scope, ok := fake.Scope(c.Password)
	if !ok || !slices.Equal(scope.Repositories, []string{"widgets"}) || !maps.Equal(scope.Permissions, map[string]string{"contents": "write", "pull_requests": "write"}) {
		t.Fatalf("minted for %+v (valid %v), want widgets alone with contents and pull requests write", scope, ok)
	}
	if app, _ := fake.TokenApp(c.Password); app != "42" {
		t.Fatalf("minted by App %q, want 42 through the broker", app)
	}
	if u := fake.Unauthorized(); len(u) != 0 {
		t.Fatalf("GitHub refused %v", u)
	}
	if err := tools.RevokeGitTokens(context.Background(), "x/1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.Scope(c.Password); ok {
		t.Fatal("the execution's token still works once its segment ended")
	}
}

// TestGitCredentialWithoutAnIssue: Work that owns no issue (a Slack thread,
// a job, child Work) gets git's credential for the repository git asks for,
// when its scope registers it: the only one without a path, the one the
// path names among several, and none for a repository it doesn't register
// (#590).
func TestGitCredentialWithoutAnIssue(t *testing.T) {
	thread := domain.Work{ID: "work/thread", Kind: "slack.conversation", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: "slack/T1", ExternalID: "C1/1.0"}}}
	fake, _, call := gitCredLabFor(t, `{"auth":"app","app_id":"42"}`, nil, thread)
	out, err := call.do("x/1", `{"protocol":"https","host":"github.com"}`)
	if err != nil {
		t.Fatal(err)
	}
	if scope, ok := fake.Scope(credentialOf(t, out).Password); !ok || !slices.Equal(scope.Repositories, []string{"widgets"}) {
		t.Fatalf("minted for %+v (valid %v)", scope, ok)
	}

	_, _, call = gitCredLabFor(t, `{"auth":"app","app_id":"42"}`, nil, thread, "octo/gadgets")
	if out, err := call.do("x/1", `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`); err != nil || credentialOf(t, out).Password == "" {
		t.Fatalf("named among several: %s %v", out.Data, err)
	}
	if out, err := call.do("x/1", `{"protocol":"https","host":"github.com","path":"octo/elsewhere.git"}`); err != nil || credentialOf(t, out).Password != "" {
		t.Fatalf("unregistered: %s %v, want no credential", out.Data, err)
	}
	var op *extension.OperationError
	if _, err := call.do("x/1", `{"protocol":"https","host":"github.com"}`); !errors.As(err, &op) || op.Code != "repo_required" {
		t.Fatalf("no path among several: %v", err)
	}
}

// TestGitCredentialWaitsForPropagation: GitHub can refuse a token it has
// just minted for push ("Permission to <repo>.git denied") for a few
// seconds and then accept it, so a token is handed to git only once git's
// first request of a push, the receive-pack advertisement, accepts it. One
// still refused once the checks run out is revoked and refused with a code
// saying so, and the next ask mints afresh.
func TestGitCredentialWaitsForPropagation(t *testing.T) {
	fake, _, call := gitCredLab(t, `{"auth":"app","app_id":"42"}`)
	in := `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`
	fake.SetGitPropagation(3 * time.Second)
	out, err := call.do("x/1", in)
	if err != nil {
		t.Fatal(err)
	}
	c := credentialOf(t, out)
	if !fake.GitPushable(c.Password) {
		t.Fatal("handed git a token GitHub's git service still refuses for push")
	}
	if n := fake.GitPushChecks(); n < 2 {
		t.Fatalf("%d push checks, want the refused one and the accepted one", n)
	}
	// The cached token was accepted once; handing it out again checks nothing.
	before := fake.GitPushChecks()
	if again, _ := call.do("x/1", in); credentialOf(t, again).Password != c.Password || fake.GitPushChecks() != before {
		t.Fatal("the accepted token was checked or minted again")
	}

	fake.SetGitPropagation(time.Hour)
	_, err = call.do("x/2", in)
	var op *extension.OperationError
	if !errors.As(err, &op) || op.Code != "git_token_unaccepted" {
		t.Fatalf("a token never accepted: %v, want git_token_unaccepted", err)
	}
	issued := fake.InstallationTokensIssued()
	tok := fmt.Sprintf("ghs_42_%d", issued)
	if _, ok := fake.Scope(tok); ok {
		t.Fatal("the refused token was left live")
	}
	fake.SetGitPropagation(0)
	if _, err := call.do("x/2", in); err != nil || fake.InstallationTokensIssued() != issued+1 {
		t.Fatalf("after a refusal: %v, %d tokens minted, want a new one", err, fake.InstallationTokensIssued()-issued)
	}
}

// TestGitCredentialGrantedPermissions: the git token carries, beyond
// contents: write, the write permissions the execution's granted
// operations need (issues for an issue comment, pull requests for the PR
// operations), so a pushed "Closes #12" closes the issue as the bot. Reads
// add nothing, and a permission the App's installation lacks is left out
// rather than failing the push.
func TestGitCredentialGrantedPermissions(t *testing.T) {
	fake, _, call := gitCredLab(t, `{"auth":"app","app_id":"42"}`)
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read"})
	in := `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`
	mint := func(exec domain.ID, c credCall) map[string]string {
		t.Helper()
		out, err := c.do(exec, in)
		if err != nil {
			t.Fatal(err)
		}
		scope, ok := fake.Scope(credentialOf(t, out).Password)
		if !ok {
			t.Fatalf("%s: no valid token", exec)
		}
		return scope.Permissions
	}
	author := call.granted(gh.OpIssueView, gh.OpIssueComment, gh.OpIssueCreate, gh.OpPRCreate, gh.OpPRReply, gh.OpChecks, gh.OpGitCredential)
	if got, want := mint("x/1", author), map[string]string{"contents": "write", "issues": "write", "pull_requests": "write"}; !maps.Equal(got, want) {
		t.Errorf("author binding: minted %v, want %v", got, want)
	}
	if got, want := mint("x/2", call.granted(gh.OpIssueView, gh.OpPRView, gh.OpPRReview, gh.OpGitCredential)), map[string]string{"contents": "write", "pull_requests": "write"}; !maps.Equal(got, want) {
		t.Errorf("reviewer binding: minted %v, want %v", got, want)
	}
	if got, want := mint("x/3", call.granted(gh.OpIssueView, gh.OpPRList, gh.OpGitCredential)), map[string]string{"contents": "write"}; !maps.Equal(got, want) {
		t.Errorf("read-only binding: minted %v, want %v", got, want)
	}
	// An installation with Issues read only: the token goes without, and
	// git still gets one (the fake refuses a token asking for more than
	// the installation holds, as GitHub does).
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "issues": "read", "pull_requests": "write"})
	if got, want := mint("x/4", author), map[string]string{"contents": "write", "pull_requests": "write"}; !maps.Equal(got, want) {
		t.Errorf("installation without Issues write: minted %v, want %v", got, want)
	}
}

// TestGitCredentialStaticToken: a connection signed in with a token has
// nothing to mint, and says so.
func TestGitCredentialStaticToken(t *testing.T) {
	fake, _, call := gitCredLab(t, `{}`)
	_, err := call.do("x/1", `{"protocol":"https","host":"github.com"}`)
	var op *extension.OperationError
	if !errors.As(err, &op) || op.Code != "github_static_token" {
		t.Fatalf("token connection: %v", err)
	}
	if fake.InstallationTokensIssued() != 0 {
		t.Fatal("minted a token on a token connection")
	}
}

// TestGitHandlerScopes: the fake's git endpoint enforces what a token was
// minted for, as github.com does (the Docker test pushes through it).
func TestGitHandlerScopes(t *testing.T) {
	fake, _, call := gitCredLab(t, `{"auth":"app","app_id":"42"}`)
	out, _ := call.do("x/1", `{"protocol":"https","host":"github.com"}`)
	tok := credentialOf(t, out).Password
	h := fake.GitHandler(t.TempDir(), "/nonexistent-git")
	for path, want := range map[string]int{
		"/octo/other.git/info/refs?service=git-receive-pack":       http.StatusUnauthorized,
		"/elsewhere/widgets.git/info/refs?service=git-upload-pack": http.StatusUnauthorized,
	} {
		r, _ := http.NewRequest(http.MethodGet, "https://github.com"+path, nil)
		r.SetBasicAuth("x-access-token", tok)
		w := &recorder{h: http.Header{}}
		h.ServeHTTP(w, r)
		if w.code != want {
			t.Errorf("%s: %d, want %d", path, w.code, want)
		}
	}
}

type recorder struct {
	h    http.Header
	code int
}

func (r *recorder) Header() http.Header         { return r.h }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(c int)           { r.code = c }

// TestRunEnvironment: a connection with git "bot" gives each run of its
// repository's Work the toolbelt's git transport for the GitHub web host,
// with git's credential helpers cleared, signing
// off and the bot user of the App that mints git's tokens (the bot App,
// else the sign-in App) as author and committer, with the noreply address
// GitHub links to that user. The identity is looked up once. A connection
// without git "bot" gives only the static token helper, and git "bot"
// needs an App.
func TestRunEnvironment(t *testing.T) {
	for _, c := range []struct{ name, auth, app string }{
		{"sign-in App", `{"auth":"app","app_id":"42","git":"bot"}`, "42"},
		{"bot App", `{"auth":"token","bot_app_id":"43","git":"bot"}`, "43"},
		{"bot App over a sign-in App", `{"auth":"app","app_id":"42","bot_app_id":"43","git":"bot"}`, "43"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake, tools, call := gitCredLab(t, c.auth)
			_, login, id := githubtest.AppBot(c.app)
			email := fmt.Sprintf("%d+%s@users.noreply.github.com", id, login)
			for i := 0; i < 2; i++ {
				env, err := tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: call.work, ExecutionID: "x/1"}})
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]string{
					"GIT_CONFIG_COUNT": "6",
					"GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": "",
					"GIT_CONFIG_KEY_1": "commit.gpgsign", "GIT_CONFIG_VALUE_1": "false",
					"GIT_CONFIG_KEY_2": "tag.gpgsign", "GIT_CONFIG_VALUE_2": "false",
					"GIT_CONFIG_KEY_3": "alias.remote-open-conduit", "GIT_CONFIG_VALUE_3": "!os git-remote",
					"GIT_CONFIG_KEY_4": "protocol.open-conduit.allow", "GIT_CONFIG_VALUE_4": "always",
					"GIT_CONFIG_KEY_5": "url.open-conduit::https://github.com/.insteadOf", "GIT_CONFIG_VALUE_5": "https://github.com/",
					"GIT_AUTHOR_NAME": login, "GIT_AUTHOR_EMAIL": email, "GIT_COMMITTER_NAME": login, "GIT_COMMITTER_EMAIL": email,
				}
				if !maps.Equal(env, want) {
					t.Fatalf("env %v, want %v", env, want)
				}
			}
			n := 0
			for _, r := range fake.Requests() {
				if r == "GET /app" {
					n++
				}
			}
			if n != 1 {
				t.Errorf("GET /app %d times, want once", n)
			}
		})
	}
	_, tools, call := gitCredLab(t, `{"auth":"app","app_id":"42"}`)
	tokenOnly := map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "credential.https://github.com.helper", "GIT_CONFIG_VALUE_0": gh.TokenHelper}
	if env, err := tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: call.work, ExecutionID: "x/1"}}); err != nil || !maps.Equal(env, tokenOnly) {
		t.Errorf("without git bot: %v, %v; want only the static token helper", env, err)
	}
	if _, err := gh.ParseConnection([]byte(`{"auth":"token","git":"bot"}`)); err == nil {
		t.Error(`git "bot" on a token connection without a bot App was accepted`)
	}
	if _, err := gh.ParseConnection([]byte(`{"git":"someone"}`)); err == nil {
		t.Error("an unknown git was accepted")
	}
}

// TestTokenHelper runs the static token helper as git would: `get` answers
// with GH_TOKEN, else GITHUB_TOKEN; without either, and for any other
// action, it says nothing, so git asks its next helper.
func TestTokenHelper(t *testing.T) {
	run := func(action string, env ...string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", strings.TrimPrefix(gh.TokenHelper, "!")+` "$@"`, "helper", action)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		return string(out)
	}
	for _, c := range []struct {
		action string
		env    []string
		want   string
	}{
		{"get", []string{"GH_TOKEN=gh-tok", "GITHUB_TOKEN=other"}, "username=x-access-token\npassword=gh-tok\n"},
		{"get", []string{"GITHUB_TOKEN=github-tok"}, "username=x-access-token\npassword=github-tok\n"},
		{"get", nil, ""},
		{"store", []string{"GH_TOKEN=gh-tok"}, ""},
	} {
		if got := run(c.action, c.env...); got != c.want {
			t.Errorf("%s with %v: %q, want %q", c.action, c.env, got, c.want)
		}
	}
}

// TestRunEnvironmentBinding: a binding naming another `github` connection
// with git "bot" (a second App) commits as that App's bot user and pushes
// with a token that App minted, while a binding in the same scope naming
// none, the entry's, or one the extension can't act as stays on the entry's
// connection. The binding's connection decides: one without git "bot"
// leaves git the operator's (with only the static token helper) even though
// the entry sets it, and one that
// can't be used fails the run rather than falling back.
func TestRunEnvironmentBinding(t *testing.T) {
	fake, tools, call := gitCredLabWith(t, `{"auth":"app","app_id":"42","git":"bot"}`, map[string]string{
		"github-reviewer": `{"auth":"app","app_id":"44","git":"bot"}`,
		"github-plain":    `{"auth":"app","app_id":"44"}`,
		"github-ghe":      `{"api_url":"https://ghe.example/api/v3","auth":"app","app_id":"44","git":"bot"}`,
	})
	env := func(conn string) (map[string]string, error) {
		return tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: call.work, ExecutionID: domain.ID("x/" + conn)}, Connection: conn})
	}
	minted := func(conn string) string {
		t.Helper()
		out, err := call.as(conn).do(domain.ID("x/"+conn), `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`)
		if err != nil {
			t.Fatalf("%s: %v", conn, err)
		}
		app, ok := fake.TokenApp(credentialOf(t, out).Password)
		if !ok {
			t.Fatalf("%s: credential not an installation token", conn)
		}
		return app
	}
	for conn, app := range map[string]string{"github-reviewer": "44", "": "42", "github": "42", "slack": "42"} {
		e, err := env(conn)
		if err != nil {
			t.Fatalf("%q: %v", conn, err)
		}
		_, login, _ := githubtest.AppBot(app)
		if e["GIT_AUTHOR_NAME"] != login || e["GIT_COMMITTER_NAME"] != login || e["GIT_CONFIG_VALUE_3"] != "!os git-remote" {
			t.Errorf("binding naming %q: env %v, want App %s's bot", conn, e, app)
		}
		if got := minted(conn); got != app {
			t.Errorf("binding naming %q: git token minted by App %s, want %s", conn, got, app)
		}
	}
	if e, err := env("github-plain"); err != nil || e["GIT_CONFIG_COUNT"] != "1" || e["GIT_CONFIG_VALUE_0"] != gh.TokenHelper || e["GIT_AUTHOR_NAME"] != "" {
		t.Errorf("binding connection without git bot: %v, %v; want only the static token helper", e, err)
	}
	if _, err := env("github-ghe"); err == nil {
		t.Error("a binding connection on another GitHub fell back to the entry's")
	}
	var op *extension.OperationError
	if _, err := call.as("github-ghe").do("x/ghe", `{"protocol":"https","host":"github.com"}`); !errors.As(err, &op) || op.Code != "github_writer" {
		t.Errorf("credential for a binding connection on another GitHub: %v", err)
	}
}

// TestGitCredentialConfiguredPermissions: a connection's git_permissions
// add to every token it mints (#1053), each only while the App's
// installation holds it. Negative control: the same binding on a
// connection without them gets contents: write alone.
func TestGitCredentialConfiguredPermissions(t *testing.T) {
	in := `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`
	mint := func(fake *githubtest.Server, exec domain.ID, c credCall) map[string]string {
		t.Helper()
		out, err := c.do(exec, in)
		if err != nil {
			t.Fatal(err)
		}
		scope, ok := fake.Scope(credentialOf(t, out).Password)
		if !ok {
			t.Fatalf("%s: no valid token", exec)
		}
		return scope.Permissions
	}
	fake, _, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot","git_permissions":{"workflows":"write","contents":"read"}}`)
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "workflows": "write", "metadata": "read"})
	if got, want := mint(fake, "x/1", call.granted(gh.OpGitCredential)), map[string]string{"contents": "write", "workflows": "write"}; !maps.Equal(got, want) {
		t.Errorf("with git_permissions: minted %v, want %v (contents: read never narrows the token)", got, want)
	}
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "metadata": "read"})
	if got, want := mint(fake, "x/2", call.granted(gh.OpGitCredential)), map[string]string{"contents": "write"}; !maps.Equal(got, want) {
		t.Errorf("installation without Workflows: minted %v, want %v", got, want)
	}

	fake, _, call = gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot"}`)
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "workflows": "write", "metadata": "read"})
	if got, want := mint(fake, "x/3", call.granted(gh.OpGitCredential)), map[string]string{"contents": "write"}; !maps.Equal(got, want) {
		t.Errorf("without git_permissions: minted %v, want %v", got, want)
	}
}

// TestParseConnectionGitPermissions: git_permissions take GitHub's
// permission names and levels, and need git "bot".
func TestParseConnectionGitPermissions(t *testing.T) {
	ok := `{"auth":"app","app_id":"42","git":"bot","git_permissions":{"workflows":"write","actions":"read"}}`
	if c, err := gh.ParseConnection([]byte(ok)); err != nil || c.GitPermissions["workflows"] != "write" {
		t.Fatalf("valid: %+v %v", c, err)
	}
	for name, cfg := range map[string]string{
		"no git bot":  `{"auth":"app","app_id":"42","git_permissions":{"workflows":"write"}}`,
		"bad name":    `{"auth":"app","app_id":"42","git":"bot","git_permissions":{"Work Flows":"write"}}`,
		"bad level":   `{"auth":"app","app_id":"42","git":"bot","git_permissions":{"workflows":"all"}}`,
		"empty level": `{"auth":"app","app_id":"42","git":"bot","git_permissions":{"workflows":""}}`,
	} {
		if _, err := gh.ParseConnection([]byte(cfg)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
