package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
)

func doctorChecks(t *testing.T, x *gh.Extension) (ordinary, deep func(context.Context) inproc.CheckResult) {
	t.Helper()
	for _, c := range x.Checks() {
		run := c.Run
		f := func(ctx context.Context) inproc.CheckResult { return run(ctx, protocol.CheckConfig{}) }
		switch {
		case c.Deep:
			deep = f
		case !c.Offline && ordinary == nil:
			ordinary = f
		}
	}
	if ordinary == nil || deep == nil {
		t.Fatalf("checks: %+v", x.Checks())
	}
	return ordinary, deep
}

// TestExtensionDoctor: with no entries both checks say so; the ordinary
// check reports the host's registrations without a service call, and the
// connection test signs in as the entry's connection and as each other
// `github` connection the scope's bindings name, with secrets resolved
// through the host's scoped resolver.
func TestExtensionDoctor(t *testing.T) {
	ordinary, deep := doctorChecks(t, gh.NewExtension(nil))
	if c := ordinary(context.Background()); c.Status != inproc.CheckInfo || c.Code != "not_configured" {
		t.Fatalf("no entries: %+v", c)
	}
	if c := deep(context.Background()); c.Status != inproc.CheckInfo || c.Code != "not_configured" {
		t.Fatalf("no entries (deep): %+v", c)
	}

	fake := githubtest.New("octo/widgets", "tok", "rev")
	t.Cleanup(fake.Close)
	fake.SetPermissions(map[string]bool{"pull": true, "push": true})
	settings, err := gh.ParseExtension([]byte(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	view := gh.View{
		Entries: []gh.ViewEntry{{Name: "github/eng/main", Scope: "eng", Connection: "owner", Settings: settings,
			Scan: &gh.Scan{LastError: "rate_limited", Failures: 2}, Projection: "label_failed"}},
		Failed: map[string]string{"github/x": "github_connection_type"},
	}
	x := gh.NewExtension(func(context.Context) gh.View { return view })
	tokens := map[string]string{"owner": "tok", "reviewer": "rev", "stranger": "nope"}
	var asked []string
	if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(_ context.Context, scope domain.ID, conn string, names []string) (map[string]string, error) {
		asked = append(asked, string(scope)+"/"+conn)
		tok, ok := tokens[conn]
		if scope != "eng" || !ok || len(names) != 1 || names[0] != gh.SecretToken {
			return nil, errors.New("unauthorized")
		}
		return map[string]string{names[0]: tok}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	api := json.RawMessage(`{"api_url":"` + fake.URL + `"}`)
	conn := func(id, typ string) protocol.ConnectionEntry {
		return protocol.ConnectionEntry{ID: id, Type: typ, Config: api, Secrets: []string{gh.SecretToken}}
	}
	owner := conn("owner", gh.Type)
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: &owner,
		BindingConnections: []protocol.ConnectionEntry{owner, conn("reviewer", gh.Type), conn("stranger", gh.Type), conn("chat", "slack")}}}})
	ordinary, deep = doctorChecks(t, x)

	c := ordinary(context.Background())
	items := strings.Join(c.Items, "\n")
	if c.Status != inproc.CheckFail || c.Code != "github_connection_type" || !strings.Contains(items, "github/x: not registered (github_connection_type)") ||
		!strings.Contains(items, "github/w: reconcile failing (rate_limited, 2 failures); projection label_failed") || len(asked) != 0 {
		t.Fatalf("ordinary: %+v (secrets asked %v)", c, asked)
	}

	c = deep(context.Background())
	items = strings.Join(c.Items, "\n")
	for _, want := range []string{"github/w: pull=true push=true admin=false", "github/w: binding connection reviewer: authenticated", "github/w: binding connection stranger: credential_rejected: GitHub refused the credential"} {
		if !strings.Contains(items, want) {
			t.Fatalf("deep: missing %q in %+v", want, c)
		}
	}
	if c.Status != inproc.CheckFail || c.Code != "credential_rejected" || strings.Contains(items, "chat") || strings.Contains(items, "connection owner") {
		t.Fatalf("deep: %+v", c)
	}

	// The entry's own connection unavailable is reported, not skipped.
	x.Configure(context.Background(), protocol.ConfigureParams{})
	if c := deep(context.Background()); c.Code != "credential_unavailable" || len(c.Items) != 1 || !strings.Contains(c.Items[0], "run gh auth login") {
		t.Fatalf("no configured connection: %+v", c)
	}
}

