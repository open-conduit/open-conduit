package management

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// OpenAPI is the management API's published description: an OpenAPI 3.1
// document of every operator route, generated from the route table and the
// request and response types each handler's signature declares (respond,
// accept), so it says what the server does. The toolbelt's routes are left
// out: an execution reaches them with its own token, never an operator.
// The document is deterministic, so a checked-in copy shows any drift.
func OpenAPI() ([]byte, error) {
	doc, err := openAPI(routes)
	if err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// OpenAPIPath is where the published description is served from the docs
// site, and checked in under site/public.
const OpenAPIPath = "/openapi/management-v1.json"

// routeQuery is the query parameters of the routes that aren't lists (a
// list's are listFilters, with limit and cursor), with what each means.
var routeQuery = map[string][]queryParam{
	"work/*":            {{"annotations", "`runtime` leaves out the extensions' annotations, keeping the host's own."}},
	"events/*":          {{"with", "`route` adds the Event's routing explanation, as `GET /v1/events/{id}/route` gives it."}},
	"work/*/continuity": {{"tail", "The most bytes of each output to return, from the end: a positive byte count up to 4 MiB (64 KiB by default)."}},
	"runs/*/live":       {{"tail", "The most bytes of each output to return, from the end: a positive byte count up to 4 MiB (64 KiB by default)."}},
	"doctor":            {{"check_secrets", "`true` resolves every secret reference the config makes, and needs admin."}},
	"usage": {
		{"from", "The first UTC day, `YYYY-MM-DD` (29 days before `to` by default). At most a year before `to`."},
		{"to", "The last UTC day, `YYYY-MM-DD` (today by default)."},
		{"top", "How many of the Work, and of the runs, that cost the most in that time to list too, the dearest first (1 to 100; none by default)."},
		{"person", "Gives only the budgets one person has, each with what they have used, and no days: `kind:id`, such as `github:octocat`. It goes with no other parameter."},
	},
	"audit": {
		{"after", "The sequence to read after (0, the default, reads from the start)."},
		{"limit", "1 to 1000 records (1000 by default)."},
	},
}

type queryParam struct{ name, description string }

// listQuery is each list endpoint's query filters, described.
var filterDescriptions = map[string]string{
	"with":    "Adds to each item what its own endpoint returns, comma-separated. On events, `description` adds what the event says to a person reading its Work's history.",
	"sort":    "The order of the list; a leading `-` puts the latest first.",
	"key":     "The external ID of a correlation key, whatever its source. It also finds the keys beneath it: `issue/12` finds `issue/12/generation/2`, and not `issue/120`.",
	"q":       "Words that must all appear in each Work's title, reference, kind, ID, scope (its ID or name), state, keys, requester, links or latest outcome.",
	"may":     "Keeps only the scopes the caller holds this role in: `view`, `operate`, `configure` or `admin`.",
	"enabled": "`true` or `false`.",
	"state":   "A state, or several comma-separated where the list allows.",
}

// openAPIErrorCodes are the error codes every route may answer with, by
// HTTP status; a route's own are in its description in the HTTP API
// reference.
const openAPIErrors = "A failure is `{\"error\": {\"code\", \"message\", \"request_id\", \"details\"?}}` with an HTTP status to match: `400 malformed`, `invalid_filter`, `query_not_allowed`, `idempotency_key_required` or `invalid_idempotency_key`, `401 unauthenticated` or `subject_unauthenticated`, `403 forbidden_role`, `forbidden_scope`, `forbidden_subject`, `subject_not_permitted` or `wrong_credential_class`, `404 not_found`, `405 method_not_allowed`, `409 revision_conflict`, `state_conflict` or `idempotency_conflict`, `410 cursor_expired`, `413 body_too_large`, `422 invalid_request` or `invalid_config` (with `details`: each diagnostic's `path`, `code` and `message`), `429 too_many_auth_failures` and `503 unavailable` (retry) or `503 starting` (the daemon holds its state but doesn't serve yet; the message says what it is doing). A route may answer with codes of its own; the HTTP API reference names them."

const openAPIDescription = `The daemon's management API: what the CLI, the terminal UI and the web view use, and what a tool of your own can call. It is served over the Unix socket ` + "`<state>/management.sock`" + `, and over a management listener when one is configured; the host name in a URL over the socket is not used.

Every request carries an operator credential as ` + "`Authorization: Bearer <token>`" + `. Each route needs a least role (` + "`x-open-conduit-role`" + `: view, operate, configure or admin), checked where it is served, and acts on a target (` + "`x-open-conduit-target`" + `) whose scope a scoped grant must cover. A client that acts for the people signed in to it names one in ` + "`Open-Conduit-Subject`" + `, or sends their own credential in ` + "`Open-Conduit-Subject-Token`" + `.

A success is ` + "`{\"data\": …}`" + `. ` + openAPIErrors + ` Every response has an ` + "`X-Request-Id`" + ` header.

A request that changes something takes a JSON body of at most 1 MiB (14 MiB for an extension operation on ` + "`POST /v1/toolbelt/call`" + `, whose input reaches its extension in one message) and no query string; unknown, duplicate and null fields are refused as ` + "`400 malformed`" + `. An ` + "`Idempotency-Key`" + ` (1 to 128 printable ASCII characters) makes it safe to retry: the same key with the same body, within 30 days, returns the first response, and with another body is ` + "`409 idempotency_conflict`" + `. ` + "`x-open-conduit-idempotency-key`" + ` says where it is required.

IDs are opaque and often contain ` + "`/`" + `: percent-encode the whole ID as one path segment. A list returns ` + "`{\"items\", \"next_cursor\"}`" + `; pass ` + "`next_cursor`" + ` back as ` + "`cursor`" + `, with the same filters, until it is empty. A cursor expires after 15 minutes (` + "`410 cursor_expired`" + `). A record read by ID carries an ` + "`ETag`" + ` of its revision, and ` + "`If-None-Match`" + ` with it answers ` + "`304`" + ` while it is unchanged.

Sequences, revisions and generations are decimal strings, and times are RFC 3339 in UTC. Optional fields are omitted rather than null.`

type openAPIGen struct {
	// schemas are the named schemas so far, by component name; names
	// their component names by type and use.
	schemas map[string]any
	names   map[schemaKey]string
	taken   map[string]schemaKey
}

// schemaKey is a type as a request reads it or a response writes it. A
// response writes every field without omitempty, a nil pointer among them
// as null; a request may leave any field out and refuses null, so a type
// used both ways has two schemas.
type schemaKey struct {
	t       reflect.Type
	request bool
}

func openAPI(rs []route) (map[string]any, error) {
	g := &openAPIGen{schemas: map[string]any{}, names: map[schemaKey]string{}, taken: map[string]schemaKey{}}
	paths := map[string]map[string]any{}
	for i := range rs {
		rt := &rs[i]
		if rt.pattern[0] == "toolbelt" {
			continue
		}
		path := strings.TrimPrefix(routePath(rt), "/v1")
		op, err := g.operation(rt)
		if err != nil {
			return nil, err
		}
		item := paths["/v1"+path]
		if item == nil {
			item = map[string]any{}
			if params := pathParams(routePath(rt)); len(params) > 0 {
				item["parameters"] = params
			}
			paths["/v1"+path] = item
		}
		item[strings.ToLower(rt.method)] = op
	}
	g.schemas["Error"] = map[string]any{
		"type":     "object",
		"required": []string{"error"},
		"properties": map[string]any{"error": map[string]any{
			"type":     "object",
			"required": []string{"code", "message", "request_id"},
			"properties": map[string]any{
				"code":       map[string]any{"type": "string", "description": "A stable code, such as `not_found`."},
				"message":    map[string]any{"type": "string"},
				"request_id": map[string]any{"type": "string", "description": "The response's `X-Request-Id`."},
				"details":    map[string]any{"description": "More about the failure: for `invalid_config`, each diagnostic's `path`, `code` and `message`."},
			},
		}},
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "Open Conduit management API",
			"version":     APIVersion,
			"description": openAPIDescription,
			"license":     map[string]any{"name": "MIT", "identifier": "MIT"},
		},
		"servers":  []any{map[string]any{"url": "http://localhost", "description": "The management socket (the host name is not used) or a management listener's address."}},
		"security": []any{map[string]any{"bearer": []string{}}},
		"paths":    paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{"bearer": map[string]any{
				"type": "http", "scheme": "bearer",
				"description": "An operator credential: the owner's from `<state>/private/operator.token`, one `open-conduit auth add` issued, or a trusted identity provider's token.",
			}},
			"parameters": map[string]any{
				"IdempotencyKeyRequired": idempotencyParam(true),
				"IdempotencyKeyOptional": idempotencyParam(false),
				"Subject": map[string]any{
					"name": "Open-Conduit-Subject", "in": "header", "required": false,
					"description": "`KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor.",
					"schema":      map[string]any{"type": "string"},
				},
				"SubjectToken": map[string]any{
					"name": "Open-Conduit-Subject-Token", "in": "header", "required": false,
					"description": "The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`.",
					"schema":      map[string]any{"type": "string"},
				},
				"Limit": map[string]any{
					"name": "limit", "in": "query", "required": false,
					"description": "Items per page: 1 to 200 (50 by default).",
					"schema":      map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
				},
				"Cursor": map[string]any{
					"name": "cursor", "in": "query", "required": false,
					"description": "The previous page's `next_cursor`, with the same filters.",
					"schema":      map[string]any{"type": "string"},
				},
			},
			"responses": map[string]any{"Error": map[string]any{
				"description": openAPIErrors,
				"content":     map[string]any{"application/json": map[string]any{"schema": ref("Error")}},
			}},
			"schemas": g.schemas,
		},
	}, nil
}

