package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	bb "github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/extensions/bitbucket/bitbuckettest"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensions/jira"
	"github.com/open-conduit/open-conduit/extensions/jira/jiratest"
	"github.com/open-conduit/open-conduit/extensions/linear"
	"github.com/open-conduit/open-conduit/extensions/linear/lineartest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// trackerFake is one tracker service fake behind a common test surface, so
// the same runtime cases run for Linear and Jira (06-01): the core projects
// the same state for every tracker without a label or transition branch.
type trackerFake struct {
	typ, ns, scope, key1, key2, key3, other string
	entry                                   string
	service                                 func(now func() time.Time) tracker.Service
	settings                                tracker.Settings
	addIssue                                func(key, title, status string, labels ...string)
	comment                                 func(key, user, body string) string
	relocate                                func(key, to string)
	edit                                    func(id, body string)
	move                                    func(key, status string)
	snapshot                                func(key string) (labels []string, status string, bodies []string)
	loseComment                             func()
	// answerWrite sets how the next comment or issue creation is answered;
	// titled counts the issues with a title.
	answerWrite        func(conformance.WriteAnswer)
	titled             func(title string) int
	open, review, done string
	close              func()
	// own is the word for the team's own people, and outside the others.
	own     string
	outside []string
	// refFor is how a PR refers to an issue (tracker.Kind.RefFor).
	refFor func(key string) string
	// issueBy and commentBy make one by an author of kind: one of outside,
	// own, "" for one the service says nothing about. appToken makes the
	// connection's account an application's.
	issueBy   func(key, title, kind string, labels ...string)
	commentBy func(key, user, body, kind string) string
	appToken  func()
	// label adds a label to an issue, and reads is how often one was read on
	// its own (Jira's only).
	label func(key, label string)
	reads func(key string) int
}

// admitting is a tracker whose entry admits the kinds authors.
func admitting(make func(*testing.T, *ghClock) *trackerFake, authors ...string) func(*testing.T, *ghClock) *trackerFake {
	return func(t *testing.T, clock *ghClock) *trackerFake {
		f := make(t, clock)
		list, _ := json.Marshal(authors)
		f.entry = `{"admit":{"authors":` + string(list) + `},` + strings.TrimPrefix(f.entry, "{")
		return f
	}
}

func linearFake(t *testing.T, clock *ghClock) *trackerFake {
	return linearFakeWith(t, clock, `["ENG"]`)
}

