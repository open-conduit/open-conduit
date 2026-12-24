package web

import (
	"context"
	"strings"

	"github.com/open-conduit/open-conduit/client"
)

// What extensions contribute, rendered as data: panels and actions. Nothing
// here or in panels.html names an extension, so a new one shows up without
// changes. Panels follow extension/panel.go: each section's title, text,
// fields, table, links and action controls, in that order.

// panelView is a panel with what its controls need: the page and the
// target. Own says the panel is from the extension whose page it is on, so
// the page already says whose it is.
type panelView struct {
	client.Panel
	Page            *page
	ScopeID, WorkID string
	Own             bool
}

// actionView is one action control with its target and page. Back, when
// set, is where the change returns to instead of the page it is on (a
// confirmation page returns to where it was opened from).
type actionView struct {
	client.Action
	Page            *page
	ScopeID, WorkID string
	Back            string
}

// Return is where the action's change returns to.
func (a actionView) Return() string {
	if a.Back != "" {
		return a.Back
	}
	return a.Page.Back
}

// Hint is the control's one-line instruction: "label — prompt".
func (a actionView) Hint() string {
	if a.Prompt == "" || a.Prompt == a.Label {
		return a.Label
	}
	return a.Label + " — " + a.Prompt
}

// panels fetches a target's panels for p. A daemon too old to serve them
// shows none: its actions say it needs upgrading.
func (s *Server) panels(ctx context.Context, p *page, t client.ActionTarget) ([]panelView, error) {
	ps, err := s.src.Panels(ctx, t)
	if tooOld(err) {
		return nil, nil
	}
	out := make([]panelView, len(ps))
	for i, x := range ps {
		out[i] = panelView{Panel: x, Page: p, ScopeID: t.ScopeID, WorkID: t.WorkID}
	}
	return out, err
}

// actionIn is a panel section's action with the panel's target.
func actionIn(a client.Action, v panelView) actionView {
	return actionView{Action: a, Page: v.Page, ScopeID: v.ScopeID, WorkID: v.WorkID}
}

// panelsOf are the panels alone.
func panelsOf(vs []panelView) []client.Panel {
	out := make([]client.Panel, len(vs))
	for i, v := range vs {
		out[i] = v.Panel
	}
	return out
}

// unshown are the actions no panel offers.
func unshown(actions []client.Action, panels []client.Panel) []client.Action {
	in := map[[2]string]bool{}
	for _, p := range panels {
		for _, sec := range p.Sections {
			for _, a := range sec.Actions {
				in[[2]string{a.Provider, a.ID}] = true
			}
		}
	}
	var out []client.Action
	for _, a := range actions {
		if !in[[2]string{a.Provider, a.ID}] {
			out = append(out, a)
		}
	}
	return out
}

// paras splits a panel's text into paragraphs at blank lines.
func paras(s string) []string {
	var out []string
	for _, p := range strings.Split(s, "\n\n") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