// TestExtensionDoctorLiveWriter: the connection test verifies through the
// client the registered entry runs with, and warns restart_required when the
// connection config has since moved writes to a bot App and git to the bot,
// rather than reporting the configured bot writer as authenticated (#276).
func TestExtensionDoctorLiveWriter(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok", "rev")
	t.Cleanup(fake.Close)
	fake.SetPermissions(map[string]bool{"pull": true, "push": true})
	fake.RequireChecks("main", "ci")
	settings, err := gh.ParseExtension([]byte(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	secrets := func(_ context.Context, name string) (string, error) {
		if name != gh.SecretToken {
			return "", gh.ErrCredential
		}
		return "tok", nil
	}
	live, err := gh.NewClient(gh.ConnectionConfig{APIURL: fake.URL, Auth: "token"}, secrets, gh.ClientOptions{Now: fake.Now})
	if err != nil {
		t.Fatal(err)
	}
	view := gh.View{Entries: []gh.ViewEntry{{Name: "github/eng/main", Scope: "eng", Connection: "owner", Settings: settings, Client: live}}}
	x := gh.NewExtension(func(context.Context) gh.View { return view })
	if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(_ context.Context, _ domain.ID, _ string, names []string) (map[string]string, error) {
		return nil, errors.New("the configured client must not be called")
	}}); err != nil {
		t.Fatal(err)
	}
	configure := func(cfg string) {
		owner := protocol.ConnectionEntry{ID: "owner", Type: gh.Type, Config: json.RawMessage(cfg), Secrets: []string{gh.SecretToken, gh.SecretBotPrivateKey}}
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: &owner}}})
	}
	_, deep := doctorChecks(t, x)

	configure(`{"api_url":"` + fake.URL + `","bot_app_id":"42","git":"bot"}`)
	c := deep(context.Background())
	items := strings.Join(c.Items, "\n")
	want := "github/w: restart_required: writes still go out as the connection's token, the config names bot App 42; git still works as the owner, the config says the bot"
	if c.Status != inproc.CheckWarn || c.Code != "restart_required" || !strings.Contains(items, want) ||
		!strings.Contains(items, "github/w: pull=true push=true admin=false") || strings.Contains(items, "bot writer authenticated") {
		t.Fatalf("drifted: %+v", c)
	}

	// Once the config matches the running client again, nothing is raised.
	configure(`{"api_url":"` + fake.URL + `"}`)
	if c := deep(context.Background()); c.Status != inproc.CheckOK || c.Code != "verified" || strings.Contains(strings.Join(c.Items, "\n"), "restart_required") {
		t.Fatalf("in step: %+v", c)
	}
}

// TestExtensionDoctorExposure: the connection test warns when the base
// branch has no protection or ruleset, and when a public repository with no
// labels.require starts a binding that runs unconfined on the host (#346).
// Either is quiet once fixed.
func TestExtensionDoctorExposure(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok", "rev")
	t.Cleanup(fake.Close)
	fake.SetPermissions(map[string]bool{"pull": true, "push": true})
	secrets := func(_ context.Context, name string) (string, error) { return "tok", nil }
	client, err := gh.NewClient(gh.ConnectionConfig{APIURL: fake.URL, Auth: "token"}, secrets, gh.ClientOptions{Now: fake.Now})
	if err != nil {
		t.Fatal(err)
	}
	entry := func(cfg string) gh.View {
		settings, err := gh.ParseExtension([]byte(cfg), nil)
		if err != nil {
			t.Fatal(err)
		}
		return gh.View{Entries: []gh.ViewEntry{{Name: "github/eng/main", Scope: "eng", Connection: "owner", Settings: settings, Client: client}}}
	}
	view := entry(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets"}`)
	x := gh.NewExtension(func(context.Context) gh.View { return view })
	if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{gh.SecretToken: "tok"}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	owner := protocol.ConnectionEntry{ID: "owner", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `"}`), Secrets: []string{gh.SecretToken}}
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: &owner}}})
	var deep func(context.Context, protocol.CheckConfig) inproc.CheckResult
	for _, c := range x.Checks() {
		if c.Deep {
			deep = c.Run
		}
	}
	scope := func(isolation string) protocol.CheckConfig {
		return protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng",
			Routes:   []protocol.CheckRoute{{Name: "issues", Handler: gh.Type, Binding: "agent"}},
			Bindings: []protocol.CheckBinding{{Name: "agent", Executor: "claude-code", Isolation: isolation}}}}}
	}
	run := func(cfg protocol.CheckConfig) (inproc.CheckResult, string) {
		c := deep(context.Background(), cfg)
		return c, strings.Join(c.Items, "\n")
	}

	// Private, unprotected: only the branch warns.
	c, items := run(scope(""))
	if c.Code != "base_unprotected" || !strings.Contains(items, "octo/widgets main has no branch protection or ruleset") || strings.Contains(items, "is public") {
		t.Fatalf("unprotected: %+v", c)
	}
	// A ruleset on main is protection enough.
	fake.RequireRulesetChecks("main", "ci")
	if c, items = run(scope("")); c.Status != inproc.CheckOK || strings.Contains(items, "no branch protection") {
		t.Fatalf("ruleset: %+v", c)
	}

	// Public with no labels.require and an unsandboxed agent warns; a
	// sandbox, a container or a require label each quiets it.
	fake.SetPublic(true)
	if c, items = run(scope("")); c.Code != "public_unconfined" || !strings.Contains(items, "octo/widgets is public, no labels.require is set and binding agent run unsandboxed") {
		t.Fatalf("public: %+v", c)
	}
	for _, iso := range []string{protocol.IsolationSandbox, protocol.IsolationContainer} {
		if c, _ = run(scope(iso)); c.Status != inproc.CheckOK {
			t.Fatalf("public with %s: %+v", iso, c)
		}
	}
	view = entry(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets","labels":{"require":["agent"]}}`)
	if c, _ = run(scope("")); c.Status != inproc.CheckOK {
		t.Fatalf("public with labels.require: %+v", c)
	}
}

