package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestNamesTheDeploymentAndLinksBackToItsPortal: a view a company fronts
// with its own portal names the deployment beside the wordmark and in the
// title, and links back to the portal, escaped; the wordmark stays.
func TestNamesTheDeploymentAndLinksBackToItsPortal(t *testing.T) {
	s, err := New(newFake(), Options{Addr: addr, Name: "Acme <agents>", PortalURL: "https://portal.acme.example/home?a=1&b=2", PortalLabel: "Acme portal"})
	if err != nil {
		t.Fatal(err)
	}
	body := get(t, s, "/")
	for _, want := range []string{
		`<title>Work · Acme &lt;agents&gt; · Open Conduit</title>`,
		`<span class="deployment">Acme &lt;agents&gt;</span>`,
		`<a class="portal-link" href="https://portal.acme.example/home?a=1&amp;b=2"><span aria-hidden="true">←</span> Acme portal</a>`,
		`<span>Open<b>Conduit</b></span>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s:\n%s", want, body)
		}
	}

	// Without them, the view is Open Conduit's alone.
	plain, err := New(newFake(), Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	body = get(t, plain, "/")
	for _, absent := range []string{`class="deployment"`, `class="portal-link"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("unnamed view shows %s", absent)
		}
	}
	if !strings.Contains(body, `<title>Work · Open Conduit</title>`) {
		t.Fatalf("unnamed view's title changed:\n%s", body)
	}

	// A relative link is the view's own origin; the label defaults.
	s, err = New(newFake(), Options{Addr: addr, PortalURL: "/portal"})
	if err != nil {
		t.Fatal(err)
	}
	if body := get(t, s, "/"); !strings.Contains(body, `href="/portal"><span aria-hidden="true">←</span> Portal</a>`) {
		t.Fatalf("relative portal link:\n%s", body)
	}
}

// TestRefusesAPortalLinkOffHTTPS: the portal link is https:// or a path on
// the view's own origin, and the name and label are one short line.
func TestRefusesAPortalLinkOffHTTPS(t *testing.T) {
	for _, o := range []Options{
		{PortalURL: "http://portal.acme.example"},
		{PortalURL: "javascript:alert(1)"},
		{PortalURL: "//evil.example"},
		{PortalURL: "/\\evil.example"},
		{PortalURL: "https://"},
		{PortalURL: "https://user:pw@portal.acme.example"},
		{PortalURL: "portal"},
		{PortalURL: "/a b"},
		{PortalLabel: "Portal"},
		{Name: "Acme\nagents"},
		{Name: strings.Repeat("a", maxBrandText+1)},
		{PortalURL: "/portal", PortalLabel: "a\tb"},
	} {
		o.Addr = addr
		if _, err := New(newFake(), o); err == nil {
			t.Errorf("accepted %+v", o)
		}
	}
}

// TestNamesTheDomainTheThemeIsSharedOver: theme.js finds the domain on the
// page, and a view given none says nothing of one.
func TestNamesTheDomainTheThemeIsSharedOver(t *testing.T) {
	for given, want := range map[string]string{
		"":                  `<html lang="en">`,
		"acme.example":      `<html lang="en" data-theme-domain="acme.example">`,
		".Acme.example":     `<html lang="en" data-theme-domain="acme.example">`,
		"view.acme.example": `<html lang="en" data-theme-domain="view.acme.example">`,
	} {
		s, err := New(newFake(), Options{Addr: addr, Host: "view.acme.example", ThemeDomain: given})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "view.acme.example"
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testSession(s)})
		w := httptest.NewRecorder()
		s.Handler(addr).ServeHTTP(w, req)
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("theme domain %q: missing %s", given, want)
		}
	}
}

// TestRefusesAThemeDomainTheViewIsNotOn: a browser would drop the cookie, so
// the view says so when it starts.
func TestRefusesAThemeDomainTheViewIsNotOn(t *testing.T) {
	for host, domains := range map[string][]string{
		"view.acme.example": {"other.example", "me.example", "x.view.acme.example", "example", ".", " ", "https://acme.example", "acme.example; Path=/x", "acme.example:443"},
		"127.0.0.1":         {"127.0.0.1", "0.0.1"},
	} {
		for _, d := range domains {
			if _, err := New(newFake(), Options{Addr: addr, Host: host, ThemeDomain: d}); err == nil {
				t.Errorf("accepted %q for %s", d, host)
			}
		}
	}
}

// TestThemeMenuOffersTheSystem: every choice of theme is in the menu, the
// system's too, which is how a person who chose one goes back.
func TestThemeMenuOffersTheSystem(t *testing.T) {
	_, s := example(t)
	_, menu, _ := strings.Cut(get(t, s, "/"), "data-theme-menu")
	menu, _, _ = strings.Cut(menu, "</details>")
	for _, theme := range []string{"system", "light", "dark"} {
		if n := strings.Count(menu, `data-theme-set="`+theme+`"`); n != 1 {
			t.Errorf("the theme menu offers %s %d times", theme, n)
		}
	}
}
