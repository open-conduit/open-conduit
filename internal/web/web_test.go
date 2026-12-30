package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

type invoked struct {
	target           client.ActionTarget
	provider, id, in string
}

type fake struct {
	flows map[string]client.WorkFlow
	// usage is what the turns used, by day, and usageErr why it can't be read.
	usage     []client.UsageDay
	usageWork []client.UsageWork
	usageRuns []client.UsageRun
	usageErr  error
	// budgets are the limits the daemon says are on it.
	budgets []client.UsageBudget
	// aheadOf is what a release says it passes.
	aheadOf int
	// recordScopes records every scope list, with the subject it was for.
	recordScopes bool
	runs         []client.Run
	work         map[string]client.Work
	waits        []client.Wait
	actions      map[string][]client.Action
	panels       map[string][]client.Panel
	scopes       []client.Scope
	config       *client.Config
	live         map[string]client.LiveRun
	content      map[string]string

	events  []client.Event
	health  *client.Health
	trace   *client.RouteTrace
	samples map[string][]client.RouteSample

	healthErr error
	// old is a daemon from before the list forms (#124); noRuns one from
	// before the Work list's runs and query (#544).
	old    bool
	noRuns bool
	// unsupported is a daemon whose executors have no live output.
	unsupported bool
	// refuse are the list calls, as calls records them, the daemon fails.
	refuse map[string]bool
	// runtimeReads counts WorkRuntime reads (holds runs them concurrently).
	runtimeReads atomic.Int32
	invoked      []invoked
	controls     []string
	calls        []string
	// actions: the reason each control was sent with.
	reasons   []string
	traced    []string
	withCalls int

	// Extension pages, a session's candidate and what applying it does.
	pages        []client.ExtensionPage
	titles       []client.ExtensionTitle
	candidate    *client.ConfigCandidate
	opening      string
	applyErr     error
	applied      []string
	doctor       *client.Doctor
	doctorCalled int
	// operable are the scopes the caller may operate (may=operate); noMay is
	// a daemon from before that filter. created is each Work created, by
	// Idempotency-Key, with the subject it was asked as; createErr is the
	// daemon's refusal.
	operable  []client.Scope
	noMay     bool
	created   map[string]createdWork
	createErr error
	// lostAnswer makes the next create and then fails it as a timeout.
	lostAnswer bool
	// The admin pages: adminRefused is the daemon refusing the caller's role.
	adminRefused bool
	invokeErr    error
	secrets      []client.Secret
	defaultStore string
	stored       []string
	removed      []string
	operators    []client.Operator
	issued       []client.OperatorRequest
	revoked      []string
	// installed are the releases the daemon was asked to install, each
	// with the subject it was asked as ("" for the view's own credential);
	// installErr is the daemon's refusal.
	installed  []string
	installErr error
	// installing, when set, is called while the daemon installs.
	installing func(context.Context)
	// runReads are the work_id each runs list was read for; runs are read
	// concurrently, so rmu guards it.
	rmu      sync.Mutex
	runReads []string
}

