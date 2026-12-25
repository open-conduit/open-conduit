package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
)

// workRoute is the first-party "work" route handler: it binds child Work,
// which another Work's execution asked for with create_work, to the route's
// binding. It takes only the child's own creation (a core.work.created Event
// from core.work for Work with a parent) whose kind its config lists:
//
//	{"handler": "work", "binding": "engineer", "config": {"kinds": [
//		{"kind": "agent.task.engineer", "description": "The engineering agent: code, builds, deploys and incidents."}]}}
//
// The operator decides in config which kinds exist, which binding does
// each and what each is for (the description an asking agent is shown, and
// what the child is called when its context gives no title); who may ask for
// a kind is the asking binding's work_kinds, checked by the host when it
// serves create_work.
type workRoute struct{}

// workRouteConfig is a work route's config.
type workRouteConfig struct {
	Kinds []workRouteKind `json:"kinds"`
}

// workRouteKind is one kind a work route takes, and what it is for.
type workRouteKind struct {
	Kind        string `json:"kind"`
	Description string `json:"description,omitempty"`
}

// takes reports whether the route takes child Work of kind.
func (c workRouteConfig) takes(kind string) (workRouteKind, bool) {
	for _, k := range c.Kinds {
		if k.Kind == kind {
			return k, true
		}
	}
	return workRouteKind{}, false
}

// workRouteKinds are the kinds a work route's config binds
// (config.Registry.HandlerWorkKinds); none when the config is invalid.
func workRouteKinds(raw json.RawMessage) []extension.WorkKind {
	c, err := parseWorkRoute(raw)
	if err != nil {
		return nil
	}
	kinds := make([]extension.WorkKind, 0, len(c.Kinds))
	for _, k := range c.Kinds {
		kinds = append(kinds, extension.WorkKind{Kind: k.Kind, Description: k.Description})
	}
	return kinds
}

// describeWorkKind is what a kind is for in a scope: the description the
// first route of the scope that binds it gives, whatever its handler
// (config.Registry.HandlerWorkKinds: the bundled work route's or an
// installed package's), or "".
func describeWorkKind(reg config.Registry) func(config.EffectiveScope, string) string {
	return func(scope config.EffectiveScope, kind string) string {
		for _, r := range scope.Routes {
			if k, ok := config.RoutedWorkKind(reg, r, kind); ok && k.Description != "" {
				return k.Description
			}
		}
		return ""
	}
}

// parseWorkRoute decodes and checks a work route's config: one or more
// kinds, each a namespaced Work kind, none repeated.
func parseWorkRoute(raw json.RawMessage) (workRouteConfig, error) {
	var c workRouteConfig
	if len(raw) == 0 {
		return c, errors.New(`a work route's config lists the kinds of child Work it takes: {"kinds": [{"kind": "agent.task.engineer", "description": "…"}]}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("a work route's config is {\"kinds\": [{\"kind\": ..., \"description\": ...}]}: %w", err)
	}
	if len(c.Kinds) == 0 {
		return c, errors.New("a work route's config lists at least one kind")
	}
	for i, k := range c.Kinds {
		if !config.WorkKind(k.Kind) {
			return c, fmt.Errorf("kind %q is not a Work kind: lower-case words joined by dots, such as agent.task.engineer", k.Kind)
		}
		if _, ok := (workRouteConfig{Kinds: c.Kinds[:i]}).takes(k.Kind); ok {
			return c, fmt.Errorf("kind %q is listed twice", k.Kind)
		}
	}
	return c, nil
}

func (workRoute) Match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if e.Type != "core.work.created" || e.Source != "core.work" {
		return extension.Skip("not the creation of child Work"), nil
	}
	if in.Work == nil || in.Work.ID != e.WorkID || in.Work.ParentID == "" {
		return extension.Skip("the Work it creates has no parent"), nil
	}
	c, err := parseWorkRoute(in.Route.Config.Data)
	if err != nil {
		return extension.Skip(err.Error()), nil
	}
	k, ok := c.takes(in.Work.Kind)
	if !ok {
		return extension.Skip("child Work of kind " + in.Work.Kind + ", which this route does not take"), nil
	}
	return extension.RouteDecision{Match: true, Reason: "child Work of kind " + in.Work.Kind, Display: k.display(*in.Work)}, nil
}

// display is what w, child Work of the kind, is called: the title its
// context gives, as operator views name Work without a display, else what
// the operator says the kind is for. nil when neither says, or w has a
// display already.
func (k workRouteKind) display(w domain.Work) *domain.WorkDisplay {
	if w.Display != nil {
		return nil
	}
	var c struct {
		Title string `json:"title"`
	}
	_ = json.Unmarshal(w.Context.Data, &c)
	for _, s := range []string{c.Title, k.Description} {
		if title := extension.Clip(s, extension.MaxDisplayTitle); title != "" {
			return &domain.WorkDisplay{Title: title}
		}
	}
	return nil
}