func idempotencyParam(required bool) map[string]any {
	d := "Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters."
	if required {
		d += " Required: a request without one is `400 idempotency_key_required`."
	}
	return map[string]any{"name": "Idempotency-Key", "in": "header", "required": required, "description": d,
		"schema": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}}
}

func ref(name string) map[string]any {
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func pathParams(path string) []any {
	var out []any
	for _, seg := range strings.Split(path, "/") {
		if strings.HasPrefix(seg, "{") {
			name := strings.Trim(seg, "{}")
			d := "The record's ID, percent-encoded as one path segment."
			switch name {
			case "provider":
				d = "The action provider: an extension's name."
			case "action":
				d = "The action's ID."
			case "type":
				d = "The extension entry's type, as the scope's config has it."
			case "name":
				d = "The extension entry's name in the scope."
			case "probe":
				d = "The probe's full name: its extension's, a dot and its own, such as mcp.server."
			case "field":
				d = "The field at the top level of the entry's config."
			}
			out = append(out, map[string]any{"name": name, "in": "path", "required": true, "description": d, "schema": map[string]any{"type": "string"}})
		}
	}
	return out
}

func (g *openAPIGen) operation(rt *route) (map[string]any, error) {
	e := apiRoute(rt)
	op := map[string]any{
		"operationId":             rt.handler.name,
		"summary":                 rt.method + " " + e.Path,
		"tags":                    []string{tagOf(rt)},
		"x-open-conduit-role":     e.Role,
		"x-open-conduit-target":   e.Target,
		"responses":               map[string]any{"4XX": map[string]any{"$ref": "#/components/responses/Error"}, "5XX": map[string]any{"$ref": "#/components/responses/Error"}},
		"x-open-conduit-mutation": rt.mutation,
	}
	params := []any{map[string]any{"$ref": "#/components/parameters/Subject"}, map[string]any{"$ref": "#/components/parameters/SubjectToken"}}
	switch e.IdempotencyKey {
	case "required":
		params = append(params, map[string]any{"$ref": "#/components/parameters/IdempotencyKeyRequired"})
	case "optional":
		params = append(params, map[string]any{"$ref": "#/components/parameters/IdempotencyKeyOptional"})
	}
	if e.IdempotencyKey != "" {
		op["x-open-conduit-idempotency-key"] = e.IdempotencyKey
	}
	key := strings.Join(rt.pattern, "/")
	if rt.method == "GET" {
		if _, list := listFilters[key]; list && key != "audit" {
			params = append(params, map[string]any{"$ref": "#/components/parameters/Limit"}, map[string]any{"$ref": "#/components/parameters/Cursor"})
			for _, f := range e.Filters {
				p := map[string]any{"name": f, "in": "query", "required": false, "schema": map[string]any{"type": "string"}}
				if d, ok := filterDescriptions[f]; ok {
					p["description"] = d
				}
				params = append(params, p)
			}
		}
		for _, q := range routeQuery[key] {
			params = append(params, map[string]any{"name": q.name, "in": "query", "required": false, "description": q.description, "schema": map[string]any{"type": "string"}})
		}
	}
	op["parameters"] = params
	responses := op["responses"].(map[string]any)
	h := rt.handler
	switch {
	case h.out != nil:
		s, err := g.schema(h.out, false)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", rt.method, e.Path, err)
		}
		for _, status := range h.statuses {
			responses[strconv.Itoa(status)] = map[string]any{
				"description": successDescription(status),
				"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
					"type": "object", "required": []string{"data"}, "properties": map[string]any{"data": s},
				}}},
			}
		}
	case h.name == "artifactContent":
		for _, status := range h.statuses {
			d := "The artifact's bytes."
			if status == 206 {
				d = "The one byte range a `Range` header asks for."
			}
			responses[strconv.Itoa(status)] = map[string]any{
				"description": d,
				"content":     map[string]any{"application/octet-stream": map[string]any{"schema": map[string]any{"type": "string", "contentMediaType": "application/octet-stream"}}},
			}
		}
	case h.name == "openTerminal":
		responses["101"] = map[string]any{"description": "A WebSocket to the Work's terminal."}
	default:
		return nil, fmt.Errorf("%s %s: the route declares no response; use respond or accept", rt.method, e.Path)
	}
	if h.in != nil {
		s, err := g.schema(h.in, true)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", rt.method, e.Path, err)
		}
		// Only a DELETE may come without a body (serve refuses any other
		// request without JSON), so a noBody route's {} is optional there
		// alone.
		optional := h.in == reflect.TypeFor[noBody]() && rt.method == "DELETE"
		body := map[string]any{"required": !optional, "content": map[string]any{"application/json": map[string]any{"schema": s}}}
		op["requestBody"] = body
	}
	return op, nil
}

