package shell

import (
	"reflect"
	"strings"
	"testing"
)

// The catalogue lists every field the config takes.
func TestEveryConfigFieldIsListed(t *testing.T) {
	listed := map[string]bool{}
	for _, f := range NewExtension().Executors()[Name].Fields {
		listed[f.Name] = true
	}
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