// TestExtensionDoctorBindingPermissions: the connection test reads the App
// installation's permissions and warns about a binding granted an operation
// they don't cover: github.pr.resolve on a bot App without Contents write
// (#459). Negative control: the same binding once the App has Contents
// write reports nothing.
func TestExtensionDoctorBindingPermissions(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	t.Cleanup(fake.Close)
	fake.SetPermissions(map[string]bool{"pull": true, "push": true})
	fake.RequireRulesetChecks("main", "ci")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("7", &key.PublicKey)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	settings, err := gh.ParseExtension([]byte(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	view := gh.View{Entries: []gh.ViewEntry{{Name: "github/eng/main", Scope: "eng", Connection: "owner", Settings: settings}}}
	x := gh.NewExtension(func(context.Context) gh.View { return view })
	if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(_ context.Context, _ domain.ID, _ string, names []string) (map[string]string, error) {
		out := map[string]string{}
		for _, n := range names {
			out[n] = map[string]string{gh.SecretToken: "tok", gh.SecretBotPrivateKey: pemText}[n]
		}
		return out, nil
	}}); err != nil {
		t.Fatal(err)
	}
	owner := protocol.ConnectionEntry{ID: "owner", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `"}`), Secrets: []string{gh.SecretToken}}
	reviewerCfg := json.RawMessage(`{"api_url":"` + fake.URL + `","bot_app_id":"7"}`)
	reviewer := protocol.ConnectionEntry{ID: "reviewer", Type: gh.Type, Config: reviewerCfg, Secrets: []string{gh.SecretToken, gh.SecretBotPrivateKey}}
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: &owner,
		BindingConnections: []protocol.ConnectionEntry{owner, reviewer}}}})
	var deep func(context.Context, protocol.CheckConfig) inproc.CheckResult
	for _, c := range x.Checks() {
		if c.Deep {
			deep = c.Run
		}
	}
	cfg := protocol.CheckConfig{
		Connections: []protocol.CheckConnection{{ID: "owner", Type: gh.Type}, {ID: "reviewer", Type: gh.Type, Config: reviewerCfg}},
		Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{
			{Name: "review", Executor: "claude-code", Connection: "reviewer", Operations: []string{gh.OpPRView, gh.OpPRReview, gh.OpPRResolve}},
			// The entry's own token connection: GitHub doesn't report a
			// token's permissions, so nothing is said of it.
			{Name: "agent", Executor: "claude-code", Operations: []string{gh.OpPRResolve}},
		}}},
	}

	fake.SetInstallationPermissions(map[string]string{"pull_requests": "write", "contents": "read", "metadata": "read"})
	c := deep(context.Background(), cfg)
	items := strings.Join(c.Items, "\n")
	want := "github/w: binding review is granted github.pr.resolve, but bot App 7 has Contents read on octo/widgets, not write, so GitHub refuses it; grant Contents write"
	if c.Status != inproc.CheckWarn || c.Code != "permission_missing" || !strings.Contains(items, want) ||
		strings.Contains(items, "Pull requests") || strings.Contains(items, "binding agent") {
		t.Fatalf("lacking Contents write: %+v", c)
	}

	fake.SetInstallationPermissions(map[string]string{"pull_requests": "write", "contents": "write", "metadata": "read"})
	if c := deep(context.Background(), cfg); c.Code == "permission_missing" || strings.Contains(strings.Join(c.Items, "\n"), "is granted") {
		t.Fatalf("with Contents write: %+v", c)
	}

	// Opening and editing a PR go out as the entry's connection, even for a
	// binding with its own: the reviewer App's permissions don't bear on
	// them. With Pull requests read only, the binding's review is flagged
	// and its edit isn't.
	cfg.Scopes[0].Bindings = []protocol.CheckBinding{{Name: "review", Executor: "claude-code", Connection: "reviewer", Operations: []string{gh.OpPREdit, gh.OpPRCreate, gh.OpPRReview}}}
	fake.SetInstallationPermissions(map[string]string{"pull_requests": "read", "contents": "write", "metadata": "read"})
	c = deep(context.Background(), cfg)
	items = strings.Join(c.Items, "\n")
	if c.Code != "permission_missing" || !strings.Contains(items, "binding review is granted github.pr.review, but bot App 7 has Pull requests read") ||
		strings.Contains(items, gh.OpPREdit) || strings.Contains(items, gh.OpPRCreate) {
		t.Fatalf("edit and create judged against the binding's App: %+v", c)
	}

	// A git binding's token is minted by its own connection's App with the
	// permissions its granted operations add (#524). Without Issues write
	// there, the token goes without it, and doctor says so. Pull requests
	// write is held, so nothing is said of it.
	cfg.Scopes[0].Bindings = []protocol.CheckBinding{{Name: "review", Executor: "claude-code", Connection: "reviewer", Operations: []string{gh.OpIssueComment, gh.OpIssueCreate, gh.OpPRReview, gh.OpGitCredential}}}
	fake.SetInstallationPermissions(map[string]string{"issues": "read", "pull_requests": "write", "contents": "write", "metadata": "read"})
	c = deep(context.Background(), cfg)
	items = strings.Join(c.Items, "\n")
	want = "github/w: binding review is granted github.issue.comment, github.issue.create and github.git.credential, but bot App 7 has Issues read on octo/widgets, not write, so its git token goes without it"
	if c.Status != inproc.CheckWarn || c.Code != "git_permission_missing" || !strings.Contains(items, want) || strings.Contains(items, "Pull requests") {
		t.Fatalf("git token without Issues write: %+v", c)
	}
	// Negative controls: with Issues write, and without github.git.credential.
	fake.SetInstallationPermissions(map[string]string{"issues": "write", "pull_requests": "write", "contents": "write", "metadata": "read"})
	if c := deep(context.Background(), cfg); strings.Contains(c.Code, "permission_missing") || strings.Contains(strings.Join(c.Items, "\n"), "is granted") {
		t.Fatalf("with Issues write: %+v", c)
	}
	fake.SetInstallationPermissions(map[string]string{"issues": "read", "pull_requests": "write", "contents": "write", "metadata": "read"})
	cfg.Scopes[0].Bindings[0].Operations = []string{gh.OpIssueComment, gh.OpPRReview}
	if c := deep(context.Background(), cfg); strings.Contains(c.Code, "permission_missing") || strings.Contains(strings.Join(c.Items, "\n"), "is granted") {
		t.Fatalf("without %s: %+v", gh.OpGitCredential, c)
	}
}