// successDescription says what a success status means in this API.
func successDescription(status int) string {
	switch status {
	case 200:
		return "Success: the data in its envelope."
	case 201:
		return "Created: what the request made, in its envelope."
	case 202:
		return "Accepted: the request is recorded and the runtime acts on it. The data is in its envelope."
	}
	return "Success."
}

// apiRoute is rt as APIRoutes reports it.
func apiRoute(rt *route) APIRoute {
	for _, e := range APIRoutes() {
		if e.Method == rt.method && e.Path == routePath(rt) {
			return e
		}
	}
	return APIRoute{Method: rt.method, Path: routePath(rt)}
}

// tagOf groups a route by the first segment of its path.
func tagOf(rt *route) string {
	return rt.pattern[0]
}

var (
	timeType      = reflect.TypeFor[time.Time]()
	rawType       = reflect.TypeFor[json.RawMessage]()
	marshalerType = reflect.TypeFor[json.Marshaler]()
	textType      = reflect.TypeFor[encoding.TextMarshaler]()
)

// schema is t's JSON Schema as encoding/json writes it: a named struct as a
// reference to its component.
func (g *openAPIGen) schema(t reflect.Type, request bool) (map[string]any, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == timeType:
		return map[string]any{"type": "string", "format": "date-time"}, nil
	case t == rawType:
		return map[string]any{"description": "Any JSON value."}, nil
	case t.Implements(marshalerType) || reflect.PointerTo(t).Implements(marshalerType):
		return nil, fmt.Errorf("%s marshals itself: describe it or give it a plain type", t)
	case t.Kind() != reflect.String && (t.Implements(textType) || reflect.PointerTo(t).Implements(textType)):
		return nil, fmt.Errorf("%s marshals itself as text: describe it or give it a plain type", t)
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}, nil
	case reflect.Bool:
		return map[string]any{"type": "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return map[string]any{"type": "integer"}, nil
	case reflect.Int64, reflect.Uint64:
		return map[string]any{"type": "integer", "format": "int64"}, nil
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}, nil
	case reflect.Interface:
		return map[string]any{"description": "Any JSON value."}, nil
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string", "contentEncoding": "base64"}, nil
		}
		items, err := g.schema(t.Elem(), request)
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "array", "items": items}, nil
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return nil, fmt.Errorf("%s: a map's keys must be strings", t)
		}
		values, err := g.schema(t.Elem(), request)
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "object", "additionalProperties": values}, nil
	case reflect.Struct:
		if t.Name() == "" {
			return g.object(t, request)
		}
		name := g.name(schemaKey{t, request})
		if _, done := g.schemas[name]; !done {
			g.schemas[name] = nil // reserved while its fields are described
			s, err := g.object(t, request)
			if err != nil {
				return nil, err
			}
			g.schemas[name] = s
		}
		return ref(name), nil
	}
	return nil, fmt.Errorf("%s: no JSON Schema for its kind", t)
}

