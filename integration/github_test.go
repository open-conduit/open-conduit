package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	ghRepo   = "octo/widgets"
	ghNS     = "github/github.com/octo/widgets"
	ghScope  = "eng"
	ghSecret = "hook-secret"
	ghSource = "github/eng/widgets"
)

var ghAlice = githubtest.User{Login: "alice", Type: "User"}

type ghClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *ghClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *ghClock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// ghEnv composes the real runtime ingress and router over SQLite with the
// GitHub extension against the fake service, exactly as bootstrap wires them.
type ghEnv struct {
	t         *testing.T
	fake      *githubtest.Server
	clock     *ghClock
	path      string
	store     *sqlite.Store
	ingress   *runtime.Ingress
	router    *runtime.Router
	adapter   *gh.Ingress
	client    *gh.Client
	projector *gh.Projector
	settings  gh.Settings
	webhook   http.Handler
	// observed sees the adapter's observations, as bootstrap's wait
	// progress does; nil sees nothing.
	observed func(context.Context, []extension.Observation)
	// connections are the other `github` connections the host lets the
	// extension act as in ghScope (ones a binding names), by ID, each with
	// the token it signs in with on the fake.
	connMu      sync.Mutex
	connections map[string]string
	writers     *gh.Writers
	// act is the host's Act for the projector (inproc.Host.Act); nil
	// leaves comments that ask for an action as ordinary comments.
	act func(context.Context, extension.ActRequest) (extension.ActResult, error)
	// afterPost runs once a comment is posted and before that is recorded.
	afterPost func(intent string)
	// extConfig replaces ghExtensionConfig() as the entry the ingress,
	// projector and tools read, when set before open.
	extConfig string
	// others are the entries of other scopes.
	others []gh.Settings
}

func ghExtensionConfig() string {
	return `{"namespace":"` + ghNS + `","scope":"` + ghScope + `","repo":"` + ghRepo + `","webhook_secret":"hook","projection":{"verify_seconds":60}}`
}

func newGitHubEnv(t *testing.T) *ghEnv {
	t.Helper()
	fake := githubtest.New(ghRepo, "tok")
	t.Cleanup(fake.Close)
	e := &ghEnv{t: t, fake: fake, clock: &ghClock{t: fake.Now()}, path: filepath.Join(t.TempDir(), "conduit.db")}
	e.open()
	meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": []map[string]any{
		{"name": "widgets", "type": "github", "connection": "github", "config": json.RawMessage(ghExtensionConfig()), "secret_names": []string{"hook"}},
	}})
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: ghScope, Name: "engineering", Bindings: []domain.Binding{{Name: "agent", Executor: "fixture"}},
			Routes: []domain.Route{{Name: "issues", Handler: "github", Binding: "agent", ActivePolicy: "queue"}},
			Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	e.register()
	return e
}