// TestExtensionDoctorGitPermissions: a connection's git_permissions are
// checked against its App's installation (git_permission_missing), and
// Workflows write through them has doctor name each protection for
// workflow changes the repository lacks (workflows_unguarded), without
// requiring any (#1053). Negative controls: the installation holding
// Workflows write, the protections in place, and a binding without
// github.git.credential.
func TestExtensionDoctorGitPermissions(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	t.Cleanup(fake.Close)
	fake.SetPermissions(map[string]bool{"pull": true, "push": true})
	fake.RequireRulesetChecks("main", "ci")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("7", &key.PublicKey)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	settings, err := gh.ParseExtension([]byte(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets","base_branch":"main"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	view := gh.View{Entries: []gh.ViewEntry{{Name: "github/eng/main", Scope: "eng", Connection: "owner", Settings: settings}}}
	x := gh.NewExtension(func(context.Context) gh.View { return view })
	if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(_ context.Context, _ domain.ID, _ string, names []string) (map[string]string, error) {
		out := map[string]string{}
		for _, n := range names {
			out[n] = map[string]string{gh.SecretToken: "tok", gh.SecretBotPrivateKey: pemText}[n]
		}
		return out, nil
	}}); err != nil {
		t.Fatal(err)
	}
	owner := protocol.ConnectionEntry{ID: "owner", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `"}`), Secrets: []string{gh.SecretToken}}
	pusherCfg := json.RawMessage(`{"api_url":"` + fake.URL + `","bot_app_id":"7","git":"bot","git_permissions":{"workflows":"write"}}`)
	pusher := protocol.ConnectionEntry{ID: "pusher", Type: gh.Type, Config: pusherCfg, Secrets: []string{gh.SecretToken, gh.SecretBotPrivateKey}}
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: &owner,
		BindingConnections: []protocol.ConnectionEntry{owner, pusher}}}})
	var deep func(context.Context, protocol.CheckConfig) inproc.CheckResult
	for _, c := range x.Checks() {
		if c.Deep {
			deep = c.Run
		}
	}
	cfg := protocol.CheckConfig{
		Connections: []protocol.CheckConnection{{ID: "owner", Type: gh.Type}, {ID: "pusher", Type: gh.Type, Config: pusherCfg}},
		Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{
			{Name: "coder", Executor: "claude-code", Connection: "pusher", Operations: []string{gh.OpGitCredential}},
		}}},
	}

	fake.SetInstallationPermissions(map[string]string{"contents": "write", "workflows": "read", "metadata": "read"})
	c := deep(context.Background(), cfg)
	items := strings.Join(c.Items, "\n")
	want := "github/w: binding coder is granted github.git.credential, and its connection's git_permissions add Workflows write to its git token, but bot App 7 has Workflows read on octo/widgets, not write"
	if c.Status != inproc.CheckWarn || !strings.Contains(items, want) {
		t.Fatalf("installation without Workflows write: %+v", c)
	}
	// Nothing guards workflow changes: no CODEOWNERS, no review rules,
	// and repository secrets every workflow can read.
	fake.SetActionsSecrets(2, 1)
	items = strings.Join(deep(context.Background(), cfg).Items, "\n")
	for _, gap := range []string{"binding coder can push with Workflows write", "CODEOWNERS names no owner for .github/workflows", "main doesn't require a code owner's review",
		"main doesn't require approval of the most recent push", "3 Actions secret(s) are open to every workflow"} {
		if !strings.Contains(items, gap) {
			t.Errorf("unguarded: no %q in %s", gap, items)
		}
	}

	fake.SetInstallationPermissions(map[string]string{"contents": "write", "workflows": "write", "metadata": "read"})
	c = deep(context.Background(), cfg)
	items = strings.Join(c.Items, "\n")
	if c.Code != "workflows_unguarded" || strings.Contains(items, "git_permissions add") {
		t.Fatalf("with Workflows write: %+v", c)
	}

	// Every protection in place: nothing is said.
	fake.SetFile(".github/CODEOWNERS", "/.github/workflows/ @octo/ci\n")
	fake.SetReviewRules("main", githubtest.ReviewRules{CodeOwner: true, LastPush: true})
	fake.SetActionsSecrets(0, 0)
	if c := deep(context.Background(), cfg); c.Code == "workflows_unguarded" || strings.Contains(strings.Join(c.Items, "\n"), "Workflows write") {
		t.Fatalf("guarded: %+v", c)
	}
	// The same in branch protection, read with Administration.
	fake.SetReviewRules("main", githubtest.ReviewRules{CodeOwner: true, LastPush: true, Protection: true})
	if c := deep(context.Background(), cfg); c.Code == "workflows_unguarded" {
		t.Fatalf("guarded by branch protection: %+v", c)
	}
	// Reads GitHub refuses say nothing: rulesets without the rules while
	// branch protection (which may hold them) is unreadable, and both
	// unreadable.
	fake.SetReviewRules("main", githubtest.ReviewRules{})
	fake.RefuseRequiredChecks(true, false)
	if c := deep(context.Background(), cfg); strings.Contains(strings.Join(c.Items, "\n"), "doesn't require") {
		t.Fatalf("unreadable branch protection reported as a gap: %+v", c)
	}
	fake.RefuseRequiredChecks(true, true)
	if c := deep(context.Background(), cfg); strings.Contains(strings.Join(c.Items, "\n"), "doesn't require") {
		t.Fatalf("refused reads reported as gaps: %+v", c)
	}
	fake.RefuseRequiredChecks(false, false)

	// A binding without github.git.credential: no token, nothing said.
	fake.SetReviewRules("main", githubtest.ReviewRules{CodeOwner: false})
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "metadata": "read"})
	cfg.Scopes[0].Bindings[0].Operations = []string{gh.OpIssueView}
	if c := deep(context.Background(), cfg); strings.Contains(c.Code, "permission_missing") || c.Code == "workflows_unguarded" {
		t.Fatalf("without %s: %+v", gh.OpGitCredential, c)
	}
}