func (f *fake) Runs(_ context.Context, q url.Values) (client.Page[client.Run], error) {
	f.rmu.Lock()
	f.runReads = append(f.runReads, q.Get("work_id"))
	f.rmu.Unlock()
	var out []client.Run
	for _, r := range f.runs {
		if (q.Get("state") == "" || q.Get("state") == r.State) && (q.Get("work_id") == "" || q.Get("work_id") == r.WorkID) {
			out = append(out, r)
		}
	}
	// Pages like the daemon: oldest first, limit at a time, the cursor the
	// offset of the next page.
	from, _ := strconv.Atoi(q.Get("cursor"))
	out = out[min(from, len(out)):]
	if n, _ := strconv.Atoi(q.Get("limit")); n > 0 && n < len(out) {
		return client.Page[client.Run]{Items: out[:n], NextCursor: strconv.Itoa(from + n)}, nil
	}
	return client.Page[client.Run]{Items: out}, nil
}
func (f *fake) Run(_ context.Context, id string) (client.Run, error) {
	for _, r := range f.runs {
		if r.ID == id {
			return r, nil
		}
	}
	return client.Run{}, &client.Error{Status: 404, Code: "not_found", Message: "no run"}
}
func (f *fake) ArtifactContent(_ context.Context, id, _ string, w io.Writer) error {
	_, err := io.WriteString(w, f.content[id])
	return err
}
func (f *fake) RunLive(_ context.Context, id string, _ int64) (client.LiveRun, error) {
	if f.unsupported {
		return client.LiveRun{}, &client.Error{Status: 422, Code: "live_unsupported"}
	}
	if l, ok := f.live[id]; ok {
		return l, nil
	}
	return client.LiveRun{}, &client.Error{Status: 409, Code: "not_live"}
}
func (f *fake) Work(_ context.Context, id string) (client.Work, error) {
	if w, ok := f.work[id]; ok {
		return w, nil
	}
	return client.Work{}, &client.Error{Status: 404, Code: "not_found"}
}
func (f *fake) WorkRuntime(_ context.Context, id string) (client.Work, error) {
	f.runtimeReads.Add(1)
	if f.old {
		return client.Work{}, &client.Error{Status: 400, Code: "invalid_filter"}
	}
	w, ok := f.work[id]
	if !ok {
		return client.Work{}, &client.Error{Status: 404, Code: "not_found"}
	}
	var own []client.Annotation
	for _, a := range w.Annotations {
		if a.Source == "runtime" {
			own = append(own, a)
		}
	}
	w.Annotations = own
	return w, nil
}
func (f *fake) Waits(_ context.Context, q url.Values) (client.Page[client.Wait], error) {
	var out []client.Wait
	for _, w := range f.waits {
		if q.Get("work_id") == "" || w.WorkID == "" || q.Get("work_id") == w.WorkID {
			out = append(out, w)
		}
	}
	return client.Page[client.Wait]{Items: out}, nil
}
func (f *fake) Scopes(ctx context.Context, q url.Values) (client.Page[client.Scope], error) {
	if _, token := client.SubjectFrom(ctx); token != "" || f.recordScopes {
		f.record("scopes as " + token)
	}
	if q.Get("may") != "" {
		// Like the daemon: only the scopes the caller may use the role in.
		if f.noMay {
			return client.Page[client.Scope]{}, &client.Error{Status: 400, Code: "invalid_filter", Message: "unknown or repeated query parameter"}
		}
		if q.Get("may") != "operate" {
			return client.Page[client.Scope]{}, nil
		}
		return client.Page[client.Scope]{Items: f.operable}, nil
	}
	return client.Page[client.Scope]{Items: f.scopes}, nil
}
func (f *fake) Config(context.Context) (client.Config, error) {
	if f.config == nil {
		return client.Config{}, &client.Error{Status: 404, Code: "not_found"}
	}
	return *f.config, nil
}
func (f *fake) control(name, id, revision string) (client.ControlResult, error) {
	f.controls = append(f.controls, name+" "+id+"@"+revision)
	return client.ControlResult{EventID: "evt_" + name}, nil
}
func (f *fake) CancelExecution(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	return f.control("cancel-execution", id, rev)
}
func (f *fake) SkipEvent(_ context.Context, id, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	return f.control("skip-event", id, "")
}
func (f *fake) RerouteEvent(_ context.Context, id, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	res, err := f.control("reroute-event", id, "")
	res.RoutedEventID = id + "-copy"
	return res, err
}
func (f *fake) CancelWork(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	return f.control("cancel", id, rev)
}
func (f *fake) RetryWork(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	return f.control("retry", id, rev)
}
func (f *fake) HoldWork(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	return f.control("hold", id, rev)
}
func (f *fake) InterruptWork(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	return f.control("interrupt", id, rev)
}
func (f *fake) ReleaseWork(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	f.reasons = append(f.reasons, reason)
	res, err := f.control("release", id, rev)
	res.AheadOf = f.aheadOf
	return res, err
}
func (f *fake) Actions(_ context.Context, t client.ActionTarget) ([]client.Action, error) {
	return f.actions[t.WorkID+t.ScopeID], nil
}
func (f *fake) Panels(_ context.Context, t client.ActionTarget) ([]client.Panel, error) {
	if f.panels == nil {
		return nil, &client.Error{Status: 404, Code: "not_found"}
	}
	return f.panels[t.WorkID+t.ScopeID], nil
}
func (f *fake) InvokeAction(ctx context.Context, t client.ActionTarget, provider, id, input, key string) (client.ActionResult, error) {
	return f.InvokeActionOpening(ctx, t, provider, id, input, "", key)
}
func (f *fake) InvokeActionOpening(_ context.Context, t client.ActionTarget, provider, id, input, opening, _ string) (client.ActionResult, error) {
	f.invoked = append(f.invoked, invoked{t, provider, id, input})
	f.opening = opening
	if f.invokeErr != nil {
		return client.ActionResult{}, f.invokeErr
	}
	return client.ActionResult{Event: client.Event{ID: "evt_answer"}, Message: "answered"}, nil
}