// linearFakeWith is linearFake with the entry's own teams, of the
// workspace's ENG and OPS.
func linearFakeWith(t *testing.T, clock *ghClock, teams string) *trackerFake {
	f := lineartest.New("k", "ENG", "OPS")
	f.Now = clock.Now
	entry := `{"namespace":"linear/eng","scope":"eng","teams":` + teams + `,"transitions":{"claimed":"In Progress","review":"In Review","done":"Done"},"webhook_secret":"hook"}`
	s, err := linear.ParseExtension([]byte(entry), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := linear.ParseConnection([]byte(`{"api_url":"` + f.URL() + `"}`))
	by := func(kind, name string) lineartest.Author {
		return map[string]lineartest.Author{"guest": {Guest: true}, "external": {External: name}, "app": {Bot: name}, "": {Unsaid: true}}[kind]
	}
	return &trackerFake{own: "member", refFor: linear.Kind().RefFor, outside: []string{"guest", "external", "app"},
		issueBy: func(key, title, kind string, labels ...string) {
			team, number, _ := strings.Cut(key, "-")
			n, _ := strconv.Atoi(number)
			f.AddIssue(team, n, title, "Todo", labels...).By = by(kind, "Ada")
		},
		commentBy: func(key, user, body, kind string) string {
			c := f.AddComment(key, user, body)
			c.By = by(kind, user)
			return c.ID
		},
		appToken: func() { f.MeApp = true },
		typ:      linear.Type, ns: "linear/eng", scope: "eng", key1: "ENG-1", key2: "ENG-2", key3: "ENG-3", other: "ENG-4", entry: entry, settings: s.Settings,
		open: "Todo", review: "In Review", done: "Done",
		service: func(now func() time.Time) tracker.Service {
			c, err := linear.NewClient(conn, s, func(context.Context, string) (string, error) { return "k", nil }, linear.ClientOptions{Now: now})
			if err != nil {
				t.Fatal(err)
			}
			return c
		},
		addIssue: func(key, title, status string, labels ...string) {
			team, number, _ := strings.Cut(key, "-")
			n, _ := strconv.Atoi(number)
			f.AddIssue(team, n, title, status, labels...)
		},
		comment: func(key, user, body string) string { return f.AddComment(key, user, body).ID },
		relocate: func(key, to string) {
			team, number, _ := strings.Cut(to, "-")
			n, _ := strconv.Atoi(number)
			f.MoveTeam(key, team, n)
		},
		edit: f.EditComment,
		move: func(key, status string) { f.Move(key, status) },
		snapshot: func(key string) ([]string, string, []string) {
			labels, state, comments := f.Snapshot(key)
			var bodies []string
			for _, c := range comments {
				bodies = append(bodies, c.Body)
			}
			return labels, state, bodies
		},
		loseComment: func() { f.LoseCommentResponse = 1 },
		answerWrite: func(a conformance.WriteAnswer) {
			f.RefuseWrite, f.WriteReason, f.LoseWrite = a.Status, refusalReason, a.Lost
		},
		titled: func(title string) (n int) {
			for _, i := range f.Issues {
				if i.Title == title {
					n++
				}
			}
			return n
		},
		close: f.Close}
}

func jiraFake(t *testing.T, clock *ghClock) *trackerFake {
	return jiraFakeWith(t, clock, `{"claimed":"In Progress","review":"In Review","done":"Done"}`, false, `["PROJ"]`)
}

// jiraFakeWith is jiraFake with its own transitions and, with noCategories,
// a site that reports no status categories (closed means resolved), and the
// entry's projects.
func jiraFakeWith(t *testing.T, clock *ghClock, transitions string, noCategories bool, projects string) *trackerFake {
	return jiraFakeOf(t, clock, noCategories, `{"namespace":"jira/acme/proj","scope":"proj","projects":`+projects+`,"transitions":`+transitions+`,"webhook_secret":"hook"}`)
}

// jiraFakeOf is jiraFake with an entry of its own.
func jiraFakeOf(t *testing.T, clock *ghClock, noCategories bool, entry string) *trackerFake {
	f, site := jiraSite(t, clock, entry)
	site.NoCategories = noCategories
	return f
}

// jiraSite is jiraFakeOf with the site itself.
func jiraSite(t *testing.T, clock *ghClock, entry string) (*trackerFake, *jiratest.Fake) {
	f := jiratest.New("me@example.com", "tok")
	f.Now = clock.Now
	s, err := jira.ParseExtension([]byte(entry), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := jira.ParseConnection([]byte(`{"base_url":"` + f.Server.URL + `","email":"me@example.com"}`))
	return &trackerFake{own: "atlassian", refFor: jira.Kind().RefFor, outside: []string{"customer", "app"},
		issueBy: func(key, title, kind string, labels ...string) {
			f.AddIssue(key, title, "To Do", labels...).ReporterType = kind
		},
		commentBy: func(key, user, body, kind string) string {
			c := f.AddComment(key, user, body)
			if c.AuthorType = kind; kind == "" {
				c.AuthorType = "-"
			}
			return c.ID
		},
		appToken: func() { f.MeType = "app" },
		label:    f.Label,
		reads:    f.Reads,
		typ:      jira.Type, ns: "jira/acme/proj", scope: "proj", key1: "PROJ-1", key2: "PROJ-2", key3: "PROJ-3", other: "PROJ-4", entry: entry, settings: s.Settings,
		open: "To Do", review: "In Review", done: "Done",
		service: func(now func() time.Time) tracker.Service {
			c, err := jira.NewClient(conn, s, func(context.Context, string) (string, error) { return "tok", nil }, jira.ClientOptions{Now: now})
			if err != nil {
				t.Fatal(err)
			}
			return c
		},
		addIssue: func(key, title, status string, labels ...string) { f.AddIssue(key, title, status, labels...) },
		comment:  func(key, user, body string) string { return f.AddComment(key, user, body).ID },
		relocate: f.MoveProject,
		edit:     f.EditComment,
		move:     func(key, status string) { f.Move(key, status) },
		snapshot: func(key string) ([]string, string, []string) {
			labels, state, comments := f.Snapshot(key)
			var bodies []string
			for _, c := range comments {
				bodies = append(bodies, c.Body)
			}
			return labels, state, bodies
		},
		loseComment: func() { f.LoseCommentResponse = 1 },
		answerWrite: func(a conformance.WriteAnswer) {
			f.RefuseWrite, f.WriteReason, f.LoseWrite = a.Status, refusalReason, a.Lost
		},
		titled: func(title string) (n int) {
			for _, i := range f.Issues {
				if i.Summary == title {
					n++
				}
			}
			return n
		},
		close: f.Close}, f
}

type trEnv struct {
	t         *testing.T
	f         *trackerFake
	clock     *ghClock
	path      string
	store     *sqlite.Store
	ingress   *runtime.Ingress
	router    *runtime.Router
	service   tracker.Service
	adapter   *tracker.Ingress
	projector *tracker.Projector
	source    string
	bb        *bitbuckettest.Fake
	bbSource  bb.Source
	bbIngress *bb.Ingress
	// afterPost runs once a comment is posted and before that is recorded.
	afterPost func(intent string)
	// gh is the scope's GitHub entry, when GitHub is its code host.
	gh *trGitHub
	// deliveries counts the webhooks delivered (push).
	deliveries int
}

func newTrackerEnv(t *testing.T, make func(*testing.T, *ghClock) *trackerFake, withBitbucket bool) *trEnv {
	t.Helper()
	return newTrackerEnvOn(t, make, withBitbucket, nil)
}

// newTrackerEnvOn is newTrackerEnv with, when github is set, the GitHub code
// host whose entry and route it returns for the fake's scope.
func newTrackerEnvOn(t *testing.T, make func(*testing.T, *ghClock) *trackerFake, withBitbucket bool, github func(*testing.T, *trackerFake) (entry json.RawMessage, route domain.Route)) *trEnv {
	t.Helper()
	clock := &ghClock{t: time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)}
	var g *trGitHub
	if github != nil {
		g = &trGitHub{fake: githubtest.New(ghRepo, "tok")}
		t.Cleanup(g.fake.Close)
		clock.t = g.fake.Now()
	}
	f := make(t, clock)
	t.Cleanup(f.close)
	e := &trEnv{t: t, f: f, clock: clock, gh: g, path: filepath.Join(t.TempDir(), "conduit.db"), source: f.typ + "/" + f.scope + "/entry"}
	extensions := []map[string]any{{"name": "entry", "type": f.typ, "connection": f.typ, "config": json.RawMessage(f.entry), "secret_names": []string{"hook"}}}
	routes := []domain.Route{{Name: "issues", Handler: f.typ, Binding: "agent", ActivePolicy: "queue"}}
	if withBitbucket {
		e.bb = bitbuckettest.New("acme/app", "me@example.com", "tok")
		e.bb.Now = clock.Now
		t.Cleanup(e.bb.Close)
		cfg := `{"namespace":"bitbucket/acme/app","scope":"` + f.scope + `","repo":"acme/app","tracker":{"namespace":"` + f.ns + `","keys":["` + strings.Split(f.key1, "-")[0] + `"]},"issue_ref":"{key}"}`
		extensions = append(extensions, map[string]any{"name": "app", "type": "bitbucket", "connection": "bitbucket", "config": json.RawMessage(cfg), "secret_names": []string{}})
		routes = append(routes, domain.Route{Name: "prs", Handler: "bitbucket", Binding: "agent", ActivePolicy: "queue"})
		s, err := bb.ParseExtension([]byte(cfg), nil)
		if err != nil {
			t.Fatal(err)
		}
		conn, _ := bb.ParseConnection([]byte(`{"api_url":"` + e.bb.URL() + `","username":"me@example.com"}`))
		e.bbSource = bb.Source{Settings: s, Client: bb.NewClient(conn, func(context.Context, string) (string, error) { return "tok", nil }, bb.ClientOptions{Now: clock.Now})}
	}
	if g != nil {
		entry, route := github(t, f)
		g.entry = entry
		extensions = append(extensions, map[string]any{"name": "code", "type": gh.Type, "connection": gh.Type, "config": entry, "secret_names": []string{}})
		routes = append(routes, route)
	}
	e.open()
	meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": extensions})
	if err := e.store.Transact(context.Background(), storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: domain.ID(f.scope), Name: f.scope, Bindings: []domain.Binding{{Name: "agent", Executor: "fixture"}},
			Routes: routes, Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	e.register()
	return e
}

func (e *trEnv) open() {
	t := e.t
	store, err := sqlite.Open(context.Background(), e.path)
	if err != nil {
		t.Fatal(err)
	}
	e.store = store
	t.Cleanup(func() { _ = store.Close() })
	if e.ingress, err = runtime.NewIngress(store, e.clock.Now, runtime.IngressOptions{}); err != nil {
		t.Fatal(err)
	}
	handlers := map[string]extension.RouteHandler{e.f.typ: tracker.Route{Type: e.f.typ, Authors: tracker.AuthorKinds{Own: e.f.own, Outside: e.f.outside}, RefFor: e.f.refFor}, "bitbucket": bb.Route{}, gh.Type: gh.Route{}}
	if e.router, err = runtime.NewRouter(store, e.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: handlers, Bindings: map[string]runtime.RouteBinding{"fixture": {}}}); err != nil {
		t.Fatal(err)
	}
	e.service = e.f.service(e.clock.Now)
	e.adapter = tracker.NewIngress(e.f.settings, e.service, e.clock.Now, tracker.IngressOptions{BatchUnits: 3, Store: store})
	if e.projector, err = tracker.NewProjector(tracker.ProjectorOptions{Store: store, Service: e.service, Settings: e.f.settings, Now: e.clock.Now,
		Retry: hostRetry(store, e.clock.Now), Hold: hostHold(store, e.clock.Now), AfterPost: e.afterPost}); err != nil {
		t.Fatal(err)
	}
	if e.bb != nil {
		e.bbSource.Outbox = bb.NewOutbox(store, e.bbSource.Settings, e.clock.Now)
		e.bbIngress = bb.NewIngress(e.bbSource.Settings, e.bbSource.Client, e.clock.Now, bb.IngressOptions{
			Generations: bb.StoreGenerations(store, domain.ID(e.f.scope), e.f.ns, e.clock.Now)})
	}
	if e.gh != nil {
		e.gh.open(e)
	}
}

func (e *trEnv) register() {
	if err := e.ingress.Register(context.Background(), e.source, extension.Source{Namespace: e.f.ns, ScopeID: domain.ID(e.f.scope)}, e.adapter, 15*time.Minute); err != nil {
		e.t.Fatal(err)
	}
	if e.bb != nil {
		if err := e.ingress.Register(context.Background(), "bitbucket/"+e.f.scope+"/app", extension.Source{Namespace: "bitbucket/acme/app", ScopeID: domain.ID(e.f.scope)}, e.bbIngress, 15*time.Minute); err != nil {
			e.t.Fatal(err)
		}
	}
	if e.gh != nil {
		if err := e.ingress.Register(context.Background(), e.gh.source, extension.Source{Namespace: e.gh.settings.Namespace, ScopeID: domain.ID(e.f.scope)}, e.gh.ingress, 15*time.Minute); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *trEnv) reopen() {
	_ = e.store.Close()
	e.open()
	e.register()
}

func (e *trEnv) reconcile(source string) int {
	e.t.Helper()
	accepted := 0
	for i := 0; i < 200; i++ {
		res, err := e.ingress.Reconcile(context.Background(), source)
		if err != nil {
			e.t.Fatalf("reconcile %s: %v (%s)", source, err, res.ErrorCode)
		}
		accepted += len(res.Accepted)
		if res.Complete {
			return accepted
		}
	}
	e.t.Fatal("reconcile did not complete")
	return 0
}

func (e *trEnv) route() {
	e.t.Helper()
	for {
		page, err := e.ingress.Pending(context.Background(), 0, 200)
		if err != nil {
			e.t.Fatal(err)
		}
		if len(page.Items) == 0 {
			return
		}
		for _, p := range page.Items {
			if p.Diagnostic != "" {
				e.t.Fatalf("pending diagnostic %s for %s", p.Diagnostic, p.Event.Event.ID)
			}
			if err := e.router.Route(context.Background(), p.Event.Event.ID); err != nil {
				e.t.Fatalf("route %s: %v", p.Event.Event.Type, err)
			}
		}
	}
}

func (e *trEnv) read(fn func(storage.Tx) error) {
	e.t.Helper()
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, fn); err != nil {
		e.t.Fatal(err)
	}
}

func (e *trEnv) workFor(external string) (domain.Work, bool) {
	var w domain.Work
	found := false
	e.read(func(tx storage.Tx) error {
		var err error
		w, err = tx.WorkByCorrelation(domain.CorrelationKey{Source: e.f.ns, ExternalID: external})
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		found = err == nil
		return err
	})
	return w, found
}

func (e *trEnv) queued(work domain.ID) []string {
	inputs, err := e.router.PendingInputs(context.Background(), work)
	if err != nil {
		e.t.Fatal(err)
	}
	var types []string
	e.read(func(tx storage.Tx) error {
		for _, in := range inputs {
			a, err := tx.Event(in.EventID)
			if err != nil {
				return err
			}
			types = append(types, a.Event.Type)
		}
		return nil
	})
	return types
}

func (e *trEnv) startAttempt(work domain.ID) domain.ID {
	e.t.Helper()
	var id domain.ID
	e.read(func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(work)
		if err != nil {
			return err
		}
		inputs, err := runtime.PendingInputsInTx(tx, work)
		if err != nil || len(inputs) == 0 {
			return errors.New("no input to start from")
		}
		id = domain.ID(string(work) + "/attempt/" + strconv.Itoa(len(xs)+1))
		if err := tx.PutExecution(domain.Execution{ID: id, WorkID: work, ExecutorBinding: "agent", Attempt: uint32(len(xs) + 1), State: domain.ExecutionPending, TriggerID: inputs[0].EventID}, 0); err != nil {
			return err
		}
		if _, err = tx.Claim(id, "test", time.Hour); err != nil {
			return err
		}
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		w.State = domain.WorkRunning
		return tx.PutWork(w, w.Revision)
	})
	return id
}