// TestExtensionDoctorAccess: doctor warns about a repository in a binding's
// access.github that the App its runs sign in as isn't installed on, or can't
// read, in a scope with no entry. Negative control: an App installed on both.
func TestExtensionDoctorAccess(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	t.Cleanup(fake.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "issues": "write"})
	fake.AddApp("7", &key.PublicKey)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	bot := json.RawMessage(`{"api_url":"` + fake.URL + `","auth":"app","app_id":"7","git":"bot"}`)
	entry := func(repo, connection string) protocol.CheckEntry {
		return protocol.CheckEntry{Name: connection, Type: gh.Type, Connection: connection, Config: json.RawMessage(`{"namespace":"github/` + repo + `","scope":"chat","repo":"` + repo + `"}`)}
	}
	checkOn := func(connection string, entries ...protocol.CheckEntry) inproc.CheckResult {
		t.Helper()
		x := gh.NewExtension(func(context.Context) gh.View { return gh.View{} })
		if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{gh.SecretAppPrivateKey: pemText}, nil
		}}); err != nil {
			t.Fatal(err)
		}
		conns := []protocol.ConnectionEntry{{ID: "bot", Type: gh.Type, Config: bot, Secrets: []string{gh.SecretAppPrivateKey}}, {ID: "bot2", Type: gh.Type, Config: bot, Secrets: []string{gh.SecretAppPrivateKey}}}
		x.Configure(context.Background(), protocol.ConfigureParams{BindingConnections: []protocol.ScopeConnections{{ScopeID: "chat", Connections: conns}}})
		cfg := protocol.CheckConfig{Connections: []protocol.CheckConnection{{ID: "bot", Type: gh.Type, Config: bot}, {ID: "bot2", Type: gh.Type, Config: bot}}, Scopes: []protocol.CheckScope{{ID: "chat", Entries: entries, Bindings: []protocol.CheckBinding{{Name: "answerer", Connection: connection,
			Operations: []string{gh.OpGitRead}, Access: json.RawMessage(`{"repos":[{"repo":"octo/widgets","operations":["github.git.read"]},{"repo":"octo/shared","operations":["github.git.read"]}]}`)}}}}}
		for _, c := range x.Checks() {
			if c.Deep {
				return c.Run(context.Background(), cfg)
			}
		}
		t.Fatal("no connection test")
		return inproc.CheckResult{}
	}
	check := func() inproc.CheckResult { t.Helper(); return checkOn("bot") }
	if got := check(); got.Code != "access_repo_unavailable" || len(got.Items) != 1 || !strings.Contains(got.Items[0], "chat/answerer: its access.github lists octo/shared, but App 7 isn't installed on it") {
		t.Errorf("not installed: %+v", got)
	}
	fake.InstallOn("octo/shared")
	if got := check(); got.Code != "verified" || len(got.Items) != 1 {
		t.Errorf("installed: %+v", got)
	}
	// With no connection of its own, each repository is reached on its entry's,
	// and only one that no entry registers needs the scope to have just one.
	if got := checkOn("", entry("octo/widgets", "bot"), entry("octo/shared", "bot2")); got.Code != "verified" {
		t.Errorf("each on its entry's connection: %+v", got)
	}
	if got := checkOn("", entry("octo/widgets", "bot"), entry("octo/other", "bot2")); got.Code != "no_connection" || len(got.Items) != 1 || !strings.Contains(got.Items[0], "lists octo/shared, which no entry") {
		t.Errorf("one with no entry, and two connections: %+v", got)
	}
	fake.SetInstallationPermissions(map[string]string{"issues": "write"})
	if got := check(); got.Code != "access_repo_unavailable" || !strings.Contains(strings.Join(got.Items, "\n"), "Contents none") {
		t.Errorf("without Contents: %+v", got)
	}
}

