package management

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/storage"
)

// Extension actions (issue #51): GET /scopes/{id}/actions and
// GET /work/{id}/actions list what each provider offers on the target now;
// POST …/actions/{provider}/{action} invokes one as the operator whose
// credential made the request, or the person it acts for. The
// provider authorises the call and returns the Event; this server accepts it
// under core.action. A refusal is the provider's code and message, and
// leaves no Event.

// wireAction is one available action.
type wireAction struct {
	Provider string   `json:"provider"`
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Prompt   string   `json:"prompt,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	Pattern  string   `json:"pattern,omitempty" doc:"A regular expression (RE2) the whole of any input the action takes matches. An action without one may take any input."`
	Awaited  bool     `json:"awaited,omitempty"`
	Secret   string   `json:"secret,omitempty"`
	Opening  string   `json:"opening,omitempty"`
}

var actionID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// actionTarget reads a route's target: a scope, or Work and its scope.
func (s *Server) actionTarget(c *call, work bool) (extension.ActionTarget, error) {
	var t extension.ActionTarget
	err := s.read(c.ctx, func(tx storage.Tx) error {
		scope := domain.ID(c.params[0])
		if work {
			w, e := tx.Work(domain.ID(c.params[0]))
			if e != nil {
				return e
			}
			t.Work, scope = &w, w.ScopeID
		}
		var e error
		t.Scope, e = tx.Scope(scope)
		return e
	})
	return t, err
}

func (s *Server) providers(ctx context.Context, scope domain.ID) map[string]extension.ActionProvider {
	if s.o.Actions == nil {
		return nil
	}
	return s.o.Actions(ctx, scope)
}

// wellFormed is one provider's well-formed actions.
func wellFormed(name string, actions []extension.Action) []wireAction {
	var out []wireAction
	for _, a := range actions {
		if !actionID.MatchString(a.ID) || strings.TrimSpace(a.Label) == "" || len(a.Label) > 200 || len(a.Prompt) > 200 || len(a.Opening) > 200 {
			continue
		}
		// An action asking for a secret needs a prompt and a name the
		// secret store accepts, and takes no choices or opening message.
		if a.Secret != "" && (a.Prompt == "" || a.Opening != "" || len(a.Choices) > 0 || !config.ValidSecretName(a.Secret)) {
			continue
		}
		out = append(out, wireAction{Provider: name, ID: a.ID, Label: a.Label, Prompt: a.Prompt, Choices: choices(a), Pattern: pattern(a), Awaited: a.Awaited, Secret: a.Secret, Opening: a.Opening})
	}
	return out
}

// choices are a's well-formed choices: none unless it has a Prompt and
// every choice is a short, non-empty line.
func choices(a extension.Action) []string {
	if a.Prompt == "" || len(a.Choices) > 20 {
		return nil
	}
	for _, c := range a.Choices {
		if strings.TrimSpace(c) == "" || len(c) > 200 || strings.ContainsAny(c, "\r\n") {
			return nil
		}
	}
	return a.Choices
}

// pattern is a's well-formed pattern: none unless it has a Prompt and the
// pattern is short enough and compiles.
func pattern(a extension.Action) string {
	if a.Prompt == "" || len(a.Pattern) > extension.MaxActionPattern {
		return ""
	}
	if _, err := regexp.Compile(a.Pattern); err != nil {
		return ""
	}
	return a.Pattern
}

func (s *Server) listScopeActions(c *call) (int, *wireActions, error) { return s.listActions(c, false) }
func (s *Server) listWorkActions(c *call) (int, *wireActions, error)  { return s.listActions(c, true) }
func (s *Server) invokeScopeAction(c *call, in *wireActionRequest) (int, *wireActed, error) {
	return s.invokeAction(c, in, false)
}
func (s *Server) invokeWorkAction(c *call, in *wireActionRequest) (int, *wireActed, error) {
	return s.invokeAction(c, in, true)
}

func (s *Server) listActions(c *call, work bool) (int, *wireActions, error) {
	if err := noQuery(c); err != nil {
		return 0, nil, err
	}
	t, err := s.actionTarget(c, work)
	if err != nil {
		return 0, nil, err
	}
	v, cancel := s.viewer(c.ctx)
	defer cancel()
	return 200, &wireActions{Actions: v.view(t, true, false).actions}, nil
}

func (s *Server) invokeAction(c *call, in *wireActionRequest, work bool) (int, *wireActed, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	if len(in.Input) > 4096 {
		return 0, nil, fail(400, "malformed", "input is too long")
	}
	if utf8.RuneCountInString(in.Opening) > extension.MaxActionOpening {
		return 0, nil, fail(400, "malformed", "opening is over "+strconv.Itoa(extension.MaxActionOpening)+" characters")
	}
	t, err := s.actionTarget(c, work)
	if err != nil {
		return 0, nil, err
	}
	name, id := c.params[1], c.params[2]
	p, ok := s.providers(c.ctx, t.Scope.ID)[name]
	if !ok {
		return 0, nil, fail(404, "not_found", "no such action provider on this target")
	}
	accepted, added, msg, err := s.o.Control.Act(c.ctx, name, p, extension.ActionCall{Target: t, Action: id, Input: in.Input, Opening: strings.TrimSpace(in.Opening), Caller: c.who.acting().caller()}, c.key)
	if err != nil {
		return 0, nil, err
	}
	status := 200
	if added {
		status = 201
	}
	return status, &wireActed{Event: toEvent(accepted, t.Scope.ID), Message: msg}, nil
}
