package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// paletteItem is one thing the jump palette offers: labels and a URL only.
type paletteItem struct {
	Label string `json:"label"`
	Hint  string `json:"hint"`
	Href  string `json:"href"`
	// Mark is the item's state mark, drawn by the server.
	Mark string `json:"mark,omitempty"`
	// Find is more text the item matches, unshown: a Work's summary.
	Find string `json:"find,omitempty"`
}

// paletteClosed is how many of the latest closed Work the palette offers.
const paletteClosed = 100

// palette feeds the jump palette: each open Work (from the cached read)
// and the latest closed, then each scope, then the pages.
func (s *Server) palette(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	wd := s.cachedWorld(ctx, false)
	// The open Work, then the latest closed: the palette jumps to what is
	// current, and finding older closed Work is the Work list's search.
	closed, _, _ := s.closedWork(ctx, url.Values{"sort": {"-updated"}}, paletteClosed)
	var items []paletteItem
	label, scope := s.labeler(ctx), scopeNamer(wd.Scopes)
	for _, v := range slices.Concat(wd.Works, closed) {
		in := scope(v.ScopeID)
		items = append(items, paletteItem{Label: v.Label(), Hint: joinDot(besides(in, label(v.Source)), in, strings.ToLower(v.Disp.Label)), Href: "/work?" + url.Values{"id": {v.ID}}.Encode(), Mark: string(markSVG(v.Disp.Kind, 12, "")), Find: v.Summary})
	}
	for _, sc := range wd.Scopes {
		items = append(items, paletteItem{Label: scope(sc.ID), Hint: "scope", Href: "/config?" + url.Values{"scope": {sc.ID}}.Encode()})
	}
	items = append(items,
		paletteItem{Label: "Work", Hint: "page", Href: "/"},
		paletteItem{Label: "Needs you", Hint: "page", Href: "/attention"},
		paletteItem{Label: "Configuration", Hint: "page", Href: "/config"},
	)
	if s.opts.BarScript != "" {
		for _, t := range groupTabs[1:] {
			items = append(items, paletteItem{Label: t.Label, Hint: "page", Href: t.Href})
		}
	}
	for _, p := range s.navPages(r.Context()) {
		items = append(items, paletteItem{Label: p.Title, Hint: "page", Href: p.Href})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}
