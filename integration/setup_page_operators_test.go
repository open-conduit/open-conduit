package integration_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
	"github.com/open-conduit/open-conduit/internal/web"
)

// pageLine is what the page's conversation shows an operator's message or a
// note as: who it is from, without the time, and its text.
var pageLine = regexp.MustCompile(`<div class="msg msg-(?:user|note)"><span class="who">(.*) · [^<]*</span><div class="msg-text">([^<]*)</div>`)

// TestDaemonSetupPageNamesTheOperator (#1550): with the pinned setup package,
// one operator starts a session, writes to it, approves, rejects and
// validates. On the Setup page each of those is theirs by name to another
// operator, who can only view, and "You" to them.
func TestDaemonSetupPageNamesTheOperator(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with an installed package")
	}
	propose := func(id, pointer string, value any) extensiontest.Call {
		return extensiontest.Call{Operation: "setup.propose", RequestID: id, Input: map[string]any{"title": "Change " + id, "why": "for the test",
			"edits": []any{map[string]any{"op": "add", "pointer": pointer, "value": value}}}}
	}
	ask := func(id string) extensiontest.Call {
		return extensiontest.Call{Operation: "setup.ask", RequestID: id, Input: map[string]any{"question": "Which repository?"}}
	}
	fake := t.TempDir()
	claude, err := extensiontest.FakeClaude(fake,
		extensiontest.Turn{State: "help", Calls: []extensiontest.Call{propose("c1", "/settings/reconcile_seconds", 600), propose("c2", "/settings/max_active", 2), ask("ask-1")}},
		extensiontest.Turn{State: "help", Calls: []extensiontest.Call{ask("ask-2")}},
		extensiontest.Turn{State: "help", Calls: []extensiontest.Call{ask("ask-3")}},
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := setupBinding(fake, claude.Path)
	binding["operations"] = []string{"read_context", "wait", "declare_outcome", "setup.say", "setup.ask", "setup.propose"}
	d := extensiontest.Daemon(t, extensiontest.Package(setupPackage(t)), extensiontest.Options{Config: setupDaemonConfig(binding)})
	ctx := context.Background()
	as := func(name, role string) *client.Client {
		t.Helper()
		f, err := d.Client().AddOperator(ctx, name, role)
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(d.Socket(), f.Token)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	ada, vic := as("ada", "admin"), as("vic", "view")

	res, err := ada.InvokeActionOpening(ctx, client.ActionTarget{ScopeID: "setup"}, "setup", "start", "opus", "Look for new work less often", "start")
	if err != nil {
		t.Fatal(err)
	}
	session := client.ActionTarget{WorkID: res.Event.RoutedWorkID}
	settled := func(turns int) {
		t.Helper()
		d.Until("turn "+strconv.Itoa(turns)+" to park", extensiontest.Deadline, func() bool {
			w, _ := ada.Work(ctx, session.WorkID)
			return len(claude.Turns()) == turns && w.State == "waiting"
		})
	}
	settled(1)
	for _, step := range []struct {
		action, input string
		turns         int
	}{{"approve_c1", "", 1}, {"validate", "", 1}, {"message", "the work account", 2}, {"reject_c2", "not yet", 3}} {
		if _, err := ada.InvokeAction(ctx, session, "setup", step.action, step.input, step.action); err != nil {
			t.Fatalf("%s: %v", step.action, err)
		}
		settled(step.turns)
	}

	// Each reads the page through a web view of their own.
	page := func(c *client.Client) string {
		t.Helper()
		const addr = "127.0.0.1:7420"
		s, err := web.New(c, web.Options{Addr: addr, SignIn: &web.SignIn{Login: "login", Session: "session"}})
		if err != nil {
			t.Fatal(err)
		}
		h := s.Handler(addr)
		get := func(path string, cookies []*http.Cookie) *httptest.ResponseRecorder {
			req := httptest.NewRequest("GET", path, nil)
			req.Host = addr
			for _, k := range cookies {
				req.AddCookie(k)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			return w
		}
		in, err := url.Parse(s.LoginURLs(addr)[1])
		if err != nil {
			t.Fatal(err)
		}
		w := get("/pages/setup", get(in.RequestURI(), nil).Result().Cookies())
		if w.Code != http.StatusOK {
			t.Fatalf("the page: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	for name, x := range map[string]struct {
		c   *client.Client
		who string
	}{"ada": {ada, "You"}, "vic": {vic, "ada"}} {
		body := page(x.c)
		var got []string
		for _, m := range pageLine.FindAllStringSubmatch(body, -1) {
			got = append(got, m[1]+": "+m[2])
		}
		for _, want := range []string{
			x.who + ": Look for new work less often",
			"Changes · " + x.who + ": Approved c1",
			"Changes · " + x.who + ": Validated the approved changes: 1 change, valid",
			x.who + ": the work account",
			"Changes · " + x.who + ": Rejected c2: not yet",
		} {
			if !slices.Contains(got, want) {
				t.Errorf("%s doesn't read %q, only %q", name, want, got)
			}
		}
	}
}
