package management

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func openAPIDoc(t *testing.T, rs []route) map[string]any {
	t.Helper()
	doc, err := openAPI(rs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The published description has every operator route APIRoutes reports,
// with its role, target and Idempotency-Key, and nothing else: no
// toolbelt route, which only an execution's token reaches.
func TestOpenAPICoversEveryOperatorRoute(t *testing.T) {
	doc := openAPIDoc(t, routes)
	paths := doc["paths"].(map[string]any)
	seen := 0
	for _, r := range APIRoutes() {
		item, _ := paths[r.Path].(map[string]any)
		op, _ := item[strings.ToLower(r.Method)].(map[string]any)
		if strings.HasPrefix(r.Path, "/v1/toolbelt/") {
			if op != nil {
				t.Errorf("%s %s: a toolbelt route is published", r.Method, r.Path)
			}
			continue
		}
		if op == nil {
			t.Errorf("%s %s is not in the description", r.Method, r.Path)
			continue
		}
		seen++
		if op["x-open-conduit-role"] != r.Role || op["x-open-conduit-target"] != r.Target {
			t.Errorf("%s %s: role %v target %v, want %s %s", r.Method, r.Path, op["x-open-conduit-role"], op["x-open-conduit-target"], r.Role, r.Target)
		}
		if key, _ := op["x-open-conduit-idempotency-key"].(string); key != r.IdempotencyKey {
			t.Errorf("%s %s: Idempotency-Key %q, want %q", r.Method, r.Path, key, r.IdempotencyKey)
		}
		params, _ := json.Marshal(op["parameters"])
		for _, f := range r.Filters {
			if !bytes.Contains(params, []byte(`"name":"`+f+`"`)) {
				t.Errorf("%s %s: filter %s is not a parameter", r.Method, r.Path, f)
			}
		}
		// serve refuses a request without a JSON body unless it is a
		// DELETE, so only a DELETE's body may be optional.
		if body, ok := op["requestBody"].(map[string]any); ok && body["required"] != true && r.Method != "DELETE" {
			t.Errorf("%s %s: its body is optional, but serve requires one", r.Method, r.Path)
		}
		if _, ok := op["responses"].(map[string]any)["4XX"]; !ok {
			t.Errorf("%s %s: no error response", r.Method, r.Path)
		}
	}
	ops := 0
	for _, item := range paths {
		for k := range item.(map[string]any) {
			if k != "parameters" {
				ops++
			}
		}
	}
	if ops != seen || seen == 0 {
		t.Errorf("the description has %d operations, APIRoutes %d operator routes", ops, seen)
	}
}

// Every reference in the description resolves, and every path parameter
// is declared.
func TestOpenAPIReferencesResolve(t *testing.T) {
	doc := openAPIDoc(t, routes)
	b, _ := json.Marshal(doc)
	comps := doc["components"].(map[string]any)
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if r, ok := v["$ref"].(string); ok {
				parts := strings.Split(strings.TrimPrefix(r, "#/components/"), "/")
				if len(parts) != 2 || comps[parts[0]].(map[string]any)[parts[1]] == nil {
					t.Errorf("%s does not resolve", r)
				}
			}
			for _, x := range v {
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(doc)
	for path, item := range doc["paths"].(map[string]any) {
		declared, _ := json.Marshal(item.(map[string]any)["parameters"])
		for _, seg := range strings.Split(path, "/") {
			if strings.HasPrefix(seg, "{") && !bytes.Contains(declared, []byte(`"name":"`+strings.Trim(seg, "{}")+`"`)) {
				t.Errorf("%s: %s is not declared", path, seg)
			}
		}
	}
	if !bytes.Contains(b, []byte(`"openapi":"3.1.0"`)) {
		t.Error("not an OpenAPI 3.1 document")
	}
}

// A route that takes {} needs it unless it is a DELETE: serve refuses any
// other request without a JSON body, and an idempotent one hashes it.
func TestOpenAPIEmptyBodyRequiredButOnDelete(t *testing.T) {
	paths := openAPIDoc(t, routes)["paths"].(map[string]any)
	required := func(method, path string) any {
		op := paths[path].(map[string]any)[method].(map[string]any)
		return op["requestBody"].(map[string]any)["required"]
	}
	for _, path := range []string{"/v1/work/{id}/attach", "/v1/work/{id}/container-attach", "/v1/quiescence/stop"} {
		if required("post", path) != true {
			t.Errorf("POST %s: its {} body is optional", path)
		}
	}
	if required("delete", "/v1/secrets/{id}") != false {
		t.Error("DELETE /v1/secrets/{id}: its body is required")
	}
}

// The description is deterministic, and changes when a route, a request
// field or a response field does: the negative controls for the
// checked-in copy's drift test.
func TestOpenAPIDetectsDrift(t *testing.T) {
	render := func(rs []route) string {
		doc, err := openAPI(rs)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(doc)
		return string(b)
	}
	base := render(routes)
	if render(routes) != base {
		t.Fatal("the description is not deterministic")
	}
	find := func(rs []route, method, path string) *route {
		for i := range rs {
			if rs[i].method == method && routePath(&rs[i]) == path {
				return &rs[i]
			}
		}
		t.Fatalf("no route %s %s", method, path)
		return nil
	}
	type extraField struct {
		wireCreatedWork
		Extra string `json:"extra"`
	}
	type extraRequest struct {
		wirePostWorkRequest
		Extra string `json:"extra"`
	}
	type requiredDropped struct {
		ScopeID string `json:"scope_id" api:"required"`
		Kind    string `json:"kind" api:"required"`
		Binding string `json:"binding"`
	}
	type renamedField struct {
		Work    wireWork `json:"work"`
		EventID string   `json:"created_event_id"`
	}
	cases := map[string]func([]route) []route{
		"a route removed": func(rs []route) []route {
			return slices.DeleteFunc(rs, func(r route) bool { return r.method == "GET" && routePath(&r) == "/v1/runs/{id}/live" })
		},
		"a route's role changed": func(rs []route) []route {
			find(rs, "POST", "/v1/config/validate").mutation = false
			find(rs, "GET", "/v1/config").pattern = []string{"config", "now"}
			return rs
		},
		"a response field added": func(rs []route) []route {
			find(rs, "POST", "/v1/work").handler.out = reflect.TypeFor[extraField]()
			return rs
		},
		"a response field renamed": func(rs []route) []route {
			find(rs, "POST", "/v1/work").handler.out = reflect.TypeFor[renamedField]()
			return rs
		},
		"a request field added": func(rs []route) []route {
			find(rs, "POST", "/v1/work").handler.in = reflect.TypeFor[extraRequest]()
			return rs
		},
		"a request body dropped": func(rs []route) []route { find(rs, "POST", "/v1/drain").handler.in = nil; return rs },
		"a required request field unmarked": func(rs []route) []route {
			find(rs, "POST", "/v1/work").handler.in = reflect.TypeFor[requiredDropped]()
			return rs
		},
		"a success status changed": func(rs []route) []route {
			find(rs, "POST", "/v1/work").handler.statuses = []int{200}
			return rs
		},
		"a list filter added": func(rs []route) []route {
			listFilters["runs"] = append(slices.Clone(listFilters["runs"]), "extra")
			return rs
		},
	}
	for name, change := range cases {
		saved := listFilters["runs"]
		got := render(change(slices.Clone(routes)))
		listFilters["runs"] = saved
		if got == base {
			t.Errorf("%s: the description did not change", name)
		}
	}
	if render(routes) != base {
		t.Fatal("a case changed the route table itself")
	}
}

// A route's request and response are its handler's: respond and accept
// take them from the signature, so a handler can't answer with or read a
// type the description doesn't name.
func TestOpenAPITypesAreTheHandlers(t *testing.T) {
	r := find(t, "POST", "/v1/work")
	if r.handler.in != reflect.TypeFor[wirePostWorkRequest]() || r.handler.out != reflect.TypeFor[wireCreatedWork]() {
		t.Fatalf("POST /v1/work declares %v and %v", r.handler.in, r.handler.out)
	}
	if r.handler.name != "postWork" {
		t.Fatalf("operationId %q, want postWork", r.handler.name)
	}
	// A handler that reads a body it doesn't declare is refused, not
	// decoded into something else.
	c := &call{rt: find(t, "GET", "/v1/health"), body: []byte(`{}`)}
	if err := c.decode(); err == nil {
		t.Fatal("decode without a declared request succeeded")
	}
	in := new(wireDrainBeginRequest)
	c = &call{rt: find(t, "POST", "/v1/drain"), body: []byte(`{"reason":"move"}`), in: in}
	if err := c.decode(); err != nil || in.Reason != "move" {
		t.Fatalf("decode into the declared request: %v %+v", err, in)
	}
}

func find(t *testing.T, method, path string) *route {
	t.Helper()
	for i := range routes {
		if routes[i].method == method && routePath(&routes[i]) == path {
			return &routes[i]
		}
	}
	t.Fatalf("no route %s %s", method, path)
	return nil
}

// Each operation lists the statuses its route declares, 200 unless it
// names others, and nothing as a range; a request lists the fields its
// type tags required, and its groups of alternatives.
func TestOpenAPIStatusesAndRequiredFields(t *testing.T) {
	doc := openAPIDoc(t, routes)
	paths := doc["paths"].(map[string]any)
	successes := func(method, path string) []string {
		var out []string
		for k := range paths[path].(map[string]any)[method].(map[string]any)["responses"].(map[string]any) {
			if k != "4XX" && k != "5XX" {
				out = append(out, k)
			}
		}
		slices.Sort(out)
		return out
	}
	for _, c := range []struct {
		method, path string
		want         []string
	}{
		{"get", "/v1/health", []string{"200"}},
		{"post", "/v1/work", []string{"201"}},
		{"post", "/v1/events", []string{"200", "201"}},
		{"post", "/v1/work/{id}/cancel", []string{"202"}},
		{"get", "/v1/artifacts/{id}/content", []string{"200", "206"}},
		{"get", "/v1/work/{id}/terminal", []string{"101"}},
	} {
		if got := successes(c.method, c.path); !slices.Equal(got, c.want) {
			t.Errorf("%s %s: successes %v, want %v", c.method, c.path, got, c.want)
		}
	}
	b, _ := json.Marshal(doc)
	if bytes.Contains(b, []byte(`"2XX"`)) {
		t.Error("a success is given as a range")
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	required := func(name string) any { return schemas[name].(map[string]any)["required"] }
	if got, _ := json.Marshal(required("PostWorkRequest")); string(got) != `["binding","kind","scope_id"]` {
		t.Errorf("POST /v1/work requires %s", got)
	}
	if got := required("ControlRequest"); got != nil {
		t.Errorf("a control requires %v", got)
	}
	apply, _ := json.Marshal(schemas["ApplyConfigRequest"].(map[string]any)["allOf"])
	if !bytes.Contains(apply, []byte(`"oneOf"`)) || !bytes.Contains(apply, []byte(`"required":["config"]`)) || !bytes.Contains(apply, []byte(`"required":["config_text"]`)) {
		t.Errorf("config apply's config or config_text: %s", apply)
	}
	operator, _ := json.Marshal(schemas["AddOperatorRequest"].(map[string]any)["allOf"])
	if !bytes.Contains(operator, []byte(`"anyOf"`)) {
		t.Errorf("an operator's role or grants: %s", operator)
	}
}

// An api tag the generator doesn't know is refused, not ignored.
func TestOpenAPIRefusesUnknownAPITag(t *testing.T) {
	type badTag struct {
		Name string `json:"name" api:"mandatory"`
	}
	rs := slices.Clone(routes)
	for i := range rs {
		if rs[i].method == "POST" && routePath(&rs[i]) == "/v1/work" {
			rs[i].handler.in = reflect.TypeFor[badTag]()
		}
	}
	if _, err := openAPI(rs); err == nil || !strings.Contains(err.Error(), "mandatory") {
		t.Fatalf("an unknown api tag: %v", err)
	}
}
