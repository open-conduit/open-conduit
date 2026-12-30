package web

import "github.com/open-conduit/open-conduit/client"

// flowView is the flow a Work is part of (client.WorkFlow), for the page to
// draw.
type flowView struct {
	Boxes   []flowBox         `json:"boxes"`
	Links   []client.FlowLink `json:"links"`
	LeftOut int               `json:"left_out,omitempty"`
}

// flowBox is one box, with its times as the page counts them.
type flowBox struct {
	ID     string `json:"id"`
	Here   bool   `json:"here,omitempty"`
	Hidden bool   `json:"hidden,omitempty"`
	Erased bool   `json:"erased,omitempty"`
	Stage  int    `json:"stage"`
	// Scope is the project's name, left out when the flow is all in one.
	Scope   string               `json:"scope,omitempty"`
	Ref     string               `json:"ref,omitempty"`
	Title   string               `json:"title,omitempty"`
	Links   []client.DisplayLink `json:"links,omitempty"`
	Works   []string             `json:"works,omitempty"`
	AskedBy string               `json:"asked_by,omitempty"`
	// ForPerson is as client.FlowBox.ForPerson.
	ForPerson bool                `json:"for_person,omitempty"`
	After     []client.FlowReason `json:"after,omitempty"`
	State     string              `json:"state"`
	Detail    string              `json:"detail,omitempty"`
	Words     []string            `json:"words,omitempty"`
	Start     int64               `json:"start,omitempty"`
	End       int64               `json:"end,omitempty"`
}

// flowOf is nil for a flow of one box, which says nothing the page doesn't.
func flowOf(f client.WorkFlow) *flowView {
	if len(f.Boxes) < 2 {
		return nil
	}
	scopes := map[string]bool{}
	for _, b := range f.Boxes {
		scopes[b.ScopeID] = true
	}
	v := &flowView{Links: orEmpty(f.Links), LeftOut: f.LeftOut}
	for _, b := range f.Boxes {
		scope := b.ScopeName
		if scope == "" {
			scope = b.ScopeID
		}
		if len(scopes) == 1 {
			scope = ""
		}
		v.Boxes = append(v.Boxes, flowBox{ID: b.ID, Here: b.Here, Hidden: b.Hidden, Erased: b.Erased, Stage: b.Stage, Scope: scope, Ref: b.Ref, Title: b.Title, Links: b.Links, Works: b.WorkIDs,
			AskedBy: b.AskedBy, ForPerson: b.ForPerson, After: b.After, State: b.State, Detail: b.Detail, Words: b.Words, Start: millis(parseTime(b.StartedAt)), End: millis(parseTime(b.EndedAt))})
	}
	return v
}