// object is a struct's schema: each field encoding/json writes, embedded
// structs' fields in place. A response's fields without omitempty are
// required. A request takes no other fields, and requires those its
// handler refuses it without: each tagged `api:"required"`, and of each
// group tagged `api:"oneof=GROUP"` exactly one, or `api:"anyof=GROUP"` at
// least one.
func (g *openAPIGen) object(t reflect.Type, request bool) (map[string]any, error) {
	o := objectFields{props: map[string]any{}, groups: map[string][]string{}, exclusive: map[string]bool{}}
	if err := g.fields(t, request, &o); err != nil {
		return nil, err
	}
	sort.Strings(o.required)
	out := map[string]any{"type": "object", "properties": o.props}
	if len(o.required) > 0 {
		out["required"] = o.required
	}
	if request {
		out["additionalProperties"] = false
		names := make([]string, 0, len(o.groups))
		for name := range o.groups {
			names = append(names, name)
		}
		sort.Strings(names)
		var allOf []any
		for _, name := range names {
			var alts []any
			// Each alternative names its field's schema as well as
			// requiring it, so a generated client's types say which.
			for _, f := range o.groups[name] {
				alts = append(alts, map[string]any{"required": []string{f}, "properties": map[string]any{f: o.props[f]}})
			}
			kind := "anyOf"
			if o.exclusive[name] {
				kind = "oneOf"
			}
			allOf = append(allOf, map[string]any{kind: alts})
		}
		// Under allOf, as a constraint beside the properties: a generated
		// client then joins it to them rather than offering it instead.
		if len(allOf) > 0 {
			out["allOf"] = allOf
		}
	}
	return out, nil
}

