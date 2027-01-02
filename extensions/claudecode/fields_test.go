package claudecode

import (
	"reflect"
	"strings"
	"testing"
)

// The catalogue lists every field the config takes, but handoff_share, which is ignored and on its way out.
func TestEveryConfigFieldIsListed(t *testing.T) {
	listed := map[string]bool{}
	for _, f := range bindingFields() {
		listed[f.Name] = true
	}
	listed["handoff_share"] = true
	config := reflect.TypeFor[Config]()
	for i := range config.NumField() {
		name, _, _ := strings.Cut(config.Field(i).Tag.Get("json"), ",")
		if !listed[name] {
			t.Errorf("%s is not listed", name)
		}
		delete(listed, name)
	}
	for name := range listed {
		t.Errorf("%s is listed and not taken", name)
	}
}
