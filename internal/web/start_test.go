package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

var formKey = regexp.MustCompile(`name="key" value="([^"]+)"`)

// TestStartWork checks the Start Work form: it offers only the scopes the
// daemon says the person may operate, creates the Work through POST
// /v1/work with the key the form was drawn with (so a double submit is one
// Work), and opens the new Work's page.
func TestStartWork(t *testing.T) {
	f := newFake()
	n := 0
	s, err := New(f, Options{Addr: addr, NewKey: func() string { n++; return "web-key-" + itoa(n) }, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(addr)
	f.scopes = append(f.scopes, client.Scope{ID: "scope_b", Name: "Docs", Enabled: true, Bindings: []client.Binding{{Name: "writer", Executor: "shell"}}})
	f.operable = []client.Scope{{ID: "scope_a", Name: "Open Conduit", Enabled: true, Bindings: []client.Binding{{Name: "claude", Executor: "claude-code"}, {Name: "script", Executor: "shell"}}}}

	if w := do(h, "GET", "/", nil, s); !strings.Contains(w.Body.String(), `href="/work/start"`) {
		t.Fatalf("the Runs page doesn't offer Start Work to an operator: %s", w.Body)
	}
	w := do(h, "GET", "/work/start?scope=scope_a&binding=script", nil, s)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `<form method="post" action="/work/start"`) {
		t.Fatalf("form: %d %s", w.Code, body)
	}
	if strings.Contains(body, "scope_b") || strings.Contains(body, "writer") {
		t.Fatal("the form offers a scope the person may not operate")
	}
	script := startTarget("scope_a", "script")
	if !strings.Contains(body, `value="`+attr(script)+`" selected`) {
		t.Fatalf("the binding asked for isn't chosen: %s", body)
	}
	if !strings.Contains(body, `name="kind" required value="manual.task"`) {
		t.Fatal("the form doesn't suggest a namespaced kind")
	}
	m := formKey.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("the form carries no Idempotency-Key")
	}
	key := m[1]

	form := url.Values{"csrf": {s.csrf}, "key": {key}, "target": {script}, "kind": {"manual.task"}, "title": {"Check the build"}, "text": {"Run make check on main."}}
	for i := 0; i < 2; i++ {
		w = do(h, "POST", "/work/start", form, s)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != workHref("manual/"+key, 0) {
			t.Fatalf("submit %d: %d %s %s", i+1, w.Code, w.Header().Get("Location"), w.Body)
		}
		form.Set("csrf", s.csrf)
	}
	if len(f.created) != 1 {
		t.Fatalf("a double submit made %d Work: %v", len(f.created), f.created)
	}
	got := f.created[key].Request
	if got.ScopeID != "scope_a" || got.Binding != "script" || got.Kind != "manual.task" || got.Context == nil || got.Context.Schema != startSchema {
		t.Fatalf("created %+v", got)
	}
	var task map[string]string
	if err := json.Unmarshal(got.Context.Data, &task); err != nil || task["title"] != "Check the build" || task["body"] != "Run make check on main." {
		t.Fatalf("task %s: %v", got.Context.Data, err)
	}

	// Without a CSRF token the view refuses the post itself.
	form.Del("csrf")
	if w = do(h, "POST", "/work/start", form, s); w.Code != http.StatusForbidden {
		t.Fatalf("no csrf: %d", w.Code)
	}

	// The daemon's refusal is shown on the form, with what was typed.
	f.createErr = &client.Error{Status: 403, Code: "forbidden_scope", Message: "operator dana holds no grant of operate covering this body scope_id's scope"}
	form = url.Values{"csrf": {s.csrf}, "key": {"web-forged"}, "target": {startTarget("scope_b", "writer")}, "kind": {"manual.task"}, "text": {"forged"}}
	w = do(h, "POST", "/work/start", form, s)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "holds no grant of operate") || !strings.Contains(w.Body.String(), ">forged</textarea>") {
		t.Fatalf("refused: %d %s", w.Code, w.Body)
	}
	if _, made := f.created["web-forged"]; made {
		t.Fatal("refused Work was made")
	}

	// Nothing to say is refused before the daemon is asked.
	f.createErr = nil
	form = url.Values{"csrf": {s.csrf}, "key": {"web-empty"}, "target": {script}, "kind": {"manual.task"}}
	if w = do(h, "POST", "/work/start", form, s); w.Code != http.StatusBadRequest || len(f.created) != 1 {
		t.Fatalf("an empty task: %d %v", w.Code, f.created)
	}
}

