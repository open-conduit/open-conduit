package web

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

const barScript = "/host/bar.js"

func hostBarView(t *testing.T) *Server {
	t.Helper()
	f, s := example(t)
	fillShell(f)
	s, err := New(f, Options{Addr: addr, Now: s.opts.Now, BarScript: barScript, Updates: &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// hostPages are the view's pages, with the section each is in.
var hostPages = map[string]string{
	"/": "work", "/work?id=w-wait": "work", "/work/start": "work", "/attention": "attention", "/config": "config", "/spend": "admin",
	"/secrets": "admin", "/operators": "admin", "/doctor": "admin", "/status": "admin", "/update": "admin", "/pages/setup": "page",
}

// TestHostBar: each page gives the host's script its element, with where the
// person is, what needs them and the extension pages, and has no status bar.
// The view's own bar is still there to reach every page from.
func TestHostBar(t *testing.T) {
	s := hostBarView(t)
	n := itoa(s.needsYou(context.Background()))
	if n == "0" {
		t.Fatal("the example needs nobody")
	}
	for target, section := range hostPages {
		body := get(t, s, target)
		page := ""
		if section == "page" {
			page = "setup"
		}
		for _, want := range []string{
			`<script src="/host/bar.js" defer></script>`,
			`id="host-bar" data-section="` + section + `" data-page="` + page + `" data-needs-you="` + n + `"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s", target, want)
			}
		}
		m := regexp.MustCompile(`data-pages="([^"]*)"`).FindStringSubmatch(body)
		if m == nil || html.UnescapeString(m[1]) != `[{"id":"setup","title":"Setup","href":"/pages/setup"}]` {
			t.Errorf("%s: pages %q", target, m)
		}
		if strings.Contains(body, `class="status"`) {
			t.Errorf("%s has a status bar", target)
		}
		_, own, _ := strings.Cut(body, `<header class="bar">`)
		own, _, _ = strings.Cut(own, "</header>")
		for _, want := range []string{`href="/"`, `href="/attention"`, `href="/spend"`, `href="/config"`, `href="/secrets"`, `href="/pages/setup"`} {
			if !strings.Contains(own, want) {
				t.Errorf("%s: the view's own bar lacks %s", target, want)
			}
		}
	}
}

// TestInternalsAreOneGroup: Configuration, the admin pages and what the
// status bar said reach each other through one set of tabs.
func TestInternalsAreOneGroup(t *testing.T) {
	s := hostBarView(t)
	for target, on := range map[string]string{"/spend": "/spend", "/config": "/config", "/config?scope=open-conduit": "/config", "/secrets": "/secrets", "/operators": "/operators", "/doctor": "/doctor", "/status": "/status", "/update": "/status"} {
		_, tabs, ok := strings.Cut(get(t, s, target), `<nav class="tabs group-tabs"`)
		tabs, _, _ = strings.Cut(tabs, "</nav>")
		if !ok || !strings.Contains(tabs, `href="`+on+`" class="is-on" aria-current="page"`) || strings.Count(tabs, "is-on") != 1 {
			t.Errorf("%s: tabs %s", target, tabs)
		}
		for _, x := range groupTabs {
			if !strings.Contains(tabs, `href="`+x.Href+`"`) {
				t.Errorf("%s: the tabs lack %s", target, x.Href)
			}
		}
	}
	if strings.Contains(get(t, s, "/"), "group-tabs") {
		t.Error("the Work page has the group's tabs")
	}
	body := get(t, s, "/status")
	for _, want := range []string{"ready", "v0.9.0", "generation 4", ">1/2</dd>", `<a href="/update">v1.0.0 available</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("Status lacks %s", want)
		}
	}
	if _, main, _ := strings.Cut(body, `<main`); !strings.Contains(main, `action="/signout"`) {
		t.Error("Status doesn't offer signing out everywhere")
	}
	if p := do(s.Handler(addr), "GET", "/palette.json", nil, s).Body.String(); !strings.Contains(p, `"/status"`) {
		t.Errorf("Jump to lacks Status: %s", p)
	}

	// Behind a sign-in proxy, signing out is the proxy's.
	proxied, err := New(newFake(), Options{Addr: addr, BarScript: barScript, SubjectHeader: "X-Token"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/status", nil)
	r.Host = "open-conduit.localhost:7420"
	r.Header.Set("X-Token", "t")
	w := httptest.NewRecorder()
	proxied.Handler(addr).ServeHTTP(w, r)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "/signout") {
		t.Errorf("Status behind a proxy: %d %s", w.Code, w.Body)
	}
}

// TestNeedsYouIsATabOfWork: the Work list's Needs you tab opens the page,
// which shows the same tabs.
func TestNeedsYouIsATabOfWork(t *testing.T) {
	s := hostBarView(t)
	f := s.src.(*fake)
	f.operable = f.scopes
	h, n := s.Handler(addr), s.needsYou(context.Background())
	find := func(tabs []tabView, label string) tabView {
		for _, x := range tabs {
			if x.Label == label {
				return x
			}
		}
		t.Fatalf("no %s in %+v", label, tabs)
		return tabView{}
	}
	list := viewAt(t, h, s, "/?").List.Tabs
	if got := find(list, "Needs you"); got != (tabView{Label: "Needs you", Href: "/attention", N: n}) {
		t.Errorf("on Work: %+v", got)
	}
	if l, v := viewAt(t, h, s, "/?").List, viewAt(t, h, s, "/attention").Needs; !l.Start || !v.Start {
		t.Errorf("Start Work is offered on Work: %v, on Needs you: %v", l.Start, v.Start)
	}
	needs := viewAt(t, h, s, "/attention").Needs.Tabs
	if got := find(needs, "Needs you"); got.Href != "/attention" || got.N != n || !got.On {
		t.Errorf("on Needs you: %+v", got)
	}
	if got, want := find(needs, "Finished"), find(list, "Finished"); got != want {
		t.Errorf("Finished is %+v on Needs you, %+v on Work", got, want)
	}
	if got := find(needs, "Open"); got.On || got.Href != "/" {
		t.Errorf("Open on Needs you: %+v", got)
	}
}

// TestOwnBarWithoutAScript: without the option the view has its own bar and
// status bar, and nothing for a host.
func TestOwnBarWithoutAScript(t *testing.T) {
	f, s := example(t)
	fillShell(f)
	for target := range hostPages {
		if target == "/status" || target == "/update" {
			continue
		}
		body := get(t, s, target)
		for _, absent := range []string{"host-bar", "group-tabs", `"/status"`} {
			if strings.Contains(body, absent) {
				t.Errorf("%s has %s", target, absent)
			}
		}
		if !strings.Contains(body, `<footer class="status"`) {
			t.Errorf("%s has no status bar", target)
		}
	}
	if w := do(s.Handler(addr), "GET", "/status", nil, s); w.Code != http.StatusNotFound {
		t.Errorf("/status: %d", w.Code)
	}
	if v := viewAt(t, s.Handler(addr), s, "/attention"); v.Needs.Tabs != nil {
		t.Errorf("Needs you has tabs: %+v", v.Needs.Tabs)
	}
}

// TestRefusesABarScriptOffItsOrigin: the script is a path on the view's own
// origin.
func TestRefusesABarScriptOffItsOrigin(t *testing.T) {
	for _, v := range []string{"https://host.example/bar.js", "http://host.example/bar.js", "//host.example/bar.js", `/\host.example/bar.js`, "javascript:alert(1)", "data:text/javascript,1", "bar.js", "/a b.js", "/\t/host.example/bar.js"} {
		if _, err := New(newFake(), Options{Addr: addr, BarScript: v}); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
	if _, err := New(newFake(), Options{Addr: addr, BarScript: "/host/bar.js?v=2"}); err != nil {
		t.Error(err)
	}
}
