package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// TestAccessIdentity: a run starts though the App isn't installed on the first
// repository git may use, a public one say, since the App's identity comes from
// any listed one it is on, whatever git may do there. Negative control: on none
// of them, the run fails and says so.
func TestAccessIdentity(t *testing.T) {
	const absent = "octo/absent" // listed before the others, by name
	for name, c := range map[string]struct {
		access allows
		starts bool
	}{
		"another git may use":     {allows{absent: {gh.OpGitRead}, shared: {gh.OpGitCredential}}, true},
		"another git may not":     {allows{absent: {gh.OpGitRead}, shared: {gh.OpFileView}}, true},
		"on none of those listed": {allows{absent: {gh.OpGitRead}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newAccessLab(t, nil, c.access, gh.OpGitCredential, gh.OpGitRead) // a client that has looked nothing up
			out, err := l.tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1"}, Binding: "coder", Connection: "github", Operations: l.ops, Access: c.access.config()})
			if c.starts && (err != nil || !strings.Contains(out["GIT_AUTHOR_NAME"], "[bot]")) {
				t.Errorf("%v %v", err, out)
			}
			if !c.starts && (err == nil || !strings.Contains(err.Error(), "installed on none of the repositories")) {
				t.Errorf("started: %v %v", err, out)
			}
		})
	}
	// The same for one there is no connection for: no entry registers it, the
	// binding names none, and the scope's entries use two.
	l := newAccessLab(t, nil, nil, gh.OpGitCredential, gh.OpGitRead)
	sources := slices.Clone(l.opts.Sources())
	other := sources[0]
	other.Settings.Namespace, other.Settings.Repo, other.Connection = "github/other", "octo/other", "github-other"
	l.opts.Sources = func() []gh.Source { return append(slices.Clone(sources), other) }
	l.grantLab = l.as(t, l.work)
	start := func(access allows) (map[string]string, error) {
		return l.tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1"}, Binding: "coder", Operations: l.ops, Access: access.config()})
	}
	if out, err := start(allows{absent: {gh.OpGitRead}, repo: {gh.OpGitCredential}}); err != nil || !strings.Contains(out["GIT_AUTHOR_NAME"], "[bot]") {
		t.Errorf("one with no connection first: %v %v", err, out)
	}
	if out, err := start(allows{absent: {gh.OpGitRead}}); err == nil || !strings.Contains(err.Error(), "no one GitHub connection") {
		t.Errorf("none with a connection: %v %v", err, out)
	}
}

// allows is a binding's access.github, by repository.
type allows map[string][]string

func (a allows) config() json.RawMessage {
	repos := []gh.AccessRepo{}
	for _, r := range slices.Sorted(maps.Keys(a)) {
		repos = append(repos, gh.AccessRepo{Repo: r, Operations: a[r]})
	}
	data, _ := json.Marshal(gh.RepoAccess{Repos: repos})
	return data
}

// accessLab is a sharedLab whose calls are a binding's that is granted ops and
// has access.github access (nil for none).
type accessLab struct {
	*sharedLab
	ops    []string
	access allows
}

func newAccessLab(t *testing.T, work *domain.Work, access allows, ops ...string) *accessLab {
	t.Helper()
	l := newSharedLab(t)
	sources := slices.Clone(l.opts.Sources())
	l.opts.Sources = func() []gh.Source { return sources }
	if work == nil {
		work = &l.work
	}
	l.grantLab = l.as(t, *work)
	for i, s := range sources {
		p, err := gh.NewProjector(gh.ProjectorOptions{Store: l.kv, Client: s.Client, Settings: s.Settings, Now: l.fake.Now, Writers: l.opts.Writers, Scope: "eng"})
		if err != nil {
			t.Fatal(err)
		}
		sources[i].Projector = p
	}
	return &accessLab{l, ops, access}
}

func (l *accessLab) authority() extension.Authority {
	a := l.sharedLab.authority()
	a.Operations = l.ops
	if l.access != nil {
		a.Access = l.access.config()
	}
	return a
}

func (l *accessLab) try(t *testing.T, op string, in map[string]any) (map[string]any, error) {
	t.Helper()
	data, _ := json.Marshal(in)
	return l.callAs(t, l.authority(), op, string(data))
}