func (e *trEnv) finishAttempt(id domain.ID, state domain.WorkState, decl *domain.TurnDeclaration) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		x, err := tx.Execution(id)
		if err != nil {
			return err
		}
		x.State = domain.ExecutionCompleted
		x.Outcome = &domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "done"}
		if decl != nil {
			data, _ := json.Marshal(decl)
			x.Outcome.Data = domain.Payload{Schema: domain.TurnSchema, Data: data}
		}
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		if _, err := runtime.ConsumeInputsInTx(tx, x.WorkID, id); err != nil {
			return err
		}
		w, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		w.State = state
		return tx.PutWork(w, w.Revision)
	})
}

func (e *trEnv) converge() tracker.ProjectionResult {
	e.t.Helper()
	res, err := e.projector.Converge(context.Background(), 50)
	if err != nil {
		e.t.Fatalf("projection: %v %v", err, res.Codes)
	}
	return res
}

func trackerKinds() map[string]func(*testing.T, *ghClock) *trackerFake {
	return map[string]func(*testing.T, *ghClock) *trackerFake{"linear": linearFake, "jira": jiraFake}
}

// TestTrackerReconcileClaimProjectAndRecover runs the same runtime case for
// Linear and Jira: reconcile-only claim with the opt-in/skip rules, input
// selection, label + workflow-status convergence from durable Work state
// (no projection feedback into input), a marked comment published exactly
// once across a lost answer and a restart, and close/reopen generations.
func TestTrackerReconcileClaimProjectAndRecover(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, make, false)
			f := e.f
			f.addIssue(f.key1, "Header wobbles", f.open, "bug")
			f.addIssue(f.key2, "Later", f.open, "backlog")
			f.addIssue(f.key3, "Owned by v1", f.open, "agent-in-progress")
			f.comment(f.key1, "Ada", "please make it blue")
			if e.reconcile(e.source) == 0 {
				t.Fatal("reconcile accepted nothing")
			}
			e.route()
			w, ok := e.workFor("issue/" + f.key1)
			if !ok || w.Kind != f.typ+".issue" || w.State != domain.WorkReady {
				t.Fatalf("claimable issue produced no Work: %+v", w)
			}
			for _, other := range []string{f.key2, f.key3} {
				if _, ok := e.workFor("issue/" + other); ok {
					t.Fatalf("%s (skip label / another owner's claim) was claimed", other)
				}
			}
			if got := e.queued(w.ID); len(got) != 2 || got[0] != f.typ+".issue.open" || got[1] != f.typ+".comment.human" {
				t.Fatalf("queued inputs %v", got)
			}
			if again := e.reconcile(e.source); again != 0 {
				t.Fatalf("unchanged reconcile accepted %d", again)
			}
			// Running: claimed label and the claimed workflow status.
			x := e.startAttempt(w.ID)
			e.converge()
			labels, status, _ := f.snapshot(f.key1)
			if strings.Join(labels, ",") != "agent-in-progress,bug" || status != "In Progress" {
				t.Fatalf("while running: %v %s", labels, status)
			}
			// The attempt declares review with one comment; the answer is lost.
			f.loseComment()
			e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "review", Comment: "Ready: see the PR"})
			res, _ := e.projector.Converge(context.Background(), 50)
			labels, status, bodies := f.snapshot(f.key1)
			if strings.Join(labels, ",") != "agent-in-progress,bug,ready-for-review" || status != f.review {
				t.Fatalf("after review: %v %s (%v)", labels, status, res.Codes)
			}
			if len(bodies) != 2 {
				t.Fatalf("the lost answer still created the comment once: %v", bodies)
			}
			// A restart, then the mark search finds the comment: never posted twice.
			e.reopen()
			e.clock.Add(time.Minute)
			if res := e.converge(); res.Recovered != 1 || res.Posted != 0 {
				t.Fatalf("recovery %+v", res)
			}
			e.converge()
			if _, _, bodies := f.snapshot(f.key1); len(bodies) != 2 {
				t.Fatalf("comment posted twice: %v", bodies)
			}
			// Projection writes (labels, status, marked comment) never become input.
			e.reconcile(e.source)
			e.route()
			if got := e.queued(w.ID); len(got) != 0 {
				t.Fatalf("projection fed back as input: %v", got)
			}
			// A human reply is input; then the issue closes.
			f.comment(f.key1, "Ada", "merged, thanks")
			f.move(f.key1, f.done)
			e.reconcile(e.source)
			e.route()
			if got := e.queued(w.ID); len(got) != 2 || !hasAllTypes(got, f.typ+".comment.human", f.typ+".issue.closed") {
				t.Fatalf("reply and close: %v", got)
			}
			x2 := e.startAttempt(w.ID)
			e.finishAttempt(x2, domain.WorkCompleted, &domain.TurnDeclaration{Status: "finished"})
			e.converge()
			if labels, _, _ := f.snapshot(f.key1); strings.Join(labels, ",") != "bug" {
				t.Fatalf("closed completed issue: %v", labels)
			}
			// Reopened: a successor generation claims it although it is labelled claimed.
			e.clock.Add(time.Hour)
			f.move(f.key1, f.open)
			e.reconcile(e.source)
			e.route()
			gen := "issue/" + f.key1 + "/generation/reopen-" + strconv.FormatInt(e.clock.Now().Unix(), 10)
			succ, ok := e.workFor(gen)
			if !ok || succ.ID == w.ID {
				t.Fatalf("reopened issue made no successor Work (%s)", gen)
			}
			if old, _ := e.workFor("issue/" + f.key1); old.ID != w.ID || old.State != domain.WorkCompleted {
				t.Fatal("the terminal owner keeps its key")
			}
		})
	}
}

