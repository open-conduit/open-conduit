package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// A binding's access.github lists the repositories its own runs may use, and
// the operations allowed in each. With one, that is all they have: what the
// scope's entries register, what the binding's git resource names and what any
// entry's read_repos lists give them nothing. No other binding has what it
// lists, in the scope or outside it, which is how it differs from read_repos.
// The host hands it to each call as the config has it then
// (extension.Authority.Access).

// RepoAccess is a binding's access.github.
type RepoAccess struct {
	Repos []AccessRepo `json:"repos"`
}

// AccessRepo is one repository a binding's runs may use (owner/name), for
// Operations and no others. They narrow the binding's own operations, which a
// call must be granted too. github.git.read and github.git.credential say what
// git may do there, and with neither it gets no token for it. Operations may name
// a toolset of the extension as "@<name>", which once parsed is what it holds.
//
// Workflows are the workflow files github.workflow.run may start there, in place
// of the ones the repository's entry lists for every binding; nil leaves those.
type AccessRepo struct {
	Repo       string   `json:"repo"`
	Operations []string `json:"operations"`
	Workflows  []string `json:"workflows,omitzero"`
	// named are the operations the config names itself, without what a toolset
	// adds.
	named []string
}

var errAccess = errors.New("github access")

// ParseAccess decodes and checks a binding's access.github. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseAccess(data json.RawMessage) (RepoAccess, error) {
	var a RepoAccess
	if err := extension.DecodeConfig(data, &a); err != nil {
		return RepoAccess{}, fmt.Errorf("%w: %w", errAccess, err)
	}
	ce := &extension.ConfigError{}
	if a.Repos == nil {
		ce.Add("/repos", "missing_field", "repos is required: the repositories this binding's runs may use, each with the operations allowed there")
	}
	known, sets := Operations(), Toolsets()
	for i := range a.Repos {
		r := &a.Repos[i]
		at := extension.ConfigPointer("repos", i)
		if !repoPattern.MatchString(r.Repo) || strings.HasSuffix(r.Repo, ".git") {
			ce.Add(at+"/repo", "invalid_repo", "repo takes a repository as owner/name, such as acme/shared")
		} else if slices.ContainsFunc(a.Repos[:i], func(o AccessRepo) bool { return strings.EqualFold(o.Repo, r.Repo) }) {
			ce.Add(at+"/repo", "duplicate_repo", "a repository is listed once, with every operation allowed there")
		}
		if len(r.Operations) == 0 {
			ce.Add(at+"/operations", "no_operations", "a repository with no operations allows nothing: list some, such as github.git.read, or take it out")
		}
		ops := []string{}
		for k, op := range r.Operations {
			name, toolset := strings.CutPrefix(op, "@")
			at := slices.IndexFunc(sets, func(t extension.Toolset) bool { return t.Name == name })
			switch {
			case toolset && at >= 0:
				for _, held := range sets[at].Names() {
					if slices.Contains(known, held) && !slices.Contains(ops, held) {
						ops = append(ops, held)
					}
				}
			case toolset || !slices.Contains(known, op):
				ce.Add(extension.ConfigPointer("repos", i, "operations", k), "unknown_operation", "operations takes the names of the GitHub extension's operations, such as github.git.read or github.pr.comment, and of its toolsets, such as @github.author")
			default:
				r.named = append(r.named, op)
				if !slices.Contains(ops, op) {
					ops = append(ops, op)
				}
			}
		}
		r.Operations = ops
		for k, w := range r.Workflows {
			if !workflowPattern.MatchString(w) {
				ce.Add(extension.ConfigPointer("repos", i, "workflows", k), "invalid_workflow", "workflows takes workflow file names in .github/workflows, such as release.yml")
			}
		}
		if r.Workflows != nil && !slices.Contains(ops, OpWorkflowRun) {
			ce.Add(at+"/workflows", "no_operation", "workflows are what "+OpWorkflowRun+" may start: list that in this repository's operations too")
		}
	}
	return a, ce.RefusedAs(errAccess)
}

// accessFields describe a binding's access.github.
func accessFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "repos", Required: true, Help: `the repositories this binding's runs may use, and no others, each {"repo": "owner/name", "operations": [...]} with the GitHub operations (or @toolsets) allowed there, which the binding must have too; github.git.read lets git fetch and github.git.credential push; "workflows": [...] are what github.workflow.run may start there, in place of the entry's`},
	}
}

// of is what is listed for repo, nil when nothing is.
func (a *RepoAccess) of(repo string) *AccessRepo {
	for i := range a.Repos {
		if strings.EqualFold(a.Repos[i].Repo, repo) {
			return &a.Repos[i]
		}
	}
	return nil
}