// git is what the host is answered when the run's git asks for repo: the first
// credential a git operation the binding is granted gives, as the host asks.
func (l *accessLab) git(t *testing.T, protocol, repo string) (map[string]any, githubtest.TokenScope) {
	t.Helper()
	none := map[string]any{}
	for _, op := range l.ops {
		if op != gh.OpGitRead && op != gh.OpGitCredential {
			continue
		}
		out, err := l.try(t, op, map[string]any{"protocol": protocol, "host": "github.com", "path": repo + ".git"})
		if err != nil {
			t.Fatalf("%s for %s: %v", op, repo, err)
		}
		if token, _ := out["password"].(string); token != "" {
			scope, live := l.fake.Scope(token)
			if !live {
				t.Fatalf("git's token for %s isn't live", repo)
			}
			return out, scope
		}
		if out["no_credential"] != nil {
			none = out
		}
	}
	return none, githubtest.TokenScope{}
}

func works() map[string]*domain.Work {
	issue := domain.Work{ID: "work/issue", Kind: "github.issue", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: "github/github.com/" + repo, ExternalID: gh.IssueKey(7, "")}}}
	pull := pullWork(1)
	return map[string]*domain.Work{"an issue's": &issue, "a PR's": &pull, "a chat's": nil}
}

// TestAccessReads: a binding whose access lists a private repository to read
// fetches it with git and reads its files, in Work for an issue, for a PR and
// with neither. Its token can only read that one repository, over https and for
// its SSH address, and the host is told to refuse its pushes. The same run
// loses it at the next call once it is off the list. Negative controls: a
// binding beside it with no access can do none of it.
func TestAccessReads(t *testing.T) {
	for name, work := range works() {
		t.Run(name, func(t *testing.T) {
			ops := []string{gh.OpGitRead}
			for op := range sharedReads {
				ops = append(ops, op)
			}
			l := newAccessLab(t, work, allows{"octo/shared": ops}, ops...)
			for _, protocol := range []string{"https", "ssh"} {
				cred, scope := l.git(t, protocol, shared)
				if !sameScope(scope, readShared) || !strings.Contains(fmt.Sprint(cred["push_refused"]), "may read octo/shared and not push") {
					t.Errorf("over %s: %v, minted for %+v", protocol, cred, scope)
				}
			}
			for op, read := range sharedReads {
				out, err := l.try(t, op, onShared(read.in))
				if data, _ := json.Marshal(out); err != nil || !strings.Contains(string(data), read.want) {
					t.Errorf("%s: %s %v, want %q", op, data, err, read.want)
				}
			}
			for _, r := range l.shared.FileReads() {
				if scope, _ := l.fake.Scope(r.Token); !sameScope(scope, readShared) {
					t.Errorf("%s was read with a token for %+v", r.Path, scope)
				}
			}

			beside := &accessLab{l.sharedLab, ops, nil}
			if cred, _ := beside.git(t, "https", shared); cred["password"] != nil {
				t.Errorf("git of a binding with no access: %v", cred)
			}
			if _, err := beside.try(t, gh.OpFileView, onShared(map[string]any{"path": "src/price.ts"})); !refusedWith(err, "unregistered_repo") {
				t.Errorf("a read by a binding with no access: %v", err)
			}

			l.access = allows{"octo/widgets": ops}
			if cred, _ := l.git(t, "https", shared); cred["password"] != nil || !strings.Contains(fmt.Sprint(cred["no_credential"]), "access.github doesn't list it") {
				t.Errorf("git once it is off the list: %v", cred)
			}
			if _, err := l.try(t, gh.OpFileView, onShared(map[string]any{"path": "src/price.ts"})); !refusedWith(err, "unregistered_repo") {
				t.Errorf("a read once it is off the list: %v", err)
			}
		})
	}
}