// objectFields is a struct's fields as object collects them: each one's
// schema, those required, and a request's groups of alternatives by name
// (exclusive for oneof).
type objectFields struct {
	props     map[string]any
	required  []string
	groups    map[string][]string
	exclusive map[string]bool
}

func (g *openAPIGen) fields(t reflect.Type, request bool, o *objectFields) error {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				if err := g.fields(ft, request, o); err != nil {
					return err
				}
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		var s map[string]any
		var err error
		if strings.Contains(","+opts+",", ",string,") {
			s = map[string]any{"type": "string"}
		} else if s, err = g.schema(f.Type, request); err != nil {
			return fmt.Errorf("%s.%s: %w", t.Name(), f.Name, err)
		}
		omit := strings.Contains(","+opts+",", ",omitempty,") || strings.Contains(","+opts+",", ",omitzero,")
		if !omit && !request && f.Type.Kind() == reflect.Pointer {
			s = map[string]any{"anyOf": []any{s, map[string]any{"type": "null"}}}
		}
		if d := f.Tag.Get("doc"); d != "" {
			s["description"] = d
		}
		o.props[name] = s
		if !request {
			if !omit {
				o.required = append(o.required, name)
			}
			continue
		}
		switch api := f.Tag.Get("api"); {
		case api == "":
		case api == "required":
			o.required = append(o.required, name)
		case strings.HasPrefix(api, "oneof=") || strings.HasPrefix(api, "anyof="):
			group := api[len("oneof="):]
			o.groups[group] = append(o.groups[group], name)
			o.exclusive[group] = strings.HasPrefix(api, "oneof=")
		default:
			return fmt.Errorf("%s.%s: api tag %q is not required, oneof=GROUP or anyof=GROUP", t.Name(), f.Name, api)
		}
	}
	return nil
}

// name is a struct type's component name: its Go name without the wire
// prefix, an instance of a generic type named after its arguments
// (wireList[wireScope] is ScopeList), and qualified by its package when
// another package's type has the name already. A request's is suffixed
// Input, unless the type is a request's own (wirePostWorkRequest, keyIn).
func (g *openAPIGen) name(k schemaKey) string {
	if n, ok := g.names[k]; ok {
		return n
	}
	t := k.t
	base := t.Name()
	if i := strings.Index(base, "["); i >= 0 {
		args := strings.Split(strings.TrimSuffix(base[i+1:], "]"), ",")
		base = base[:i]
		var b strings.Builder
		for _, a := range args {
			b.WriteString(exported(strings.TrimPrefix(a[strings.LastIndex(a, ".")+1:], "wire")))
		}
		base = b.String() + exported(strings.TrimPrefix(base, "wire"))
	} else {
		base = exported(strings.TrimPrefix(base, "wire"))
	}
	if k.request && !strings.HasSuffix(t.Name(), "Request") && !strings.HasSuffix(t.Name(), "In") && t != reflect.TypeFor[noBody]() {
		base += "Input"
	}
	n := base
	if other, ok := g.taken[n]; ok && other != k {
		pkg := t.PkgPath()
		n = exported(pkg[strings.LastIndex(pkg, "/")+1:]) + base
	}
	g.names[k], g.taken[n] = n, k
	return n
}

func exported(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}