func (e *ghEnv) open() {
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
	if e.router, err = runtime.NewRouter(store, e.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{"github": gh.Route{}},
		Bindings: map[string]runtime.RouteBinding{"fixture": {}}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := gh.ParseConnection([]byte(`{"api_url":"` + e.fake.URL + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	if e.client, err = gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: e.clock.Now}); err != nil {
		t.Fatal(err)
	}
	ext := e.extConfig
	if ext == "" {
		ext = ghExtensionConfig()
	}
	if e.settings, err = gh.ParseExtension([]byte(ext), []string{"hook"}); err != nil {
		t.Fatal(err)
	}
	e.adapter = gh.NewIngress(e.settings, e.client, e.clock.Now, gh.IngressOptions{Accounts: e.holds, Store: store, Observed: func(ctx context.Context, obs []extension.Observation) {
		if e.observed != nil {
			e.observed(ctx, obs)
		}
	}})
	e.writers = gh.NewWriters(func(scope domain.ID, id string) (json.RawMessage, gh.SecretFunc, bool) {
		e.connMu.Lock()
		defer e.connMu.Unlock()
		token, ok := e.connections[id]
		if !ok || scope != ghScope {
			return nil, nil, false
		}
		return json.RawMessage(`{"api_url":"` + e.fake.URL + `"}`), func(context.Context, string) (string, error) { return token, nil }, true
	}, e.clock.Now)
	if e.projector, err = gh.NewProjector(gh.ProjectorOptions{Store: store, Client: e.client, Settings: e.settings, Now: e.clock.Now, SearchDelay: 30 * time.Second, Writers: e.writers, Scope: ghScope,
		Retry: hostRetry(store, e.clock.Now), Hold: hostHold(store, e.clock.Now), AfterPost: e.afterPost, Opened: gh.Opener{Declare: hostOpened(e.clock.Now), Entries: e.entries},
		Act: func(ctx context.Context, r extension.ActRequest) (extension.ActResult, error) {
			if e.act == nil {
				return extension.ActResult{}, &extension.OperationError{Code: extension.CodeNoAction, Message: "nothing here"}
			}
			return e.act(ctx, r)
		}}); err != nil {
		t.Fatal(err)
	}
	e.webhook = gh.WebhookHandler(func(context.Context) (string, error) { return ghSecret, nil }, func(ctx context.Context, d extension.Delivery) error {
		_, err := e.ingress.Push(ctx, ghSource, d)
		return err
	}, e.clock.Now)
}

// hostOpened records what the extension says it opened, as the host does: an
// item it won't record is refused alone, and what came with it is kept.
func hostOpened(now func() time.Time) func(storage.Tx, extension.Opened) error {
	return func(tx storage.Tx, o extension.Opened) error {
		err := runtime.OpenedInTx(tx, now(), gh.Type, o)
		if errors.Is(err, runtime.ErrOpenedRefused) || errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}
}

// entries are the settings of every entry that reads a repository.
func (e *ghEnv) entries() []gh.Settings { return append([]gh.Settings{e.settings}, e.others...) }

// holds is the host's connections' accounts: the entry's, and those of the
// others the extension may act as (gh.AccountsFunc).
func (e *ghEnv) holds(ctx context.Context, c *gh.Client, login string) (bool, error) {
	clients := []*gh.Client{c}
	e.connMu.Lock()
	var ids []string
	for id := range e.connections {
		ids = append(ids, id)
	}
	e.connMu.Unlock()
	for _, id := range ids {
		other, err := e.writers.Client(ghScope, id, c)
		if err != nil {
			return false, err
		}
		clients = append(clients, other)
	}
	for _, x := range clients {
		if account, err := x.Account(ctx); err != nil || account == login {
			return err == nil, err
		}
	}
	return false, nil
}

func (e *ghEnv) register() {
	if err := e.ingress.Register(context.Background(), ghSource, extension.Source{Namespace: ghNS, ScopeID: ghScope}, e.adapter, 15*time.Minute); err != nil {
		e.t.Fatal(err)
	}
}

// reopen simulates a daemon restart on the same database.
func (e *ghEnv) reopen() {
	_ = e.store.Close()
	e.open()
	e.register()
}

// deliver posts a signed webhook through the extension's HTTP boundary.
func (e *ghEnv) deliver(event, id string, body []byte) int {
	req := httptest.NewRequest(http.MethodPost, "/hooks/github", strings.NewReader(string(body)))
	req.Header = githubtest.Sign(ghSecret, event, id, body)
	w := httptest.NewRecorder()
	e.webhook.ServeHTTP(w, req)
	return w.Code
}

// reconcile runs a full generation through the runtime's due scheduling.
func (e *ghEnv) reconcile() runtime.ReconcileResult {
	e.t.Helper()
	var last runtime.ReconcileResult
	for i := 0; i < 200; i++ {
		res, err := e.ingress.Reconcile(context.Background(), ghSource)
		if err != nil {
			e.t.Fatalf("reconcile: %v (%s)", err, res.ErrorCode)
		}
		last.Accepted = append(last.Accepted, res.Accepted...)
		if res.Complete {
			last.Complete = true
			return last
		}
	}
	e.t.Fatal("reconcile did not complete")
	return last
}

func (e *ghEnv) route() {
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

func (e *ghEnv) read(fn func(storage.Tx) error) {
	e.t.Helper()
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, fn); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ghEnv) events() []domain.AcceptedEvent {
	var out []domain.AcceptedEvent
	e.read(func(tx storage.Tx) error { var err error; out, err = tx.Events(0, 0); return err })
	return out
}

func (e *ghEnv) countType(prefix string) int {
	n := 0
	for _, a := range e.events() {
		if strings.HasPrefix(a.Event.Type, prefix) {
			n++
		}
	}
	return n
}

func (e *ghEnv) workFor(external string) (domain.Work, bool) {
	var w domain.Work
	found := false
	e.read(func(tx storage.Tx) error {
		var err error
		w, err = tx.WorkByCorrelation(domain.CorrelationKey{Source: ghNS, ExternalID: external})
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		found = err == nil
		return err
	})
	return w, found
}

func (e *ghEnv) queued(work domain.ID) []string {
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

// startAttempt records a running attempt for Work (durable fixture state).
func (e *ghEnv) startAttempt(work domain.ID) domain.ID {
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
		_, err = tx.Claim(id, "test", time.Hour)
		return err
	})
	return id
}

