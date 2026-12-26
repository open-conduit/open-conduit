package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// A host that serves the view behind a site of its own can draw the bar at
// the top itself (Options.BarScript): the layout gives its script an element
// to fill, which says where the person is and how much needs them, and the
// view's own bar stays until the script marks the element ready. The view
// then folds its internals away: there is no status bar, and Spend,
// Configuration, the admin pages and what the status bar said are one group with
// its own tabs. What a script can rely on is in the team guide.

// checkBarScript accepts a path on the view's own origin only: the pages'
// Content-Security-Policy runs no script from anywhere else.
func checkBarScript(v string) error {
	if v != "" && !onOwnOrigin(v) {
		return fmt.Errorf("bar script %q must be a path on the view's own origin, starting with /", v)
	}
	return nil
}

// Section is the part of the view the page is in, for the host's script:
// work, attention, config, admin, page (an extension's), or "" for none.
func (p *page) Section() string {
	switch {
	case p.Nav == "runs":
		return "work"
	case strings.HasPrefix(p.Nav, "page:"):
		return "page"
	case p.Nav == "" && p.Tab != "", p.Nav == "spend":
		return "admin"
	}
	return p.Nav
}

// PageID is the ID of the extension page this is, or "".
func (p *page) PageID() string {
	id, _ := strings.CutPrefix(p.Nav, "page:")
	if id == p.Nav {
		return ""
	}
	return id
}

// PagesJSON is the extension pages in the navigation, for the host's script
// to link to.
func (p *page) PagesJSON() (string, error) {
	type link struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Href  string `json:"href"`
	}
	links := []link{}
	for _, x := range p.Pages {
		links = append(links, link{ID: x.ID, Title: x.Title, Href: x.Href})
	}
	b, err := json.Marshal(links)
	return string(b), err
}

// groupTab is one tab of the group the view's internals are folded into.
type groupTab struct{ ID, Label, Href string }

var groupTabs = []groupTab{
	{"spend", "Spend", "/spend"},
	{"config", "Configuration", "/config"},
	{"secrets", "Secrets", "/secrets"},
	{"operators", "Operators", "/operators"},
	{"doctor", "Doctor", "/doctor"},
	{"status", "Status", "/status"},
}

// GroupTabs are the group's tabs, or none when the view has its own bar.
func (p *page) GroupTabs() []groupTab {
	if p.BarScript == "" {
		return nil
	}
	return groupTabs
}

// statusPage shows what the status bar does in a view with its own bar.
func (s *Server) statusPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "status", &page{Title: "Status", Nav: "admin", Tab: "status"}, nil)
}

// needsTab makes the Work list's Needs you tab open the Needs you page, with
// its count, in place of listing the same Work.
func needsTab(tabs []tabView, n int, on bool) []tabView {
	for i := range tabs {
		switch {
		case tabs[i].Label == railGroups[0].Label:
			tabs[i] = tabView{Label: tabs[i].Label, Href: "/attention", N: n, On: on || tabs[i].On, Unread: tabs[i].Unread}
		case on:
			tabs[i].On = false
		}
	}
	return tabs
}
