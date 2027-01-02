package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// A repository added to a daemon that has recorded 20,000 Events of another,
// 2,000 of them people's comments, has its own comments and "/answer"s
// acknowledged on the first pass after they are routed, and the GitHub
// extension, reading through the protocol as its process does, is sent none
// of the history that isn't comments (#1698).
func TestGitHubAcknowledgesANewRepositoryOverALongLog(t *testing.T) {
	const history = 20000
	e := newGitHubEnv(t)
	fk, ctx := e.fake, context.Background()
	now := e.clock.Now()
	var ten []domain.Event
	for i := range 10 {
		id, typ := "first-"+strconv.Itoa(i), gh.TypeDelivery
		if i == 0 {
			typ = gh.TypeCommentHuman
		}
		ten = append(ten, domain.Event{ID: domain.ID(id), Type: typ, Source: "github/github.com/octo/first", DeliveryID: id})
	}
	longLog(t, e.store, e.path, storage.Guard{Now: now}, ghScope, history, ten...)

	sent := sentEvents{}
	acts := 0
	e.act = func(_ context.Context, r extension.ActRequest) (extension.ActResult, error) {
		if r.Action != "answer" || r.Input != "approve" {
			return extension.ActResult{}, &extension.OperationError{Code: extension.CodeNoAction, Message: "nothing here"}
		}
		acts++
		return extension.ActResult{Added: true}, nil
	}
	// projector is an entry's, as the extension's process has it.
	projector := func(s gh.Settings) *gh.Projector {
		t.Helper()
		svc, err := extproc.NewService(githubext.Manifest(), extproc.Deps{Store: e.store, Now: e.clock.Now, Scopes: func() []domain.ID { return []domain.ID{ghScope} }})
		if err != nil {
			t.Fatal(err)
		}
		p, err := gh.NewProjector(gh.ProjectorOptions{Store: storage.Retry(sdk.NewStore(pipeHandler(t, sent.count(svc.Handle))), storage.DefaultRetry),
			Client: e.client, Settings: s, Now: e.clock.Now, SearchDelay: 30 * time.Second, Writers: e.writers, Scope: ghScope,
			Act: func(ctx context.Context, r extension.ActRequest) (extension.ActResult, error) { return e.act(ctx, r) }})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	cheap := func(what string) {
		t.Helper()
		if others := sent.total() - sent[gh.TypeCommentHuman]; others > 100 {
			t.Errorf("%s: the extension was sent %d events that aren't comments: %v", what, others, sent)
		}
		clear(sent)
	}

	// An entry nobody has commented in yet has nothing to do, and says so
	// without reading the log.
	settings, err := gh.ParseExtension([]byte(strings.ReplaceAll(ghExtensionConfig(), ghRepo, "octo/untouched")), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	untouched := projector(settings)
	for _, pass := range []string{"the first pass", "the next pass"} {
		if res, err := untouched.Converge(ctx, 50); err != nil || len(res.Codes) != 0 {
			t.Fatalf("%s: %+v %v", pass, res, err)
		}
		if quiet, next, err := untouched.Quiet(ctx); err != nil || !quiet || !next.IsZero() {
			t.Fatalf("after %s: quiet %v until %v (%v)", pass, quiet, next, err)
		}
		if pass == "the next pass" && sent.total() != 0 {
			t.Errorf("%s read the log again: %v", pass, sent)
		}
		cheap(pass)
	}

	// Comments made before the new entry's first pass.
	n := fk.OpenIssue("Deploy", "", ghAlice)
	e.reconcile()
	e.route()
	comment := func(id, body string) int64 {
		c := fk.AddComment(n, ghAlice, body)
		e.deliver("issue_comment", id, fk.CommentHook("created", c))
		return c
	}
	plain, answer := comment("d-1", "please"), comment("d-2", "/answer approve")
	e.route()
	e.projector = projector(e.settings)
	if res := e.converge(); res.Reacted != 2 || fk.Reactions(plain)["+1"] != 1 || fk.Reactions(answer)["+1"] != 1 || acts != 1 {
		t.Errorf("the first pass: %+v, reactions %v and %v, %d actions", res, fk.Reactions(plain), fk.Reactions(answer), acts)
	}
	cheap("the first pass with comments")

	// One the router hasn't reached yet holds the cursor, whatever other
	// repositories' comments follow it.
	unrouted := comment("d-3", "and another")
	e.read(func(tx storage.Tx) error {
		_, _, err := runtime.AcceptInTx(tx, ghScope, domain.Event{ID: "first-late", Type: gh.TypeCommentHuman, Source: "github/github.com/octo/first", DeliveryID: "first-late", OccurredAt: now, ReceivedAt: now})
		return err
	})
	if res := e.converge(); res.Reacted != 0 {
		t.Errorf("acknowledged before it was routed: %+v", res)
	}
	e.read(func(tx storage.Tx) error { return tx.MarkRouted("first-late", "", "test") })
	e.route()
	if e.converge(); fk.Reactions(unrouted)["+1"] != 1 {
		t.Error("a comment that waited for the router was never acknowledged")
	}

	// One set aside until its route answers holds up no other, and is
	// acknowledged once it is routed.
	w, _ := e.workFor("issue/" + strconv.Itoa(n))
	aside := comment("d-5", "this one waits")
	var id domain.ID
	for _, a := range e.events() {
		if !a.Routed && a.Event.Type == gh.TypeCommentHuman {
			id = a.Event.ID
		}
	}
	e.read(func(tx storage.Tx) error { return tx.SetAside(id, w.ID) })
	after := comment("d-6", "this one doesn't")
	for _, a := range e.events() {
		if !a.Routed && a.Event.ID != id {
			if err := e.router.Route(ctx, a.Event.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if e.converge(); fk.Reactions(after)["+1"] != 1 || len(fk.Reactions(aside)) != 0 {
		t.Errorf("past a comment set aside: reactions %v, and %v on it", fk.Reactions(after), fk.Reactions(aside))
	}
	e.read(func(tx storage.Tx) error { return tx.MarkRouted(id, w.ID, "queue") })
	if e.converge(); fk.Reactions(aside)["+1"] != 1 {
		t.Error("a comment set aside was never acknowledged once routed")
	}

	// The daemon stops with one comment routed and unanswered, and another
	// is made while it is down.
	before := comment("d-4", "one more")
	e.route()
	during := fk.AddComment(n, ghAlice, "are you there?")
	e.reopen()
	e.clock.Add(time.Hour)
	e.reconcile()
	e.route()
	e.projector = projector(e.settings)
	if e.converge(); fk.Reactions(before)["+1"] != 1 || fk.Reactions(during)["+1"] != 1 {
		t.Errorf("after a restart: reactions %v and %v", fk.Reactions(before), fk.Reactions(during))
	}
	cheap("the passes after")
}

// githubProcess is the GitHub extension as its process has it: the store is
// the host's, reached through the protocol, and sent counts the Events that
// come through it.
type githubProcess struct {
	e    *ghEnv
	x    *gh.Extension
	sent sentEvents
}

// githubProcess starts one with nothing configured.
func (e *ghEnv) githubProcess() *githubProcess {
	e.t.Helper()
	p := &githubProcess{e: e, x: gh.New(), sent: sentEvents{}}
	svc, err := extproc.NewService(githubext.Manifest(), extproc.Deps{Store: e.store, Now: e.clock.Now, Scopes: func() []domain.ID { return []domain.ID{ghScope} }})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := p.x.Start(context.Background(), inproc.Host{Store: storage.Retry(sdk.NewStore(pipeHandler(e.t, p.sent.count(svc.Handle))), storage.DefaultRetry), Now: e.clock.Now,
		Secrets: func(_ context.Context, _ domain.ID, _ string, names []string) (map[string]string, error) {
			return map[string]string{names[0]: map[string]string{"token": "tok", "hook": ghSecret}[names[0]]}, nil
		},
		Act: func(ctx context.Context, r extension.ActRequest) (extension.ActResult, error) { return e.act(ctx, r) }}); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// configure makes the config's entries those of repos.
func (p *githubProcess) configure(repos ...string) {
	var entries []protocol.ConfigEntry
	for _, repo := range repos {
		entries = append(entries, protocol.ConfigEntry{ScopeID: ghScope, Type: gh.Type, Name: strings.ReplaceAll(repo, "/", "-"), Secrets: []string{"hook"},
			Config:     json.RawMessage(strings.ReplaceAll(ghExtensionConfig(), ghRepo, repo)),
			Connection: &protocol.ConnectionEntry{ID: "github", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + p.e.fake.URL + `"}`), Secrets: []string{"token"}}})
	}
	p.x.Configure(context.Background(), protocol.ConfigureParams{Generation: "1", Entries: entries})
}

// pass runs the projection task once.
func (p *githubProcess) pass() {
	p.e.t.Helper()
	p.run("projection")
}

// run runs one of its tasks once.
func (p *githubProcess) run(name string) {
	p.e.t.Helper()
	for _, task := range p.x.Tasks() {
		if task.Name == name {
			if _, err := task.Plan(context.Background()); err != nil {
				p.e.t.Fatal(err)
			}
		}
	}
}

// othersComments records n routed comments people made in repo, another
// repository of the daemon's.
func (e *ghEnv) othersComments(repo, name string, n int) {
	e.t.Helper()
	longLog(e.t, e.store, e.path, storage.Guard{Now: e.clock.Now()}, ghScope, n, domain.Event{ID: domain.ID(name), Type: gh.TypeCommentHuman, Source: "github/github.com/" + repo, DeliveryID: name})
}

// answers has e's host take "/answer approve" and counts those it took.
func (e *ghEnv) answers() *int {
	acts := new(int)
	e.act = func(_ context.Context, r extension.ActRequest) (extension.ActResult, error) {
		if r.Action != "answer" || r.Input != "approve" {
			return extension.ActResult{}, &extension.OperationError{Code: extension.CodeNoAction, Message: "nothing here"}
		}
		*acts++
		return extension.ActResult{Added: true}, nil
	}
	return acts
}

// A repository added to a daemon that has thousands of another's comments is
// sent none of them, and misses none of its own, whenever they come (#1764).
func TestAddingAGitHubRepositoryReadsNoCommentsOfTheOthers(t *testing.T) {
	const history, page = 5000, 200
	e := newGitHubEnv(t)
	fk := e.fake
	e.othersComments("octo/first", "old", history)
	acts := e.answers()
	n := fk.OpenIssue("Deploy", "", ghAlice)
	comments := 0
	comment := func(body string) int64 {
		t.Helper()
		comments++
		c := fk.AddComment(n, ghAlice, body)
		if code := e.deliver("issue_comment", "c-"+strconv.Itoa(comments), fk.CommentHook("created", c)); code != http.StatusAccepted {
			t.Fatalf("comment %q: %d", body, code)
		}
		return c
	}
	heard := func(when string, want int, ids ...int64) {
		t.Helper()
		for _, id := range ids {
			if got := fk.Reactions(id)["+1"]; got != want {
				t.Errorf("%s: %d reactions on comment %d, want %d", when, got, id, want)
			}
		}
	}

	p := e.githubProcess()
	p.configure("octo/first")
	p.pass()
	clear(p.sent)
	p.configure("octo/first", ghRepo)
	e.reconcile()
	e.route()
	plain, answer := comment("please"), comment("/answer approve")
	e.route()
	p.pass()
	heard("between the repository being added and its first pass", 1, plain, answer)
	if *acts != 1 {
		t.Errorf("the first pass took %d answers, want 1", *acts)
	}
	if p.sent.total() > page {
		t.Errorf("adding a repository sent the extension %d events, want at most %d: %v", p.sent.total(), page, p.sent)
	}

	// One the router hasn't reached holds the cursor, across a restart too.
	unrouted := comment("not routed yet")
	e.othersComments("octo/first", "later", 1)
	p.pass()
	heard("before it was routed", 0, unrouted)
	during := fk.AddComment(n, ghAlice, "are you there?") // while the daemon is stopped
	e.reopen()
	p = e.githubProcess()
	p.configure("octo/first", ghRepo)
	p.pass()
	heard("before it was routed, after a restart", 0, unrouted)
	e.clock.Add(time.Hour)
	e.reconcile()
	e.route()
	p.pass()
	heard("once the daemon was back", 1, unrouted, during)

	// Taken out with a comment waiting and another on its way in, and put back
	// after thousands of a third's, whose own entry isn't here to be sent them
	// (#1775). When the daemon was stopped,
	// nothing saw the repository go.
	for _, stopped := range []bool{false, true} {
		name := "daemon stopped " + strconv.FormatBool(stopped)
		waiting := comment("one more, " + name)
		e.route()
		if stopped {
			e.reopen()
			p = e.githubProcess()
		}
		p.configure("octo/first")
		late := comment("as it goes, " + name)
		e.route()
		p.pass()
		e.othersComments("octo/third", "meanwhile-"+strconv.FormatBool(stopped), history)
		p.pass()
		heard("while the repository was out, "+name, 0, waiting, late)
		clear(p.sent)
		p.configure("octo/first", ghRepo)
		after := comment("and now? " + name)
		e.route()
		p.pass()
		heard("once the repository was back, "+name, 1, waiting, late, after)
		if p.sent.total() > page {
			t.Errorf("%s: putting a repository back sent the extension %d events, want at most %d: %v", name, p.sent.total(), page, p.sent)
		}
	}
}

// An entry from before new ones began at the end of the log goes on from
// where it was: from its cursor, or from the beginning when it had yet to
// finish a pass (#1764).
func TestAnUpgradedGitHubEntryKeepsItsPlace(t *testing.T) {
	for name, passed := range map[string]bool{"with a cursor": true, "before its first pass": false} {
		t.Run(name, func(t *testing.T) {
			e := newGitHubEnv(t)
			e.answers()
			n := e.fake.OpenIssue("Deploy", "", ghAlice)
			e.reconcile()
			e.route()
			// What an earlier version left when it registered the entry.
			e.read(func(tx storage.Tx) error {
				return tx.Put("github.approvals", url.PathEscape(ghNS), []byte(`"2026-12-25T00:00:00Z"`))
			})
			if passed {
				e.converge()
			}
			c := e.fake.AddComment(n, ghAlice, "please")
			e.deliver("issue_comment", "c-1", e.fake.CommentHook("created", c))
			e.route()
			e.othersComments("octo/first", "others", 10)
			e.reopen()
			p := e.githubProcess()
			p.configure(ghRepo)
			p.pass()
			if e.fake.Reactions(c)["+1"] != 1 {
				t.Error("a comment from before the upgrade was never acknowledged")
			}
		})
	}
}
