package config

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// TestBindingAccess: a binding's access is its extension's to check and is kept
// as written, and one for an extension that wouldn't hold the binding to it is
// refused rather than ignored.
func TestBindingAccess(t *testing.T) {
	doc := func(access string) []byte {
		return []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"web","name":"web",
			"authorization":{"connections":[],"operations":[],"read_scopes":[]},
			"bindings":[{"name":"front","executor":"shell","operations":[],"secret_names":[],"config":{},"access":` + access + `}],"routes":[]}]}`)
	}
	reg := registry()
	reg.Access = map[string]func(json.RawMessage) error{"code": func(raw json.RawMessage) error {
		if string(raw) != `{"repos":["a"]}` {
			return extension.Invalid("/repos/0", "invalid_repo", "not a repository")
		}
		return nil
	}}
	s := mustValidate(t, doc(`{"code":{"repos":["a"]}}`), reg)
	if got := string(s.Scopes["web"].Bindings[0].Access["code"]); got != `{"repos":["a"]}` {
		t.Fatalf("access = %s", got)
	}
	again, err := ValidateStored(s.Normalized, reg)
	if err != nil || string(again.Scopes["web"].Bindings[0].Access["code"]) != `{"repos":["a"]}` {
		t.Fatalf("stored: %v", err)
	}
	for _, c := range []struct{ access, path, code string }{
		{`{"code":{"repos":["b"]}}`, "scopes/0/bindings/0/access/code/repos/0", "invalid_repo"},
		{`{"chat":{}}`, "scopes/0/bindings/0/access/chat", "unknown_registration"},
		{`{"code":[]}`, "scopes/0/bindings/0/access/code", "invalid_type"},
		{`[]`, "scopes/0/bindings/0/access", "invalid_type"},
	} {
		_, err := Validate(doc(c.access), reg)
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Diagnostics[0].Path != c.path || ve.Diagnostics[0].Code != c.code {
			t.Errorf("%s: %v, want %s at %s", c.access, err, c.code, c.path)
		}
	}
}
