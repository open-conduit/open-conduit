package config

import (
	"strings"
	"testing"
)

// An entry whose type needs a connection is refused without one of that type,
// where it is declared, and one whose type doesn't is left alone.
func TestEntryNeedsItsConnection(t *testing.T) {
	reg := registry()
	reg.Extensions["cloud"] = ExtensionType{Connection: "chat"}
	check := func(entry string) error {
		_, err := Validate([]byte(`{"version":1,"settings":{},"connections":[{"id":"c","type":"chat","config":{}},{"id":"d","type":"code","config":{}}],
			"scopes":[{"id":"s","name":"S","authorization":{"connections":["c","d"],"operations":[],"read_scopes":[]},"extensions":[`+entry+`]},
			{"id":"under","name":"Under","parent":"s"}]}`), reg)
		return err
	}
	for entry, want := range map[string]string{
		`{"name":"e","type":"cloud","connection":"c"}`: "",
		`{"name":"e","type":"schedule"}`:               "",
		`{"name":"e","type":"cloud"}`:                  "scopes/0/extensions/0: connection_required",
		`{"name":"e","type":"cloud","connection":"d"}`: "scopes/0/extensions/0/connection: connection_type",
	} {
		err := check(entry)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want) || strings.Count(err.Error(), "connection_") != 1) {
			t.Errorf("%s: %v, want %q", entry, err, want)
		}
	}
}