// TestTrackerWorkFollowsAMovedIssue covers an issue moved to another team or
// project while a Work owns it, to one of the entry's own and to one outside
// it: what people write there still reaches the Work, nothing is handed over
// twice, no second Work is made, and the Work's status is still projected.
func TestTrackerWorkFollowsAMovedIssue(t *testing.T) {
	const transitions = `{"claimed":"In Progress","review":"In Review","done":"Done"}`
	for name, make := range map[string]func(*testing.T, *ghClock) *trackerFake{
		"linear within the entry": func(t *testing.T, c *ghClock) *trackerFake { return linearFakeWith(t, c, `["ENG","OPS"]`) },
		"linear out of the entry": linearFake,
		"jira within the entry": func(t *testing.T, c *ghClock) *trackerFake {
			return jiraFakeWith(t, c, transitions, false, `["PROJ","OPS"]`)
		},
		"jira out of the entry": jiraFake,
	} {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, make, false)
			f := e.f
			f.addIssue(f.key1, "Header wobbles", f.open)
			// Others, so the scan takes several pages.
			f.addIssue(f.key2, "Another", f.open)
			f.addIssue(f.key3, "A third", f.open)
			f.comment(f.key1, "Ada", "before the move")
			e.reconcile(e.source)
			e.route()
			w, ok := e.workFor("issue/" + f.key1)
			if !ok {
				t.Fatal("no Work")
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, nil)
			e.converge()
			if _, status, _ := f.snapshot(f.key1); status != "In Progress" {
				t.Fatalf("before the move: %s", status)
			}
			if got := e.queued(w.ID); len(got) != 0 {
				t.Fatalf("input left: %v", got)
			}

			e.clock.Add(time.Minute)
			const moved = "OPS-70"
			f.relocate(f.key1, moved)
			f.comment(moved, "Ada", "stop, wrong approach")
			e.reopen() // nothing about the move is held in memory
			e.reconcile(e.source)
			e.route()
			if got := e.queued(w.ID); len(got) != 1 || got[0] != f.typ+".comment.human" {
				t.Fatalf("after the move: %v", got)
			}
			if _, ok := e.workFor("issue/" + moved); ok {
				t.Fatal("the moved issue got Work of its own")
			}
			if again := e.reconcile(e.source); again != 0 {
				t.Fatalf("unchanged reconcile accepted %d", again)
			}

			// A delivery about it is the same comment reconcile would find.
			id := f.comment(moved, "Ada", "and another thing")
			hook, _ := json.Marshal(tracker.Hook{ID: "d1", Event: "comment", Comments: []tracker.CommentRef{{Issue: moved, ID: id}}})
			res, err := e.adapter.Push(context.Background(), extension.Source{Namespace: f.ns, ScopeID: domain.ID(f.scope)},
				extension.Delivery{ID: "d1", ReceivedAt: e.clock.Now(), ContentType: tracker.DeliveryContentType(f.typ), Body: hook})
			if err != nil || len(res.Observations) != 1 || res.Observations[0].Event.CorrelationKey.ExternalID != "issue/"+f.key1 {
				t.Fatalf("push: %+v %v", res.Observations, err)
			}

			// The Work's status and comments still reach the issue.
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "review", Comment: "Stopped"})
			if res := e.converge(); len(res.Codes) != 0 || res.Posted != 1 {
				t.Fatalf("projection %+v", res)
			}
			labels, status, bodies := f.snapshot(moved)
			if !slices.Contains(labels, "ready-for-review") || status != f.review || len(bodies) != 4 {
				t.Fatalf("projected %v %s %v", labels, status, bodies)
			}

			// And its close reaches the Work.
			e.reconcile(e.source)
			e.route()
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, nil)
			f.move(moved, f.done)
			e.reconcile(e.source)
			e.route()
			if got := e.queued(w.ID); len(got) != 1 || got[0] != f.typ+".issue.closed" {
				t.Fatalf("closed after the move: %v", got)
			}
		})
	}
}