// TestAccessIsAll: a list is all the binding has. What its scope registers,
// its git resource names and read_repos lists is refused to it, whichever
// operation asks, and a binding beside it with no list has it still.
func TestAccessIsAll(t *testing.T) {
	ops := []string{gh.OpGitCredential, gh.OpPRComment, gh.OpIssueComment, gh.OpPRList, gh.OpFileView, gh.OpWait}
	for name, work := range works() {
		t.Run(name, func(t *testing.T) {
			l := newAccessLab(t, work, allows{"octo/other": ops}, ops...)
			l.lists("eng", shared)
			l.resource = &extension.BindingResource{Provider: "git", Config: json.RawMessage(`{"repository":"https://github.com/octo/widgets.git"}`)}
			l.connection = "github"
			pr := l.fake.OpenPull("feat: a", "", "side", side, githubtest.User{Login: "alice"})
			calls := map[string]map[string]any{
				gh.OpPRComment:    {"number": pr, "body": "hello", "repo": repo},
				gh.OpIssueComment: {"number": pr, "body": "hello"},
				gh.OpPRList:       {"repo": repo, "open": true},
				gh.OpFileView:     {"repo": shared, "path": "src/price.ts"},
			}
			for op, in := range calls {
				if _, err := l.try(t, op, in); !refusedWith(err, "unregistered_repo") && (work != nil || op != gh.OpIssueComment) {
					t.Errorf("%s: %v, want unregistered_repo", op, err)
				}
			}
			if n := len(l.fake.Comments(pr)); n != 0 {
				t.Errorf("%d comments were posted on octo/widgets", n)
			}
			for _, r := range []string{repo, shared} {
				if cred, _ := l.git(t, "https", r); cred["password"] != nil {
					t.Errorf("git was given a token for %s", r)
				}
			}

			beside := &accessLab{l.sharedLab, ops, nil}
			for op, in := range calls {
				if _, err := beside.try(t, op, in); err != nil {
					t.Errorf("negative control: %s with no access: %v", op, err)
				}
			}
			if cred, scope := beside.git(t, "https", repo); cred["password"] == nil || scope.Permissions["contents"] != "write" {
				t.Errorf("negative control: git with no access: %v %+v", cred, scope)
			}
		})
	}
}

// TestAccessByOperation: each repository allows its own operations. A binding
// with github.pr.comment in one and not in the other comments in the first and
// is refused in the second, with why.
func TestAccessByOperation(t *testing.T) {
	for name, work := range works() {
		t.Run(name, func(t *testing.T) {
			l := newAccessLab(t, work, allows{repo: {gh.OpPRComment, gh.OpGitRead}, shared: {gh.OpGitRead}}, gh.OpPRComment, gh.OpGitRead, gh.OpContext)
			here := l.fake.OpenPull("feat: a", "", "side", side, githubtest.User{Login: "alice"})
			if _, err := l.try(t, gh.OpPRComment, map[string]any{"number": here, "body": "hello", "repo": repo}); err != nil || len(l.fake.Comments(here)) != 1 {
				t.Errorf("where it is allowed: %v, %d comments", err, len(l.fake.Comments(here)))
			}
			_, err := l.try(t, gh.OpPRComment, map[string]any{"number": 1, "body": "hello", "repo": shared})
			if !refusedWith(err, "operation_not_allowed") || !strings.Contains(err.Error(), "github.pr.comment isn't allowed in octo/shared") {
				t.Errorf("where it isn't: %v", err)
			}
			out, err := l.try(t, gh.OpContext, map[string]any{})
			if data, _ := json.Marshal(out["access"]); err != nil || !strings.Contains(string(data), `{"operations":["github.git.read"],"repo":"octo/shared"}`) {
				t.Errorf("github.context: %s %v", data, err)
			}
		})
	}
}

// TestAccessToAnUnregisteredRepository: a repository no entry of the scope
// registers takes the operations its binding's access allows there, on the
// binding's connection, and needs no git resource naming it.
func TestAccessToAnUnregisteredRepository(t *testing.T) {
	l := newGrantLab(t)
	pr := l.fake.OpenPull("feat: a", "", "side", side, githubtest.User{Login: "alice"})
	a := binding{connection: "github"}.authority(l.work.ID, "x/1")
	in := fmt.Sprintf(`{"number":%d,"body":"hello","repo":"octo/widgets"}`, pr)
	if _, err := l.callAs(t, a, gh.OpPRComment, in); !refusedWith(err, "unregistered_repo") {
		t.Errorf("negative control: with no access: %v", err)
	}
	a.Access = allows{repo: {gh.OpPRComment, gh.OpPRView}}.config()
	if _, err := l.callAs(t, a, gh.OpPRComment, in); err != nil || len(l.fake.Comments(pr)) != 1 {
		t.Errorf("%v, %d comments", err, len(l.fake.Comments(pr)))
	}
	if _, err := l.callAs(t, a, gh.OpPRView, fmt.Sprintf(`{"number":%d}`, pr)); err != nil {
		t.Errorf("the only one that allows it, unnamed: %v", err)
	}
	a.Connection = ""
	if _, err := l.callAs(t, a, gh.OpPRComment, in); !refusedWith(err, "no_connection") {
		t.Errorf("with no connection: %v", err)
	}
}