func run(id, work, state, created string) client.Run {
	r := client.Run{WorkKind: "github.issue", WorkState: "active"}
	r.ID, r.WorkID, r.State, r.Revision, r.CreatedAt = id, work, state, "3", created
	return r
}

func newFake() *fake {
	parked := run("exe_2", "wrk_1", "parked", "2026-10-28T01:00:00Z")
	parked.Attempt = 2
	done := run("exe_1", "wrk_1", "completed", "2026-10-28T00:00:00Z")
	done.Attempt = 1
	done.Artifacts = []client.Artifact{{ID: "art_log", MediaType: "text/plain", Size: 5}}
	return &fake{
		runs: []client.Run{done, parked, run("exe_3", "wrk_2", "running", "2026-10-28T02:00:00Z")},
		work: map[string]client.Work{
			"wrk_1": {ID: "wrk_1", State: "active", Revision: "7", Annotations: []client.Annotation{{Source: "github", Name: "issue", Value: "open-conduit/open-conduit#88"}}},
			"wrk_2": {ID: "wrk_2", State: "active", Revision: "2", Hold: &client.Hold{Reason: "busy"}, Annotations: []client.Annotation{{Source: "human", Name: "question", Value: "<script>alert(1)</script>"}}},
		},
		actions: map[string][]client.Action{
			"wrk_1":   {{Provider: "human", ID: "answer", Label: "Answer the agent's question", Prompt: "your answer", Awaited: true}},
			"scope_a": {{Provider: "github", ID: "claim", Label: "Claim an issue", Prompt: "issue number"}},
		},
		scopes:  []client.Scope{{ID: "scope_a", Name: "Open Conduit", Enabled: true}},
		live:    map[string]client.LiveRun{"exe_3": {RunID: "exe_3", Outputs: []client.LiveOutput{{Name: "stdout", MediaType: "text/plain", Content: "working…"}}}},
		content: map[string]string{"art_log": "done\n"},
	}
}

const addr = "127.0.0.1:7420"

