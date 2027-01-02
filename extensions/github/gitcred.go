package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// OpGitCredential is git's credential for the Work's repository, or one that
// read_repos lets its runs read, minted for the execution: the host asks for
// it when the execution's git reaches the repository through the toolbelt's git
// transport, and signs git's requests in with it. It is not an agent's tool,
// and it answers only the host: agents run git and never see the token.
const OpGitCredential = "github.git.credential"

// OpGitRead is OpGitCredential for a binding that is to read a repository and
// push nothing: every token it answers with has contents: read alone, whatever
// else the binding is granted, so GitHub itself refuses a push. A binding
// granted both pushes: OpGitCredential then answers, and this one nothing. A
// run granted it alone whose git wouldn't sign in with that token is refused
// (RunEnvironment).
const OpGitRead = "github.git.read"

// readsOnly reports whether ops let a run's git read and not push.
func readsOnly(ops []string) bool {
	return slices.Contains(ops, OpGitRead) && !slices.Contains(ops, OpGitCredential)
}

// signsGitIn reports whether ops have the host sign a run's git in.
func signsGitIn(ops []string) bool {
	return slices.Contains(ops, OpGitRead) || slices.Contains(ops, OpGitCredential)
}

// gitOpPermissions are the permissions beyond contents: write a git token
// carries for each operation the execution is granted: the write each
// already lets the agent make through the toolbelt, and nothing more,
// since anything the token allows the agent can do with it outside the
// toolbelt too. They matter to what git does as the pusher: GitHub closes
// an issue a pushed commit's closing keyword names ("Closes #12") only
// when the pusher can write issues.
var gitOpPermissions = map[string]Permission{
	OpIssueComment: {"issues", "write"},
	OpIssueCreate:  {"issues", "write"},
	OpIssueRelease: {"issues", "write"},
	OpIssueClose:   {"issues", "write"},
	OpPRCreate:     {"pull_requests", "write"},
	OpPREdit:       {"pull_requests", "write"},
	OpPRComment:    {"pull_requests", "write"},
	OpPRReply:      {"pull_requests", "write"},
	OpPRReview:     {"pull_requests", "write"},
	OpPRResolve:    {"pull_requests", "write"},
}