// TestExtensionDoctorReadRepos: doctor warns about a listed repository that the
// App git signs in as isn't installed on, or can't read, and about a list on a
// connection whose git is no App's. Each connection the scope's git signs in as
// is checked. Negative controls: an App installed on it, and no list.
func TestExtensionDoctorReadRepos(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	t.Cleanup(fake.Close)
	fake.SetPermissions(map[string]bool{"pull": true, "push": true})
	fake.RequireRulesetChecks("main", "ci")
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read"})
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("7", &key.PublicKey)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	entry := func(more string) json.RawMessage {
		return json.RawMessage(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets","base_branch":"main"` + more + `}`)
	}
	settings, err := gh.ParseExtension(entry(""), nil)
	if err != nil {
		t.Fatal(err)
	}
	token := json.RawMessage(`{"api_url":"` + fake.URL + `"}`)
	bot := json.RawMessage(`{"api_url":"` + fake.URL + `","bot_app_id":"7","git":"bot"}`)
	owner := json.RawMessage(`{"api_url":"` + fake.URL + `","bot_app_id":"7"}`)
	// check runs the connection test for an entry on connection main and a
	// coder on connection, with the current config listing list.
	check := func(main json.RawMessage, connection, list string) (string, string) {
		t.Helper()
		x := gh.NewExtension(func(context.Context) gh.View {
			return gh.View{Entries: []gh.ViewEntry{{Name: "github/eng/main", Scope: "eng", Connection: "main", Settings: settings}}}
		})
		if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(_ context.Context, _ domain.ID, _ string, names []string) (map[string]string, error) {
			out := map[string]string{}
			for _, n := range names {
				out[n] = map[string]string{gh.SecretToken: "tok", gh.SecretBotPrivateKey: pemText}[n]
			}
			return out, nil
		}}); err != nil {
			t.Fatal(err)
		}
		secrets := []string{gh.SecretToken, gh.SecretBotPrivateKey}
		conns := []protocol.ConnectionEntry{{ID: "main", Type: gh.Type, Config: main, Secrets: secrets}, {ID: "pusher", Type: gh.Type, Config: bot, Secrets: secrets}}
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: &conns[0], BindingConnections: conns}}})
		cfg := protocol.CheckConfig{Connections: []protocol.CheckConnection{{ID: "main", Type: gh.Type, Config: main}, {ID: "pusher", Type: gh.Type, Config: bot}},
			Scopes: []protocol.CheckScope{{ID: "eng", Entries: []protocol.CheckEntry{{Name: "main", Type: gh.Type, Connection: "main", Config: entry(list)}},
				Bindings: []protocol.CheckBinding{{Name: "coder", Executor: "claude-code", Connection: connection, Operations: []string{gh.OpGitCredential}}}}}}
		for _, c := range x.Checks() {
			if c.Deep {
				r := c.Run(context.Background(), cfg)
				return r.Code, strings.Join(r.Items, "\n")
			}
		}
		t.Fatal("no connection test")
		return "", ""
	}
	const list = `,"read_repos":["octo/shared"]`
	missing := func(conn string) string {
		return "github/w: read_repos lists octo/shared, but bot App 7 isn't installed on it, so runs on connection " + conn
	}
	unused := "github/w: read_repos does nothing for runs on connection main"
	if code, items := check(bot, "", list); code != "read_repo_unavailable" || !strings.Contains(items, missing("main")) || strings.Contains(items, unused) {
		t.Errorf("not installed: %s\n%s", code, items)
	}
	if code, items := check(token, "", list); code != "read_repos_unused" || !strings.Contains(items, unused) || strings.Contains(items, "isn't installed") {
		t.Errorf("a token's: %s\n%s", code, items)
	}
	if _, items := check(token, "pusher", list); !strings.Contains(items, unused) || !strings.Contains(items, missing("pusher")) {
		t.Errorf("a binding's own App:\n%s", items)
	}
	// An App whose bot git isn't still reads them for the operations.
	if _, items := check(owner, "", list); strings.Contains(items, unused) || !strings.Contains(items, "github/w: read_repos does nothing for git in runs on connection main, only for the operations") || !strings.Contains(items, missing("main")) {
		t.Errorf("an App without git \"bot\":\n%s", items)
	}
	fake.InstallOn("octo/shared")
	if _, items := check(bot, "", list); strings.Contains(items, "read_repos") {
		t.Errorf("installed:\n%s", items)
	}
	fake.SetInstallationPermissions(map[string]string{"issues": "write", "pull_requests": "write", "metadata": "read"})
	if _, items := check(bot, "", list); !strings.Contains(items, "read_repos lists octo/shared, but bot App 7 has Contents none on it") {
		t.Errorf("without Contents:\n%s", items)
	}
	if _, items := check(token, "", ""); strings.Contains(items, "read_repos") {
		t.Errorf("nothing listed:\n%s", items)
	}
}

