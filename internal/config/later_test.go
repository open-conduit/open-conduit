package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// laterExecutor refuses {"old":true} by a rule added later and {"bad":true} by
// one it always had.
type laterExecutor struct{ extension.Executor }

func (laterExecutor) Name() string { return "later" }
func (laterExecutor) Capabilities() domain.Capabilities {
	return domain.Capabilities{Toolbelt: extension.ToolbeltCLI}
}
func (laterExecutor) ValidateConfig(raw json.RawMessage, _ []string) error { return laterRule(raw) }

func laterRule(raw json.RawMessage) error {
	var c struct{ Old, Bad bool }
	_ = json.Unmarshal(raw, &c)
	ce := &extension.ConfigError{}
	if c.Old {
		ce.AddLater("/old", "old_rule", "this was accepted once")
	}
	if c.Bad {
		ce.Add("/bad", "bad_value", "this never was")
	}
	return ce.Err()
}

func laterRegistry() Registry {
	check := func(raw json.RawMessage, _ []string) error { return laterRule(raw) }
	return Registry{Executors: map[string]extension.Executor{"later": laterExecutor{}}, Handlers: map[string]bool{"manual": true},
		HandlerConfig: map[string]func(json.RawMessage) error{"manual": laterRule}, Connections: map[string]func(json.RawMessage) error{"svc": laterRule},
		Extensions: map[string]ExtensionType{"svc": {Validate: check, Connection: "svc", Bindings: func(raw json.RawMessage) []string {
			var c struct{ Binding string }
			if json.Unmarshal(raw, &c); c.Binding == "" {
				return nil
			}
			return []string{c.Binding}
		}}}}
}

func laterConfig(binding, grant, route, entry, connection string) []byte {
	return fmt.Appendf(nil, `{"version":1,"settings":{},"connections":[{"id":"svc","type":"svc","config":{}}],"scopes":[{"id":"s","name":"S",
		"authorization":{"connections":["svc"],"operations":[],"read_scopes":[]},
		"bindings":[{"name":"b","executor":"later","requires":{"toolbelt":"cli"},"operations":[],"secret_names":[],"config":%s,"grants":[{"name":"g","config":%s}]}],
		"routes":[{"name":"r","handler":"manual","binding":"b","active_policy":"queue","config":%s}],
		"extensions":[{"name":"x","type":"svc","secret_names":[],"config":%s%s}]}]}`, binding, grant, route, entry, connection)
}

// What a rule added later refuses, an extension's (ConfigDiagnostic.Later) or
// the core's own, is refused in a config being applied. In a generation that was
// applied before the rule it loads, so an upgrade doesn't stop a daemon, and so
// it does in someone else's part of an apply. A rule that isn't later holds
// for each.
func TestALaterRuleSparesWhatWasApplied(t *testing.T) {
	const connected = `,"connection":"svc"`
	for name, c := range map[string]struct {
		config []byte
		path   string
	}{
		"a binding":                {laterConfig(`{"old":true}`, `{}`, `{}`, `{}`, connected), "scopes/0/bindings/0/config/old"},
		"a grant":                  {laterConfig(`{}`, `{"old":true}`, `{}`, `{}`, connected), "scopes/0/bindings/0/grants/0/config/old"},
		"a route":                  {laterConfig(`{}`, `{}`, `{"old":true}`, `{}`, connected), "scopes/0/routes/0/config/old"},
		"an entry":                 {laterConfig(`{}`, `{}`, `{}`, `{"old":true}`, connected), "scopes/0/extensions/0/config/old"},
		"an entry's connection":    {laterConfig(`{}`, `{}`, `{}`, `{}`, ``), "scopes/0/extensions/0"},
		"a binding an entry names": {laterConfig(`{}`, `{}`, `{}`, `{"binding":"gone"}`, connected), "scopes/0/extensions/0/config"},
	} {
		_, err := Validate(c.config, laterRegistry())
		if ds := diagnostics(t, err); len(ds) != 1 || ds[0].Path != c.path {
			t.Errorf("%s, being applied: %+v, want one at %s", name, ds, c.path)
		}
		if _, err := ValidateStored(c.config, laterRegistry()); err != nil {
			t.Errorf("%s, applied before: %v", name, err)
		}
		doc, err := Parse(c.config)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := validateDocument(doc, laterRegistry(), policyMode{fragment: "team"}); err != nil {
			t.Errorf("%s, in a team's apply of its own part: %v", name, err)
		}
		doc.Scopes[0].Source = SubmittedSource("team")
		if _, err := validateDocument(doc, laterRegistry(), policyMode{fragment: "team"}); err == nil {
			t.Errorf("%s, in the part a team applies: accepted", name)
		}
	}
	both := `{"old":true,"bad":true}`
	_, err := ValidateStored(laterConfig(both, `{}`, both, both, connected), laterRegistry())
	ds := diagnostics(t, err)
	if len(ds) != 3 || slices.ContainsFunc(ds, func(d Diagnostic) bool { return !strings.HasSuffix(d.Path, "/config/bad") }) {
		t.Errorf("rules it always had: %+v", ds)
	}
}
