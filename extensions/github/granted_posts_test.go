package github_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// kvStore is a Work and the extension's KV, which outlives the extension.
type kvStore struct {
	mu   sync.Mutex
	work domain.Work
	kv   map[string][]byte
	// scope is a scope as the config has it now, if any.
	scope *domain.Scope
}

func (s *kvStore) Transact(ctx context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := &kvTx{s: s, kv: maps.Clone(s.kv)}
	if err := fn(tx); err != nil {
		return err
	}
	s.kv = tx.kv
	return nil
}

// holds counts the keys kept in a namespace that begins with ns.
func (s *kvStore) holds(ns string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k := range s.kv {
		if strings.HasPrefix(k, ns) {
			n++
		}
	}
	return n
}

// unfinishedGrants counts the grants a pass still reads. One that is done
// with stays, so that what was posted under it can be found.
func (s *kvStore) unfinishedGrants(t *testing.T) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	kept, n := 0, 0
	for k, v := range s.kv {
		if !strings.HasPrefix(k, "github.grants\x00") {
			continue
		}
		var g struct{ Done bool }
		if err := json.Unmarshal(v, &g); err != nil {
			t.Fatal(err)
		}
		if kept++; !g.Done {
			n++
		}
	}
	if kept == 0 {
		t.Fatal("no grant is kept")
	}
	return n
}

type kvTx struct {
	storage.Tx
	s  *kvStore
	kv map[string][]byte
}

func (t *kvTx) Work(id domain.ID) (domain.Work, error) {
	if id != t.s.work.ID {
		return domain.Work{}, storage.ErrNotFound
	}
	return t.s.work, nil
}

func (t *kvTx) LiveWorks() ([]domain.Work, error) { return []domain.Work{t.s.work}, nil }

func (t *kvTx) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	if !slices.Contains(t.s.work.CorrelationKeys, k) {
		return domain.Work{}, storage.ErrNotFound
	}
	return t.s.work, nil
}

func (t *kvTx) Scope(id domain.ID) (domain.Scope, error) {
	if t.s.scope == nil || id != t.s.scope.ID {
		return domain.Scope{}, storage.ErrNotFound
	}
	return *t.s.scope, nil
}

func (t *kvTx) QueryEvents(storage.EventQuery) ([]domain.AcceptedEvent, error) { return nil, nil }

func (t *kvTx) LatestSequence() (uint64, error) { return 0, nil }