func setup(t *testing.T) (*fake, *Server, http.Handler) {
	t.Helper()
	f := newFake()
	s, err := New(f, Options{Addr: addr, NewKey: func() string { return "k" }, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return f, s, s.Handler(addr)
}

func do(h http.Handler, method, target string, form url.Values, signedIn *Server) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	req.Host = "open-conduit.localhost:7420"
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if signedIn != nil {
		session := testSession(signedIn)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
		if form != nil && form.Get("csrf") == signedIn.csrf {
			// A test's form carries the process's secret: post it as the
			// token this session's pages show.
			form.Set("csrf", signedIn.sessionToken(session))
			req.Body = io.NopCloser(strings.NewReader(form.Encode()))
			req.ContentLength = int64(len(form.Encode()))
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestNewRefusesNonLoopback(t *testing.T) {
	for _, a := range []string{"0.0.0.0:7420", "192.168.1.4:80", ":7420", "example.com:80", "7420"} {
		if _, err := New(newFake(), Options{Addr: a}); err == nil {
			t.Errorf("%s: accepted", a)
		}
	}
	for _, a := range []string{"127.0.0.1:0", "localhost:7420", "[::1]:7420"} {
		if _, err := New(newFake(), Options{Addr: a}); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
	if _, err := New(newFake(), Options{Host: "evil.com:80"}); err == nil {
		t.Error("host with a port accepted")
	}
}

func TestSignInAndHostCheck(t *testing.T) {
	_, s, h := setup(t)
	if w := do(h, "GET", "/", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned: %d", w.Code)
	}
	if w := do(h, "GET", "/login?token=wrong", nil, nil); w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 0 {
		t.Fatalf("wrong token: %d", w.Code)
	}
	w := do(h, "GET", "/login?token="+s.login, nil, nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("login: %d %s", w.Code, w.Header().Get("Location"))
	}
	c := w.Result().Cookies()
	if len(c) != 1 || c[0].Domain != "" || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie: %+v", c)
	}
	if w.Header().Get("Referrer-Policy") != "same-origin" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("headers: %v", w.Header())
	}
	// A rebound DNS name reaches the listener but is refused, signed in or
	// not. Bare localhost is another server's (port 80), not ours.
	for _, host := range []string{"attacker.example:7420", "attacker.example", "localhost"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = host
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.newSession()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Fatalf("foreign host %s: %d", host, rec.Code)
		}
	}
	// The view's own name arrives bare through a reverse proxy on 443.
	for _, host := range []string{"localhost:7420", addr, "open-conduit.localhost"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = host
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.newSession()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", host, rec.Code)
		}
	}
	// Signed in through an HTTPS proxy, the cookie must never go out over
	// plain HTTP; signed in locally, it stays as it was.
	for host, secure := range map[string]bool{"open-conduit.localhost": true, "open-conduit.localhost:7420": false} {
		req := httptest.NewRequest("GET", "/login?token="+s.login, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		c := rec.Result().Cookies()
		if rec.Code != http.StatusSeeOther || len(c) != 1 || c[0].Secure != secure {
			t.Fatalf("%s: %d %+v", host, rec.Code, c)
		}
	}
	if urls := s.LoginURLs(addr); urls[0] != "http://open-conduit.localhost:7420/login?token="+s.login || urls[1] != "http://"+addr+"/login?token="+s.login {
		t.Fatalf("login urls: %v", urls)
	}
}

func TestChangesNeedCSRFAndSameOrigin(t *testing.T) {
	f, s, h := setup(t)
	form := url.Values{"work": {"wrk_1"}, "provider": {"human"}, "action": {"answer"}, "label": {"Answer"}, "input": {" option 2 "}, "back": {"/run?id=exe_2"}}
	if w := do(h, "POST", "/actions", form, s); w.Code != http.StatusForbidden {
		t.Fatalf("no csrf: %d", w.Code)
	}
	form.Set("csrf", s.sessionToken(testSession(s)))
	if w := do(h, "POST", "/actions", form, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("not signed in: %d", w.Code)
	}
	req := httptest.NewRequest("POST", "/actions", strings.NewReader(form.Encode()))
	req.Host = "open-conduit.localhost:7420"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://attacker.example")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(s)})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || len(f.invoked) != 0 {
		t.Fatalf("cross origin: %d %v", rec.Code, f.invoked)
	}

	// The view's own pages send their origin with a post.
	req = httptest.NewRequest("POST", "/actions", strings.NewReader(form.Encode()))
	req.Host = "open-conduit.localhost:7420"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://open-conduit.localhost:7420")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(s)})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("same origin: %d %s", rec.Code, rec.Body)
	}
	f.invoked = nil

	// So do they through a TLS reverse proxy that passes Host through.
	req = httptest.NewRequest("POST", "/actions", strings.NewReader(form.Encode()))
	req.Host = "open-conduit.localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://open-conduit.localhost")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(s)})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("proxied same origin: %d %s", rec.Code, rec.Body)
	}
	f.invoked = nil

	w := do(h, "POST", "/actions", form, s)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/run?id=exe_2" {
		t.Fatalf("invoke: %d %s", w.Code, w.Header().Get("Location"))
	}
	if len(f.invoked) != 1 || f.invoked[0] != (invoked{client.ActionTarget{WorkID: "wrk_1"}, "human", "answer", "option 2"}) {
		t.Fatalf("invoked: %+v", f.invoked)
	}
	// The outcome shows once on the page it returns to.
	req = httptest.NewRequest("GET", "/work?id=wrk_1", nil)
	req.Host = "open-conduit.localhost:7420"
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(s)})
	for _, c := range w.Result().Cookies() {
		req.AddCookie(c)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if b := rec.Body.String(); !strings.Contains(b, `<div class="toast-text">answered</div>`) || !strings.Contains(b, "event evt_answer") || !strings.Contains(b, "POST /v1/work/wrk_1/actions/human/answer") {
		t.Fatalf("flash not shown:\n%s", b)
	}

	// A scope action, and a back that would leave the view goes home.
	w = do(h, "POST", "/actions", url.Values{"csrf": {s.csrf}, "scope": {"scope_a"}, "provider": {"github"}, "action": {"claim"}, "input": {"12"}, "back": {"//attacker.example/"}}, s)
	if w.Header().Get("Location") != "/" || f.invoked[1].target.ScopeID != "scope_a" {
		t.Fatalf("scope action: %s %+v", w.Header().Get("Location"), f.invoked)
	}
	if w := do(h, "POST", "/actions", url.Values{"csrf": {s.csrf}, "provider": {"x"}}, s); w.Code != http.StatusBadRequest {
		t.Fatalf("no target: %d", w.Code)
	}

	// Every control needs the token and the view's own origin.
	f.controls = nil
	for _, path := range []string{"/work/hold", "/work/release", "/work/retry", "/work/cancel", "/work/wake", "/work/rebind", "/run/cancel", "/events/skip", "/events/reroute"} {
		form := url.Values{"work": {"wrk_1"}, "run": {"exe_2"}, "event": {"evt_1"}, "type": {"x.y"}, "binding": {"b"}}
		if w := do(h, "POST", path, form, s); w.Code != http.StatusForbidden {
			t.Fatalf("%s without csrf: %d", path, w.Code)
		}
		form.Set("csrf", s.csrf)
		req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
		req.Host = "open-conduit.localhost:7420"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://attacker.example")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(s)})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s cross origin: %d", path, rec.Code)
		}
	}
	if len(f.controls) != 0 {
		t.Fatalf("refused changes reached the daemon: %v", f.controls)
	}
}

