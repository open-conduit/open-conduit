package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

const shared = "octo/shared"

// sharedLab is a readLab of octo/widgets beside octo/shared, which has two
// commits on main and whose App is installed.
type sharedLab struct {
	*readLab
	shared     *githubtest.Server
	connection string
}

func newSharedLab(t *testing.T) *sharedLab {
	t.Helper()
	l := &sharedLab{readLab: newReadLab(t)}
	l.shared = l.fake.AddRepository(shared)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	l.shared.AddCommit("main", githubtest.Commit{SHA: third, Message: "feat: parse a price", Author: "dana", At: at,
		Files:   map[string]*string{"package.json": text("{\"name\":\"shared\"}\n"), "src/price.ts": text("export const price = 1\n")},
		Changes: []githubtest.File{{Path: "src/price.ts", Status: "added", Additions: 1, Patch: "@@ -0,0 +1 @@\n+export const price = 1"}}})
	l.shared.AddCommit("main", githubtest.Commit{SHA: moved, Parent: third, Message: "fix: round a price", Author: "dana", At: at.Add(time.Hour),
		Files:   map[string]*string{"src/price.ts": text("export const price = 2\n")},
		Changes: []githubtest.File{{Path: "src/price.ts", Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-export const price = 1\n+export const price = 2"}}})
	l.shared.SetCompare(third, moved, third, githubtest.File{Path: "src/price.ts", Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-export const price = 1\n+export const price = 2"})
	return l
}

// moved is octo/shared's head.
const moved = "b555555555555555555555555555555555555555"

// lists applies a config in which scope's entry for octo/widgets has read_repos
// repos.
func (l *sharedLab) lists(scope string, repos ...string) {
	type x = map[string]any
	data, _ := json.Marshal(x{"extensions": []x{{"type": gh.Type, "config": x{"namespace": "github/github.com/" + repo, "scope": scope, "repo": repo, "read_repos": repos}}}})
	l.kv.scope = &domain.Scope{ID: domain.ID(scope), Config: domain.Payload{Data: data}}
}

func (l *sharedLab) try(t *testing.T, op string, in map[string]any) (map[string]any, error) {
	t.Helper()
	data, _ := json.Marshal(in)
	return l.callAs(t, l.authority(), op, string(data))
}

func (l *sharedLab) authority() extension.Authority {
	return extension.Authority{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1", Connection: l.connection, Resource: l.resource}
}

// sharedReads are a call of each operation that reads a repository without a
// checkout, on octo/shared, and what its answer has.
var sharedReads = map[string]struct {
	in   map[string]any
	want string
}{
	gh.OpFileView:      {map[string]any{"path": "src/price.ts"}, "price = 2"},
	gh.OpFileList:      {map[string]any{"path": "src"}, "src/price.ts"},
	gh.OpFileSearch:    {map[string]any{"text": "price ="}, "export const price = 2"},
	gh.OpCommitList:    {map[string]any{"path": "src"}, "feat: parse a price"},
	gh.OpCommitView:    {map[string]any{"commit": third}, "+export const price = 1"},
	gh.OpCommitCompare: {map[string]any{"base": third, "head": moved}, "-export const price = 1"},
	gh.OpBranchList:    {map[string]any{}, moved},
}

func onShared(in map[string]any) map[string]any {
	out := map[string]any{"repo": shared}
	for k, v := range in {
		out[k] = v
	}
	return out
}

// TestReadsOfAListedRepository: the operations that read a repository without a
// checkout read one that read_repos lists for the Work's own, each asking
// GitHub with a token for that repository alone that can read its contents and
// nothing else, minted once. They are all a reviewer's, which has no git
// credential. An issue's Work, a PR's, Work with neither and Work whose
// repository only its binding grants all read it, and always as the App that
// reads the Work's own repository, whichever the binding writes as. Its base
// branch is its own. Off the list, the same run's next call is refused, though
// the commit it reads was kept.
func TestReadsOfAListedRepository(t *testing.T) {
	reviewer := map[string]bool{}
	for _, s := range gh.Toolsets() {
		for _, o := range s.Operations {
			reviewer[o.Name] = reviewer[o.Name] || s.Name == gh.ToolsetReviewer
		}
	}
	if reviewer[gh.OpGitCredential] {
		t.Fatal("a reviewer has git's credential, so this shows nothing")
	}
	issue := domain.Work{ID: "work/issue", Kind: "github.issue", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: "github/github.com/" + repo, ExternalID: gh.IssueKey(7, "")}}}
	for _, tc := range []struct {
		name, connection, scope, entry string
		work                           *domain.Work
	}{
		{name: "a PR's", scope: "eng", entry: "the github entry for octo/widgets", work: ptr(pullWork(1))},
		{name: "a PR's, on the reviewer's own App", connection: "github-other", scope: "eng", entry: "the github entry for octo/widgets", work: ptr(pullWork(1))},
		{name: "an issue's", scope: "eng", entry: "the github entry for octo/widgets", work: &issue},
		{name: "a chat's", scope: "eng", entry: "the github entry for octo/widgets"},
		{name: "a binding's grant", connection: "github", scope: "web", entry: "the github entry for octo/widgets in project web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newSharedLab(t)
			sources := slices.Clone(l.opts.Sources())
			sources[0].Settings.BaseBranch, sources[0].Settings.Scope = "release", tc.scope
			l.opts.Sources = func() []gh.Source { return sources }
			work := l.work
			if tc.work != nil {
				work = *tc.work
			}
			l.grantLab, l.connection = l.as(t, work), tc.connection
			if tc.scope != "eng" {
				l.resource = &extension.BindingResource{Provider: "git", Config: json.RawMessage(`{"repository":"https://github.com/octo/widgets.git"}`)}
			}
			l.lists(tc.scope, "octo/other", "Octo/Shared")

			for op, read := range sharedReads {
				if !reviewer[op] {
					t.Errorf("%s isn't a reviewer's", op)
				}
				out, err := l.try(t, op, onShared(read.in))
				if err != nil {
					t.Errorf("%s: %v", op, err)
					continue
				}
				if data, _ := json.Marshal(out); out["repo"] != "Octo/Shared" || !strings.Contains(string(data), read.want) {
					t.Errorf("%s: %s, want %q", op, data, read.want)
				}
			}
			asked := l.shared.FileReads()
			if len(asked) < len(sharedReads) {
				t.Fatalf("GitHub was asked %d times about octo/shared", len(asked))
			}
			for _, r := range asked {
				scope, live := l.fake.Scope(r.Token)
				app, _ := l.fake.TokenApp(r.Token)
				if want := (githubtest.TokenScope{Repositories: []string{"Shared"}, Permissions: readShared.Permissions}); !live || !sameScope(scope, want) || app != "42" || r.Token != asked[0].Token {
					t.Errorf("%s %s was asked with a token for %+v of App %s (live: %v), want one for %+v of App 42", r.Method, r.Path, scope, app, live, want)
				}
			}

			l.lists(tc.scope, "octo/other")
			for op, read := range sharedReads {
				out, err := l.try(t, op, onShared(read.in))
				if !refusedWith(err, "unregistered_repo") || !strings.Contains(err.Error(), "octo/shared isn't a repository") || !strings.HasSuffix(err.Error(), "add octo/shared to read_repos on "+tc.entry) {
					t.Errorf("%s off the list: %v %v, want it refused, and to add it on %s", op, out, err, tc.entry)
				}
			}
			if n := len(l.shared.FileReads()); n != len(asked) {
				t.Errorf("GitHub was asked %d more times about octo/shared once it was off the list", n-len(asked))
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

// TestReadsOfAnUnlistedRepository: a repository no list has is refused without
// asking GitHub. What only begins like a listed one isn't listed, and a name
// that is no repository's gets no advice to list it.
func TestReadsOfAnUnlistedRepository(t *testing.T) {
	l := newSharedLab(t)
	l.fake.AddRepository("octo/shared-tools")
	l.lists("eng", shared)
	before := len(l.fake.Requests())
	for name, advice := range map[string]bool{"octo/shared-tools": true, "octo/other": true, "octo/shared/../other": false, "shared": false} {
		_, err := l.try(t, gh.OpFileView, map[string]any{"repo": name, "path": "package.json"})
		if !refusedWith(err, "unregistered_repo") || strings.Contains(err.Error(), "read_repos on the github entry for octo/widgets") != advice {
			t.Errorf("%s: %v, want it refused, with how to list it: %v", name, err, advice)
		}
	}
	// A binding that grants another repository has nothing of the list.
	l.resource, l.connection = &extension.BindingResource{Provider: "git", Config: json.RawMessage(`{"repository":"https://github.com/octo/tools.git"}`)}, "github"
	l.opts.Sources = func() []gh.Source { return nil }
	l.grantLab = l.as(t, l.work)
	if _, err := l.try(t, gh.OpFileView, onShared(sharedReads[gh.OpFileView].in)); !refusedWith(err, "unregistered_repo") || !strings.Contains(err.Error(), "a github entry for octo/tools on connection github (there is none)") {
		t.Errorf("listed for another repository: %v", err)
	}
	if n := len(l.fake.Requests()); n != before {
		t.Errorf("GitHub was asked %d times", n-before)
	}
}

// TestListedRepositoryIsOnlyRead: every other operation that takes a repo
// refuses one that read_repos lists, and GitHub hears nothing of it. The
// operations are the declared ones, so a new one has to be put in this table or
// in sharedReads.
func TestListedRepositoryIsOnlyRead(t *testing.T) {
	inputs := map[string]map[string]any{
		gh.OpIssueView:      {"number": 1},
		gh.OpIssueComment:   {"number": 1, "body": "b"},
		gh.OpIssueList:      {},
		gh.OpIssueCreate:    {"title": "t", "body": "b"},
		gh.OpIssueRelease:   {"number": 1},
		gh.OpPRList:         {"open": true},
		gh.OpPRSearch:       {},
		gh.OpPRView:         {"number": 1},
		gh.OpPRDiff:         {"number": 1},
		gh.OpPRCreate:       {"title": "t", "body": "b", "head": "h"},
		gh.OpPREdit:         {"number": 1, "title": "t"},
		gh.OpPRComment:      {"number": 1, "body": "b"},
		gh.OpPRReply:        {"number": 1, "comment_id": 1, "body": "b"},
		gh.OpPRResolve:      {"number": 1, "comment_id": 1},
		gh.OpCommentEdit:    {"comment_id": 1, "body": "b"},
		gh.OpPRReview:       {"number": 1, "event": "comment", "body": "b"},
		gh.OpPRMerge:        {"number": 1, "head": side},
		gh.OpPRDequeue:      {"number": 1},
		gh.OpPRUpdateBranch: {"number": 1, "head": side},
		gh.OpChecks:         {"number": 1},
		gh.OpChecksLog:      {"number": 1, "check": "ci"},
		gh.OpChecksRerun:    {"number": 1},
		gh.OpWorkflowRun:    {"workflow": "ci.yml"},
		gh.OpWait:           {"conditions": []string{"pr:1:merged"}, "reason": "r"},
	}
	l := newSharedLab(t)
	l.lists("eng", shared)
	before := len(l.fake.Requests())
	for _, op := range gh.Declared() {
		if !strings.Contains(string(op.Input), `"repo":`) {
			continue
		}
		if _, reads := sharedReads[op.Name]; reads {
			continue
		}
		in, ok := inputs[op.Name]
		if !ok {
			t.Errorf("%s takes a repo: say here whether it may read a listed one", op.Name)
			continue
		}
		var err error
		if data, _ := json.Marshal(onShared(in)); l.ops[op.Name].Wait != nil {
			_, err = l.ops[op.Name].Wait(context.Background(), l.authority(), domain.Payload{Data: data})
		} else {
			_, err = l.callAs(t, l.authority(), op.Name, string(data))
		}
		if !refusedWith(err, "unregistered_repo") {
			t.Errorf("%s: %v, want unregistered_repo", op.Name, err)
		}
	}
	if n := len(l.fake.Requests()); n != before {
		t.Errorf("GitHub was asked %d times: %v", n-before, l.fake.Requests()[before:])
	}
}

// TestReadsOfAListedRepositoryNeedAnApp: a listed repository the App isn't
// installed on, and any on a connection with no App, are refused with why. The
// token is minted again once it has expired, and by the App the connection has
// now.
func TestReadsOfAListedRepositoryNeedAnApp(t *testing.T) {
	l := newSharedLab(t)
	l.lists("eng", shared, "octo/missing")
	view := func(name string) error {
		t.Helper()
		_, err := l.try(t, gh.OpFileView, map[string]any{"repo": name, "path": "package.json"})
		return err
	}
	if err := view("octo/missing"); !refusedWith(err, "read_repo_unavailable") || !strings.Contains(fmt.Sprint(err), "read_repos lists octo/missing, but GitHub gives App 42 no token to read it") {
		t.Errorf("not installed: %v", err)
	}
	l.fake.ExpireInstallationTokens()
	for range 2 {
		if err := view(shared); err != nil {
			t.Fatal(err)
		}
		l.fake.Advance(2 * time.Hour)
	}
	reads := l.shared.FileReads()
	if first, last := reads[0].Token, reads[len(reads)-1].Token; first == last {
		t.Error("an expired token was used again")
	}
	cfg, err := gh.ParseConnection([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.opts.Sources()[0].Client.Reconfigure(cfg, func(context.Context, string) (string, error) { return "pat", nil }); err != nil {
		t.Fatal(err)
	}
	if err := view(shared); !refusedWith(err, "github_static_token") {
		t.Errorf("on a token's connection: %v", err)
	}
}
