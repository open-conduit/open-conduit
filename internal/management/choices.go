package management

import (
	"context"
	"errors"
	"net/http"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Field choices (issue #1452): GET /scopes/{id}/extensions/{type}/{name}/choices/{field}
// answers what a field of an entry's config can name, from the extension that
// owns the entry's type (extension.ChoiceProvider), which asks the outside
// service with the entry's own credential. It is a read of the scope: nothing
// is written, and the answer isn't kept.

// wireChoices is what a field of an entry's config can name, as the outside
// service has it now. truncated says the service has more than items holds.
type wireChoices struct {
	Items     []wireChoice `json:"items"`
	Truncated bool         `json:"truncated"`
}

// wireChoice is one of them: value is what the field takes, name what people
// call it in the service ("" when it has no name), and private whether the
// service shows it only to some of its people.
type wireChoice struct {
	Value   string `json:"value"`
	Name    string `json:"name"`
	Private bool   `json:"private"`
}

// listChoices never answers with an empty list for a service it couldn't
// read. What the extension says of that failure is the service's answer, not
// a fault in the request, so it is a 502 with the extension's own code.
func (s *Server) listChoices(c *call) (int, *wireChoices, error) {
	if err := noQuery(c); err != nil {
		return 0, nil, err
	}
	if s.o.Choices == nil {
		return 0, nil, noChoices()
	}
	l, err := s.o.Choices(c.ctx, extension.ChoiceQuery{Scope: domain.ID(c.params[0]), Type: c.params[1], Entry: c.params[2], Field: c.params[3]})
	var refusal *extension.OperationError
	switch {
	case errors.As(err, &refusal):
		refused := mapError(err)
		refused.status = http.StatusBadGateway
		return 0, nil, refused
	case errors.Is(err, extension.ErrUnsupported), errors.Is(err, storage.ErrNotFound):
		return 0, nil, noChoices()
	case errors.Is(err, context.DeadlineExceeded):
		return 0, nil, fail(503, "unavailable", "the extension didn't answer in time; retry")
	case err != nil:
		return 0, nil, err
	}
	out := wireChoices{Items: make([]wireChoice, 0, len(l.Items)), Truncated: l.Truncated}
	for _, x := range l.Items {
		out.Items = append(out.Items, wireChoice(x))
	}
	return 200, &out, nil
}

func noChoices() *apiError {
	return fail(404, "not_found", "the scope has no entry of that type and name with a field of that name whose choices can be listed")
}