func TestControlsUseCurrentRevision(t *testing.T) {
	f, s, h := setup(t)
	for _, c := range []string{"retry", "hold", "release", "cancel", "interrupt"} {
		if w := do(h, "POST", "/work/"+c, url.Values{"csrf": {s.csrf}, "work": {"wrk_1"}}, s); w.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d", c, w.Code)
		}
	}
	do(h, "POST", "/run/cancel", url.Values{"csrf": {s.csrf}, "run": {"exe_2"}}, s)
	want := []string{"retry wrk_1@7", "hold wrk_1@7", "release wrk_1@7", "cancel wrk_1@7", "interrupt wrk_1@7", "cancel-execution exe_2@3"}
	if strings.Join(f.controls, ",") != strings.Join(want, ",") {
		t.Fatalf("controls: %v", f.controls)
	}
	if w := do(h, "POST", "/work/delete", url.Values{"csrf": {s.csrf}}, s); w.Code != 404 {
		t.Fatalf("unknown control: %d", w.Code)
	}
}

func TestOutputLiveAndArtifact(t *testing.T) {
	_, s, h := setup(t)
	var o output
	if err := json.Unmarshal(do(h, "GET", "/output?run=exe_3&format=json", nil, s).Body.Bytes(), &o); err != nil {
		t.Fatal(err)
	}
	if !o.Live || o.Text != "working…" {
		t.Fatalf("live: %+v", o)
	}
	body := do(h, "GET", "/output?run=exe_3", nil, s).Body.String()
	if !strings.Contains(body, `data-follow="/output?run=exe_3&amp;pick=log&amp;format=json"`) {
		t.Fatalf("live page should follow:\n%s", body)
	}
	body = do(h, "GET", "/output?run=exe_1&pick=log", nil, s).Body.String()
	if !strings.Contains(body, "done\n</pre>") || strings.Contains(body, "data-follow") {
		t.Fatalf("artifact:\n%s", body)
	}
	if body := do(h, "GET", "/output?run=exe_1&pick=transcript", nil, s).Body.String(); !strings.Contains(body, "run has no transcript") {
		t.Fatal("missing transcript should say so")
	}
}