// TestTrackerDropsAMovedIssueOnceItsWorkEnds covers an issue that left the
// entry's teams or projects: reopened there it is not the entry's, whether
// its Work has ended or not, and once the Work has ended nothing about it is.
func TestTrackerDropsAMovedIssueOnceItsWorkEnds(t *testing.T) {
	const moved = "OPS-70"
	for name, make := range trackerKinds() {
		for _, ended := range []bool{false, true} {
			t.Run(name+"/ended="+strconv.FormatBool(ended), func(t *testing.T) {
				e := newTrackerEnv(t, make, false)
				f := e.f
				deliveries := 0
				push := func(comment string) int {
					t.Helper()
					deliveries++
					id := "d" + strconv.Itoa(deliveries)
					hook := tracker.Hook{ID: id, Event: "change", Issues: []string{moved}}
					if comment != "" {
						hook.Comments = []tracker.CommentRef{{Issue: moved, ID: comment}}
					}
					body, _ := json.Marshal(hook)
					res, err := e.adapter.Push(context.Background(), extension.Source{Namespace: f.ns, ScopeID: domain.ID(f.scope)},
						extension.Delivery{ID: id, ReceivedAt: e.clock.Now(), ContentType: tracker.DeliveryContentType(f.typ), Body: body})
					if err != nil {
						t.Fatal(err)
					}
					return len(res.Observations)
				}
				f.addIssue(f.key1, "Header wobbles", f.open)
				e.reconcile(e.source)
				e.route()
				w, ok := e.workFor("issue/" + f.key1)
				if !ok {
					t.Fatal("no Work")
				}
				e.clock.Add(time.Minute)
				f.relocate(f.key1, moved)
				e.reconcile(e.source)
				e.route()
				if got := push(f.comment(moved, "Ada", "still yours")); got != 2 {
					t.Fatalf("while its Work is live, a push made %d observations", got)
				}
				if ended {
					e.finishAttempt(e.startAttempt(w.ID), domain.WorkCompleted, nil)
					// No reconcile has run since the Work ended.
					if got := push(f.comment(moved, "Ada", "after the end")); got != 0 {
						t.Fatalf("after its Work ended, a push made %d observations", got)
					}
				}

				e.clock.Add(time.Minute)
				f.move(moved, f.done)
				e.clock.Add(time.Minute)
				f.move(moved, f.open)
				e.clock.Add(time.Minute)
				if got := push(f.comment(moved, "Ada", "reopened")); got != 0 {
					t.Fatalf("reopened outside the entry, a push made %d observations", got)
				}
				e.reconcile(e.source)
				e.route()
				e.read(func(tx storage.Tx) error {
					works, err := tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(f.scope)})
					if err == nil && len(works) != 1 {
						t.Errorf("an issue reopened outside the entry started Work: %d in all", len(works))
					}
					return err
				})
			})
		}
	}
}

// TestTrackerClaimsAMovedIssueByItsCurrentKey covers an issue moved before
// any Work owned it: its Work is known by the key people see.
func TestTrackerClaimsAMovedIssueByItsCurrentKey(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, make, false)
			f := e.f
			f.addIssue("OPS-5", "Triaged elsewhere", f.open)
			f.relocate("OPS-5", f.key1)
			e.reconcile(e.source)
			e.route()
			if _, ok := e.workFor("issue/" + f.key1); !ok {
				t.Fatal("not claimed by its current key")
			}
			if again := e.reconcile(e.source); again != 0 {
				t.Fatalf("unchanged reconcile accepted %d", again)
			}
		})
	}
}

