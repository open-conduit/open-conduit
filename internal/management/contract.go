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
}

// handlerName is the name of the method f is, (*Server).name.
func handlerName(f any) string {
	full := runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()
	return strings.TrimSuffix(full[strings.LastIndex(full, ".")+1:], "-fm")
}

// respond is a route that reads no body and answers with Out's JSON as
// its data.
func respond[Out any](f func(*Server, *call) (int, *Out, error)) handlerSpec {
	return handlerSpec{
		fn: func(s *Server, c *call) (int, any, error) {
			status, out, err := f(s, c)
			if out == nil {
				return status, nil, err
			}
			return status, out, err
		},
		out:  reflect.TypeFor[Out](),
		name: handlerName(f),
	}
}

// accept is a route that reads In from its JSON body and answers with
// Out's. The handler decodes the body with c.decode where it is ready to,
// into the In it is given, so what it reads is always In.
func accept[In, Out any](f func(*Server, *call, *In) (int, *Out, error)) handlerSpec {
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
		in:   reflect.TypeFor[In](),
		out:  reflect.TypeFor[Out](),
		name: handlerName(f),
	}
}

// raw is a route whose answer isn't a JSON envelope: it writes its own
// response (an artifact's bytes, a WebSocket, a git exchange) or, for the
// toolbelt, answers with data the published description leaves out.
func raw(f func(*Server, *call) (int, any, error)) handlerSpec {
	return handlerSpec{fn: f, name: handlerName(f)}
}

// noBody is the request of a route that takes an empty body or {}.
type noBody struct{}
