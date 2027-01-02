package config

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// referenceRegistry registers the "approvals" entry type, whose config's
// operations and kinds are the names it refers to, beside entryRegistry's
// "mcp" type, whose entries declare operations of their own. "tracker.edit"
// and the kind "tracker.issue" are an installed package's.
func referenceRegistry() Registry {
	reg := entryRegistry()
	reg.Operations = append(slices.Clone(reg.Operations), "tracker.edit")
	reg.WorkKinds = map[string]bool{"tracker.issue": true}
	reg.Extensions["approvals"] = ExtensionType{Owner: "approvals", References: func(raw json.RawMessage) []extension.ConfigReference {
		var c struct{ Operations, Kinds []string }
		_ = json.Unmarshal(raw, &c)
		var out []extension.ConfigReference
		for i, op := range c.Operations {
			out = append(out, extension.ConfigReference{Operation: op, Path: extension.ConfigPointer("operations", i)})
		}
		for i, k := range c.Kinds {
			out = append(out, extension.ConfigReference{WorkKind: k, Path: extension.ConfigPointer("kinds", i)})
		}
		return out
	}}
	return reg
}

// referenceConfig is a scope with an approvals entry of config and the crm
// entry, whose operations are bridge.crm.lookup and bridge.crm.archive, and a
// child scope that inherits both.
func referenceConfig(config string) []byte {
	return []byte(`{"version":1,"settings":{},"connections":[],"scopes":[
		{"id":"org","name":"Org","authorization":{"connections":[],"operations":["read_context"],"read_scopes":[]},"extensions":[
			{"name":"gates","type":"approvals","secret_names":[],"config":` + config + `},
			{"name":"crm","type":"mcp","secret_names":[],"config":` + crm + `}]},
		{"id":"team","name":"Team","parent":"org"}]}`)
}

// An entry that names an operation nobody registers is refused, at the name
// and naming it; one an installed package or another entry registers isn't.
func TestReferenceToAnUnregisteredOperationIsRefused(t *testing.T) {
	_, err := Validate(referenceConfig(`{"operations":["tracker.edit","tracker.edti"]}`), referenceRegistry())
	ds := diagnostics(t, err)
	if len(ds) != 1 || ds[0].Path != "scopes/0/extensions/0/config/operations/1" || ds[0].Code != "unknown_reference" ||
		!strings.Contains(ds[0].Message, "tracker.edti") || !strings.Contains(ds[0].Message, `did you mean "tracker.edit"?`) {
		t.Fatalf("diagnostics %+v", ds)
	}
	s := mustValidate(t, referenceConfig(`{"operations":["tracker.edit","tracker.*","bridge.crm.lookup","bridge.crm.*"],"kinds":["tracker.issue","tracker.*"]}`), referenceRegistry())
	if w := ReferenceWarnings(s, referenceRegistry()); len(w) != 0 {
		t.Fatalf("warnings about names that match: %v", w)
	}
	// Negative control: without the package, its operation is refused.
	reg := referenceRegistry()
	reg.Operations = slices.DeleteFunc(reg.Operations, func(op string) bool { return op == "tracker.edit" })
	if _, err := Validate(referenceConfig(`{"operations":["tracker.edit"]}`), reg); err == nil {
		t.Fatal("accepted an operation whose package isn't installed")
	}
}

// A prefix or a kind that matches nothing is accepted with a warning, once,
// at the scope that declares the entry.
func TestReferenceWarnings(t *testing.T) {
	reg := referenceRegistry()
	s := mustValidate(t, referenceConfig(`{"operations":["deploy.*"],"kinds":["tracker.isue","release.*"]}`), reg)
	got := ReferenceWarnings(s, reg)
	if len(got) != 3 {
		t.Fatalf("warnings %q, want 3", got)
	}
	for i, want := range []string{"/operations/0 names deploy.*", "/kinds/0 names the Work kind tracker.isue", "/kinds/1 names the Work kind release.*"} {
		if !strings.Contains(got[i], "scope org extension gates") || !strings.Contains(got[i], want) {
			t.Errorf("warning %q, want %q", got[i], want)
		}
	}
	// A kind a route binds for child Work is known, though no package makes it.
	reg.Handlers["work"] = true
	reg.HandlerWorkKinds = map[string]func(json.RawMessage) []extension.WorkKind{"work": func(json.RawMessage) []extension.WorkKind {
		return []extension.WorkKind{{Kind: "release.cut"}}
	}}
	routed := strings.Replace(string(referenceConfig(`{"kinds":["release.*"]}`)), `"parent":"org"`, `"parent":"org",
		"bindings":[{"name":"b","executor":"shell","requires":{"toolbelt":"cli"},"operations":[],"secret_names":[],"config":{}}],
		"routes":[{"name":"r","handler":"work","binding":"b","active_policy":"queue","config":{}}]`, 1)
	if got := ReferenceWarnings(mustValidate(t, []byte(routed), reg), reg); len(got) != 0 {
		t.Errorf("warnings about a routed kind: %q", got)
	}
}

// A generation committed before the check still loads, with a warning that
// names the operation; the same config applied again is refused.
func TestStoredReferenceToAnUnregisteredOperationLoads(t *testing.T) {
	reg, data := referenceRegistry(), referenceConfig(`{"operations":["tracker.edti"]}`)
	s, err := ValidateStored(data, reg)
	if err != nil {
		t.Fatalf("a stored generation was refused: %v", err)
	}
	if got := ReferenceWarnings(s, reg); len(got) != 1 || !strings.Contains(got[0], "tracker.edti, which nothing registers") {
		t.Fatalf("warnings %q", got)
	}
	var invalid *ValidationError
	if _, err := Validate(data, reg); !errors.As(err, &invalid) {
		t.Fatalf("applying it again: %v", err)
	}
}

// A team applying its own fragment isn't refused for a name in an entry only
// the root's author can change.
func TestFragmentApplyIgnoresTheRootsReferences(t *testing.T) {
	doc, err := Parse(referenceConfig(`{"operations":["tracker.edti"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validateDocument(doc, referenceRegistry(), policyMode{fragment: "team"}); err != nil {
		t.Fatalf("a fragment was refused for the root's entry: %v", err)
	}
	doc.Scopes[0].Source = SubmittedSource("team")
	if _, err := validateDocument(doc, referenceRegistry(), policyMode{fragment: "team"}); err == nil || !strings.Contains(err.Error(), "unknown_reference") {
		t.Fatalf("the fragment's own entry: %v", err)
	}
}