func TestServePrintsLoginAndStops(t *testing.T) {
	s, err := New(newFake(), Options{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, l, &out) }()
	login := "http://" + l.Addr().String() + "/login?token=" + s.login
	jar := &cookieJar{}
	c := &http.Client{Jar: jar}
	var res *http.Response
	for i := 0; i < 50; i++ {
		if res, err = c.Get(login); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || res.Request.URL.Path != "/" {
		t.Fatalf("login then list: %d %s", res.StatusCode, res.Request.URL)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), login) || !strings.Contains(out.String(), "open-conduit.localhost:") {
		t.Fatalf("output: %s", out.String())
	}
}

// cookieJar is a minimal single-host jar.
type cookieJar struct{ cookies []*http.Cookie }

func (j *cookieJar) SetCookies(_ *url.URL, cs []*http.Cookie) { j.cookies = append(j.cookies, cs...) }
func (j *cookieJar) Cookies(*url.URL) []*http.Cookie          { return j.cookies }

// sessionToken is the form token the pages of the session cookie value
// signs show.
func (s *Server) sessionToken(cookie string) string {
	v, ok := decodeSession(s.sess, cookie, s.opts.Now())
	if !ok {
		panic("undecodable test session")
	}
	return sessionMAC(s.csrf, "form."+v.nonce)
}

// testSessions are each test Server's one browser session, so a test's
// requests are one person's, as a browser's are.
var testSessions sync.Map

// testSession is s's test browser's session cookie value.
func testSession(s *Server) string {
	v, _ := testSessions.LoadOrStore(s, s.newSession())
	return v.(string)
}

// testNonce is the nonce of s's test browser's session.
func testNonce(s *Server) string {
	v, _ := decodeSession(s.sess, testSession(s), s.opts.Now())
	return v.nonce
}

