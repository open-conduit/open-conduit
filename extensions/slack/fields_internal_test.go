package slack

import (
	"reflect"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Every field of a slack entry's and a route's config is in the operator's
// catalogue (`open-conduit adapters slack`) with what it is for, so one the
// config accepts is never missing from what the operator is shown (issue #759).
func TestFieldsListEveryConfigField(t *testing.T) {
	configs := map[string]reflect.Type{protocol.ValidateExtension: reflect.TypeFor[ExtensionConfig](), protocol.ValidateRoute: reflect.TypeFor[RouteConfig]()}
	for _, c := range New().Types() {
		typ, ok := configs[c.Kind]
		if !ok {
			continue
		}
		fields(t, c, typ)
		delete(configs, c.Kind)
	}
	if len(configs) > 0 {
		t.Errorf("not checked: %v", configs)
	}
}

func fields(t *testing.T, c inproc.ConfigType, typ reflect.Type) {
	t.Helper()
	known := map[string]bool{}
	for i := range typ.NumField() {
		if name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			known[name] = true
		}
	}
	for _, f := range c.Fields {
		if !known[f.Name] {
			t.Errorf("%s field %q isn't one of its config", c.Kind, f.Name)
		}
		if f.Help == "" {
			t.Errorf("%s field %q doesn't say what it is", c.Kind, f.Name)
		}
		delete(known, f.Name)
	}
	for name := range known {
		t.Errorf("%s field %q is not listed", c.Kind, name)
	}
}