// allows reports whether op may be used in r. github.context acts on no
// repository, only says what the run has, so any that is listed will do.
func (r *AccessRepo) allows(op string) bool {
	return r != nil && (op == OpContext || slices.Contains(r.Operations, op))
}

// allowing are the repositories op may be used in.
func (a *RepoAccess) allowing(op string) []string {
	var out []string
	for i := range a.Repos {
		if a.Repos[i].allows(op) {
			out = append(out, a.Repos[i].Repo)
		}
	}
	return out
}

// gitOp is the git operation that decides what git may do in r, of those the
// run is granted: the one that pushes, else the one that reads, else "".
func (r *AccessRepo) gitOp(granted []string) string {
	for _, op := range []string{OpGitCredential, OpGitRead} {
		if r.allows(op) && slices.Contains(granted, op) {
			return op
		}
	}
	return ""
}

// operationsIn are the operations a binding granted granted may use in repo:
// all of them, or with access what that allows there.
func operationsIn(access json.RawMessage, granted []string, repo string) []string {
	if access == nil {
		return granted
	}
	a, err := ParseAccess(access)
	if err != nil {
		return nil
	}
	return a.of(repo).among(granted)
}

// among are the operations of granted that r allows.
func (r *AccessRepo) among(granted []string) []string {
	var out []string
	for _, op := range granted {
		if r.allows(op) {
			out = append(out, op)
		}
	}
	return out
}

// allow refuses src when the binding has access that doesn't allow the
// operation being called in its repository.
func (b *bound) allow(src Source) error { return b.allowIn(src.Settings.Repo) }

func (b *bound) allowIn(repo string) error {
	if b.access == nil {
		return nil
	}
	r := b.access.of(repo)
	switch {
	case r == nil:
		return refuse("unregistered_repo", "%s isn't a repository this run may use: its binding's access.github doesn't list it. An operator can add it there, with the operations the run needs", repo)
	case !r.allows(b.op):
		return refuse("operation_not_allowed", "%s isn't allowed in %s: this run's binding has access to that repository for %s alone. An operator can add it to the repository's operations in the binding's access.github", b.op, r.Repo, strings.Join(r.Operations, ", "))
	}
	return nil
}

// allowed is those of sources allow takes.
func (b *bound) allowed(sources ...Source) []Source {
	var out []Source
	for _, s := range sources {
		if s.Client != nil && b.allow(s) == nil {
			out = append(out, s)
		}
	}
	return out
}

// accessDefault is the repository a call that names none acts on, for a
// binding with access: the Work's own, else the only one that allows the
// operation, else, of those, the one the binding's git resource clones.
func (b *bound) accessDefault() (string, error) {
	if b.number > 0 || b.pull > 0 {
		return b.code.Settings.Repo, nil
	}
	repos := b.access.allowing(b.op)
	switch len(repos) {
	case 0:
		return "", refuse("no_repository", "this run's binding allows %s in no repository: its access.github lists the repositories the run may use and what it may do in each", b.op)
	case 1:
		return repos[0], nil
	}
	if r := b.a.Resource; r != nil {
		if _, repo, ok := ResourceRepository(r.Provider, r.Config); ok && namesRepo(repos, repo) {
			return repo, nil
		}
	}
	return "", refuse("repo_required", "this run may use %s in several repositories (%s): name one with repo", b.op, strings.Join(repos, ", "))
}

// accessClient is the connection a run whose binding has access reaches GitHub
// on, where no entry of the scope registers the repository: the binding's own
// `github` connection, else that of the Work's own repository, else the one the
// scope's entries share.
func (t *Tools) accessClient(b *bound) (string, *Client, error) {
	var in []Source
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == string(b.work.ScopeID) && s.Client != nil {
			in = append(in, s)
		}
	}
	if id := b.a.Connection; id != "" {
		for _, s := range in {
			if s.Connection == id {
				return id, s.Client, nil
			}
		}
		c, err := t.o.Writers.Client(b.work.ScopeID, id, nil)
		if !errors.Is(err, errNotWriter) {
			return id, c, err
		}
	}
	if b.code.Client != nil {
		return b.code.Connection, b.code.Client, nil
	}
	for _, s := range in {
		if s.Connection != in[0].Connection {
			in = nil
			break
		}
	}
	if len(in) == 0 {
		return "", nil, refuse("no_connection", "this run's binding has access.github, but there is no one GitHub connection to reach those repositories on: an operator has to set the binding's connection")
	}
	return in[0].Connection, in[0].Client, nil
}