// TestActsForTheSignedInPerson: behind a sign-in proxy that passes each
// person's credential, a request needs nothing else (no session of the
// view's own), every call acts for that person, and the view caches no
// one's reads for another.
func TestActsForTheSignedInPerson(t *testing.T) {
	if _, err := New(newFake(), Options{Addr: addr, SubjectHeader: "X-Token: x"}); err == nil {
		t.Fatal("a subject header that isn't a header name was accepted")
	}
	f := newFake()
	f.recordScopes = true
	s, err := New(f, Options{Addr: addr, SubjectHeader: "X-Forwarded-Access-Token", Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(addr)
	as := func(token string, target ...string) *httptest.ResponseRecorder {
		path := "/"
		if len(target) > 0 {
			path = target[0]
		}
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "open-conduit.localhost:7420"
		if token != "" {
			req.Header.Set("X-Forwarded-Access-Token", token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := as(""); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "X-Forwarded-Access-Token") {
		t.Fatalf("no credential from the proxy: %d %s", w.Code, w.Body)
	}
	if len(f.calls) != 0 {
		t.Fatalf("called the daemon for no one: %v", f.calls)
	}
	for _, token := range []string{"tok-alice", "tok-bob"} {
		f.calls = nil
		if w := as(token); w.Code != http.StatusOK {
			t.Fatalf("%s: %d", token, w.Code)
		}
		// The Work page's controls read the scope's bindings, and the
		// runs page labels sources, both as the person.
		if w := as(token, "/work?id=wrk_1"); w.Code != http.StatusOK {
			t.Fatalf("%s's Work page: %d", token, w.Code)
		}
		if !slices.Contains(f.calls, "scopes as "+token) {
			t.Fatalf("%s's Work page never read the scope's bindings as them: %v", token, f.calls)
		}
		works := 0
		for _, c := range f.calls {
			if strings.HasPrefix(c, "as ") && c != "as "+token {
				t.Fatalf("%s's page called as %s", token, c)
			}
			if strings.HasPrefix(c, "works") {
				works++
			}
		}
		for _, c := range f.calls {
			if (strings.HasPrefix(c, "extensions as") || strings.HasPrefix(c, "scopes as")) && !strings.HasSuffix(c, " as "+token) {
				t.Fatalf("%s's page read the extensions as %q", token, c)
			}
		}
		if !slices.Contains(f.calls, "extensions as "+token) {
			t.Fatalf("%s's page never labelled a source as them: %v", token, f.calls)
		}
		if !slices.Contains(f.calls, "as "+token) || works == 0 {
			t.Fatalf("%s's page: %v", token, f.calls)
		}
	}
	// What one person read is never what another is shown.
	f.calls = nil
	for _, token := range []string{"tok-alice", "tok-bob"} {
		ctx := client.WithSubjectToken(context.Background(), token)
		s.cachedWorld(ctx, false)
		if _, err := s.closedFacets(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reads := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "works") || strings.HasPrefix(c, "facets") {
			reads++
		}
	}
	if reads < 4 {
		t.Fatalf("a cached read served another person: %v", f.calls)
	}
}

// proxyBrowser opens h's front page as a browser behind a sign-in proxy
// passing token, as the first thing it does, and returns the nonce cookie
// the view gave it and the form token its pages carry.
func proxyBrowser(t *testing.T, s *Server, h http.Handler, token string) (*http.Cookie, string) {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "open-conduit.localhost:7420"
	req.Header.Set(s.opts.SubjectHeader, token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("first visit as %s: %d %s", token, w.Code, w.Body)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == browserCookie {
			if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("browser cookie %+v", c)
			}
			csrf := sessionMAC(s.csrf, "form."+c.Value)
			if !strings.Contains(w.Body.String(), csrf) {
				t.Fatal("the page carries no form token for its browser")
			}
			return &http.Cookie{Name: c.Name, Value: c.Value}, csrf
		}
	}
	t.Fatalf("no browser cookie on a first visit: %v", w.Header()["Set-Cookie"])
	return nil, ""
}

func proxyPost(h http.Handler, target, header, token string, cookie *http.Cookie, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", target, strings.NewReader(form.Encode()))
	req.Host = "open-conduit.localhost:7420"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		req.Header.Set(header, token)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// refusesNoOne is the rule behind a sign-in proxy: a request the proxy
// sent no credential with is refused, for a page or a change, and the
// daemon is never called for it. It returns what broke the rule, or "".
func refusesNoOne(h http.Handler, f *fake, header string) string {
	f.calls = nil
	for _, target := range []string{"/", "/work?id=wrk_1", "/attention"} {
		req := httptest.NewRequest("GET", target, nil)
		req.Host = "open-conduit.localhost:7420"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), header) {
			return "GET " + target + " without a credential: " + strconv.Itoa(w.Code)
		}
	}
	if w := proxyPost(h, "/work/cancel", header, "", nil, url.Values{"work": {"wrk_1"}}); w.Code != http.StatusUnauthorized {
		return "a change without a credential: " + strconv.Itoa(w.Code)
	}
	if len(f.calls) != 0 || len(f.controls) != 0 {
		return "called the daemon for no one: " + strings.Join(f.calls, ", ")
	}
	return ""
}

// TestRefusesARequestWithoutTheProxysCredential: behind a sign-in proxy,
// the view never falls back to its own credential. The negative control is
// a view that does, serving a request without the header as itself: the
// rule catches it.
func TestRefusesARequestWithoutTheProxysCredential(t *testing.T) {
	const header = "X-Forwarded-Access-Token"
	f := newFake()
	s, err := New(f, Options{Addr: addr, SubjectHeader: header, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	if broke := refusesNoOne(s.Handler(addr), f, header); broke != "" {
		t.Fatal(broke)
	}

	// The negative control: without the header, it serves the request as
	// the view's own signed-in credential.
	own, _ := New(f, Options{Addr: addr, Now: s.opts.Now})
	proxied, itself := s.Handler(addr), own.Handler(addr)
	fallsBack := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(header) != "" {
			proxied.ServeHTTP(w, r)
			return
		}
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(own)})
		itself.ServeHTTP(w, r)
	})
	if refusesNoOne(fallsBack, f, header) == "" {
		t.Fatal("a view that falls back to its own credential passed")
	}
}

