package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// The answer is the extension's list as it gave it. A list there isn't is
// told apart: no such field to list, a scope that is off, a service that
// refused or couldn't be reached, and an extension that didn't answer.
func TestListChoices(t *testing.T) {
	var asked extension.ChoiceQuery
	list, failure := extension.ChoiceList{}, error(nil)
	s := &Server{o: Options{Choices: func(_ context.Context, q extension.ChoiceQuery) (extension.ChoiceList, error) {
		asked = q
		return list, failure
	}}}
	get := func(s *Server, query string) (string, error) {
		_, out, err := s.listChoices(&call{ctx: context.Background(), r: httptest.NewRequest("GET", "/v1/x"+query, nil), params: []string{"support/a", "slack", "helpdesk", "channels"}})
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	}
	if got, err := get(s, ""); err != nil || got != `{"items":[],"truncated":false}` {
		t.Errorf("nothing to name: %s %v", got, err)
	}
	if asked != (extension.ChoiceQuery{Scope: "support/a", Type: "slack", Entry: "helpdesk", Field: "channels"}) {
		t.Errorf("asked %+v", asked)
	}
	list = extension.ChoiceList{Items: []extension.Choice{{Value: "C1", Name: "general"}, {Value: "G2", Private: true}}, Truncated: true}
	if got, err := get(s, ""); err != nil || got != `{"items":[{"value":"C1","name":"general","private":false},{"value":"G2","name":"","private":true}],"truncated":true}` {
		t.Errorf("listed %s %v", got, err)
	}
	refused := func(what string, s *Server, query string, status int, code string) {
		t.Helper()
		got, err := get(s, query)
		if e := mapError(err); err == nil || e.status != status || e.code != code {
			t.Errorf("%s: %s %v, want %d %s", what, got, err, status, code)
		}
	}
	refused("a query", s, "?limit=1", 400, "invalid_filter")
	refused("a host with no extensions", &Server{}, "", 404, "not_found")
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{&extension.OperationError{Code: "slack_missing_scope", Message: "Slack refused"}, 502, "slack_missing_scope"},
		{storage.ErrNotFound, 404, "not_found"},
		{extension.ErrUnsupported, 404, "not_found"},
		{runtime.ErrScopeInactive, 409, "scope_inactive"},
		{context.DeadlineExceeded, 503, "unavailable"},
		{errors.New("something with a secret in it"), 503, "unavailable"},
	} {
		failure = c.err
		refused(c.err.Error(), s, "", c.status, c.code)
	}
}