// TestTrackerCompletedClosedIssueDropsTheClaim covers the label set a
// Work's end projects, for Linear and Jira: a completed Work's closed issue
// no longer reads as claimed, and is still never claimed again.
func TestTrackerCompletedClosedIssueDropsTheClaim(t *testing.T) {
	transitions := map[string]string{"claimed": "In Progress", "review": "In Review", "done": "Done", "finished": "Done"}
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, moving(make, transitions), false)
			f := e.f
			l := f.settings.Labels
			done, finished, failed := f.key1, f.key2, f.key3
			for _, key := range []string{done, finished, failed} {
				f.addIssue(key, "Issue "+key, f.open)
			}
			e.reconcile(e.source)
			e.route()
			works := map[string]domain.ID{}
			end := func(key string, state domain.WorkState, status string) {
				w, ok := e.workFor("issue/" + key)
				if !ok {
					t.Fatalf("%s not claimed", key)
				}
				works[key] = w.ID
				e.finishAttempt(e.startAttempt(w.ID), state, &domain.TurnDeclaration{Status: status})
			}
			end(done, domain.WorkReady, "done")
			end(finished, domain.WorkCompleted, "finished")
			end(failed, domain.WorkFailed, "")
			// A later change moves the projection's change cursor past the
			// finished Work in the pass that closes its issue (#707): the
			// completed Work is still read, from the watch list, until its
			// issue is seen where it was moved.
			e.clock.Add(2 * storage.ChangeLag)
			e.read(func(tx storage.Tx) error {
				w, err := tx.Work(works[done])
				if err != nil {
					return err
				}
				return tx.PutWork(w, w.Revision)
			})
			e.converge()
			labelled := func(key string, want ...string) {
				t.Helper()
				got, _, _ := f.snapshot(key)
				got = append([]string(nil), got...)
				sort.Strings(got)
				sort.Strings(want)
				if strings.Join(got, ",") != strings.Join(want, ",") {
					t.Fatalf("%s labels %v, want %v", key, got, want)
				}
			}
			labelled(done, l.Claimed, l.Status("done"))
			// That pass read the issue open: still claimed, so nobody else
			// picks it up.
			labelled(finished, l.Claimed)
			labelled(failed, l.Claimed, l.Status("help"))
			e.converge()
			labelled(finished)
			f.move(failed, f.done)
			e.reconcile(e.source)
			e.route()
			e.clock.Add(f.settings.VerifyInterval + time.Second)
			e.converge()
			labelled(finished)
			// Failed work still asks for help, closed or not.
			labelled(failed, l.Claimed, l.Status("help"))
			if _, status, _ := f.snapshot(finished); status != f.done {
				t.Fatalf("closed issue moved back to %s", status)
			}
			// Settled: the closed issues are not re-read; only the open,
			// still-owned issue is verified.
			e.clock.Add(f.settings.VerifyInterval + time.Second)
			if res := e.converge(); res.Labeled != 1 {
				t.Fatalf("settled projection re-read the closed issues: %+v", res)
			}
			// Without the claimed label the closed issue is still not claimed again.
			e.reconcile(e.source)
			e.route()
			for key, id := range works {
				if w, _ := e.workFor("issue/" + key); w.ID != id {
					t.Fatalf("%s claimed again: %s", key, w.ID)
				}
			}
			var n int
			e.read(func(tx storage.Tx) error { ws, err := tx.ListWorks(); n = len(ws); return err })
			if n != 3 {
				t.Fatalf("completed issue claimed again: %d Works", n)
			}
		})
	}
}

// TestTrackerJiraClosedIssueDropsTheClaim checks Jira's own close semantics
// against the claimed label: an issue is closed once its status is in the
// done category or, on a site that reports no categories, once it is
// resolved. The projector's own finished/done transition to Done closes it,
// and the next pass drops the label from completed Work without moving it
// again. Failed Work keeps the label; a reopened issue is claimed again.
func TestTrackerJiraClosedIssueDropsTheClaim(t *testing.T) {
	for name, noCategories := range map[string]bool{"categories": false, "resolution": true} {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, func(t *testing.T, clock *ghClock) *trackerFake {
				return jiraFakeWith(t, clock, `{"claimed":"In Progress","review":"In Review","done":"Done","finished":"Done"}`, noCategories, `["PROJ"]`)
			}, false)
			f := e.f
			l := f.settings.Labels
			finished, done, failed := f.key1, f.key2, f.key3
			for _, key := range []string{finished, done, failed} {
				f.addIssue(key, "Issue "+key, f.open)
			}
			e.reconcile(e.source)
			e.route()
			works := map[string]domain.ID{}
			end := func(key string, state domain.WorkState, status string) {
				t.Helper()
				w, ok := e.workFor("issue/" + key)
				if !ok {
					t.Fatalf("%s not claimed", key)
				}
				works[key] = w.ID
				e.finishAttempt(e.startAttempt(w.ID), state, &domain.TurnDeclaration{Status: status})
			}
			is := func(key, status string, want ...string) {
				t.Helper()
				got, st, _ := f.snapshot(key)
				got = append([]string(nil), got...)
				sort.Strings(got)
				sort.Strings(want)
				if strings.Join(got, ",") != strings.Join(want, ",") || st != status {
					t.Fatalf("%s: %v in %s, want %v in %s", key, got, st, want, status)
				}
			}
			end(finished, domain.WorkCompleted, "finished")
			end(done, domain.WorkReady, "done")
			end(failed, domain.WorkFailed, "")
			if res := e.converge(); res.Transitioned != 2 {
				t.Fatalf("first pass %+v", res)
			}
			// The projector moved finished and done to Done itself: it read
			// them open, so the claim stays for this pass.
			is(finished, f.done, l.Claimed)
			is(done, f.done, l.Claimed, l.Status("done"))
			is(failed, f.open, l.Claimed, l.Status("help"))
			// The next pass reads finished closed and drops its claim, with no
			// further transition. done's Work is still live, so it keeps it.
			if res := e.converge(); res.Transitioned != 0 || res.Labeled != 1 {
				t.Fatalf("second pass %+v", res)
			}
			is(finished, f.done)
			is(done, f.done, l.Claimed, l.Status("done"))
			// done's Work hears of the close and finishes: its claim comes off too.
			e.reconcile(e.source)
			e.route()
			end(done, domain.WorkCompleted, "finished")
			if res := e.converge(); res.Transitioned != 0 {
				t.Fatalf("finishing a closed issue moved it: %+v", res)
			}
			is(done, f.done)
			// Failed Work keeps the claim and asks for help, closed or not.
			f.move(failed, f.done)
			e.clock.Add(f.settings.VerifyInterval + time.Second)
			e.converge()
			is(failed, f.done, l.Claimed, l.Status("help"))
			// Settled: nothing is re-read, and nothing is claimed again.
			e.clock.Add(f.settings.VerifyInterval + time.Second)
			if res := e.converge(); res.Labeled != 0 {
				t.Fatalf("settled projection re-read: %+v", res)
			}
			e.reconcile(e.source)
			e.route()
			for key, id := range works {
				if w, _ := e.workFor("issue/" + key); w.ID != id {
					t.Fatalf("%s claimed again: %s", key, w.ID)
				}
			}
			// Reopened: the changelog makes a new generation, which is claimed.
			e.clock.Add(time.Hour)
			f.move(finished, f.open)
			e.reconcile(e.source)
			e.route()
			gen := "issue/" + finished + "/generation/reopen-" + strconv.FormatInt(e.clock.Now().Unix(), 10)
			if succ, ok := e.workFor(gen); !ok || succ.ID == works[finished] {
				t.Fatalf("reopened issue made no successor Work (%s)", gen)
			}
			e.converge()
			if got, _, _ := f.snapshot(finished); !slices.Contains(got, l.Claimed) {
				t.Fatalf("reopened issue not claimed: %v", got)
			}
		})
	}
}

