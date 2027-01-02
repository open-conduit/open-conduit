package linear_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/linear"
	"github.com/open-conduit/open-conduit/extensions/linear/lineartest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// memory is a store of what the tools and the projector read and write. A
// transaction that fails leaves it as it was.
type memory struct {
	mu     sync.Mutex
	kv     map[string][]byte
	works  []domain.Work
	runs   []domain.Execution
	scopes []domain.Scope
}

type memoryTx struct {
	storage.Tx
	m  *memory
	kv map[string][]byte
}

func (m *memory) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	tx := memoryTx{m: m, kv: maps.Clone(m.kv)}
	if err := fn(tx); err != nil {
		return err
	}
	m.kv = tx.kv
	return nil
}

func (t memoryTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.kv[ns+"|"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}
func (t memoryTx) Put(ns, key string, v []byte) error { t.kv[ns+"|"+key] = v; return nil }
func (t memoryTx) Delete(ns, key string) error        { delete(t.kv, ns+"|"+key); return nil }
func (t memoryTx) List(ns, prefix string) (out []storage.Entry, err error) {
	for _, k := range slices.Sorted(maps.Keys(t.kv)) {
		if key, ok := strings.CutPrefix(k, ns+"|"); ok && strings.HasPrefix(key, prefix) {
			out = append(out, storage.Entry{Key: key, Value: t.kv[k]})
		}
	}
	return out, nil
}
func (t memoryTx) Work(id domain.ID) (domain.Work, error) {
	for _, w := range t.m.works {
		if w.ID == id {
			return w, nil
		}
	}
	return domain.Work{}, storage.ErrNotFound
}
func (t memoryTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	works, _ := storage.SelectWorks(t.m.works, q)
	return works, nil
}
func (t memoryTx) ListExecutions(work domain.ID) (out []domain.Execution, err error) {
	for _, x := range t.m.runs {
		if x.WorkID == work {
			out = append(out, x)
		}
	}
	return out, nil
}
func (memoryTx) WorkEvents(domain.ID, uint64, int) ([]domain.AcceptedEvent, error) {
	return nil, nil
}
func (t memoryTx) ListScopes() ([]domain.Scope, error) { return t.m.scopes, nil }
func (t memoryTx) Scope(id domain.ID) (domain.Scope, error) {
	for _, s := range t.m.scopes {
		if s.ID == id {
			return s, nil
		}
	}
	return domain.Scope{}, storage.ErrNotFound
}

// env is the Linear extension over a fake of two teams, each in a scope of its
// own (eng and ops), called by three Works: eng's ENG-1, a job of eng's, and a
// job of a scope with no entry (desk).
type env struct {
	t      *testing.T
	f      *lineartest.Fake
	x      *tracker.Extension
	at     time.Time
	store  *memory
	grants map[string]bool // "file eng ops"
	opened []extension.Opened
	hold   *inproc.HoldStatus // what keeps the Works from starting
}

func newTools(t *testing.T) *env { return newToolsWith(t, "") }

// newToolsWith is newTools with more in each entry's config.
func newToolsWith(t *testing.T, more string) *env {
	t.Helper()
	e := &env{t: t, f: lineartest.New("k", "ENG", "OPS"), x: linear.New(), at: time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC), grants: map[string]bool{}}
	t.Cleanup(e.f.Close)
	now := func() time.Time { return e.at }
	e.f.Now = now
	e.f.AddIssue("ENG", 1, "Header wobbles", "Todo")
	e.f.AddIssue("ENG", 2, "Footer wobbles", "Todo")
	e.f.AddIssue("OPS", 1, "Disk full", "Todo")
	work := func(id, scope string, keys ...domain.CorrelationKey) domain.Work {
		return domain.Work{ID: domain.ID(id), ScopeID: domain.ID(scope), State: domain.WorkRunning, CorrelationKeys: keys, CreatedAt: e.at, UpdatedAt: e.at}
	}
	e.store = &memory{kv: map[string][]byte{}, works: []domain.Work{
		work("issue", "eng", domain.CorrelationKey{Source: "linear/eng", ExternalID: "issue/ENG-1"}), work("job", "eng"), work("desk", "desk")}}
	if err := e.x.Start(context.Background(), inproc.Host{Store: e.store, Now: now,
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{"token": "k"}, nil
		},
		OpenedInTx: func(_ storage.Tx, o extension.Opened) error {
			e.opened = append(e.opened, o)
			return o.Validate()
		},
		Retry: func(_ context.Context, work domain.ID) (inproc.RetryStatus, bool, error) {
			for _, x := range e.store.runs {
				if x.WorkID == work && x.State == domain.ExecutionFailed {
					return inproc.RetryStatus{Execution: x.ID, Blocked: true, Exhausted: true}, true, nil
				}
			}
			return inproc.RetryStatus{}, false, nil
		},
		Hold: func(context.Context, domain.ID) (inproc.HoldStatus, bool, error) {
			if e.hold == nil {
				return inproc.HoldStatus{}, false, nil
			}
			return *e.hold, true, nil
		},
		Authorize: func(kind string, from, to domain.ID) error {
			if e.grants[fmt.Sprint(kind, " ", from, " ", to)] {
				return nil
			}
			return errors.New("not granted")
		}}); err != nil {
		t.Fatal(err)
	}
	conn := &protocol.ConnectionEntry{ID: "linear", Type: linear.Type, Config: json.RawMessage(`{"api_url":"` + e.f.URL() + `"}`), Secrets: []string{"token"}}
	var p protocol.ConfigureParams
	for scope, team := range map[string]string{"eng": "ENG", "ops": "OPS"} {
		config := json.RawMessage(`{"namespace":"linear/` + scope + `","scope":"` + scope + `","teams":["` + team + `"]` + more + `}`)
		p.Entries = append(p.Entries, protocol.ConfigEntry{ScopeID: scope, Type: linear.Type, Name: "issues", Config: config, Connection: conn})
		meta, _ := json.Marshal(map[string]any{"extensions": []any{map[string]any{"type": linear.Type, "config": config}}})
		e.store.scopes = append(e.store.scopes, domain.Scope{ID: domain.ID(scope), Name: strings.ToUpper(scope) + " team", Config: domain.Payload{Data: meta}})
	}
	e.x.Configure(context.Background(), p)
	return e
}