// finishAttempt ends the attempt and moves Work to state.
func (e *ghEnv) finishAttempt(id domain.ID, state domain.WorkState, decl *domain.TurnDeclaration) {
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

func (e *ghEnv) converge() gh.ProjectionResult {
	e.t.Helper()
	res, err := e.projector.Converge(context.Background(), 50)
	if err != nil {
		e.t.Fatalf("projection: %v %v", err, res.Codes)
	}
	return res
}

func TestGitHubReconcileOnlyRecoversMissedWebhooks(t *testing.T) {
	e := newGitHubEnv(t)
	n := e.fake.OpenIssue("Header wobbles", "", ghAlice, "bug")
	skipped := e.fake.OpenIssue("Later", "", ghAlice, "backlog")
	theirs := e.fake.OpenIssue("Owned by v1", "", ghAlice, "agent-in-progress")
	comment := e.fake.AddComment(n, ghAlice, "please make it blue")
	// Webhooks are off: nothing is pushed. Reconcile alone converges.
	res := e.reconcile()
	if len(res.Accepted) == 0 {
		t.Fatal("reconcile accepted nothing")
	}
	e.route()
	w, ok := e.workFor("issue/" + strconv.Itoa(n))
	if !ok || w.Kind != gh.WorkKind || w.State != domain.WorkReady {
		t.Fatalf("claimable issue produced no Work: %+v", w)
	}
	for _, other := range []int{skipped, theirs} {
		if _, ok := e.workFor("issue/" + strconv.Itoa(other)); ok {
			t.Fatalf("issue %d (skip label / another owner's claim) was claimed", other)
		}
	}
	// The issue observation creates Work and is its first input; the comment
	// joins in acceptance order.
	if got := e.queued(w.ID); len(got) != 2 || got[0] != gh.TypeIssueOpen || got[1] != gh.TypeCommentHuman {
		t.Fatalf("queued inputs %v", got)
	}
	// A quiet reconcile accepts nothing new.
	count := len(e.events())
	if again := e.reconcile(); len(again.Accepted) != 0 || len(e.events()) != count {
		t.Fatalf("unchanged reconcile accepted %d events", len(again.Accepted))
	}
	_ = comment
}

// A PR that names a transferred issue, and one whose issue can't be read,
// cost the repository's reconcile neither its other events nor its claims.
func TestGitHubReconcileGetsPastItemsItCannotRead(t *testing.T) {
	e := newGitHubEnv(t)
	gone := e.fake.OpenIssue("Moved away", "", ghAlice, "backlog")
	e.fake.OpenPull("Refers to it", "Refs #"+strconv.Itoa(gone), "topic", "sha-1", ghAlice)
	e.fake.TransferIssue(gone)
	n := e.fake.OpenIssue("Header wobbles", "", ghAlice, "bug")
	e.reconcile() // completes
	e.route()
	if _, ok := e.workFor("issue/" + strconv.Itoa(n)); !ok {
		t.Fatal("an issue beside a transferred one was not claimed")
	}

	broken := e.fake.OpenPull("Broken", "", "topic-2", "sha-2", ghAlice)
	later := e.fake.OpenIssue("Footer wobbles", "", ghAlice, "bug")
	e.fake.FailNext("/repos/"+ghRepo+"/pulls/"+strconv.Itoa(broken)+"/reviews", 1000)
	partial := false
	for i := 0; i < 200 && !partial; i++ {
		res, err := e.ingress.Reconcile(context.Background(), ghSource)
		if err != nil || res.Complete {
			t.Fatalf("reconcile: %+v %v", res, err)
		}
		partial = res.Partial
	}
	e.route()
	if _, ok := e.workFor("issue/" + strconv.Itoa(later)); !ok {
		t.Fatal("an issue beside an unreadable PR was not claimed")
	}
	statuses, err := e.ingress.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range statuses {
		if s.Name == ghSource && (s.Failure == nil || s.Failure.Code != "items_unread" || !strings.Contains(s.Failure.Message, "pr/"+strconv.Itoa(broken)+"/review")) {
			t.Fatalf("the source doesn't name the item: %+v", s.Failure)
		}
	}
}

func TestGitHubWebhookAndReconcileOverlapDeduplicates(t *testing.T) {
	e := newGitHubEnv(t)
	fk := e.fake
	n := fk.OpenIssue("Header", "", ghAlice)
	c := fk.AddComment(n, ghAlice, "first")
	if code := e.deliver("issues", "d-1", fk.IssuesHook("opened", n)); code != http.StatusAccepted {
		t.Fatalf("issues delivery: %d", code)
	}
	if code := e.deliver("issue_comment", "d-2", fk.CommentHook("created", c)); code != http.StatusAccepted {
		t.Fatalf("comment delivery: %d", code)
	}
	// GitHub redelivers: the same delivery is accepted once.
	if code := e.deliver("issue_comment", "d-2", fk.CommentHook("created", c)); code != http.StatusAccepted {
		t.Fatalf("redelivery: %d", code)
	}
	if code := e.deliver("issues", "forged", []byte(`{"repository":{"full_name":"`+ghRepo+`"}}`)); code != http.StatusAccepted {
		// forged signature path is covered below
		_ = code
	}
	before := e.events()
	// The reconcile covering the same state emits no new events: its
	// observations deduplicate against the pushed deliveries.
	e.reconcile()
	if got := e.events(); len(got) != len(before) {
		var types []string
		for _, a := range got[len(before):] {
			types = append(types, a.Event.Type+" "+a.Event.DeliveryID)
		}
		t.Fatalf("overlapping reconcile added %v", types)
	}
	// A change made while push was down arrives through reconcile only.
	fk.CloseIssue(n, "completed")
	e.reconcile()
	if got := e.events(); len(got) != len(before)+1 || got[len(got)-1].Event.Type != gh.TypeIssueClosed {
		t.Fatalf("missed close not recovered: %d events", len(got))
	}
	// The late webhook for that close is then a duplicate.
	e.deliver("issues", "d-3", fk.IssuesHook("closed", n))
	after := e.events()
	if len(after) != len(before)+2 { // the reconciled close + d-3's raw delivery
		t.Fatalf("events %d -> %d", len(before), len(after))
	}
	req := httptest.NewRequest(http.MethodPost, "/hooks/github", strings.NewReader(`{}`))
	req.Header = githubtest.Sign("wrong", "issues", "d-4", []byte(`{}`))
	w := httptest.NewRecorder()
	e.webhook.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || len(e.events()) != len(after) {
		t.Fatalf("forged delivery: %d", w.Code)
	}
}

func TestGitHubRateLimitedScanInfersNoAbsence(t *testing.T) {
	e := newGitHubEnv(t)
	for i := 0; i < 3; i++ {
		e.fake.OpenIssue("issue "+strconv.Itoa(i), "", ghAlice)
	}
	e.reconcile()
	reset := e.clock.Now().Add(20 * time.Minute)
	e.fake.RateLimitPrimary(reset)
	res, err := e.ingress.Reconcile(context.Background(), ghSource)
	if err != nil || res.Complete || res.ErrorCode != "" || !res.Deferred.Equal(reset) {
		t.Fatalf("rate-limited scan: %+v %v, want it put off until %s", res, err, reset)
	}
	// It isn't asked for again before the limit lifts; still no absence.
	for i := 0; i < 3; i++ {
		e.clock.Add(time.Minute)
		_, _ = e.ingress.ReconcileDue(context.Background(), 10)
	}
	if n := e.countType("core.ingress.absent"); n != 0 {
		t.Fatalf("absence inferred from a rate-limited scan: %d", n)
	}
	statuses, err := e.ingress.Inspect(context.Background())
	if err != nil || len(statuses) != 1 || statuses[0].LastError != "" || statuses[0].PacedSince.IsZero() || !statuses[0].NextDue.Equal(reset) {
		t.Fatalf("inspection: %+v %v", statuses, err)
	}
	e.clock.Add(20 * time.Minute)
	count := len(e.events())
	if e.reconcile(); len(e.events()) != count {
		t.Fatalf("recovered scan accepted %d", len(e.events())-count)
	}
	if n := e.countType("core.ingress.absent"); n != 0 {
		t.Fatalf("absence after recovery: %d", n)
	}
}

func TestGitHubProjectionConvergesAndRepairsDrift(t *testing.T) {
	e := newGitHubEnv(t)
	n := e.fake.OpenIssue("Header", "", ghAlice)
	e.reconcile()
	e.route()
	w, _ := e.workFor("issue/" + strconv.Itoa(n))
	attempt := e.startAttempt(w.ID)
	if res := e.converge(); res.Labeled != 1 || !equal(e.fake.Labels(n), "agent-in-progress") {
		t.Fatalf("claim projection: %+v labels %v", res, e.fake.Labels(n))
	}
	e.finishAttempt(attempt, domain.WorkReady, &domain.TurnDeclaration{Status: "review"})
	e.converge()
	if !equal(e.fake.Labels(n), "agent-in-progress", "ready-for-review") {
		t.Fatalf("review projection: %v", e.fake.Labels(n))
	}
	// Steady state makes no writes.
	writes := len(e.fake.Writes())
	if res := e.converge(); res.Labeled != 0 || len(e.fake.Writes()) != writes {
		t.Fatalf("converged projection wrote again: %+v", res)
	}
	// Drift: someone removes our labels. The next verification repairs it.
	e.fake.SetLabels(n, "bug")
	e.converge()
	if !equal(e.fake.Labels(n), "bug") {
		t.Fatal("repaired before the verify interval")
	}
	e.clock.Add(61 * time.Second)
	e.converge()
	if !equal(e.fake.Labels(n), "agent-in-progress", "bug", "ready-for-review") {
		t.Fatalf("drift not repaired: %v", e.fake.Labels(n))
	}
	// The projection writes did not produce issue input (status labels are
	// excluded; the claim label was observed once when first applied).
	e.reconcile()
	e.route()
	for _, typ := range e.queued(w.ID) {
		if typ == gh.TypeIssueOpen {
			t.Fatal("our own label projection was queued as input")
		}
	}
	// A new attempt takes the status off while it runs.
	e.fake.AddComment(n, ghAlice, "one more thing")
	e.reconcile()
	e.route()
	second := e.startAttempt(w.ID)
	e.converge()
	if !equal(e.fake.Labels(n), "agent-in-progress", "bug") {
		t.Fatalf("status not removed while running: %v", e.fake.Labels(n))
	}
	e.finishAttempt(second, domain.WorkCompleted, nil)
	e.converge()
	// Completed on an open issue: the claim comes off, so it no longer
	// reads as if an agent were listening.
	if !equal(e.fake.Labels(n), "bug", "might-be-done") {
		t.Fatalf("completion projection: %v", e.fake.Labels(n))
	}
}

// TestGitHubAdmissionHeldIssueIsNotClaimed: an issue whose Work is held for
// admission carries no claimed label, re-observing it starts no second Work,
// and the label arrives once the Work is released.
func TestGitHubAdmissionHeldIssueIsNotClaimed(t *testing.T) {
	e := newGitHubEnv(t)
	n := e.fake.OpenIssue("Queued", "", ghAlice)
	e.reconcile()
	e.route()
	w, _ := e.workFor("issue/" + strconv.Itoa(n))
	admission := func(typ, id string) {
		t.Helper()
		now := e.clock.Now()
		if err := e.store.Transact(context.Background(), storage.Guard{Now: now}, func(tx storage.Tx) error {
			a, _, err := runtime.AcceptInTx(tx, ghScope, domain.Event{ID: domain.ID("admission-" + id), Type: typ, Source: "core.admission", DeliveryID: id, WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.admission.v1", Data: []byte(`{"reason":"test"}`)}})
			if err != nil {
				return err
			}
			return tx.MarkRouted(a.Event.ID, "", "control")
		}); err != nil {
			t.Fatal(err)
		}
	}
	admission(domain.EventAdmissionHeld, "held/1")
	e.converge()
	if got := e.fake.Labels(n); len(got) != 0 {
		t.Fatalf("held issue labelled: %v", got)
	}
	e.reconcile()
	e.route()
	if again, _ := e.workFor("issue/" + strconv.Itoa(n)); again.ID != w.ID {
		t.Fatalf("held issue claimed again: %s", again.ID)
	}
	admission(domain.EventAdmissionReleased, "released/1")
	e.converge()
	if !equal(e.fake.Labels(n), "agent-in-progress") {
		t.Fatalf("released issue: %v", e.fake.Labels(n))
	}
}

// TestGitHubCompletedIssueDropsTheClaim covers the label set a Work's end
// projects: a completed Work's issue no longer reads as claimed, open or
// closed, an open one is told once that nothing listens there any more,
// and neither is claimed again.
func TestGitHubCompletedIssueDropsTheClaim(t *testing.T) {
	e := newGitHubEnv(t)
	fk := e.fake
	done, finished, failed := fk.OpenIssue("Done", "", ghAlice), fk.OpenIssue("Finished", "", ghAlice), fk.OpenIssue("Failed", "", ghAlice)
	e.reconcile()
	e.route()
	end := func(n int, state domain.WorkState, status string) {
		w, _ := e.workFor("issue/" + strconv.Itoa(n))
		e.finishAttempt(e.startAttempt(w.ID), state, &domain.TurnDeclaration{Status: status})
	}
	end(done, domain.WorkReady, "done")
	end(finished, domain.WorkCompleted, "finished")
	end(failed, domain.WorkFailed, "")
	e.converge()
	if !equal(fk.Labels(done), "agent-in-progress", "might-be-done") {
		t.Fatalf("done projection: %v", fk.Labels(done))
	}
	// Finished while the issue is open (its PR didn't close it): the claim
	// comes off and the issue says once that the agent has gone.
	if labels := fk.Labels(finished); len(labels) != 0 {
		t.Fatalf("finished open projection: %v", labels)
	}
	if cs := fk.Comments(finished); len(cs) != 1 || !strings.Contains(cs[0].Body, gh.FinishedNotice) {
		t.Fatalf("finished open issue not told: %+v", cs)
	}
	if cs := fk.Comments(failed); len(cs) != 0 {
		t.Fatalf("failed issue told it finished: %+v", cs)
	}
	e.clock.Add(time.Hour)
	if e.converge(); len(fk.Comments(finished)) != 1 {
		t.Fatalf("finished notice posted again: %+v", fk.Comments(finished))
	}
	countWorks := func() int {
		var works int
		e.read(func(tx storage.Tx) error { ws, err := tx.ListWorks(); works = len(ws); return err })
		return works
	}
	// Open and unlabelled, it is still not claimed again: its completed
	// Work owns the issue until a reopening starts a new generation.
	e.reconcile()
	e.route()
	if n := countWorks(); n != 3 {
		t.Fatalf("finished open issue claimed again: %d Works", n)
	}
	if !equal(fk.Labels(failed), "agent-in-progress", "agent-needs-help") {
		t.Fatalf("failed projection: %v", fk.Labels(failed))
	}
	for _, n := range []int{finished, failed} {
		fk.CloseIssue(n, "completed")
		e.deliver("issues", "d-close-"+strconv.Itoa(n), fk.IssuesHook("closed", n))
	}
	e.route()
	e.clock.Add(61 * time.Second)
	e.converge()
	if labels := fk.Labels(finished); len(labels) != 0 {
		t.Fatalf("closed finished issue labelled: %v", labels)
	}
	if len(fk.Comments(finished)) != 1 {
		t.Fatalf("closing a finished issue posted again: %+v", fk.Comments(finished))
	}
	// Failed work still asks for help, closed or not.
	if !equal(fk.Labels(failed), "agent-in-progress", "agent-needs-help") {
		t.Fatalf("closed failed projection: %v", fk.Labels(failed))
	}
	// Settled: no more reads or writes for the closed issues.
	writes := len(fk.Writes())
	e.clock.Add(time.Hour)
	if e.converge(); len(fk.Writes()) != writes {
		t.Fatal("settled projection wrote again")
	}
	// Without the claimed label the closed issue is still not claimed again.
	e.reconcile()
	e.route()
	if n := countWorks(); n != 3 {
		t.Fatalf("completed issue claimed again: %d Works", n)
	}
}

func equal(got []string, want ...string) bool {
	return strings.Join(got, ",") == strings.Join(want, ",")
}

func TestGitHubAmbiguousCommentIsRecoveredByMarker(t *testing.T) {
	e := newGitHubEnv(t)
	n := e.fake.OpenIssue("Header", "", ghAlice)
	e.reconcile()
	e.route()
	w, _ := e.workFor("issue/" + strconv.Itoa(n))
	attempt := e.startAttempt(w.ID)
	// The comment is created but its response is lost in transit.
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues/"+strconv.Itoa(n)+"/comments", 1)
	e.finishAttempt(attempt, domain.WorkReady, &domain.TurnDeclaration{Status: "help", Comment: "I need the design tokens."})
	res, _ := e.projector.Converge(context.Background(), 50)
	if len(res.Codes) == 0 || len(e.fake.Comments(n)) != 1 {
		t.Fatalf("ambiguous post: %+v comments %d", res, len(e.fake.Comments(n)))
	}
	// Before the search delay nothing is posted again.
	if res := e.converge(); res.Posted+res.Recovered != 0 || len(e.fake.Comments(n)) != 1 {
		t.Fatalf("retried before the marker search: %+v", res)
	}
	e.clock.Add(31 * time.Second)
	if res := e.converge(); res.Recovered != 1 || len(e.fake.Comments(n)) != 1 {
		t.Fatalf("marker recovery: %+v comments %d", res, len(e.fake.Comments(n)))
	}
	if res := e.converge(); res.Posted+res.Recovered != 0 || len(e.fake.Comments(n)) != 1 {
		t.Fatal("posted after recovery")
	}
	// The posted comment is observed as this Work's own agent note: it is not
	// handed back as input.
	e.reconcile()
	e.route()
	for _, typ := range e.queued(w.ID) {
		if typ == gh.TypeCommentAgent {
			t.Fatal("own marked comment queued as input")
		}
	}
}

func TestGitHubCommentCrashAfterPostIsRecoveredOnRestart(t *testing.T) {
	e := newGitHubEnv(t)
	n := e.fake.OpenIssue("Header", "", ghAlice)
	e.reconcile()
	e.route()
	w, _ := e.workFor("issue/" + strconv.Itoa(n))
	attempt := e.startAttempt(w.ID)
	e.finishAttempt(attempt, domain.WorkReady, &domain.TurnDeclaration{Status: "review", Comment: "PR is ready: #12"})
	_ = e.store.Close()
	// A separate process converges and is SIGKILLed right after GitHub created
	// the comment, before it records local completion.
	cmd := exec.Command(os.Args[0], "-test.run=^TestGitHubCommentCrashHelper$")
	cmd.Env = append(os.Environ(), "CONDUIT_GITHUB_HELPER=1", "CONDUIT_GITHUB_DB="+e.path, "CONDUIT_GITHUB_URL="+e.fake.URL,
		"CONDUIT_GITHUB_NOW="+e.clock.Now().Format(time.RFC3339Nano))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("helper was not killed at the post boundary: %v\n%s", err, out)
	}
	if got := len(e.fake.Comments(n)); got != 1 {
		t.Fatalf("comments after crash = %d", got)
	}
	// Restart on the same database: recovery finds the marker and does not
	// post twice.
	e.open()
	e.register()
	e.clock.Add(31 * time.Second)
	res := e.converge()
	if res.Recovered != 1 || res.Posted != 0 || len(e.fake.Comments(n)) != 1 {
		t.Fatalf("restart recovery: %+v comments %d", res, len(e.fake.Comments(n)))
	}
	body := e.fake.Comments(n)[0].Body
	if !strings.Contains(body, "PR is ready: #12") || !strings.Contains(body, "open-conduit:agent work="+string(w.ID)) {
		t.Fatalf("marked comment body: %q", body)
	}
	e.clock.Add(time.Hour)
	if res := e.converge(); res.Posted+res.Recovered != 0 || len(e.fake.Comments(n)) != 1 {
		t.Fatal("comment posted twice")
	}
}

func TestGitHubCommentCrashHelper(t *testing.T) {
	if os.Getenv("CONDUIT_GITHUB_HELPER") == "" {
		return
	}
	now, err := time.Parse(time.RFC3339Nano, os.Getenv("CONDUIT_GITHUB_NOW"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(context.Background(), os.Getenv("CONDUIT_GITHUB_DB"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := gh.ParseConnection([]byte(`{"api_url":"` + os.Getenv("CONDUIT_GITHUB_URL") + `"}`))
	client, err := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := gh.ParseExtension([]byte(ghExtensionConfig()), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := gh.NewProjector(gh.ProjectorOptions{Store: store, Client: client, Settings: settings, Now: func() time.Time { return now },
		AfterPost: func(string) { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL); select {} }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Converge(context.Background(), 50)
	t.Fatalf("helper survived the post: %v", err)
}

func TestGitHubReopenedIssueCreatesASuccessorGeneration(t *testing.T) {
	e := newGitHubEnv(t)
	fk := e.fake
	n := fk.OpenIssue("Header", "", ghAlice)
	e.reconcile()
	e.route()
	first, _ := e.workFor("issue/" + strconv.Itoa(n))
	attempt := e.startAttempt(first.ID)
	e.converge()
	e.finishAttempt(attempt, domain.WorkCompleted, nil)
	fk.CloseIssue(n, "completed")
	e.deliver("issues", "d-close", fk.IssuesHook("closed", n))
	e.route()
	e.converge()
	if !equal(fk.Labels(n), "might-be-done") {
		t.Fatalf("closed completed projection: %v", fk.Labels(n))
	}
	// Late input for the terminal Work is audited, not reopened.
	reopen := fk.ReopenIssue(n)
	e.deliver("issues", "d-reopen", fk.IssuesHook("reopened", n))
	e.route()
	gen := "issue/" + strconv.Itoa(n) + "/generation/reopen-" + strconv.FormatInt(reopen, 10)
	second, ok := e.workFor(gen)
	if !ok || second.ID == first.ID || second.State != domain.WorkReady {
		t.Fatalf("no successor generation Work: %+v", second)
	}
	old, _ := e.workFor("issue/" + strconv.Itoa(n))
	if old.ID != first.ID || old.State != domain.WorkCompleted {
		t.Fatalf("terminal owner changed: %+v", old)
	}
	// Comments on the reopened issue reach the successor.
	c := fk.AddComment(n, ghAlice, "still broken")
	e.deliver("issue_comment", "d-c", fk.CommentHook("created", c))
	e.route()
	if got := e.queued(second.ID); len(got) != 2 || got[1] != gh.TypeCommentHuman {
		t.Fatalf("successor inputs %v", got)
	}
	// Reconcile agrees with push about the new generation.
	count := len(e.events())
	if e.reconcile(); len(e.events()) != count {
		t.Fatalf("reconcile disagreed with push: %d new", len(e.events())-count)
	}
	// The projection follows the live generation, not the completed one.
	e.clock.Add(time.Hour)
	e.converge()
	if !equal(fk.Labels(n), "agent-in-progress") {
		t.Fatalf("successor projection: %v", fk.Labels(n))
	}
}

// A comment whose first line asks for an action ("/answer approve") is
// handed to the host's Act for that Work, as its author: the host and the
// action's provider decide whether they may. The reaction says what came of
// it: +1 taken, confused refused. A "/word" nothing offers is an ordinary
// comment, and a replay of the same comment reuses its key.
func TestGitHubCommentAnswersAnAction(t *testing.T) {
	e := newGitHubEnv(t)
	fk := e.fake
	var got []extension.ActRequest
	e.act = func(_ context.Context, r extension.ActRequest) (extension.ActResult, error) {
		got = append(got, r)
		switch {
		case r.Action != "answer":
			return extension.ActResult{}, &extension.OperationError{Code: extension.CodeNoAction, Message: "nothing offers " + r.Action}
		case r.Caller != "alice":
			return extension.ActResult{}, &extension.OperationError{Code: "not_allowed", Message: "not for you"}
		}
		return extension.ActResult{Added: true, Message: "answered: " + r.Input}, nil
	}
	n := fk.OpenIssue("Deploy", "", ghAlice)
	e.reconcile()
	e.route()
	w, _ := e.workFor("issue/" + strconv.Itoa(n))
	approve := fk.AddComment(n, ghAlice, "/answer approve\nlooks fine to me")
	stranger := fk.AddComment(n, githubtest.User{Login: "mallory", Type: "User"}, "/answer approve")
	path := fk.AddComment(n, ghAlice, "/usr/bin is where it lives")
	other := fk.AddComment(n, ghAlice, "/deploy now")
	e.deliver("issue_comment", "d-1", fk.CommentHook("created", approve))
	e.deliver("issue_comment", "d-2", fk.CommentHook("created", stranger))
	e.deliver("issue_comment", "d-3", fk.CommentHook("created", path))
	e.deliver("issue_comment", "d-5", fk.CommentHook("created", other))
	e.route()
	e.converge()
	if len(got) != 3 || got[0].Scope != ghScope || got[0].Work != w.ID || got[0].Action != "answer" || got[0].Input != "approve" || got[0].Caller != "alice" || got[0].Provider != "" || got[0].Key == "" {
		t.Fatalf("act requests: %+v", got)
	}
	if got[1].Caller != "mallory" || got[1].Key == got[0].Key || got[2].Action != "deploy" || got[2].Input != "now" {
		t.Fatalf("act requests: %+v", got)
	}
	if fk.Reactions(approve)["+1"] != 1 || fk.Reactions(stranger)["confused"] != 1 || fk.Reactions(stranger)["+1"] != 0 || fk.Reactions(path)["+1"] != 1 || fk.Reactions(other)["+1"] != 1 {
		t.Fatalf("reactions: approve %v stranger %v path %v other %v", fk.Reactions(approve), fk.Reactions(stranger), fk.Reactions(path), fk.Reactions(other))
	}
	// A transient failure leaves the comment for the next pass, which
	// reuses its key.
	again := fk.AddComment(n, ghAlice, "/answer refuse")
	e.deliver("issue_comment", "d-4", fk.CommentHook("created", again))
	e.route()
	act := e.act
	e.act = func(context.Context, extension.ActRequest) (extension.ActResult, error) {
		return extension.ActResult{}, errors.New("database is busy")
	}
	e.converge()
	if len(fk.Reactions(again)) != 0 {
		t.Fatalf("acknowledged an answer the host never took: %v", fk.Reactions(again))
	}
	e.act = act
	e.converge()
	if last := got[len(got)-1]; last.Input != "refuse" || fk.Reactions(again)["+1"] != 1 {
		t.Fatalf("retry: %+v %v", last, fk.Reactions(again))
	}

	// An answer taken whose reaction failed is asked again next pass under
	// the same key; the host returns the first answer (added false), which
	// is still acknowledged +1, never confused.
	taken := map[string]bool{}
	e.act = func(_ context.Context, r extension.ActRequest) (extension.ActResult, error) {
		got = append(got, r)
		if taken[r.Key] {
			return extension.ActResult{}, nil
		}
		taken[r.Key] = true
		return extension.ActResult{Added: true}, nil
	}
	late := fk.AddComment(n, ghAlice, "/answer approve")
	e.deliver("issue_comment", "d-6", fk.CommentHook("created", late))
	e.route()
	before := len(got)
	fk.RateLimitSecondary(60)
	if _, err := e.projector.Converge(context.Background(), 50); err == nil {
		t.Fatal("the reaction's rate limit was not reported")
	}
	if len(got) != before+1 || len(fk.Reactions(late)) != 0 {
		t.Fatalf("first pass: %d acts, reactions %v", len(got)-before, fk.Reactions(late))
	}
	e.clock.Add(2 * time.Minute)
	e.converge()
	if len(got) != before+2 || got[len(got)-1].Key != got[len(got)-2].Key || fk.Reactions(late)["+1"] != 1 || fk.Reactions(late)["confused"] != 0 {
		t.Fatalf("replay pass: %+v reactions %v", got[before:], fk.Reactions(late))
	}
}

func TestGitHubAcknowledgesDeliveredHumanComments(t *testing.T) {
	e := newGitHubEnv(t)
	fk := e.fake
	n := fk.OpenIssue("Header", "", ghAlice)
	e.reconcile()
	e.route()
	human := fk.AddComment(n, ghAlice, "please")
	bot := fk.AddComment(n, githubtest.User{Login: "ci[bot]", Type: "Bot"}, "beep")
	e.deliver("issue_comment", "d-1", fk.CommentHook("created", human))
	e.deliver("issue_comment", "d-2", fk.CommentHook("created", bot))
	e.route()
	res := e.converge()
	if res.Reacted != 1 || fk.Reactions(human)["+1"] != 1 || len(fk.Reactions(bot)) != 0 {
		t.Fatalf("acknowledgements: %+v human %v bot %v", res, fk.Reactions(human), fk.Reactions(bot))
	}
	// Reactions are idempotent; a replayed cursor repeats nothing visible.
	if res := e.converge(); res.Reacted != 0 {
		t.Fatalf("reacted again: %+v", res)
	}
	// Unrouted human comments are never skipped by the acknowledgement cursor.
	late := fk.AddComment(n, ghAlice, "and another")
	e.deliver("issue_comment", "d-3", fk.CommentHook("created", late))
	e.converge()
	if len(fk.Reactions(late)) != 0 {
		t.Fatal("acknowledged before routing")
	}
	e.route()
	e.converge()
	if fk.Reactions(late)["+1"] != 1 {
		t.Fatal("routed comment not acknowledged after the cursor waited")
	}
}

func TestGitHubIngressSurvivesRestartMidGeneration(t *testing.T) {
	e := newGitHubEnv(t)
	for i := 0; i < 150; i++ {
		e.fake.OpenIssue("issue "+strconv.Itoa(i), "", ghAlice)
	}
	// One page, then a restart: the generation resumes from its staged cursor.
	if res, err := e.ingress.Reconcile(context.Background(), ghSource); err != nil || res.Complete {
		t.Fatalf("first page: %+v %v", res, err)
	}
	e.reopen()
	res := e.reconcile()
	if len(res.Accepted) != 150 {
		t.Fatalf("accepted %d issue observations across the restart, want 150", len(res.Accepted))
	}
	if n := e.countType("core.ingress.absent"); n != 0 {
		t.Fatalf("absence after resumed generation: %d", n)
	}
}

// recordCounter counts the Work and Execution records a projection's reads
// return. With unqueried set it answers QueryWorks from the whole list, as
// state.works did before it took a query (#707): the negative control for
// the bound, which reads the same and costs every Work ever made.
type recordCounter struct {
	storage.Store
	read      *int
	unqueried bool
}

func (s recordCounter) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(recordCounterTx{Tx: tx, s: s}) })
}

type recordCounterTx struct {
	storage.Tx
	s recordCounter
}

func (t recordCounterTx) ListWorks() ([]domain.Work, error) {
	works, err := t.Tx.ListWorks()
	*t.s.read += len(works)
	return works, err
}

func (t recordCounterTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	if t.s.unqueried {
		all, err := t.ListWorks()
		page, _ := storage.SelectWorks(all, q)
		return page, err
	}
	works, err := t.Tx.QueryWorks(q)
	*t.s.read += len(works)
	return works, err
}

func (t recordCounterTx) Work(id domain.ID) (domain.Work, error) {
	*t.s.read++
	return t.Tx.Work(id)
}

func (t recordCounterTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	xs, err := t.Tx.ListExecutions(work)
	*t.s.read += len(xs)
	return xs, err
}

// A projection pass reads the Work of its scope that is live or changed
// since its cursor, not every Work ever made: once 40 finished issues are
// projected, a pass reads the one live issue's records, however many
// finished ones the store holds (#707). Work that finishes later is still
// projected, once. The control, a store answering every query from the
// whole list, projects the same and fails the bound.
func TestGitHubProjectionPassReadsTheLiveAndChanged(t *testing.T) {
	for _, unqueried := range []bool{false, true} {
		e := newGitHubEnv(t)
		read := 0
		p, err := gh.NewProjector(gh.ProjectorOptions{Store: recordCounter{Store: e.store, read: &read, unqueried: unqueried}, Client: e.client, Settings: e.settings,
			Now: e.clock.Now, SearchDelay: 30 * time.Second, Writers: e.writers, Scope: ghScope})
		if err != nil {
			t.Fatal(err)
		}
		e.projector = p
		var finished []int
		for i := range 40 {
			finished = append(finished, e.fake.OpenIssue("Finished "+strconv.Itoa(i), "", ghAlice))
		}
		live := e.fake.OpenIssue("Live", "", ghAlice)
		last := e.fake.OpenIssue("Finishes later", "", ghAlice)
		e.reconcile()
		e.route()
		for _, n := range finished {
			w, _ := e.workFor("issue/" + strconv.Itoa(n))
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkCompleted, nil)
		}
		lw, _ := e.workFor("issue/" + strconv.Itoa(live))
		turn := e.startAttempt(lw.ID)
		e.clock.Add(time.Second)
		for range 3 {
			e.converge()
		}
		if !equal(e.fake.Labels(finished[0]), "might-be-done") || !equal(e.fake.Labels(live), "agent-in-progress") {
			t.Fatalf("projection: finished %v live %v", e.fake.Labels(finished[0]), e.fake.Labels(live))
		}
		// The cursor stays a lag behind the latest change it read, so it
		// passes the settled Work once a later change comes: here the live
		// Work's turn ending.
		e.clock.Add(2 * storage.ChangeLag)
		e.finishAttempt(turn, domain.WorkWaiting, nil)
		e.converge()
		read = 0
		e.converge()
		// The live issue and the one still ready, each with its attempts.
		if bound := 4; unqueried == (read <= bound) {
			t.Fatalf("unqueried %v: a settled pass read %d records, bound %d", unqueried, read, bound)
		}
		lastWork, _ := e.workFor("issue/" + strconv.Itoa(last))
		e.finishAttempt(e.startAttempt(lastWork.ID), domain.WorkCompleted, nil)
		e.clock.Add(time.Second)
		e.converge()
		if !equal(e.fake.Labels(last), "might-be-done") {
			t.Fatalf("unqueried %v: Work finished after the cursor moved: %v", unqueried, e.fake.Labels(last))
		}
	}
}

// TestGitHubCommentEditedBeforeItIsSeenIsInput: with no push delivery, a
// comment whose author fixes a typo before the next reconcile reaches the
// agent, once, and is acknowledged; an edit of one already seen does not, nor
// an original that arrives after its edit. An
// edited comment asks for no action, since its author may not be its editor.
func TestGitHubCommentEditedBeforeItIsSeenIsInput(t *testing.T) {
	e := newGitHubEnv(t)
	fk := e.fake
	acts := 0
	e.act = func(context.Context, extension.ActRequest) (extension.ActResult, error) {
		acts++
		return extension.ActResult{Added: true}, nil
	}
	n := fk.OpenIssue("Header", "", ghAlice)
	e.reconcile()
	e.route()
	w, ok := e.workFor("issue/" + strconv.Itoa(n))
	if !ok {
		t.Fatal("the issue was not claimed")
	}
	heard := func(want int) {
		t.Helper()
		e.reconcile()
		e.route()
		got := 0
		for _, typ := range e.queued(w.ID) {
			if typ == gh.TypeCommentHuman {
				got++
			}
		}
		if got != want {
			t.Fatalf("%d comments reached the agent, want %d", got, want)
		}
	}
	early := fk.AddComment(n, ghAlice, "make it bleu")
	e.clock.Add(time.Minute)
	fk.EditComment(early, "/answer approve")
	heard(1)
	e.converge()
	if acts != 0 || fk.Reactions(early)["+1"] != 1 {
		t.Fatalf("an edited comment: %d acts, reactions %v", acts, fk.Reactions(early))
	}
	e.clock.Add(time.Minute)
	fk.EditComment(early, "make it dark blue")
	heard(1)
	seen := fk.AddComment(n, ghAlice, "and bold")
	heard(2)
	e.clock.Add(time.Minute)
	fk.EditComment(seen, "and bolder")
	heard(2)

	// The original's webhook arrives after its edit was accepted.
	late := fk.AddComment(n, ghAlice, "/answer aprove")
	original := fk.CommentHook("created", late)
	e.clock.Add(time.Minute)
	fk.EditComment(late, "approve it")
	heard(3)
	if code := e.deliver("issue_comment", "late", original); code != http.StatusAccepted {
		t.Fatalf("the late webhook: %d", code)
	}
	heard(3)
	e.converge()
	if acts != 0 {
		t.Fatalf("a comment's superseded original asked for %d acts", acts)
	}

	// A comment on a PR nobody linked is new to the issue it is linked to.
	pr := fk.OpenPull("Fix it", "", "fix", "aaa1111", ghAlice)
	moved := fk.AddComment(pr, ghAlice, "see the header too")
	heard(3)
	e.clock.Add(time.Minute)
	fk.DescribePull(pr, "Closes #"+strconv.Itoa(n))
	heard(4)
	e.clock.Add(time.Minute)
	fk.EditComment(moved, "see the footer too")
	heard(4)
}