// accessSource is repo, one the binding's access lists: the Work's own or an
// entry's in its scope where one registers it, else one only the binding
// grants.
func (t *Tools) accessSource(b *bound, repo string) (Source, error) {
	for _, s := range append([]Source{b.code, b.issue}, t.o.Sources()...) {
		if s.Client != nil && s.Settings.Scope == string(b.work.ScopeID) && strings.EqualFold(s.Settings.Repo, repo) {
			return s, nil
		}
	}
	id, client, err := t.accessClient(b)
	if err != nil {
		return Source{}, err
	}
	src, ok := t.grantSource(grant{Scope: b.work.ScopeID, Connection: id, Host: client.Host(), Repo: b.access.of(repo).Repo})
	if !ok {
		return Source{}, ErrWriter
	}
	return src, nil
}

// accessPull is pullSource for a binding with access.
func (t *Tools) accessPull(b *bound, repo string) (Source, error) {
	if repo == "" {
		var err error
		if repo, err = b.accessDefault(); err != nil {
			return Source{}, err
		}
	}
	if err := b.allowIn(repo); err != nil {
		return Source{}, err
	}
	return t.accessSource(b, repo)
}

// accessRead is readSource for a binding with access. One that only the
// binding grants is read with a token that can do nothing else, where the
// connection has an App to mint it.
func (t *Tools) accessRead(ctx context.Context, b *bound, repo string) (Source, error) {
	src, err := t.accessPull(b, repo)
	if err != nil || !src.grantedOnly() || !src.Client.hasApp() {
		return src, err
	}
	return listedReader(ctx, src.Client, src.Connection, src.Settings.Scope, src.Settings.Repo, "this run's binding")
}

// accessTracker is ownTracker for Work with no issue or PR of its own whose
// binding has access: the scope's first tracker that allows the operation, else
// the repository a call that names none acts on.
func (t *Tools) accessTracker(b *bound) (issue, code Source, err error) {
	for _, s := range t.o.Sources() {
		if s.Settings.Scope != string(b.work.ScopeID) || !s.Settings.TrackIssues || len(b.allowed(s)) == 0 {
			continue
		}
		issue, code = s, s
		for _, c := range t.o.Sources() {
			if c.Settings.Scope == s.Settings.Scope && c.Settings.SharedTracker && c.Settings.TrackerNS == s.Settings.Namespace && len(b.allowed(c)) > 0 {
				code = c
			}
		}
		return issue, code, nil
	}
	repo, err := b.accessDefault()
	if err != nil {
		return Source{}, Source{}, err
	}
	src, err := t.accessSource(b, repo)
	return src, src, err
}

// accessIssues is where an issue operation acts for a binding with access, in
// repo. The list is enough, though another project works the repository's
// issues and a project named with project needs file_scopes: both are this
// scope's own config to write, and neither asks the other project.
// The run acts on its own connection, and that project gives only what its
// routes go by (issueHome.tracker).
func (t *Tools) accessIssues(ctx context.Context, b *bound, repo string) (issueHome, error) {
	if err := b.allowIn(repo); err != nil {
		return issueHome{}, err
	}
	at := issueHome{other: b.number == 0 || !strings.EqualFold(repo, b.issue.Settings.Repo), in: repo, hint: fmt.Sprintf("\"repo\": %q, ", repo)}
	var err error
	if at.Source, err = t.accessSource(b, repo); err != nil {
		return issueHome{}, err
	}
	tracks := func(s Source) bool {
		return s.Client != nil && s.Settings.TrackIssues && strings.EqualFold(s.Settings.Repo, repo) && s.Client.Host() == at.Client.Host()
	}
	entries := append([]Source{b.issue}, t.o.Sources()...)
	if i := slices.IndexFunc(entries, func(s Source) bool { return tracks(s) && s.Settings.Scope == string(b.work.ScopeID) }); i >= 0 {
		at.Source = entries[i]
	}
	if at.Source, err = t.asRouted(ctx, at.Source); err != nil {
		return issueHome{}, err
	}
	if tracks(at.Source) {
		at.tracker = at.Source
	} else if i := slices.IndexFunc(entries, tracks); i >= 0 {
		at.tracker, err = t.asRouted(ctx, entries[i])
	}
	return at, err
}