// TestStartWorkNeedsOperate checks that a person who may operate no scope
// isn't offered the form, and that an older daemon, which can't say, gets
// no form either.
func TestStartWorkNeedsOperate(t *testing.T) {
	f, s, h := setup(t)
	if w := do(h, "GET", "/", nil, s); strings.Contains(w.Body.String(), `href="/work/start"`) {
		t.Fatal("the Runs page offers Start Work to a person who may only view")
	}
	w := do(h, "GET", "/work/start", nil, s)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "<form method=\"post\" action=\"/work/start\"") || !strings.Contains(w.Body.String(), "Nothing you can start Work in") {
		t.Fatalf("view only: %d %s", w.Code, w.Body)
	}
	f.noMay = true
	w = do(h, "GET", "/work/start", nil, s)
	if strings.Contains(w.Body.String(), "<form method=\"post\" action=\"/work/start\"") || !strings.Contains(w.Body.String(), "can't start Work from here") {
		t.Fatalf("older daemon: %s", w.Body)
	}
}

// TestStartWorkActsForThePerson checks that behind a sign-in proxy the
// scopes are listed and the Work created as the person it names.
func TestStartWorkActsForThePerson(t *testing.T) {
	f := newFake()
	f.operable = []client.Scope{{ID: "scope_a", Enabled: true, Bindings: []client.Binding{{Name: "claude", Executor: "claude-code"}}}}
	s, err := New(f, Options{Addr: addr, SubjectHeader: "X-Forwarded-Access-Token", NewKey: func() string { return "web-k" }, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(addr)
	cookie, csrf := proxyBrowser(t, s, h, "tok-alice")
	form := url.Values{"csrf": {csrf}, "key": {"web-k"}, "target": {startTarget("scope_a", "claude")}, "kind": {"manual.task"}, "title": {"Try it"}}
	if w := proxyPost(h, "/work/start", s.opts.SubjectHeader, "tok-alice", cookie, form); w.Code != http.StatusSeeOther {
		t.Fatalf("start as alice: %d %s", w.Code, w.Body)
	}
	if as := f.created["web-k"].As; as != "tok-alice" {
		t.Fatalf("created as %q", as)
	}
}

// attr is s as html/template writes it in an attribute.
func attr(s string) string { return strings.ReplaceAll(s, "&", "&amp;") }

// TestStartWorkRetryAfterNoAnswer checks that when the daemon gives no
// answer to a create, which it may have made, the redrawn form keeps the
// key it was submitted with, so submitting it again replays that create
// rather than starting a second Work; a definite refusal gets a fresh key.
func TestStartWorkRetryAfterNoAnswer(t *testing.T) {
	f := newFake()
	n := 0
	s, err := New(f, Options{Addr: addr, NewKey: func() string { n++; return "web-key-" + itoa(n) }, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(addr)
	f.operable = []client.Scope{{ID: "scope_a", Enabled: true, Bindings: []client.Binding{{Name: "claude", Executor: "claude-code"}}}}
	keyOf := func(body string) string {
		t.Helper()
		m := formKey.FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no key in %s", body)
		}
		return m[1]
	}
	key := keyOf(do(h, "GET", "/work/start", nil, s).Body.String())
	form := func(key string) url.Values {
		return url.Values{"csrf": {s.csrf}, "key": {key}, "target": {startTarget("scope_a", "claude")}, "kind": {"manual.task"}, "title": {"Try it"}}
	}

	f.lostAnswer = true
	w := do(h, "POST", "/work/start", form(key), s)
	if w.Code == http.StatusSeeOther || len(f.created) != 1 {
		t.Fatalf("lost answer: %d, %d made", w.Code, len(f.created))
	}
	again := keyOf(w.Body.String())
	if again != key {
		t.Fatalf("the form drawn after no answer has key %q, not the one it was submitted with (%q)", again, key)
	}
	if w = do(h, "POST", "/work/start", form(again), s); w.Code != http.StatusSeeOther || len(f.created) != 1 {
		t.Fatalf("resubmitting after no answer: %d, %d made", w.Code, len(f.created))
	}

	// A definite refusal made nothing, so the next try is a new request.
	f.createErr = &client.Error{Status: 422, Code: "invalid_request", Message: "request is semantically invalid"}
	key = keyOf(do(h, "GET", "/work/start", nil, s).Body.String())
	w = do(h, "POST", "/work/start", form(key), s)
	if next := keyOf(w.Body.String()); next == key {
		t.Fatal("a refused create kept its key")
	}
}