// gitPermissionsFor are the permissions gitOpPermissions gives ops, each
// once, sorted.
func gitPermissionsFor(ops []string) []Permission {
	var out []Permission
	for _, op := range ops {
		if p, ok := gitOpPermissions[op]; ok && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b Permission) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// gitReuse is how long before it expires a minted token stops being handed
// out again, as the connection's own installation tokens are.
const gitReuse = 5 * time.Minute

// gitGrant is one token minted for an execution: read for one that can only
// read repo.
type gitGrant struct {
	repo    string
	read    bool
	also    []Permission // what it was asked for beyond contents
	client  *Client
	token   string
	expires time.Time
}

// gitGrants are the tokens minted for each execution, kept until the host
// revokes them. They are in memory only: a daemon restart forgets them, and
// they expire within the hour.
type gitGrants struct {
	mu   sync.Mutex
	byID map[domain.ID][]gitGrant
}

type gitCredentialInput struct {
	Protocol string `json:"protocol" doc:"the protocol git asks for: https, or ssh for a repository read_repos lists"`
	Host     string `json:"host" doc:"the host git asks for; only the code repository's GitHub host gets a credential"`
	Path     string `json:"path,omitempty" doc:"the repository path git asks for, when it sends one; only the code repository's and those read_repos lists get a credential"`
}

type gitCredentialOutput struct {
	Username  string `json:"username,omitempty"`
	Password  string `json:"password,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	// URL is where the host signs in for an SSH address.
	URL string `json:"url,omitempty"`
	// PushRefused is why the host is to refuse git's pushes: in a dry run, and
	// to a repository that is only for reading.
	PushRefused string `json:"push_refused,omitempty"`
	// NoCredential is why there is none, for git to print if it can't reach
	// the repository without.
	NoCredential string `json:"no_credential,omitempty"`
}

// dryRunPush is why a push is refused in a dry run. DryRunPushHelper has it
// inside double quotes, so it holds none, nor a $ or a backquote.
const dryRunPush = "this is a dry run, so nothing is pushed to GitHub"

// gitCredential answers git's `get` for https on the code repository's web
// host (and, when git sends one, the repository's path) with a token
// limited to that repository, with contents: write and the write
// permissions the execution's granted operations need (gitOpPermissions)
// that the App's installation holds. A repository that read_repos lists for
// it (readLists) gets one that can only read it, and has the host refuse its
// pushes; so does an SSH address of one, with the URL to use instead. Any
// other URL gets no credential, so git goes on to its next helper, and one on
// the same host says what would give it one. The token is minted by
// the connection the calling binding acts as (its own `github` connection,
// else the entry's), the one RunEnvironment took the identity from. A
// token connection has nothing to mint: its token crosses into the
// container as it is. A newly minted token that can push is handed out only
// once GitHub's git service accepts it for push (Client.GitToken), so git's
// first push doesn't meet a token GitHub is still propagating. In a dry run
// the answer has the host refuse pushes: it is read from the settings on each
// call, not kept with the token, so turning dry run on or off takes effect at
// the next git command. So is read_repos, from the stored config. A binding
// with access has what that lists instead (accessGit), in any Work, and the
// write permissions of the operations it allows in the repository alone.
func (t *Tools) gitCredential(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	return t.signGitIn(ctx, b, data, OpGitCredential)
}

// gitRead is gitCredential for OpGitRead: the Work's own repository gets a
// token that can only read it too, by its SSH address as well, so that a
// checkout with an SSH remote doesn't push with the operator's key.
func (t *Tools) gitRead(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	if b.access == nil && slices.Contains(b.a.Operations, OpGitCredential) {
		return gitCredentialOutput{}, nil
	}
	return t.signGitIn(ctx, b, data, OpGitRead)
}

func (t *Tools) signGitIn(ctx context.Context, b *bound, data json.RawMessage, op string) (any, error) {
	// A call with a request ID would keep its result, the token, for
	// replay: the host's git transport never sends one.
	if extension.CallRequestID(ctx) != "" {
		return nil, refuse("request_id_refused", "%s takes no request_id: its result is a credential and is never kept", op)
	}
	var in gitCredentialInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	path := strings.TrimSuffix(strings.Trim(in.Path, "/"), ".git")
	r, none, err := t.gitRepository(ctx, b, in, path, op)
	if err != nil {
		return nil, err
	}
	if none != nil {
		return *none, nil
	}
	repo, read, client := r.repo, r.read, r.client
	if !gitHost(client, in) {
		return gitCredentialOutput{}, nil
	}
	out := gitCredentialOutput{Username: "x-access-token", PushRefused: r.pushRefused}
	if in.Protocol == "ssh" {
		out.URL = client.Web() + "/" + repo + ".git"
	}
	if out.PushRefused == "" && r.src.Settings.Projection.DryRun {
		out.PushRefused = dryRunPush
	}
	also := gitPermissionsFor(r.ops)
	now := t.o.Now()
	exec := b.a.ExecutionID
	t.git.mu.Lock()
	for _, g := range t.git.byID[exec] {
		if g.repo == repo && g.read == read && slices.Equal(g.also, also) && g.client == client && g.expires.Sub(now) > gitReuse {
			t.git.mu.Unlock()
			out.Password, out.ExpiresAt = g.token, g.expires.UTC().Format(time.RFC3339)
			return out, nil
		}
	}
	t.git.mu.Unlock()
	var tok string
	var expires time.Time
	if read {
		tok, expires, err = client.GitReadToken(ctx, repo)
	} else {
		tok, expires, err = client.GitToken(ctx, repo, also)
	}
	if errors.Is(err, ErrStaticToken) {
		return nil, refuse("github_static_token", "this GitHub connection signs in with a token, not an App, so there is no token to mint for git")
	}
	if errors.Is(err, ErrGitTokenUnaccepted) {
		return nil, refuse("git_token_unaccepted", "GitHub minted a token for %s but its git service still refuses it for push: %v", repo, err)
	}
	if r.noToken != "" && noAccess(err) {
		// A public one needs no token, so git still tries.
		return gitCredentialOutput{NoCredential: r.noToken}, nil
	}
	if err != nil {
		return nil, err
	}
	t.git.mu.Lock()
	if t.git.byID == nil {
		t.git.byID = map[domain.ID][]gitGrant{}
	}
	t.git.byID[exec] = append(t.git.byID[exec], gitGrant{repo: repo, read: read, also: also, client: client, token: tok, expires: expires})
	if t.o.WakeSweep != nil {
		defer t.o.WakeSweep() // the sweep sleeps while no token is out
	}
	t.git.mu.Unlock()
	out.Password, out.ExpiresAt = tok, expires.UTC().Format(time.RFC3339)
	return out, nil
}

// gitRepo is the repository git is signed in to for one request.
type gitRepo struct {
	// src is the Work's repository it is reached for, whose dry run is its.
	src    Source
	client *Client
	repo   string
	// read: its token can only read it, and its pushes are refused.
	read        bool
	pushRefused string
	// noToken is what to tell git when GitHub gives the App no token for
	// it, or "" when that fails the call.
	noToken string
	// ops are the operations whose writes its token carries too.
	ops []string
}

// gitHost reports whether git asks for a repository on client's GitHub.
func gitHost(client *Client, in gitCredentialInput) bool {
	return in.Protocol == "https" && strings.EqualFold(in.Host, client.Host()) || in.Protocol == "ssh" && strings.EqualFold(in.Host, client.SSHHost())
}

// noPushGrant is why a run granted OpGitRead alone can't push to repo.
func noPushGrant(repo string) string {
	return fmt.Sprintf("this run may read %s and not push to it. If it should push, ask an operator to grant its binding %s", repo, OpGitCredential)
}

// gitRepository is the repository path names, as a run granted op may reach
// it, or the answer when there is no credential for it.
func (t *Tools) gitRepository(ctx context.Context, b *bound, in gitCredentialInput, path, op string) (r gitRepo, none *gitCredentialOutput, err error) {
	if b.access != nil {
		return t.accessGit(b, in, path, op)
	}
	// Work without an issue reaches the repository git names when its scope
	// registers several; an issue's Work, and a PR's own, only their own.
	named := ""
	if b.number == 0 && b.pull == 0 && strings.Count(path, "/") == 1 {
		named = path
	}
	src, err := t.pullSource(b, named)
	own := err == nil && (path == "" || strings.EqualFold(path, src.Settings.Repo))
	ownRead := own && op == OpGitRead
	r = gitRepo{src: src, repo: src.Settings.Repo, read: ownRead, ops: b.a.Operations}
	if !own || in.Protocol == "ssh" && !ownRead {
		lists, lerr := t.readLists(ctx, b)
		if lerr != nil {
			return r, nil, lerr
		}
		from, listed := findListed(lists, path)
		var refused *extension.OperationError
		switch {
		case listed != "" && !own:
			r = gitRepo{src: from, repo: listed, read: true}
		case listed != "":
			// Its own as well, which it may write.
		case own:
			// An SSH address nobody listed goes where it would without us.
			return r, &gitCredentialOutput{}, nil
		case err != nil && !(named != "" && errors.As(err, &refused) && refused.Code == "unregistered_repo"):
			return r, nil, err
		default:
			return r, &gitCredentialOutput{NoCredential: unlisted(lists, in, path)}, nil
		}
	}
	if _, r.client, err = t.bindingClient(b, r.src); err != nil {
		return r, nil, err
	}
	switch {
	case ownRead:
		r.pushRefused = noPushGrant(r.repo)
		r.noToken = fmt.Sprintf("GitHub gives %s no token to read %s. If it is private, ask an operator to install the App on it, with Contents read", r.client.Writer(), r.repo)
	case r.read:
		r.pushRefused = fmt.Sprintf("%s is only for reading here: read_repos lists it on the github entry for %s, and only a run on %s itself may push to it", r.repo, r.src.Settings.Repo, r.repo)
		r.noToken = fmt.Sprintf("read_repos lists %s, but GitHub gives %s no token to read it. If it is private, ask an operator to install the App on it, with Contents read", r.repo, r.client.Writer())
	}
	return r, nil, nil
}

// noAccess reports whether err is GitHub, or a broker, saying that the App has
// no access to a repository: it isn't installed there (404), or its
// installation, or what the broker allows, doesn't cover it.
func noAccess(err error) bool {
	return IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusForbidden) || IsStatus(err, http.StatusUnprocessableEntity)
}

// readList is a repository the Work may use, and what a run on it may read
// besides, as one entry lists it.
type readList struct {
	src   Source
	repos []string
	// entry names that entry for an operator, or the one to make where there
	// is none.
	entry string
}

// readLists are the lists of read_repos the Work may use: its issue's or
// PR's entry's, else those for each repository its scope registers or its
// binding grants. They are the stored config's now (currentSettings), not
// those the entries registered with, so a repository taken off one is refused
// at the next git command or read and not at the next restart. An entry its
// scope no longer has lists nothing.
//
// A repository only the binding grants has no entry in the scope, so its lists
// are those of the entries that register it on the binding's connection, in
// whichever scope they are: read_repos says what a run on the repository may
// read, wherever the run was started. That gives the scope nothing its
// operator couldn't, who can grant any repository the connection reaches.
func (t *Tools) readLists(ctx context.Context, b *bound) ([]readList, error) {
	uses := []Source{b.code}
	if b.number == 0 && b.pull == 0 {
		uses = t.scopeSources(b)
	}
	var out []readList
	for _, src := range uses {
		entries, listed := []Source{src}, len(out)
		if src.grantedOnly() {
			entries = t.registering(src)
		}
		for _, e := range entries {
			now, ok, err := currentSettings(ctx, t.o.Store, t.o.Now(), e.Settings)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			name := "the github entry for " + src.Settings.Repo
			if e.Settings.Scope != string(b.work.ScopeID) {
				name += " in project " + e.Settings.Scope
			}
			out = append(out, readList{src, now.ReadRepos, name})
		}
		if src.grantedOnly() && len(out) == listed {
			out = append(out, readList{src, nil, "a github entry for " + src.Settings.Repo + " on connection " + src.Connection + " (there is none)"})
		}
	}
	return out, nil
}

// registering are the entries, of any scope, that register the repository of
// src, which only a binding grants, on the same connection.
func (t *Tools) registering(src Source) []Source {
	var out []Source
	for _, s := range t.o.Sources() {
		// An entry keeps the GitHub it registered with until a restart, though
		// its connection may have moved to another.
		if s.Connection == src.Connection && strings.EqualFold(s.Settings.Repo, src.Settings.Repo) && s.Client != nil && strings.EqualFold(s.Client.Host(), src.Client.Host()) {
			out = append(out, s)
		}
	}
	return out
}

// findListed is the repository whose runs may read repo, and repo as it is
// listed ("" when none may).
func findListed(lists []readList, repo string) (Source, string) {
	for _, l := range lists {
		for _, r := range l.repos {
			if strings.EqualFold(r, repo) {
				return l.src, r
			}
		}
	}
	return Source{}, ""
}

// unlisted says how git could be given a credential for path, a repository
// none of lists has. It is "" for an address that names none, or one on
// another host than theirs.
func unlisted(lists []readList, in gitCredentialInput, path string) string {
	if !repoPattern.MatchString(path) {
		return ""
	}
	var entries []string
	for _, l := range lists {
		if c := l.src.Client; c != nil && gitHost(c, in) {
			entries = append(entries, l.entry)
		}
	}
	if len(entries) == 0 {
		return ""
	}
	return fmt.Sprintf("%s isn't a repository this run may use. If it is private, an operator can let the run read it: %s", path, howToList(path, entries))
}

// howToList says how an operator lets runs read repo, on one of the entries
// named (readList.entry).
func howToList(repo string, entries []string) string {
	return fmt.Sprintf("install the GitHub App on it, and add %s to read_repos on %s", repo, strings.Join(entries, " or "))
}

// RunEnvironment is the run environment layer (extension.RunEnvironment)
// for a Work in a scope with a repository this extension knows, or whose
// binding grants it one (granted). The
// connection is the binding's own `github` connection (r.Connection) when
// it names one, else the entry's, so its git setting and its App decide.
//
// With git "bot": git's https remotes on the GitHub web host go through
// the toolbelt's git transport (extension.GitTransportLayer), which signs
// git's requests in with the token gitCredential mints, on the host, so the
// token never enters the run; git's credential helpers (the operator's
// keychain or gh helper) are cleared, signing is off, and the App's bot
// user is author and committer. The SSH addresses of the repositories
// read_repos lists go through it too (extension.GitTransportSSHLayer): any
// other keeps to SSH, for which the run may have a key.
//
// Otherwise: a credential helper for the GitHub web host that hands git a
// static token the run has in GH_TOKEN or GITHUB_TOKEN (a binding's
// personal access token), and says nothing when it has neither, so git goes
// on to its next helper. Git asks the operator's own helpers first, so on
// the host it is a fallback; in a container, which has none of them, it is
// how git reaches the repository with that token.
//
// Such a run's git signs in with what the run or the operator has, not
// through the host, which so can't refuse its push in a dry run. Its layer
// does instead (dryRunPushLayer).
//
// A run that may read and not push (readsOnly) is refused where its git
// wouldn't sign in with the token that holds it to that: without git "bot", it
// would use what the run or the operator has, which may be able to push. So
// is one for no single repository, which gets no layer. The SSH addresses of
// its own repository go through the transport as well. A run whose git the host
// signs in and whose binding has access is refused the same way: nothing would
// hold another login to what that lists.
//
// Every other run gets nothing, and so does a Work whose scope has no
// single repository this extension knows and whose binding grants none,
// but for a dry run's refusal of pushes.
func (t *Tools) RunEnvironment(ctx context.Context, r extension.RunEnvironmentRequest) (map[string]string, error) {
	reads := readsOnly(r.Operations)
	b, err := t.bindWork(ctx, extension.Authority{ScopeID: r.Owner.ScopeID, WorkID: r.Owner.WorkID, ExecutionID: r.Owner.ExecutionID, Connection: r.Connection, Resource: r.Resource, Operations: r.Operations, Access: r.Access})
	if err != nil {
		if reads || r.Access != nil {
			return nil, fmt.Errorf("github git: binding %s: %w", r.Binding, err)
		}
		return nil, nil
	}
	var src Source
	if b.access != nil {
		b.op = OpContext // whatever it lists
		src, err = t.accessHome(b)
	} else {
		src, err = t.pullSource(b, "")
	}
	held := b.access != nil && signsGitIn(r.Operations)
	if held && (err != nil || src.Client == nil) {
		return nil, fmt.Errorf("github git: binding %s has access.github, and its git can't be signed in to what that lists: %w", r.Binding, errors.Join(err, extension.ErrUnsupported))
	}
	if reads && (err != nil || src.Client == nil) {
		return nil, fmt.Errorf("github git: binding %s is granted %s, which needs one repository to sign git in to, or its git could push with a login of its own: %w", r.Binding, OpGitRead, errors.Join(err, extension.ErrUnsupported))
	}
	if err != nil || src.Client == nil {
		return dryRunPushLayer(dryRunHosts(t.scopeSources(b))...), nil
	}
	_, client, err := t.bindingClient(b, src)
	if err != nil {
		return nil, fmt.Errorf("github git: binding connection %s: %w", r.Connection, err)
	}
	if !client.GitBot() {
		if held {
			return nil, fmt.Errorf("github git: binding %s has access.github, but %s: %w", r.Binding, notReadOnly, extension.ErrUnsupported)
		}
		if reads {
			return nil, fmt.Errorf("github git: binding %s is granted %s, but %s: %w", r.Binding, OpGitRead, notReadOnly, extension.ErrUnsupported)
		}
		out := map[string]string{
			"GIT_CONFIG_COUNT": "1",
			"GIT_CONFIG_KEY_0": "credential.https://" + client.Host() + ".helper", "GIT_CONFIG_VALUE_0": TokenHelper,
		}
		if src.Settings.Projection.DryRun {
			extension.ApplyEnv(out, dryRunPushLayer(client.Host()))
		}
		return out, nil
	}
	var id GitIdentity
	if b.access != nil {
		client, id, err = t.accessIdentity(ctx, b)
	} else {
		id, err = client.GitIdentity(ctx, src.Settings.Repo)
	}
	if err != nil {
		return nil, fmt.Errorf("github git bot identity: %w", err)
	}
	// The empty helper clears the ones git would otherwise ask (the
	// operator's keychain or gh), so git signs in only through the
	// transport. Signing is off because the operator's key isn't the bot's.
	out := map[string]string{
		"GIT_CONFIG_COUNT": "3",
		"GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": "",
		"GIT_CONFIG_KEY_1": "commit.gpgsign", "GIT_CONFIG_VALUE_1": "false",
		"GIT_CONFIG_KEY_2": "tag.gpgsign", "GIT_CONFIG_VALUE_2": "false",
		"GIT_AUTHOR_NAME": id.Name, "GIT_AUTHOR_EMAIL": id.Email,
		"GIT_COMMITTER_NAME": id.Name, "GIT_COMMITTER_EMAIL": id.Email,
	}
	extension.ApplyEnv(out, extension.GitTransportLayer(client.Host()))
	read, err := t.readOverSSH(ctx, b, src, reads)
	if err != nil {
		return nil, fmt.Errorf("github git: read_repos: %w", err)
	}
	extension.ApplyEnv(out, extension.GitTransportSSHLayer(client.SSHHost(), read...))
	return out, nil
}

// readOverSSH are the repositories whose SSH addresses the run's git is signed
// in to as well: those it may only read, src, its own, among them when reads
// says so.
func (t *Tools) readOverSSH(ctx context.Context, b *bound, src Source, reads bool) ([]string, error) {
	if b.access != nil {
		return b.accessOverSSH(), nil
	}
	lists, err := t.readLists(ctx, b)
	if err != nil {
		return nil, err
	}
	var read []string
	if reads {
		read = append(read, src.Settings.Repo)
	}
	for _, l := range lists {
		for _, r := range l.repos {
			if !namesRepo(read, r) {
				read = append(read, r)
			}
		}
	}
	return read, nil
}

// notReadOnly is why OpGitRead, or a binding's access, can't be held to on a connection without git
// "bot", and what to do about it.
const notReadOnly = `its connection's git isn't "bot", so git signs in with a token or login of its own, which may be able to push; use a connection with a GitHub App and git "bot", or take the operation off the binding`

// TokenHelper is the git credential helper RunEnvironment sets for the
// GitHub web host on a run without git "bot": it answers `get` with the
// run's GH_TOKEN (else GITHUB_TOKEN), and with nothing when it has neither.
const TokenHelper = `!f() { test "$1" = get || exit 0; t="${GH_TOKEN:-$GITHUB_TOKEN}"; test -n "$t" || exit 0; echo username=x-access-token; echo "password=$t"; }; f`

// DryRunPushHelper is the git remote helper a dry run sends pushes to where
// git signs in without the host: it says why and fails, so git contacts
// nothing.
const DryRunPushHelper = `!f() { echo "Open Conduit refused the push: ` + dryRunPush + `" >&2; exit 1; }; f`

// dryRunPushLayer is the git config that sends every https push to one of
// hosts to DryRunPushHelper; fetches go where they did. It keeps an agent on
// trial from pushing by mistake and is no boundary: the run holds the
// credential, so an agent that drops this config, or a remote over SSH, still
// reaches GitHub. Without hosts it is nil.
func dryRunPushLayer(hosts ...string) map[string]string {
	if len(hosts) == 0 {
		return nil
	}
	const name = "open-conduit-dry-run"
	out := map[string]string{"GIT_CONFIG_COUNT": strconv.Itoa(len(hosts) + 1), "GIT_CONFIG_KEY_0": "alias.remote-" + name, "GIT_CONFIG_VALUE_0": DryRunPushHelper}
	for i, h := range hosts {
		n := strconv.Itoa(i + 1)
		out["GIT_CONFIG_KEY_"+n], out["GIT_CONFIG_VALUE_"+n] = "url."+name+"::https://"+h+"/.pushInsteadOf", "https://"+h+"/"
	}
	return out
}

// dryRunHosts are the GitHub web hosts on which every one of sources is in a
// dry run, for Work that is for none of them in particular.
func dryRunHosts(sources []Source) []string {
	dry := map[string]bool{}
	for _, s := range sources {
		if s.Client == nil {
			continue
		}
		h := s.Client.Host()
		was, seen := dry[h]
		dry[h] = s.Settings.Projection.DryRun && (was || !seen)
	}
	var out []string
	for h, all := range dry {
		if all {
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out
}

// RevokeGitTokens revokes every git token minted for the execution, once
// its segment has ended. One that GitHub couldn't be told about is kept,
// for the next call (or SweepGitTokens) to try again.
func (t *Tools) RevokeGitTokens(ctx context.Context, execution domain.ID) error {
	t.git.mu.Lock()
	grants := t.git.byID[execution]
	delete(t.git.byID, execution)
	t.git.mu.Unlock()
	var kept []gitGrant
	var errs []error
	for _, g := range grants {
		if err := g.client.RevokeToken(ctx, g.token); err != nil {
			if !g.expires.After(t.o.Now()) {
				continue
			}
			kept, errs = append(kept, g), append(errs, err)
		}
	}
	if len(kept) > 0 {
		t.git.mu.Lock()
		if t.git.byID == nil {
			t.git.byID = map[domain.ID][]gitGrant{}
		}
		t.git.byID[execution] = append(t.git.byID[execution], kept...)
		t.git.mu.Unlock()
	}
	return errors.Join(errs...)
}

// HasGitTokens says whether any minted token is still to be revoked.
func (t *Tools) HasGitTokens() bool {
	t.git.mu.Lock()
	defer t.git.mu.Unlock()
	return len(t.git.byID) > 0
}

// SweepGitTokens revokes the git tokens of every execution live doesn't
// report running: those whose end RevokeGitTokens missed.
func (t *Tools) SweepGitTokens(ctx context.Context, live func([]domain.ID) (map[domain.ID]bool, error)) error {
	t.git.mu.Lock()
	ids := make([]domain.ID, 0, len(t.git.byID))
	for id := range t.git.byID {
		ids = append(ids, id)
	}
	t.git.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	running, err := live(ids)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if !running[id] {
			errs = append(errs, t.RevokeGitTokens(ctx, id))
		}
	}
	return errors.Join(errs...)
}