// TestProxiedChangesNeedTheBrowsersFormToken: behind a sign-in proxy a
// change needs no session of the view's own, but still needs the form
// token of a page this browser loaded, never another browser's, and an
// Origin, when sent, naming the view.
func TestProxiedChangesNeedTheBrowsersFormToken(t *testing.T) {
	const header = "X-Forwarded-Access-Token"
	f := newFake()
	s, err := New(f, Options{Addr: addr, SubjectHeader: header, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(addr)
	alice, aliceCSRF := proxyBrowser(t, s, h, "tok-alice")
	bob, bobCSRF := proxyBrowser(t, s, h, "tok-bob")
	if alice.Value == bob.Value || aliceCSRF == bobCSRF {
		t.Fatal("two browsers share a nonce")
	}
	cancel := func(cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
		return proxyPost(h, "/work/cancel", header, "tok-alice", cookie, url.Values{"work": {"wrk_1"}, "csrf": {csrf}})
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"no form token":           cancel(alice, ""),
		"another browser's token": cancel(alice, bobCSRF),
		"no browser cookie":       cancel(nil, aliceCSRF),
		"a planted nonce":         cancel(&http.Cookie{Name: browserCookie, Value: "not-a-nonce"}, sessionMAC(s.csrf, "form.not-a-nonce")),
	} {
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
	if len(f.controls) != 0 {
		t.Fatalf("a refused change reached the daemon: %v", f.controls)
	}
	req := httptest.NewRequest("POST", "/work/cancel", strings.NewReader(url.Values{"work": {"wrk_1"}, "csrf": {aliceCSRF}}.Encode()))
	req.Host = "open-conduit.localhost:7420"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(header, "tok-alice")
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(alice)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin change: %d", w.Code)
	}
	if w := cancel(alice, aliceCSRF); w.Code != http.StatusSeeOther {
		t.Fatalf("alice's own change: %d %s", w.Code, w.Body)
	}
	if len(f.controls) != 1 {
		t.Fatalf("alice's change: %v", f.controls)
	}
	// Signing in and out is the proxy's: no sign-in URL, no sign-out.
	if w := proxyPost(h, "/signout", header, "tok-alice", alice, url.Values{"csrf": {aliceCSRF}}); w.Code == http.StatusOK || w.Code == http.StatusSeeOther {
		t.Fatalf("signed out behind a proxy: %d", w.Code)
	}
	req = httptest.NewRequest("GET", "/", nil)
	req.Host = "open-conduit.localhost:7420"
	req.Header.Set(header, "tok-alice")
	req.AddCookie(alice)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), `action="/signout"`) || len(w.Result().Cookies()) != 0 {
		t.Fatalf("a returning browser was offered sign-out or a new nonce: %v", w.Header()["Set-Cookie"])
	}
	// Through an HTTPS proxy the cookie can't be planted from a sibling name.
	req = httptest.NewRequest("GET", "/", nil)
	req.Host = DefaultHost
	req.Header.Set(header, "tok-alice")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if c := w.Header().Get("Set-Cookie"); !strings.HasPrefix(c, "__Host-"+browserCookie+"=") || !strings.Contains(c, "Secure") {
		t.Fatalf("browser cookie through an HTTPS proxy: %q", c)
	}
}

// A narrow screen's menu holds every link the bar and the status line do,
// and is named after the page it is on.
func TestNarrowMenuReachesEveryPage(t *testing.T) {
	f := newFake()
	f.pages = []client.ExtensionPage{notesPage}
	s, err := New(f, Options{Addr: addr, PortalURL: "/portal", Updates: &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}})
	if err != nil {
		t.Fatal(err)
	}
	for target, here := range map[string]string{"/": "Work", "/work/start": "Work", "/attention": "Needs you", "/spend": "Spend", "/config": "Configuration", "/doctor": "Admin", notesHref: "Notes", "/update": "Update"} {
		body := get(t, s, target)
		if !strings.Contains(body, `<span class="nav-here">`+here+`</span>`) {
			t.Errorf("%s: the menu is not named %s", target, here)
		}
		_, menu, _ := strings.Cut(body, `<nav class="nav-menu"`)
		menu, _, _ = strings.Cut(menu, "</nav>")
		for _, want := range []string{`href="/"`, `href="/attention"`, `href="/spend"`, `href="/config"`, `href="/secrets"`, `href="` + notesHref + `"`, `href="/update"`, `href="/portal"`, `action="/signout"`} {
			if !strings.Contains(menu, want) {
				t.Errorf("%s: the menu lacks %s", target, want)
			}
		}
	}
}