func (e *env) call(work, op, request string, in map[string]any) (map[string]any, error) {
	e.t.Helper()
	w, err := memoryTx{m: e.store}.Work(domain.ID(work))
	if err != nil {
		e.t.Fatal(err)
	}
	data, _ := json.Marshal(in)
	for _, o := range e.x.Registration().Operations {
		if o.Name != linear.Type+op {
			continue
		}
		ctx := extension.WithCallRequestID(context.Background(), request)
		got, err := o.Handler(ctx, extension.Authority{ScopeID: w.ScopeID, WorkID: w.ID, ExecutionID: domain.ID(work + "/1")}, domain.Payload{Data: data})
		if err != nil {
			return nil, err
		}
		var out map[string]any
		return out, errors.Join(json.Unmarshal(got.Data, &out))
	}
	e.t.Fatalf("no operation %s", op)
	return nil, nil
}

func (e *env) must(work, op string, in map[string]any) map[string]any {
	e.t.Helper()
	out, err := e.call(work, op, "", in)
	if err != nil {
		e.t.Fatalf("%s %s %v: %v", work, op, in, err)
	}
	return out
}

func (e *env) refused(code, work, op string, in map[string]any) {
	e.t.Helper()
	_, err := e.call(work, op, "", in)
	var refused *extension.OperationError
	if !errors.As(err, &refused) || refused.Code != code {
		e.t.Errorf("%s %s %v: %v, want %s", work, op, in, err, code)
	}
}

// said are the comments on an issue.
func (e *env) said(key string) []string {
	var out []string
	_, _, comments := e.f.Snapshot(key)
	for _, c := range comments {
		out = append(out, c.Body)
	}
	return out
}

