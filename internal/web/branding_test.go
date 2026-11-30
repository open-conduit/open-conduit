package web

import (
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
		`<title>Runs · Acme &lt;agents&gt; · Open Conduit</title>`,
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
	if !strings.Contains(body, `<title>Runs · Open Conduit</title>`) {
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