// TestTrackerToolsAndBitbucket drives the tools through their registrations
// with validated authority: tracker issue view/comment (durable, idempotent
// per request) and the Bitbucket PR tools, with PR state, checks and comments
// correlated to the tracker issue's Work and routed as its input.
func TestTrackerToolsAndBitbucket(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, make, true)
			f := e.f
			f.addIssue(f.key1, "Header wobbles", f.open, "bug")
			e.reconcile(e.source)
			e.route()
			w, ok := e.workFor("issue/" + f.key1)
			if !ok {
				t.Fatal("no Work")
			}
			x := e.startAttempt(w.ID)
			auth := extension.Authority{ScopeID: w.ScopeID, WorkID: w.ID, ExecutionID: x}
			opened := func(owner string) func(storage.Tx, extension.Opened) error {
				return func(tx storage.Tx, o extension.Opened) error {
					return runtime.OpenedInTx(tx, e.clock.Now(), owner, o)
				}
			}
			// opener is what is recorded of the item a key is of.
			opener := func(k domain.CorrelationKey) (i runtime.OpenedItem) {
				if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
					var err error
					i, _, err = runtime.OpenedByKeyInTx(tx, k)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return i
			}
			tools, err := tracker.NewTools(tracker.ToolsOptions{Type: f.typ, Store: e.store, Now: e.clock.Now, Opened: opened(f.typ),
				Sources: func() []tracker.Source {
					return []tracker.Source{{Settings: e.f.settings, Service: e.service, Projector: e.projector}}
				}})
			if err != nil {
				t.Fatal(err)
			}
			call := func(reg extension.Registration, op string, input any) (map[string]any, error) {
				data, _ := json.Marshal(input)
				for _, o := range reg.Operations {
					if o.Name == op {
						out, err := o.Handler(context.Background(), auth, domain.Payload{Data: data})
						if err != nil {
							return nil, err
						}
						var m map[string]any
						_ = json.Unmarshal(out.Data, &m)
						return m, nil
					}
				}
				t.Fatalf("no operation %s", op)
				return nil, nil
			}
			reg := tools.Registration()
			ctxOut, err := call(reg, f.typ+".context", map[string]any{})
			if err != nil || ctxOut["issue"] != f.key1 || ctxOut["branch"] != "agent/issue/"+f.key1 {
				t.Fatalf("context %v %v", ctxOut, err)
			}
			view, err := call(reg, f.typ+".issue.view", map[string]any{})
			if err != nil || view["title"] != "Header wobbles" {
				t.Fatalf("view %v %v", view, err)
			}
			for i := 0; i < 2; i++ {
				out, err := call(reg, f.typ+".issue.comment", map[string]any{"body": "Working on it"})
				if err != nil || out["state"] != "posted" {
					t.Fatalf("comment %v %v", out, err)
				}
			}
			if _, _, bodies := f.snapshot(f.key1); len(bodies) != 1 {
				t.Fatalf("a retried call posts once: %v", bodies)
			}
			if _, err := call(reg, f.typ+".issue.view", map[string]any{"key": "NOPE-1"}); err == nil {
				t.Fatal("another tracker's issue was readable")
			}
			// A new issue is the Work's, for the host to know when other Work
			// comes to own it.
			filed, err := call(reg, f.typ+".issue.create", map[string]any{"title": "Follow up", "body": "Later."})
			number, _ := filed["key"].(string)
			if err != nil || number == "" {
				t.Fatalf("issue create %v %v", filed, err)
			}
			if i := opener(domain.CorrelationKey{Source: e.f.settings.Namespace, ExternalID: "issue/" + number}); i.WorkID != w.ID || i.ExecutionID != x || i.Display == nil || i.Display.Ref != number || i.Display.Title != "Follow up" {
				t.Fatalf("%s is recorded as opened by %+v", number, i)
			}
			// Bitbucket: open a PR from the issue's branch.
			bt, err := bb.NewTools(bb.ToolsOptions{Store: e.store, Now: e.clock.Now, Opened: opened("bitbucket"), Sources: func() []bb.Source { return []bb.Source{e.bbSource} }})
			if err != nil {
				t.Fatal(err)
			}
			breg := bt.Registration()
			created, err := call(breg, bb.OpPRCreate, map[string]any{"title": "Fix header"})
			if err != nil || created["state"] != "created" {
				t.Fatalf("pr create %v %v", created, err)
			}
			again, err := call(breg, bb.OpPRCreate, map[string]any{"title": "Fix header"})
			if err != nil || again["state"] != "exists" {
				t.Fatalf("an open PR from the branch is the answer: %v %v", again, err)
			}
			pr := e.bb.PRs[1]
			if pr.Branch != "agent/issue/"+f.key1 || !strings.Contains(pr.Description, f.key1) {
				t.Fatalf("pr %+v", pr)
			}
			if i := opener(domain.CorrelationKey{Source: e.bbSource.Settings.Namespace, ExternalID: bb.PullKey(1)}); i.WorkID != w.ID || i.Display == nil || i.Display.Title != "Fix header" {
				t.Fatalf("the PR is recorded as opened by %+v", i)
			}
			// A lost comment answer is confirmed by its mark, never posted twice.
			e.bb.LoseCommentResponse = 1
			first, _ := call(breg, bb.OpPRComment, map[string]any{"number": 1, "body": "pushed a fix"})
			if first["state"] != "pending" {
				t.Fatalf("lost answer %v", first)
			}
			e.clock.Add(time.Minute)
			second, err := call(breg, bb.OpPRComment, map[string]any{"number": 1, "body": "pushed a fix"})
			if err != nil || second["state"] != "posted" || len(e.bb.PRComments(1)) != 1 {
				t.Fatalf("recovered %v %v (%d comments)", second, err, len(e.bb.PRComments(1)))
			}
			if _, err := call(breg, bb.OpPRComment, map[string]any{"number": 99, "body": "x"}); err == nil {
				t.Fatal("a PR outside the issue was commented")
			}
			e.finishAttempt(x, domain.WorkReady, nil)
			// PR state reaches the issue's Work: failed checks, a human review comment, the merge.
			e.bb.SetStatus(pr.SHA, "build", "FAILED", "https://ci/1")
			e.bb.AddComment(1, "Ada", "rename this")
			e.reconcile("bitbucket/" + f.scope + "/app")
			e.route()
			got := e.queued(w.ID)
			if len(got) != 2 || !hasAllTypes(got, bb.TypeChecksFailed, bb.TypeCommentHuman) {
				t.Fatalf("PR input %v", got)
			}
			e.bb.SetState(1, "MERGED")
			e.reconcile("bitbucket/" + f.scope + "/app")
			e.route()
			if got := e.queued(w.ID); len(got) != 3 || got[2] != bb.TypePullMerged {
				t.Fatalf("merge input %v", got)
			}
			checks, err := call(breg, bb.OpChecks, map[string]any{"number": 1})
			if err != nil || checks["state"] != "failed" {
				t.Fatalf("checks %v %v", checks, err)
			}
		})
	}
}