// Work that no Linear issue started uses its own scope's entry: it names the
// issue, and needs no grant. An issue's Work has its own issue by default.
func TestAnyWorkUsesItsScopesTracker(t *testing.T) {
	e := newTools(t)
	if out := e.must("job", tracker.OpIssueList, nil); len(out["issues"].([]any)) != 2 {
		t.Errorf("the job lists %v", out)
	}
	if out := e.must("job", tracker.OpIssueView, map[string]any{"key": "eng-2"}); out["key"] != "ENG-2" || out["reply"] != `call linear.issue.comment {"key": "ENG-2", "body": …}` {
		t.Errorf("the job reads %v", out)
	}
	if out := e.must("issue", tracker.OpIssueView, nil); out["key"] != "ENG-1" || out["reply"] != `call linear.issue.comment {"body": …}` {
		t.Errorf("the issue's own Work reads %v", out)
	}
	e.must("job", tracker.OpIssueComment, map[string]any{"key": "ENG-2", "body": "Seen in the logs."})
	e.must("issue", tracker.OpIssueComment, map[string]any{"body": "On it."})
	if a, b := e.said("ENG-2"), e.said("ENG-1"); len(a) != 1 || !strings.Contains(a[0], "work=job") || len(b) != 1 || !strings.Contains(b[0], "work=issue") {
		t.Errorf("said %q and %q", a, b)
	}
	out := e.must("job", tracker.OpIssueCreate, map[string]any{"title": "Sidebar wobbles"})
	if out["key"] != "ENG-103" || len(e.opened) != 2 || e.opened[1].WorkID != "job" || e.opened[1].ScopeID != "eng" {
		t.Errorf("the job opened %v, declared %+v", out, e.opened)
	}
	if out := e.must("job", tracker.OpContext, nil); out["issue"] != nil || fmt.Sprint(out["keys"]) != "[ENG]" {
		t.Errorf("the job's context is %v", out)
	}
	e.refused("key_required", "job", tracker.OpIssueView, nil)
	e.refused("key_required", "job", tracker.OpIssueComment, map[string]any{"body": "Which?"})
}

// Another scope's tracker needs the operator's grant, checked at each call:
// file_scopes to write there, and that or read_scopes to read.
func TestAnotherScopesTrackerNeedsAGrant(t *testing.T) {
	e := newTools(t)
	type call struct {
		op string
		in map[string]any
	}
	reads := []call{{tracker.OpIssueList, map[string]any{"project": "ops"}}, {tracker.OpIssueView, map[string]any{"project": "OPS team", "key": "OPS-1"}}}
	writes := []call{{tracker.OpIssueComment, map[string]any{"project": "ops", "key": "OPS-1", "body": "Same here."}}, {tracker.OpIssueCreate, map[string]any{"project": "ops", "title": "Disk slow"}}}
	for _, step := range []struct {
		grant       string
		read, write bool
	}{{"", false, false}, {"file ops desk", false, false}, {"read desk ops", true, false}, {"file desk ops", true, true}} {
		e.grants = map[string]bool{step.grant: true}
		for _, kind := range []struct {
			calls []call
			may   bool
		}{{reads, step.read}, {writes, step.write}} {
			for _, c := range kind.calls {
				if kind.may {
					e.must("desk", c.op, c.in)
				} else {
					e.refused("not_allowed", "desk", c.op, c.in)
				}
			}
		}
	}
	if got := e.said("OPS-1"); len(got) != 1 || len(e.f.Issues) != 4 {
		t.Errorf("OPS-1 has %q, and there are %d issues: a refused call wrote", got, len(e.f.Issues))
	}
	// A grant is for that scope's issues, and its own issue isn't one of them.
	e.grants = map[string]bool{"file eng ops": true}
	e.refused("key_required", "issue", tracker.OpIssueView, map[string]any{"project": "ops"})
	e.refused("not_found", "issue", tracker.OpIssueView, map[string]any{"project": "ops", "key": "ENG-1"})
	e.refused("not_found", "issue", tracker.OpIssueView, map[string]any{"key": "OPS-1"})
	e.refused("no_project", "issue", tracker.OpIssueList, map[string]any{"project": "web"})
	e.refused("no_tracker", "desk", tracker.OpIssueList, nil)
}