// accessGit is gitRepository for a binding with access. Of the two git
// operations, the one that decides what git may do in the repository answers
// for it, and the other says nothing, so a run may push to one repository and
// only read another.
func (t *Tools) accessGit(b *bound, in gitCredentialInput, path, op string) (r gitRepo, none *gitCredentialOutput, err error) {
	if path == "" {
		if path, err = b.accessDefault(); err != nil {
			return r, nil, err
		}
	}
	entry := b.access.of(path)
	deciding := entry.gitOp(b.a.Operations)
	if deciding == "" {
		_, client, err := t.accessClient(b)
		if err != nil || !repoPattern.MatchString(path) || !gitHost(client, in) {
			return r, &gitCredentialOutput{}, err
		}
		why := fmt.Sprintf("%s isn't a repository this run may use: its binding's access.github doesn't list it. If it is private, an operator can let the run read it: install the GitHub App on it, and list it there with %s", path, OpGitRead)
		if entry != nil {
			why = fmt.Sprintf("git may not use %s: this run's binding lists it in access.github with no git operation the run is granted. An operator can add %s there for git to fetch from it, or %s for it to push as well", path, OpGitRead, OpGitCredential)
		}
		return r, &gitCredentialOutput{NoCredential: why}, nil
	}
	if deciding != op || in.Protocol == "ssh" && op == OpGitCredential {
		return r, &gitCredentialOutput{}, nil
	}
	r = gitRepo{repo: entry.Repo, read: op == OpGitRead, ops: entry.among(b.a.Operations)}
	if r.src, err = t.accessSource(b, entry.Repo); err != nil {
		return r, nil, err
	}
	if _, r.client, err = t.bindingClient(b, r.src); err != nil {
		return r, nil, err
	}
	if r.read {
		r.pushRefused = fmt.Sprintf("this run may read %s and not push to it. If it should push, ask an operator to list it with %s in the binding's access.github", r.repo, OpGitCredential)
	}
	r.noToken = fmt.Sprintf("this run's binding lists %s, but GitHub gives %s no token for it. If it is private, ask an operator to install the App on it, with Contents access", r.repo, r.client.Writer())
	return r, nil, nil
}

// accessHomes are the listed repositories in the order they may say whose App
// the run's git works as: those git may use, the Work's own first, then the
// rest.
func (b *bound) accessHomes() []string {
	var own, git, rest []string
	for i := range b.access.Repos {
		switch r := &b.access.Repos[i]; {
		case r.gitOp(b.a.Operations) == "":
			rest = append(rest, r.Repo)
		case strings.EqualFold(r.Repo, b.code.Settings.Repo):
			own = append(own, r.Repo)
		default:
			git = append(git, r.Repo)
		}
	}
	return slices.Concat(own, git, rest)
}

// accessHome is the first of accessHomes that there is a connection for.
func (t *Tools) accessHome(b *bound) (Source, error) {
	err := refuse("no_repository", "its access.github lists no repository")
	for i, repo := range b.accessHomes() {
		src, serr := t.accessSource(b, repo)
		if serr == nil {
			return src, nil
		}
		if i == 0 {
			err = serr
		}
	}
	return Source{}, err
}

// accessIdentity is who the run's git commits as, and the connection that says
// so, from the first of accessHomes the App is installed on. The identity is
// the App's and not a repository's, but GitHub only gives a token to look it up
// with for a repository the App is on, and a public one may be listed without.
func (t *Tools) accessIdentity(ctx context.Context, b *bound) (*Client, GitIdentity, error) {
	var refused error
	for _, repo := range b.accessHomes() {
		src, err := t.accessSource(b, repo)
		if err != nil {
			continue // one there is no connection for; the others may do
		}
		_, client, err := t.bindingClient(b, src)
		if err != nil || !client.GitBot() {
			continue
		}
		id, err := client.GitIdentity(ctx, repo)
		if err == nil || !noAccess(err) {
			return client, id, err
		}
		refused = err
	}
	return nil, GitIdentity{}, fmt.Errorf("the GitHub App is installed on none of the repositories the binding's access.github lists; install it on one: %w", refused)
}

// accessOverSSH are the repositories git only reads, whose SSH addresses it is
// signed in to as well.
func (b *bound) accessOverSSH() []string {
	var out []string
	for i := range b.access.Repos {
		if r := &b.access.Repos[i]; r.gitOp(b.a.Operations) == OpGitRead {
			out = append(out, r.Repo)
		}
	}
	return out
}

// calling carries the name of the operation being called to bindWork, which
// access goes by.
type calling struct{}

// named is op with its handler or plan told the operation's name.
func named(op extension.Operation) extension.Operation {
	with := func(ctx context.Context) context.Context { return context.WithValue(ctx, calling{}, op.Name) }
	if h := op.Handler; h != nil {
		op.Handler = func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
			return h(with(ctx), a, in)
		}
	}
	if w := op.Wait; w != nil {
		op.Wait = func(ctx context.Context, a extension.Authority, in domain.Payload) (extension.WaitPlan, error) {
			return w(with(ctx), a, in)
		}
	}
	return op
}