// TestAccessByGitOperation: git may push to one repository and only read
// another in the same run, whichever is the Work's own, and the write
// permissions a push token carries come from its own repository's operations.
// One listed with no git operation gets no token.
func TestAccessByGitOperation(t *testing.T) {
	for name, work := range works() {
		t.Run(name, func(t *testing.T) {
			l := newAccessLab(t, work, allows{repo: {gh.OpGitRead, gh.OpIssueComment}, shared: {gh.OpGitCredential, gh.OpPRCreate}}, gh.OpGitCredential, gh.OpGitRead, gh.OpIssueComment, gh.OpPRCreate)
			l.fake.SetInstallationPermissions(map[string]string{"contents": "write", "issues": "write", "pull_requests": "write"})
			if cred, scope := l.git(t, "https", repo); !sameScope(scope, readOwn) || cred["push_refused"] == nil {
				t.Errorf("its own: %v %+v", cred, scope)
			}
			cred, scope := l.git(t, "https", shared)
			if want := (githubtest.TokenScope{Repositories: []string{"shared"}, Permissions: map[string]string{"contents": "write", "pull_requests": "write"}}); !sameScope(scope, want) || cred["push_refused"] != nil {
				t.Errorf("the other: %v minted for %+v, want %+v", cred, scope, want)
			}
			// An operation taken off it takes its permission off the next token.
			l.access[shared] = []string{gh.OpGitCredential}
			if _, scope := l.git(t, "https", shared); len(scope.Permissions) != 1 || scope.Permissions["contents"] != "write" {
				t.Errorf("once it can't open PRs: %+v", scope)
			}
			l.access[shared] = []string{gh.OpPRCreate}
			if cred, _ := l.git(t, "https", shared); cred["password"] != nil || !strings.Contains(fmt.Sprint(cred["no_credential"]), "no git operation") {
				t.Errorf("with no git operation: %v", cred)
			}
		})
	}
}

// TestAccessRunEnvironment: a run whose git the host signs in only starts where
// that holds it to its access: on a connection whose git is the App's. The SSH
// addresses of what git may only read go through the host too.
func TestAccessRunEnvironment(t *testing.T) {
	l := newAccessLab(t, nil, allows{repo: {gh.OpGitCredential}, shared: {gh.OpGitRead}}, gh.OpGitCredential, gh.OpGitRead)
	env := func(connection string, access allows, ops ...string) (map[string]string, error) {
		return l.tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1"}, Binding: "coder", Connection: connection, Operations: ops, Access: access.config()})
	}
	out, err := env("github", l.access, l.ops...)
	layer := fmt.Sprint(out)
	if err != nil || !strings.Contains(layer, "git@github.com:octo/shared") || strings.Contains(layer, "git@github.com:octo/widgets") || !strings.Contains(out["GIT_AUTHOR_NAME"], "[bot]") {
		t.Errorf("%v %s", err, layer)
	}
	if _, err := env("github", allows{}, l.ops...); err == nil || !strings.Contains(err.Error(), "lists no repository") {
		t.Errorf("an empty list: %v", err)
	}
	sources := slices.Clone(l.opts.Sources())
	conn, _ := gh.ParseConnection([]byte(`{"auth":"token"}`))
	client, err := gh.NewClient(conn, func(context.Context, string) (string, error) { return "pat", nil }, gh.ClientOptions{Now: l.fake.Now})
	if err != nil {
		t.Fatal(err)
	}
	sources[0].Client, sources[0].Connection = client, "token"
	l.opts.Sources = func() []gh.Source { return sources }
	l.grantLab = l.as(t, l.work)
	if _, err := env("", allows{repo: {gh.OpGitCredential}}, l.ops...); err == nil || !strings.Contains(err.Error(), "has access.github, but its connection's git isn't \"bot\"") {
		t.Errorf("on a token's connection: %v", err)
	}
}

// TestAccessUnreadable: access the extension can't read allows nothing.
func TestAccessUnreadable(t *testing.T) {
	l := newSharedLab(t)
	a := l.authority()
	a.Access = json.RawMessage(`{"repositories":[]}`)
	if _, err := l.callAs(t, a, gh.OpPRList, `{"open":true}`); !refusedWith(err, "invalid_access") {
		t.Errorf("%v, want invalid_access", err)
	}
}