// What a job files and says is the news of the scope it is in, by that scope's
// own rules: the issue starts Work there, and the comment reaches the Work that
// has the issue, never the one that wrote it.
func TestWhatAJobFilesIsRouted(t *testing.T) {
	e := newTools(t)
	e.grants["file desk eng"] = true
	created := e.must("desk", tracker.OpIssueCreate, map[string]any{"project": "eng", "title": "Sidebar wobbles"})
	e.must("desk", tracker.OpIssueComment, map[string]any{"project": "eng", "key": "ENG-1", "body": "Same here."})
	scope, _ := memoryTx{m: e.store}.Scope("eng")
	owner, _ := memoryTx{m: e.store}.Work("issue")
	author := owner
	author.ID = "desk"
	var started, heard bool
	for _, s := range e.x.Sources() {
		if s.Source.ScopeID != "eng" {
			continue
		}
		snap, err := s.Ingress.Reconcile(context.Background(), extension.Scan{Source: s.Source})
		if err != nil {
			t.Fatal(err)
		}
		route := func(o extension.Observation, w *domain.Work) extension.RouteDecision {
			d, err := e.x.Routes()[linear.Type].Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: o.Event}, Scope: scope, Work: w})
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
		for _, o := range snap.Observations {
			switch {
			case o.Event.CorrelationKey.ExternalID == "issue/"+created["key"].(string):
				started = route(o, nil).Match
			case o.Event.Type == "linear.comment.agent":
				d := route(o, &owner)
				heard = d.Match && d.Deliver == extension.DeliverRoute && route(o, &author).Deliver == extension.DeliverNone
			}
		}
	}
	if !started || !heard {
		t.Errorf("the new issue starts Work: %v; the comment reaches the issue's Work alone: %v", started, heard)
	}
}

// A write to another scope's tracker keeps to the write contract, as one to the
// Work's own issue does (integration's TestTrackerWritesConformance).
func TestWritesElsewhereConformance(t *testing.T) {
	const reason = "Body is too long"
	for op, in := range map[string]map[string]any{
		tracker.OpIssueComment: {"project": "ops", "key": "OPS-1", "body": "Same here."},
		tracker.OpIssueCreate:  {"project": "ops", "title": "Disk slow"},
	} {
		t.Run(op, func(t *testing.T) {
			conformance.RunWrites(t, func() conformance.WriteFixture {
				e := newTools(t)
				e.grants["file desk ops"] = true
				before := len(e.f.Issues)
				return conformance.WriteFixture{Reason: reason,
					Call: func() error { _, err := e.call("desk", op, "one", in); return err },
					Made: func() int { return len(e.said("OPS-1")) + len(e.f.Issues) - before },
					Answer: func(a conformance.WriteAnswer) {
						e.f.LoseWrite = a.Lost
						if !a.Lost {
							e.f.RefuseWrite, e.f.WriteReason = a.Status, reason
						}
					},
					Settle: func() error {
						e.at = e.at.Add(time.Minute)
						return e.x.Tasks()[0].Run(context.Background())
					}}
			})
		})
	}
}

// The comment left when an agent stops for good is the entry's for why it did,
// else its text, and so is the one that says what it waits for, which text
// never replaces.
func TestFailureCommentByReason(t *testing.T) {
	const own = `,"failure_comment":{"text":"Ask in #web.","reasons":{"auth":"The model key was refused.","secret_unavailable":"No model is connected yet."}}`
	secret := &inproc.HoldStatus{Kind: inproc.HoldSecret, Reason: "The secret model-key isn't stored yet."}
	for _, c := range []struct {
		name, config, reason string
		hold                 *inproc.HoldStatus
		want                 string
	}{
		{"its reason's", own, "auth", nil, "The model key was refused."},
		{"another reason", own, "no_credit", nil, "Ask in #web."},
		{"no reason", own, "", nil, "Ask in #web."},
		{"nothing of the entry's", "", "auth", nil, tracker.StoppedNotice},
		{"waits, its reason's", own, "", secret, "No model is connected yet."},
		{"waits, text alone", `,"failure_comment":{"text":"Ask in #web."}`, "", secret, secret.Reason + tracker.WaitingNotice},
	} {
		e := newToolsWith(t, c.config)
		pass := func() {
			t.Helper()
			if err := e.x.Tasks()[0].Run(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		pass() // what stopped before the first isn't commented on
		e.at = e.at.Add(time.Minute)
		e.store.works[0].State, e.store.works[0].UpdatedAt = domain.WorkReady, e.at
		run := domain.Execution{ID: "issue/1", WorkID: "issue", Attempt: 1, State: domain.ExecutionFailed, UpdatedAt: e.at}
		if c.hold != nil {
			held := *c.hold
			held.At = e.at
			run.State, e.hold = domain.ExecutionCancelled, &held
		} else {
			outcome := domain.FailedOutcome(c.reason, "it broke")
			run.Outcome = &outcome
		}
		e.store.runs = []domain.Execution{run}
		pass()
		pass()
		if got := e.said("ENG-1"); len(got) != 1 || !strings.HasPrefix(got[0], c.want) {
			t.Errorf("%s: said %q, want %q", c.name, got, c.want)
		}
	}
}
