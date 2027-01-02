package bitbucket_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/extensions/bitbucket/bitbuckettest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/protocol"
)

const entry = `{"namespace":"bitbucket/acme/app","scope":"proj","repo":"acme/app","tracker":{"namespace":"jira/acme/proj","keys":["PROJ"]},"webhook_secret":"hook"}`

func newEnv(t *testing.T) (*bitbuckettest.Fake, *bitbucket.Client, bitbucket.Settings) {
	t.Helper()
	f := bitbuckettest.New("acme/app", "me@example.com", "tok")
	t.Cleanup(f.Close)
	fixed := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return fixed }
	conn, err := bitbucket.ParseConnection([]byte(`{"api_url":"` + f.URL() + `","username":"me@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := bitbucket.ParseExtension([]byte(entry), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	return f, bitbucket.NewClient(conn, func(context.Context, string) (string, error) { return "tok", nil }, bitbucket.ClientOptions{Now: f.Now}), s
}

func TestConfigAndIssueOf(t *testing.T) {
	for _, bad := range []string{`{}`, `{"username":"x","auth":"oauth"}`, `{"api_url":"ftp://x","auth":"bearer"}`} {
		if bitbucket.ValidateConnection(json.RawMessage(bad)) == nil {
			t.Errorf("connection %s accepted", bad)
		}
	}
	for _, bad := range []string{
		`{"namespace":"b","scope":"proj","repo":"noslash"}`,
		`{"namespace":"b","scope":"proj","repo":"a/b","tracker":{"namespace":"j","keys":["bad key"]}}`,
		`{"namespace":"b","scope":"proj","repo":"a/b","issue_ref":"no key"}`,
		`{"namespace":"b","scope":"proj","repo":"a/b","branch_pattern":"no-capture"}`,
	} {
		if bitbucket.ValidateExtension(json.RawMessage(bad), nil) == nil {
			t.Errorf("entry %s accepted", bad)
		}
	}
	_, _, s := newEnv(t)
	for _, c := range []struct{ branch, title, body, want string }{
		{"agent/issue/PROJ-7", "x", "", "PROJ-7"},
		{"agent/issue/PROJ-7/generation/reopen-12", "x", "", "PROJ-7"},
		{"feature", "Fix proj-9 crash", "", "PROJ-9"},
		{"feature", "x", "See PROJ-3", "PROJ-3"},
		{"feature", "XPROJ-4 and WEB-1", "", ""},
		{"agent/issue/WEB-1", "x", "", ""},
	} {
		if got := s.IssueOf(c.branch, c.title, c.body); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

func TestMarkRoundTrip(t *testing.T) {
	body := bitbucket.Mark("Done.\n", tracker.Mark{Work: "w-1", Intent: "iabc"})
	text, a := bitbucket.Unmark(body)
	if text != "Done." || a == nil || a.Work != "w-1" || a.Intent != "iabc" || body != "Done.\n\n[//]: # (open-conduit:agent work=w-1 intent=iabc)" {
		t.Fatalf("%q -> %q %+v", body, text, a)
	}
	if _, a := bitbucket.Unmark("plain"); a != nil {
		t.Fatal("unmarked")
	}
}

func TestReconcilePaginationCommentsAndChecks(t *testing.T) {
	f, c, s := newEnv(t)
	f.PageSize = 1
	f.AddPR(1, "Fix it", "agent/issue/PROJ-7", "aaa1111abc")
	f.AddPR(2, "Unrelated", "feature", "bbb2222abc")
	f.AddComment(1, "Ada", "looks good")
	f.AddComment(1, "Agent", bitbucket.Mark("pushed", tracker.Mark{Work: "w-9"}))
	bot := f.AddComment(1, "CI", "deployed")
	bot.App = true
	inline := f.AddComment(1, "Ada", "rename this")
	inline.Path, inline.Line = "main.go", 12
	f.SetStatus("aaa1111abc", "build", "SUCCESSFUL", "https://ci/1")
	f.SetStatus("aaa1111abc", "deploy-preview", "SUCCESSFUL", "https://preview/1")
	f.SetStatus("bbb2222abc", "build", "INPROGRESS", "")
	reads := 0
	in := bitbucket.NewIngress(s, c, f.Now, bitbucket.IngressOptions{BatchUnits: 2,
		Generations: func(context.Context) (bitbucket.GenerationAt, error) {
			reads++
			return func(key string, _ time.Time) string {
				if key == "PROJ-7" {
					return "reopen-5"
				}
				return ""
			}, nil
		}})
	src := extension.Source{Namespace: "bitbucket/acme/app", ScopeID: "proj"}
	var all []extension.Observation
	scan := extension.Scan{Source: src}
	pages := 0
	for n := 0; n < 10; n++ {
		snap, err := in.Reconcile(context.Background(), scan)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		all = append(all, snap.Observations...)
		if snap.NextCursor == "" {
			if !snap.Complete {
				t.Fatal("incomplete")
			}
			break
		}
		scan.ScanID, scan.Cursor = snap.ScanID, snap.NextCursor
	}
	// Generations are read at most once a page, not once a pull request.
	if reads == 0 || reads > pages {
		t.Errorf("generations read %d times over %d pages", reads, pages)
	}
	types := map[string]string{}
	for _, o := range all {
		types[o.ID] = o.Event.Type
	}
	want := map[string]string{"pr/1": bitbucket.TypePullOpen, "pr/1/checks": bitbucket.TypeChecksPassed, "pr/2": bitbucket.TypePullOpen, "pr/2/checks": bitbucket.TypeChecksPending}
	for id, typ := range want {
		if types[id] != typ {
			t.Errorf("%s: %s, want %s", id, types[id], typ)
		}
	}
	var human, agent, botType, inlineSeen int
	for _, o := range all {
		if o.ID == "pr/1" && o.Event.CorrelationKey.Source != "jira/acme/proj" || o.ID == "pr/1" && o.Event.CorrelationKey.ExternalID != "issue/PROJ-7/generation/reopen-5" {
			t.Errorf("PR 1 belongs to the tracker issue's generation: %+v", o.Event.CorrelationKey)
		}
		if o.ID == "pr/2" && o.Event.CorrelationKey.ExternalID != "pr/2" {
			t.Errorf("an unrelated PR keeps its own key: %+v", o.Event.CorrelationKey)
		}
		switch o.Event.Type {
		case bitbucket.TypeCommentHuman:
			human++
			var p bitbucket.CommentPayload
			_ = json.Unmarshal(o.Event.Data.Data, &p)
			if p.Path == "main.go" && p.Line == 12 {
				inlineSeen++
			}
		case bitbucket.TypeCommentAgent:
			agent++
		case bitbucket.TypeCommentBot:
			botType++
		case bitbucket.TypeChecksPassed:
			var p bitbucket.ChecksPayload
			_ = json.Unmarshal(o.Event.Data.Data, &p)
			if p.Preview != "https://preview/1" || p.SHA != "aaa1111abc" {
				t.Errorf("checks %+v", p)
			}
		}
	}
	if human != 2 || agent != 1 || botType != 1 || inlineSeen != 1 {
		t.Fatalf("comments human %d agent %d bot %d inline %d", human, agent, botType, inlineSeen)
	}
}

func signed(event string, payload map[string]any) (http.Header, []byte) {
	payload["repository"] = map[string]any{"full_name": "acme/app"}
	body, _ := json.Marshal(payload)
	h := http.Header{}
	h.Set("X-Event-Key", event)
	h.Set("X-Hub-Signature", "sha256="+tracker.SignHMAC("s3cret", body))
	h.Set("X-Request-UUID", "{"+tracker.Digest(string(body))[:12]+"}")
	return h, body
}

func TestPushMatchesReconcileAndRoute(t *testing.T) {
	f, c, s := newEnv(t)
	f.AddPR(1, "Fix it", "agent/issue/PROJ-7", "aaa1111abc")
	cm := f.AddComment(1, "Ada", "please rename")
	f.SetStatus("aaa1111abc", "build", "FAILED", "https://ci/1")
	in := bitbucket.NewIngress(s, c, f.Now, bitbucket.IngressOptions{})
	src := extension.Source{Namespace: "bitbucket/acme/app", ScopeID: "proj"}
	snap, err := in.Reconcile(context.Background(), extension.Scan{Source: src})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]extension.Observation{}
	for _, o := range snap.Observations {
		byID[o.ID] = o
	}
	for _, d := range []struct {
		event string
		p     map[string]any
		id    string
	}{
		{"pullrequest:updated", map[string]any{"pullrequest": map[string]any{"id": 1}}, "pr/1"},
		{"pullrequest:comment_created", map[string]any{"pullrequest": map[string]any{"id": 1}, "comment": map[string]any{"id": cm.ID}}, "pr/1/comment/" + jsonInt(cm.ID)},
		{"repo:commit_status_updated", map[string]any{"commit_status": map[string]any{"commit": map[string]any{"hash": "aaa1111abc"}}}, "pr/1/checks"},
	} {
		h, body := signed(d.event, d.p)
		del, err := bitbucket.VerifyDelivery(s, "s3cret", h, body, f.Now())
		if err != nil {
			t.Fatal(err)
		}
		res, err := in.Push(context.Background(), src, del)
		if err != nil || len(res.Observations) != 1 || len(res.Events) != 1 {
			t.Fatalf("%s: %+v %v", d.event, res, err)
		}
		if res.Observations[0].Event.DeliveryID != byID[d.id].Event.DeliveryID {
			t.Errorf("%s: push and reconcile identity differ", d.event)
		}
	}
	h, body := signed("pullrequest:updated", map[string]any{"pullrequest": map[string]any{"id": 1}})
	h.Set("X-Hub-Signature", "sha256=00")
	if _, err := bitbucket.VerifyDelivery(s, "s3cret", h, body, f.Now()); !errors.Is(err, tracker.ErrSignature) {
		t.Fatal("forged delivery")
	}
	// Route: input for existing Work only.
	meta, _ := json.Marshal(map[string]any{"extensions": []map[string]any{{"type": "bitbucket", "config": json.RawMessage(entry)}}})
	scope := domain.Scope{ID: "proj", Config: domain.Payload{Data: meta}}
	work := &domain.Work{ID: "w1", CorrelationKeys: []domain.CorrelationKey{{Source: "jira/acme/proj", ExternalID: "issue/PROJ-7"}}}
	route := func(o extension.Observation, w *domain.Work) bool {
		d, err := bitbucket.Route{}.Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: o.Event}, Scope: scope, Work: w})
		if err != nil {
			t.Fatal(err)
		}
		return d.Match
	}
	if route(byID["pr/1"], nil) || route(byID["pr/1"], work) {
		t.Fatal("an open PR is never input and never creates Work")
	}
	if !route(byID["pr/1/checks"], work) || !route(byID["pr/1/comment/"+jsonInt(cm.ID)], work) {
		t.Fatal("failed checks and human comments are input")
	}
	f.SetState(1, "MERGED")
	merged, _ := in.Reconcile(context.Background(), extension.Scan{Source: src})
	for _, o := range merged.Observations {
		if o.ID == "pr/1" && (o.Event.Type != bitbucket.TypePullMerged || !route(o, work)) {
			t.Fatalf("merge: %s", o.Event.Type)
		}
	}
}

// TestOwnCommentIsHistory: a comment marked as the Work's own is recorded on
// the Work without being input, and so is another version of any comment
// already seen; another Work's is input, and one whose mark names no Work is
// neither.
func TestOwnCommentIsHistory(t *testing.T) {
	meta, _ := json.Marshal(map[string]any{"extensions": []map[string]any{{"type": "bitbucket", "config": json.RawMessage(entry)}}})
	scope := domain.Scope{ID: "proj", Config: domain.Payload{Data: meta}}
	key := domain.CorrelationKey{Source: "jira/acme/proj", ExternalID: "issue/PROJ-7"}
	for _, c := range []struct {
		author  string
		revises bool
		match   bool
		deliver extension.RouteDelivery
	}{
		{author: "w1", match: true, deliver: extension.DeliverNone},
		{author: "w1", revises: true, match: true, deliver: extension.DeliverNone},
		{author: "w2", match: true},
		{author: "w2", revises: true, match: true, deliver: extension.DeliverNone},
		{author: ""},
	} {
		data, _ := json.Marshal(bitbucket.CommentPayload{Agent: &tracker.Agent{Work: c.author}})
		e := domain.Event{Type: bitbucket.TypeCommentAgent, Source: "bitbucket/acme/app", CorrelationKey: &key, Data: domain.Payload{Data: data}, Revises: c.revises}
		d, err := bitbucket.Route{}.Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: e}, Scope: scope,
			Work: &domain.Work{ID: "w1", CorrelationKeys: []domain.CorrelationKey{key}}})
		if err != nil || d.Match != c.match || d.Deliver != c.deliver {
			t.Errorf("a comment by %q (revises %v): %+v %v", c.author, c.revises, d, err)
		}
	}
}

// Only passing checks are finishing news (RouteDecision.Finishing): anything
// else for the issue's agent may ask for more work.
func TestRouteMarksFinishingNews(t *testing.T) {
	meta, _ := json.Marshal(map[string]any{"extensions": []map[string]any{{"type": "bitbucket", "config": json.RawMessage(entry)}}})
	scope := domain.Scope{ID: "proj", Config: domain.Payload{Data: meta}}
	key := domain.CorrelationKey{Source: "jira/acme/proj", ExternalID: "issue/PROJ-7"}
	for _, tc := range []struct {
		typ       string
		finishing bool
	}{
		{bitbucket.TypeChecksPassed, true},
		{bitbucket.TypeChecksFailed, false},
		{bitbucket.TypePullMerged, false},
		{bitbucket.TypePullClosed, false},
		{bitbucket.TypeCommentHuman, false},
		{bitbucket.TypeCommentAgent, false},
	} {
		data, _ := json.Marshal(bitbucket.CommentPayload{Author: "alice", Body: "Rename it."})
		e := domain.Event{Type: tc.typ, Source: "bitbucket/acme/app", CorrelationKey: &key, Data: domain.Payload{Data: data}}
		d, err := bitbucket.Route{}.Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: e}, Scope: scope,
			Work: &domain.Work{ID: "w1", CorrelationKeys: []domain.CorrelationKey{key}}})
		if err != nil || !d.Match || d.Finishing != tc.finishing {
			t.Errorf("%s: %+v %v, want finishing %v", tc.typ, d, err, tc.finishing)
		}
	}
}

func jsonInt(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestWebhookHandlerAndEnsureWebhook(t *testing.T) {
	f, c, s := newEnv(t)
	f.AddPR(1, "Fix it", "agent/issue/PROJ-7", "aaa1111abc")
	in := bitbucket.NewIngress(s, c, f.Now, bitbucket.IngressOptions{})
	accepted := 0
	handler := bitbucket.WebhookHandler(s, func(context.Context) (string, error) { return "s3cret", nil }, func(ctx context.Context, d extension.Delivery) error {
		_, err := in.Push(ctx, extension.Source{Namespace: "bitbucket/acme/app", ScopeID: "proj"}, d)
		if err == nil {
			accepted++
		}
		return err
	}, f.Now)
	h, body := signed("pullrequest:created", map[string]any{"pullrequest": map[string]any{"id": 1}})
	req := httptest.NewRequest(http.MethodPost, "/bitbucket/proj/app", strings.NewReader(string(body)))
	req.Header = h
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted || accepted != 1 {
		t.Fatalf("delivery %d", w.Code)
	}
	id, err := c.EnsureWebhook(context.Background(), s, "https://example.test/bb", "s3cret", "", false)
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	if again, err := c.EnsureWebhook(context.Background(), s, "https://example.test/new", "s3cret", id, false); err != nil || again != id || f.Hooks[id]["url"] != "https://example.test/new" {
		t.Fatal(again, err)
	}
	// A restart knows no id: the hook already at the URL is adopted, not doubled.
	if restarted, err := c.EnsureWebhook(context.Background(), s, "https://example.test/new", "s3cret", "", false); err != nil || restarted != id || len(f.Hooks) != 1 {
		t.Fatalf("restart: %s %v %d hooks", restarted, err, len(f.Hooks))
	}
	if gone, err := c.EnsureWebhook(context.Background(), s, "https://example.test/new", "s3cret", "{missing}", false); err != nil || gone != id || len(f.Hooks) != 1 {
		t.Fatalf("a gone hook gives way to the one at the URL: %s %v", gone, err)
	}
	if other, err := c.EnsureWebhook(context.Background(), s, "https://example.test/other", "s3cret", "{missing}", false); err != nil || other == id || other == "{missing}" || len(f.Hooks) != 2 {
		t.Fatalf("a gone hook with none at the URL is made again: %s %v", other, err)
	}
	if dry, _ := c.EnsureWebhook(context.Background(), s, "x", "s", "", true); dry != "dry-run" {
		t.Fatal(dry)
	}
	if who, err := c.Verify(context.Background()); err != nil || who != "signed in as Fake Owner" {
		t.Fatal(who, err)
	}
}

func TestIngressConformance(t *testing.T) {
	conformance.RunIngress(t, func() conformance.IngressFixture {
		f, c, s := newEnv(t)
		f.AddPR(1, "Fix it", "agent/issue/PROJ-7", "aaa1111abc")
		f.AddPR(2, "Other", "feature", "bbb2222abc")
		in := bitbucket.NewIngress(s, c, f.Now, bitbucket.IngressOptions{BatchUnits: 2})
		src := extension.Source{Namespace: "bitbucket/acme/app", ScopeID: "proj"}
		h, body := signed("pullrequest:updated", map[string]any{"pullrequest": map[string]any{"id": 1}})
		d, err := bitbucket.VerifyDelivery(s, "s3cret", h, body, f.Now())
		if err != nil {
			t.Fatal(err)
		}
		snap, err := in.Reconcile(context.Background(), extension.Scan{Source: src})
		if err != nil || len(snap.Observations) == 0 {
			t.Fatal(snap, err)
		}
		return conformance.IngressFixture{Ingress: in, Source: src, Delivery: d, Canonical: snap.Observations[0], OneShotType: bitbucket.TypeDelivery}
	})
}

func TestSamplesTraceAgainstTheScope(t *testing.T) {
	meta, _ := json.Marshal(map[string]any{"extensions": []map[string]any{{"type": "bitbucket", "config": json.RawMessage(entry)}}})
	scope := domain.Scope{ID: "proj", Config: domain.Payload{Data: meta}}
	samples := bitbucket.Route{}.Samples(context.Background(), extension.SampleInput{Scope: scope})
	if len(samples) == 0 {
		t.Fatal("no samples")
	}
	work := &domain.Work{ID: "w1", CorrelationKeys: []domain.CorrelationKey{{Source: "jira/acme/proj", ExternalID: "issue/PROJ-7"}}}
	for _, s := range samples {
		if s.ID == "" || s.Title == "" || s.Event.Type == "" {
			t.Fatalf("incomplete sample: %+v", s)
		}
		d, err := bitbucket.Route{}.Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: s.Event}, Scope: scope, Work: work})
		if err != nil || !d.Match {
			t.Fatalf("%s must be input for the issue's Work: %+v, %v", s.ID, d, err)
		}
	}
}

// A pull request keys the latest generation the tracker opened Work for,
// at or before the pull request, in the entry's scope and the tracker's
// namespace; with none it keys the first generation.
func TestGenerationFromWorks(t *testing.T) {
	ns := "jira/acme/proj"
	key := func(source, id string) domain.CorrelationKey {
		return domain.CorrelationKey{Source: source, ExternalID: id}
	}
	works := []domain.Work{
		{ScopeID: "proj", CorrelationKeys: []domain.CorrelationKey{key(ns, "issue/PROJ-7")}},
		{ScopeID: "proj", CorrelationKeys: []domain.CorrelationKey{key(ns, "issue/PROJ-7/generation/reopen-100")}},
		{ScopeID: "proj", CorrelationKeys: []domain.CorrelationKey{key(ns, "issue/PROJ-7/generation/reopen-300")}},
		{ScopeID: "proj", CorrelationKeys: []domain.CorrelationKey{key(ns, "issue/PROJ-8/generation/reopen-150")}},
		{ScopeID: "other", CorrelationKeys: []domain.CorrelationKey{key(ns, "issue/PROJ-7/generation/reopen-200")}},
		{ScopeID: "proj", CorrelationKeys: []domain.CorrelationKey{key("linear/eng", "issue/PROJ-7/generation/reopen-250")}},
	}
	for _, c := range []struct {
		at   int64
		want string
	}{{50, ""}, {100, "reopen-100"}, {299, "reopen-100"}, {300, "reopen-300"}, {900, "reopen-300"}} {
		if got := bitbucket.GenerationFromWorks(works, "proj", ns, "PROJ-7", time.Unix(c.at, 0)); got != c.want {
			t.Errorf("at %d: %q, want %q", c.at, got, c.want)
		}
	}
}

// A failed scan and a failed delivery say what happened, under a code of their
// own, so the host records it: never the credential, nor what the service sent
// beyond its own message.
func TestFailedScanSaysWhy(t *testing.T) {
	const token = "bb-s3cret"
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, strings.ReplaceAll(body, "CREDENTIAL", token+" "+r.Header.Get("Authorization")))
	}))
	defer srv.Close()
	conn, err := bitbucket.ParseConnection([]byte(`{"api_url":"` + srv.URL + `/2.0","username":"me@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := bitbucket.ParseExtension([]byte(entry), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	c := bitbucket.NewClient(conn, func(context.Context, string) (string, error) { return token, nil }, bitbucket.ClientOptions{})
	in := bitbucket.NewIngress(s, c, nil, bitbucket.IngressOptions{})
	src := extension.Source{Namespace: "bitbucket/acme/app", ScopeID: "proj"}
	h, raw := signed("repo:commit_status_updated", map[string]any{"commit_status": map[string]any{"commit": map[string]any{"hash": "aaa1111abc"}}})
	delivery, err := bitbucket.VerifyDelivery(s, "s3cret", h, raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		code, message string
	}{
		{"a refused token", 401, `{"error":{"message":"bad token CREDENTIAL"}}`, "credential_rejected", "bitbucket refused the connection's credential; it may be wrong, expired or revoked"},
		{"no permission", 403, `{"error":{"message":"Your token lacks a scope."},"trace":"CREDENTIAL"}`, "http_403", "bitbucket answered HTTP 403: Your token lacks a scope."},
		{"no such repository", 404, `{"error":{"message":"CREDENTIAL"}}`, "not_found", "bitbucket has nothing where this entry looks, or this connection cannot see it"},
		{"a proxy's error page", 502, `<html>proxy error CREDENTIAL</html>`, "http_502", "bitbucket answered HTTP 502"},
		{"a page that isn't JSON", 200, `<html>proxy error CREDENTIAL</html>`, "bad_answer", "bitbucket gave an answer that could not be used: it is not the expected JSON"},
		{"unreachable", 0, "", "unreachable", "bitbucket could not be reached"},
	} {
		if status, body = tc.status, tc.body; status == 0 {
			srv.Close()
		}
		_, scan := in.Reconcile(context.Background(), extension.Scan{Source: src})
		_, push := in.Push(context.Background(), src, delivery)
		for call, err := range map[string]error{"scan": scan, "delivery": push} {
			if e := protocol.Encode(err); !e.Own || e.Code != tc.code || e.Message != tc.message {
				t.Errorf("%s: a failed %s crossed as %+v (%v), want %s: %s", tc.name, call, e, err, tc.code, tc.message)
			}
		}
		if tc.code == "credential_rejected" && !errors.Is(scan, tracker.ErrCredential) {
			t.Errorf("%s: the cause is lost: %v", tc.name, scan)
		}
	}
}

// A scan Bitbucket rate limits is put off until the limit lifts, however often
// it is asked for meanwhile, and then goes on from the same page.
func TestARateLimitPutsAScanOff(t *testing.T) {
	for name, path := range map[string]string{"listing": "/pullrequests", "comments": "/pullrequests/2/comments", "statuses": "/commit/bbb2222abc/statuses"} {
		t.Run(name, func(t *testing.T) {
			f, _, s := newEnv(t)
			now := f.Now()
			clock := func() time.Time { return now }
			conn, err := bitbucket.ParseConnection([]byte(`{"api_url":"` + f.URL() + `","username":"me@example.com"}`))
			if err != nil {
				t.Fatal(err)
			}
			c := bitbucket.NewClient(conn, func(context.Context, string) (string, error) { return "tok", nil }, bitbucket.ClientOptions{Now: clock})
			f.AddPR(1, "Fix it", "agent/issue/PROJ-7", "aaa1111abc")
			f.AddPR(2, "Unrelated", "feature", "bbb2222abc")
			f.AddComment(2, "Ada", "looks good")
			f.SetStatus("bbb2222abc", "build", "SUCCESSFUL", "")
			in := bitbucket.NewIngress(s, c, clock, bitbucket.IngressOptions{BatchUnits: 2})
			scan := extension.Scan{Source: extension.Source{Namespace: "bitbucket/acme/app", ScopeID: "proj"}}
			first, err := in.Reconcile(context.Background(), scan)
			if err != nil || first.NextCursor == "" {
				t.Fatalf("first page %+v: %v", first, err)
			}
			scan.ScanID, scan.Cursor = first.ScanID, first.NextCursor

			f.RateLimitPath = path
			want := extension.Snapshot{ScanID: scan.ScanID, NextCursor: scan.Cursor, NotBefore: now.Add(time.Minute)}
			for range 5 {
				if got, err := in.Reconcile(context.Background(), scan); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("rate limited: %+v %v, want %+v", got, err, want)
				}
				now = now.Add(time.Second)
			}

			now = want.NotBefore
			got, err := in.Reconcile(context.Background(), scan)
			if err != nil || !got.Complete || got.ScanID != scan.ScanID {
				t.Fatalf("once it lifted: %+v %v", got, err)
			}
			var ids []string
			for _, o := range got.Observations {
				ids = append(ids, o.ID)
			}
			if want := []string{"pr/2", "pr/2/comment/501", "pr/2/checks"}; !reflect.DeepEqual(ids, want) {
				t.Fatalf("once it lifted it read %v, want %v", ids, want)
			}
		})
	}
}