// TestExtensionDoctorAppInstallation: for a connection signing in as a
// GitHub App, the connection test reads the installation's own
// permissions, not the user-role permissions GET /repos/<repo> answers an
// installation token with (all false), and names only what a configured
// feature lacks (#597).
func TestExtensionDoctorAppInstallation(t *testing.T) {
	fake := githubtest.New("octo/widgets")
	t.Cleanup(fake.Close)
	// What GitHub answers an installation token with: a role it has none of.
	fake.SetPermissions(map[string]bool{"admin": false, "maintain": false, "push": false, "triage": false, "pull": false})
	fake.RequireRulesetChecks("main", "ci")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("12", &key.PublicKey)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	settings, err := gh.ParseExtension([]byte(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets","manage_webhook":true,"webhook_secret":"hook"}`), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	view := gh.View{Entries: []gh.ViewEntry{{Name: "github/eng/main", Scope: "eng", Connection: "owner", Settings: settings}}}
	x := gh.NewExtension(func(context.Context) gh.View { return view })
	if err := x.Start(context.Background(), inproc.Host{Now: fake.Now, Secrets: func(_ context.Context, _ domain.ID, _ string, names []string) (map[string]string, error) {
		out := map[string]string{}
		for _, n := range names {
			out[n] = pemText
		}
		return out, nil
	}}); err != nil {
		t.Fatal(err)
	}
	owner := protocol.ConnectionEntry{ID: "owner", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `","auth":"app","app_id":"12"}`), Secrets: []string{gh.SecretAppPrivateKey}}
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: &owner}}})
	_, deep := doctorChecks(t, x)

	all := map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "checks": "write", "statuses": "write", "repository_hooks": "write", "metadata": "read"}
	fake.SetInstallationPermissions(all)
	c := deep(context.Background())
	items := strings.Join(c.Items, "\n")
	if c.Status != inproc.CheckOK || c.Code != "verified" ||
		!strings.Contains(items, "github/w: App 12 holds Contents write, Issues write, Pull requests write, Checks write, Commit statuses write, Webhooks write on octo/widgets") ||
		strings.Contains(items, "pull=") || strings.Contains(items, "needs") {
		t.Fatalf("installation with every permission: %+v", c)
	}

	noHooks := map[string]string{}
	for k, v := range all {
		if k != "repository_hooks" {
			noHooks[k] = v
		}
	}
	fake.SetInstallationPermissions(noHooks)
	c = deep(context.Background())
	items = strings.Join(c.Items, "\n")
	want := "manage_webhook needs Webhooks write on octo/widgets, but App 12 has Webhooks none there; grant Webhooks write in the App's settings"
	if c.Status != inproc.CheckWarn || c.Code != "hook_admin_missing" || !strings.Contains(items, want) || strings.Count(items, " needs ") != 1 {
		t.Fatalf("installation without Webhooks: %+v", c)
	}

	// Without manage_webhook, the same installation lacks nothing.
	view.Entries[0].Settings.ManageWebhook = false
	if c := deep(context.Background()); c.Status != inproc.CheckOK || strings.Contains(strings.Join(c.Items, "\n"), "needs") {
		t.Fatalf("without manage_webhook: %+v", c)
	}

	// Projection writes as the App: Issues read alone is named.
	limited := map[string]string{}
	for k, v := range noHooks {
		limited[k] = v
	}
	limited["issues"] = "read"
	fake.SetInstallationPermissions(limited)
	c = deep(context.Background())
	items = strings.Join(c.Items, "\n")
	if c.Code != "permission_missing" || !strings.Contains(items, "projection needs Issues write on octo/widgets, but App 12 has Issues read there") || strings.Count(items, " needs ") != 1 {
		t.Fatalf("installation with Issues read: %+v", c)
	}

	// Each need is judged on the repository it acts on: with the code in
	// another repository than the tracker, issues are read on the tracker
	// and PRs, contents and hooks on the code repository, whose
	// installation this App doesn't have.
	fake.SetInstallationPermissions(all)
	split, err := gh.ParseExtension([]byte(`{"namespace":"github/c","scope":"eng","repo":"octo/code","tracker":{"repo":"octo/widgets","namespace":"github/w"},"manage_webhook":true,"webhook_secret":"hook"}`), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	view.Entries[0].Settings = split
	c = deep(context.Background())
	items = strings.Join(c.Items, "\n")
	if c.Status != inproc.CheckWarn || c.Code != "installation_unreadable" ||
		!strings.Contains(items, "App 12 holds Contents write, Issues write, Pull requests write, Checks write, Commit statuses write, Webhooks write on octo/widgets") ||
		!strings.Contains(items, "App 12's installation permissions on octo/code could not be read") {
		t.Fatalf("code repository apart from the tracker: %+v", c)
	}
}
