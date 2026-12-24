package extproc

import (
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// An operation acts for the Work that calls it, and a binding may be granted
// an operation in a scope that has nothing else of the extension's: one that
// takes work from another service and files issues in a different scope's
// tracker. The extension has no standing in that scope, so it can't look up
// even its caller. While it serves a call, and no longer, it may read that
// Work (the Work, its attempts, Events, Waits, unread input and retry) and
// ask what the Work's scope is authorized for (scope.authorize). The toolbelt
// has checked the call's authority by then. Everything else about the scope
// (its other Work, emitting Events, timers, actions, secrets) still needs the
// scope to use the extension (Deps.Scopes).

// servedWork is a Work whose calls the extension is serving: the scope their
// authority names, and how many are in flight.
type servedWork struct {
	scope domain.ID
	calls int
}

// grantCall lets the extension look up the Work a call acts for while it
// serves the call; the returned func ends that call's grant.
func (s *Service) grantCall(a extension.Authority) func() {
	if a.WorkID == "" || a.ScopeID == "" {
		return func() {}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.serving == nil {
		s.serving = map[domain.ID]*servedWork{}
	}
	g := s.serving[a.WorkID]
	if g == nil {
		g = &servedWork{scope: a.ScopeID}
		s.serving[a.WorkID] = g
	}
	g.calls++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if g.calls--; g.calls == 0 {
			delete(s.serving, a.WorkID)
		}
	}
}

// servedScope is the scope of a Work whose call the extension is serving.
func (s *Service) servedScope(work domain.ID) (domain.ID, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.serving[work]
	if g == nil {
		return "", false
	}
	return g.scope, true
}

// serves reports whether the extension is serving a call of work, in scope.
func (s *Service) serves(work, scope domain.ID) bool {
	served, ok := s.servedScope(work)
	return ok && served == scope
}

// servesEvent reports whether a, accepted into scope, is an Event of a Work
// whose call the extension is serving: one that names it or was routed to it.
func (s *Service) servesEvent(a domain.AcceptedEvent, scope domain.ID) bool {
	return s.serves(a.RoutedWorkID, scope) || s.serves(a.Event.WorkID, scope)
}

// servesScope reports whether the extension is serving a call from scope.
func (s *Service) servesScope(scope domain.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.serving {
		if g.scope == scope {
			return true
		}
	}
	return false
}