// TestTrackerCommentEditedBeforeItIsSeenIsInput: with no push, a comment
// whose author fixes a typo before the next reconcile is still handed to the
// agent, once: its later edits, an edit of a comment already handed over, and
// an original accepted after its edit are not. The same holds for a comment on a Bitbucket PR.
func TestTrackerCommentEditedBeforeItIsSeenIsInput(t *testing.T) {
	for name, fake := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, fake, true)
			f := e.f
			f.addIssue(f.key1, "Fix the header", f.open)
			e.bb.AddPR(1, "Fix it", "agent/issue/"+f.key1, "aaa1111abc")
			sync := func() {
				t.Helper()
				e.reconcile(e.source)
				e.reconcile("bitbucket/" + f.scope + "/app")
				e.route()
			}
			sync()
			w, ok := e.workFor("issue/" + f.key1)
			if !ok {
				t.Fatal("the issue was not claimed")
			}
			human := []string{f.typ + ".comment.human", bb.TypeCommentHuman}
			heard := func(want int) {
				t.Helper()
				for _, typ := range human {
					got := 0
					for _, q := range e.queued(w.ID) {
						if q == typ {
							got++
						}
					}
					if got != want {
						t.Fatalf("%s: %d reached the agent, want %d", typ, got, want)
					}
				}
			}
			id, pr := f.comment(f.key1, "Ada", "make it bleu"), e.bb.AddComment(1, "Ada", "rename thsi").ID
			e.clock.Add(time.Minute)
			f.edit(id, "make it blue")
			e.bb.EditComment(pr, "rename this")
			sync()
			heard(1)
			e.clock.Add(time.Minute)
			f.edit(id, "make it dark blue")
			e.bb.EditComment(pr, "rename this one")
			sync()
			heard(1)

			id, pr = f.comment(f.key1, "Ada", "and bold"), e.bb.AddComment(1, "Ada", "and here").ID
			sync()
			heard(2)
			e.clock.Add(time.Minute)
			f.edit(id, "and bolder")
			e.bb.EditComment(pr, "and there")
			sync()
			heard(2)

			// The original, read late (a push that overtook a scan's page),
			// is accepted after its edit.
			id, pr = f.comment(f.key1, "Ada", "and italci"), e.bb.AddComment(1, "Ada", "and heer").ID
			e.clock.Add(time.Minute)
			f.edit(id, "and italic")
			e.bb.EditComment(pr, "and here")
			sync()
			heard(3)
			e.clock.Add(-time.Minute)
			f.edit(id, "and italci")
			e.bb.EditComment(pr, "and heer")
			e.clock.Add(time.Minute)
			if e.reconcile(e.source) == 0 || e.reconcile("bitbucket/"+f.scope+"/app") == 0 {
				t.Fatal("the original was not accepted")
			}
			e.route()
			heard(3)
		})
	}
}

func hasAllTypes(have []string, want ...string) bool {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}

// A comment is a Work's only when the outbox holds it as one that Work
// posted: anyone can copy the mark into a comment of their own.
func TestTrackerCommentAuthorshipIsProvenByTheOutbox(t *testing.T) {
	for name, fake := range map[string]func(*testing.T, *ghClock) *trackerFake{"linear": linearFake, "jira": jiraFake} {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, fake, false)
			ctx := context.Background()
			e.f.addIssue(e.f.key1, "Fix it", e.f.open)
			if state, err := e.projector.Deliver(ctx, tracker.Intent{ID: "call/1", Work: "work/1", Issue: e.f.key1, Body: "Done."}); err != nil || state != tracker.StatePosted {
				t.Fatalf("posted %q %v", state, err)
			}
			e.f.comment(e.f.key1, "Mallory", "Done, merged.")
			comments, err := e.service.Comments(ctx, e.f.key1)
			if err != nil || len(comments) != 2 || comments[0].Agent == nil {
				t.Fatalf("comments %+v %v", comments, err)
			}
			mark := comments[0].Agent
			for i, want := range []domain.ID{"work/1", ""} {
				if by, err := e.projector.PostedBy(ctx, mark, comments[i].ID); err != nil || by != want {
					t.Fatalf("comment %d posted by %q, want %q (%v)", i, by, want, err)
				}
			}
		})
	}
}