func (t *kvTx) Get(ns, key string) ([]byte, error) {
	v, ok := t.kv[ns+"\x00"+key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return bytes.Clone(v), nil
}

func (t *kvTx) List(ns, prefix string) ([]storage.Entry, error) {
	var out []storage.Entry
	for k, v := range t.kv {
		if key, ok := strings.CutPrefix(k, ns+"\x00"); ok && strings.HasPrefix(key, prefix) {
			out = append(out, storage.Entry{Key: key, Value: bytes.Clone(v)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (t *kvTx) Put(ns, key string, value []byte) error {
	t.kv[ns+"\x00"+key] = bytes.Clone(value)
	return nil
}

func (t *kvTx) Delete(ns, key string) error {
	delete(t.kv, ns+"\x00"+key)
	return nil
}

// post is one of the operations that post to a repository: its input for a
// call, and what GitHub then has of it, as each post's author and body.
type post struct {
	op, in string
	posted func() []string
}

// posts are the five, on PR and issue numbers it opens on fake.
func posts(fake *githubtest.Server) []post {
	alice := githubtest.User{Login: "alice", Type: "User"}
	pr := fake.OpenPull("Fix the header", "", "fix-header", "h1", alice)
	reviewed := fake.OpenPull("Fix the footer", "", "fix-footer", "h2", alice)
	replied := fake.OpenPull("Fix the sidebar", "", "fix-sidebar", "h3", alice)
	thread := fake.AddReviewComment(replied, alice, "Why 12?", "side.go", 12)
	issue := fake.OpenIssue("Header wobbles", "", alice)
	comments := func(n int, of func(int) []githubtest.Comment) func() []string {
		return func() []string {
			var out []string
			for _, c := range of(n) {
				if c.User != alice {
					out = append(out, c.User.Login+": "+c.Body)
				}
			}
			return out
		}
	}
	return []post{
		{gh.OpPRComment, fmt.Sprintf(`{"number":%d,"body":"Posted."}`, pr), comments(pr, fake.Comments)},
		{gh.OpPRReply, fmt.Sprintf(`{"number":%d,"comment_id":%d,"body":"Posted."}`, replied, thread), comments(replied, fake.InlineComments)},
		{gh.OpPRReview, fmt.Sprintf(`{"number":%d,"event":"approve","body":"Posted."}`, reviewed), func() []string {
			var out []string
			for _, r := range fake.Reviews(reviewed) {
				out = append(out, r.User.Login+": "+r.Body)
			}
			return out
		}},
		{gh.OpIssueComment, fmt.Sprintf(`{"number":%d,"body":"Posted."}`, issue), comments(issue, fake.Comments)},
		{gh.OpIssueCreate, `{"title":"Follow-up","body":"Posted."}`, func() []string {
			var out []string
			for _, i := range fake.Issues() {
				if i.Title == "Follow-up" {
					out = append(out, i.User.Login+": "+i.Body)
				}
			}
			return out
		}},
	}
}

// isPosted fails unless p was posted once, by the binding's App and marked
// as work's.
func (p post) isPosted(t *testing.T, when string, work domain.ID) {
	t.Helper()
	got := p.posted()
	_, login, _ := githubtest.AppBot("42")
	if len(got) != 1 || !strings.HasPrefix(got[0], login+": Posted.") {
		t.Fatalf("%s %s: GitHub has %q, want one post by %s", p.op, when, got, login)
	}
	if a := gh.ParseAgent(got[0]); a == nil || a.Work != string(work) {
		t.Fatalf("%s %s: %q isn't marked as %s's", p.op, when, got[0], work)
	}
}

// widgets is a binding that grants octo/widgets, which no entry names.
var widgets = binding{"github", "https://github.com/octo/widgets.git"}

// asApp has GitHub record what the binding's App writes as its bot's.
func asApp(fake *githubtest.Server) {
	_, login, _ := githubtest.AppBot("42")
	fake.SetIdentity("42", githubtest.User{Login: login, Type: "Bot"})
}

// TestBindingGrantPosts: each operation that posts works on a repository
// that only the binding grants, as the binding's connection, marked as the
// Work's, and once however often it is called (#1407). A repository that is
// neither registered nor granted is still refused.
func TestBindingGrantPosts(t *testing.T) {
	l := newGrantLab(t)
	asApp(l.fake)
	for _, p := range posts(l.fake) {
		for _, when := range []string{"called", "called again"} {
			out, err := l.call(t, widgets, p.op, p.in)
			if err != nil || out["state"] != "posted" || out["url"] == nil {
				t.Fatalf("%s %s: %v %v", p.op, when, out, err)
			}
			p.isPosted(t, when, l.work.ID)
		}
		if p.op == gh.OpIssueComment || p.op == gh.OpIssueCreate {
			continue // they name no repository
		}
		var in map[string]any
		if err := json.Unmarshal([]byte(p.in), &in); err != nil {
			t.Fatal(err)
		}
		in["repo"] = "octo/other"
		other, _ := json.Marshal(in)
		if _, err := l.call(t, widgets, p.op, string(other)); !refusedWith(err, "unregistered_repo") {
			t.Errorf("%s in a repository nothing grants: %v", p.op, err)
		}
	}
}

// TestBindingGrantIssuesAreNotHeld: no entry takes the events of a
// repository only the binding grants, so nothing would ever start an issue
// held or backlogged there: neither is opened.
func TestBindingGrantIssuesAreNotHeld(t *testing.T) {
	l := newGrantLab(t)
	for in, code := range map[string]string{
		`{"title":"Later","body":"b","until":"2099-01-01T00:00Z"}`: "hold_unsupported",
		`{"title":"Later","body":"b","wait":["pr:1:merged"]}`:      "hold_unsupported",
		`{"title":"Later","body":"b","backlog":true}`:              "backlog_unsupported",
	} {
		if out, err := l.call(t, widgets, gh.OpIssueCreate, in); !refusedWith(err, code) {
			t.Errorf("%s: %v %v, want %s", in, out, err, code)
		}
	}
	if n := len(l.fake.Issues()); n != 0 {
		t.Errorf("%d issues opened", n)
	}
}

// TestBindingGrantPostsDryRun: in a daemon's dry run none of them posts, and
// nothing is left for a later pass to post.
func TestBindingGrantPostsDryRun(t *testing.T) {
	l := newGrantLabWith(t, true)
	for _, p := range posts(l.fake) {
		if out, err := l.call(t, widgets, p.op, p.in); err != nil || out["state"] != "dry_run" {
			t.Fatalf("%s in a dry run: %v %v", p.op, out, err)
		}
		if got := p.posted(); len(got) != 0 {
			t.Errorf("%s in a dry run posted %q", p.op, got)
		}
	}
	if n := l.kv.holds("github."); n != 0 {
		t.Errorf("a dry run left %d records behind", n)
	}
	if i := slices.IndexFunc(l.fake.Writes(), func(w githubtest.Write) bool { return !strings.HasSuffix(w.Path, "/access_tokens") }); i >= 0 {
		t.Errorf("a dry run wrote: %+v", l.fake.Writes()[i])
	}
}

// daemonLab is the extension as a daemon runs it, in a scope with no
// `github` entry whose bindings name the token connection `github`. Its KV
// and GitHub outlive it (restart).
type daemonLab struct {
	t     *testing.T
	fake  *githubtest.Server
	kv    *kvStore
	x     *gh.Extension
	woken []string
}

func newDaemonLab(t *testing.T) *daemonLab {
	t.Helper()
	fake := githubtest.New(repo, "pat")
	t.Cleanup(fake.Close)
	_, login, _ := githubtest.AppBot("42")
	fake.SetIdentity("pat", githubtest.User{Login: login, Type: "Bot"})
	l := &daemonLab{t: t, fake: fake, kv: &kvStore{kv: map[string][]byte{}, work: domain.Work{ID: "work/thread", Kind: "slack.conversation", ScopeID: "eng"}}}
	l.restart(true)
	return l
}

// restart starts the extension afresh on what the last one stored; bound is
// whether the scope's bindings still name the connection.
func (l *daemonLab) restart(bound bool) {
	l.t.Helper()
	l.x = gh.New()
	to, _ := url.Parse(l.fake.URL)
	l.x.UseHTTP(&http.Client{Transport: apiOnly{to}})
	err := l.x.Start(context.Background(), inproc.Host{Store: l.kv, Now: l.fake.Now, WakeTask: func(task string) { l.woken = append(l.woken, task) },
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{gh.SecretToken: "pat"}, nil
		}})
	if err != nil {
		l.t.Fatal(err)
	}
	var p protocol.ConfigureParams
	if bound {
		p.BindingConnections = []protocol.ScopeConnections{{ScopeID: "eng", Connections: []protocol.ConnectionEntry{{ID: "github", Type: gh.Type, Config: json.RawMessage(`{}`), Secrets: []string{gh.SecretToken}}}}}
	}
	l.x.Configure(context.Background(), p)
}

func (l *daemonLab) call(p post) map[string]any {
	l.t.Helper()
	ops := l.x.Registration().Operations
	i := slices.IndexFunc(ops, func(o extension.Operation) bool { return o.Name == p.op })
	out, err := ops[i].Handler(context.Background(), widgets.authority(l.kv.work.ID, "x/1"), domain.Payload{Data: json.RawMessage(p.in)})
	if err != nil {
		l.t.Fatalf("%s: %v", p.op, err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Data, &m); err != nil {
		l.t.Fatal(err)
	}
	return m
}

// pass runs the projection task once and says whether it sleeps until
// something happens.
func (l *daemonLab) pass() bool {
	l.t.Helper()
	for _, task := range l.x.Tasks() {
		if task.Name == "projection" {
			plan, err := task.Plan(context.Background())
			if err != nil {
				l.t.Fatal(err)
			}
			return plan.Work
		}
	}
	l.t.Fatal("no projection task")
	return false
}

// doctor is the github check.
func (l *daemonLab) doctor() inproc.CheckResult {
	return l.x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
}

// TestBindingGrantPostsSurviveARestart: a post whose answer was lost, in a
// repository only the binding grants, is found by its marker after a
// restart, and one GitHub wouldn't take yet is made then: once each, though
// no entry leads there and the execution never calls again. A retry after
// that finds it posted (#1407).
func TestBindingGrantPostsSurviveARestart(t *testing.T) {
	for _, how := range []string{"answer lost", "not sent"} {
		for i := range len(posts(newDaemonLab(t).fake)) {
			l := newDaemonLab(t)
			p := posts(l.fake)[i]
			t.Run(how+"/"+p.op, func(t *testing.T) {
				l.t = t
				if how == "not sent" {
					l.fake.RevokeToken("pat")
				} else {
					l.fake.LoseNextResponse("/repos/"+repo+"/", 1)
				}
				if out := l.call(p); out["state"] != "pending" {
					t.Fatalf("state %v, want pending", out)
				}
				if !slices.Contains(l.woken, "projection") {
					t.Fatal("no pass was asked for")
				}
				l.fake.AddToken("pat")
				l.restart(true)
				l.fake.Advance(31 * time.Second)
				l.pass()
				p.isPosted(t, "after a restart", l.kv.work.ID)
				if out := l.call(p); out["state"] != "posted" {
					t.Fatalf("retried: %v", out)
				}
				l.pass()
				if !l.pass() || l.kv.unfinishedGrants(t) != 0 {
					t.Fatal("the task doesn't rest once the post is finished")
				}
				p.isPosted(t, "in the end", l.kv.work.ID)
			})
		}
	}
}

// TestBindingGrantPostIsReportedUntilFinished: while GitHub won't take a
// post, doctor says so though the scope has no entry; once no binding there
// may act as the connection, the post isn't made, and doctor says that; and
// when one may again it is finished.
func TestBindingGrantPostIsReportedUntilFinished(t *testing.T) {
	l := newDaemonLab(t)
	p := posts(l.fake)[0]
	if c := l.doctor(); c.Code != "not_configured" {
		t.Fatalf("doctor before any post: %+v", c)
	}
	l.fake.RevokeToken("pat")
	l.call(p)
	if l.pass() {
		t.Fatal("the task sleeps on an unfinished post")
	}
	items := func() string { return strings.Join(l.doctor().Items, "\n") }
	if c := l.doctor(); c.Status != inproc.CheckWarn || c.Code != "projection_failing" || !strings.Contains(items(), "octo/widgets (granted by a binding in eng, as github): projection comment:") {
		t.Fatalf("doctor while GitHub refuses the credential: %+v", c)
	}
	l.fake.AddToken("pat")
	l.restart(false)
	if !l.pass() {
		t.Fatal("the task doesn't rest on a post it may not finish")
	}
	if got := p.posted(); len(got) != 0 {
		t.Fatalf("posted as a connection no binding names: %q", got)
	}
	if c := l.doctor(); c.Status != inproc.CheckOK || !strings.Contains(items(), "no binding in the scope may act as the connection any more") {
		t.Fatalf("doctor once no binding names the connection: %+v", c)
	}
	l.restart(true)
	l.pass()
	p.isPosted(t, "once a binding names it again", l.kv.work.ID)
	l.pass()
	if c := l.doctor(); c.Code != "not_configured" {
		t.Fatalf("doctor once it is finished: %+v", c)
	}
}
