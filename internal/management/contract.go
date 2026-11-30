package management

import (
	"reflect"
	"runtime"
	"strings"
)

// A route's handler, with the request body it reads and the data it
// answers with taken from its own signature, so the API's published
// description (OpenAPI) can't say something the handler doesn't do. in is
// nil for a route that reads no body; out is nil for one whose answer
// isn't a JSON envelope (a stream, a WebSocket, an artifact's bytes).
type handlerSpec struct {
	fn      func(*Server, *call) (int, any, error)
	in, out reflect.Type
	// name is the handler's method name: the route's operationId.
	name string
	// statuses are the HTTP statuses the handler answers a success with,
	// which the published description lists. A handler that answers with
	// another is a bug the server reports (undeclared_status).
	statuses []int
}

// successes is the statuses a route declares, 200 when it declares none.
func successes(statuses []int) []int {
	if len(statuses) == 0 {
		return []int{200}
	}
	return statuses
}

// declares reports whether status is one of the route's successes.
func (h handlerSpec) declares(status int) bool {
	for _, s := range h.statuses {
		if s == status {
			return true
		}
	}
	return false
}

// handlerName is the name of the method f is, (*Server).name.
func handlerName(f any) string {
	full := runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()
	return strings.TrimSuffix(full[strings.LastIndex(full, ".")+1:], "-fm")
}

// respond is a route that reads no body and answers with Out's JSON as
// its data, with one of statuses (200 when none are given).
func respond[Out any](f func(*Server, *call) (int, *Out, error), statuses ...int) handlerSpec {
	return handlerSpec{
		fn: func(s *Server, c *call) (int, any, error) {
			status, out, err := f(s, c)
			if out == nil {
				return status, nil, err
			}
			return status, out, err
		},
		out:      reflect.TypeFor[Out](),
		name:     handlerName(f),
		statuses: successes(statuses),
	}
}

// accept is a route that reads In from its JSON body and answers with
// Out's, with one of statuses (200 when none are given). The handler
// decodes the body with c.decode where it is ready to, into the In it is
// given, so what it reads is always In. A field of In tagged
// `api:"required"` is one the handler refuses the request without;
// `api:"oneof=GROUP"` marks fields of which the request gives exactly one,
// and `api:"anyof=GROUP"` fields of which it gives at least one.
func accept[In, Out any](f func(*Server, *call, *In) (int, *Out, error), statuses ...int) handlerSpec {
	return handlerSpec{
		fn: func(s *Server, c *call) (int, any, error) {
			in := new(In)
			c.in = in
			status, out, err := f(s, c, in)
			if out == nil {
				return status, nil, err
			}
			return status, out, err
		},
		in:       reflect.TypeFor[In](),
		out:      reflect.TypeFor[Out](),
		name:     handlerName(f),
		statuses: successes(statuses),
	}
}

// raw is a route whose answer isn't a JSON envelope: it writes its own
// response (an artifact's bytes, a WebSocket, a git exchange) or, for the
// toolbelt, answers with data the published description leaves out.
func raw(f func(*Server, *call) (int, any, error), statuses ...int) handlerSpec {
	return handlerSpec{fn: f, name: handlerName(f), statuses: successes(statuses)}
}

// noBody is the request of a route that takes an empty body or {}.
type noBody struct{}
