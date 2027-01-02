package github

import (
	"encoding/json"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

// TestConfigCheck: each setting that is valid and can't do what it says is
// named once, in the scope that has it, and a config whose parts meet says
// nothing.
func TestConfigCheck(t *testing.T) {
	type scope = protocol.CheckScope
	entry := func(more string) []protocol.CheckEntry {
		return []protocol.CheckEntry{{Name: "web", Type: Type, Connection: "token", Config: json.RawMessage(`{"namespace":"github/web","scope":"eng","repo":"octo/web"` + more + `}`)}}
	}
	route := func(config string) []protocol.CheckRoute {
		return []protocol.CheckRoute{{Name: "issues", Handler: Type, Binding: "agent", Config: json.RawMessage(config)}}
	}
	agent := func(access, git string, ops ...string) []protocol.CheckBinding {
		b := protocol.CheckBinding{Name: "agent", Operations: ops}
		if access != "" {
			b.Access = json.RawMessage(access)
		}
		if git != "" {
			b.Resource = &protocol.CheckResource{Provider: "git", Config: json.RawMessage(git)}
		}
		return []protocol.CheckBinding{b}
	}
	inherited := func(s scope, id string) scope {
		out := scope{ID: id, Routes: slices.Clone(s.Routes), Bindings: slices.Clone(s.Bindings)}
		for i := range out.Routes {
			out.Routes[i].Inherited = true
		}
		for i := range out.Bindings {
			out.Bindings[i].Inherited = true
		}
		return out
	}
	both := `{"repos":[{"repo":"octo/web","operations":["github.pr.view","github.issue.close"]},{"repo":"octo/lib","operations":["github.pr.view"]}]}`
	above := scope{ID: "top", Routes: route(`{"claim":"pull_requests"}`), Bindings: agent("", "")}
	below := inherited(above, "eng")
	below.Entries = entry(`,"track_pull_requests":true`)
	for name, c := range map[string]struct {
		scopes []scope
		want   []string
	}{
		"parts that meet": {[]scope{{ID: "eng", Entries: entry(`,"track_pull_requests":true,"base_branch":"develop","workflows":["lint.yml"]`),
			Routes: append(route(`{}`), protocol.CheckRoute{Name: "reviews", Handler: Type, Binding: "agent", Config: json.RawMessage(`{"claim":"pull_requests"}`)}), Bindings: agent(both, `{"base_branch":"develop"}`, OpPRView, OpIssueClose, OpWorkflowRun)}}, nil},
		"a route above its entry":        {[]scope{above, below}, nil},
		"pull requests nobody reads":     {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{"claim":"pull_requests"}`)}}, []string{`scope eng route issues claims pull requests, .*"track_pull_requests": true`}},
		"pull requests nobody takes":     {[]scope{{ID: "eng", Entries: entry(`,"track_pull_requests":true`), Routes: route(`{}`)}}, []string{`scope eng entry web has track_pull_requests, and no github route`}},
		"acknowledgements nobody reads":  {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{"claim":"acknowledgements"}`)}}, []string{`route issues claims acknowledgements, .*"acknowledge_issues": true`}},
		"acknowledgements nobody takes":  {[]scope{{ID: "eng", Entries: entry(`,"acknowledge_issues":true`), Routes: route(`{}`)}}, []string{`entry web has acknowledge_issues, and no github route`}},
		"a route with no entry":          {[]scope{{ID: "eng", Routes: route(`{}`)}}, []string{`route issues takes GitHub issues .* no github entry`}},
		"a label wanted and skipped":     {[]scope{{ID: "eng", Entries: entry(`,"labels":{"require":["Agent"],"skip":["agent"]}`), Routes: route(`{}`)}}, []string{`entry web has the label Agent in both`}},
		"a label that is always skipped": {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{"match":{"labels":["backlog"]}}`)}}, []string{`route issues matches only labels that keep an issue`}},
		"read_repos with no App":         {[]scope{{ID: "eng", Entries: entry(`,"read_repos":["octo/lib"]`), Routes: route(`{}`)}}, []string{`entry web has read_repos, and its connection token has no GitHub App`}},
		"no workflows":                   {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{}`), Bindings: agent("", "", OpWorkflowRun)}}, []string{`binding agent is granted github.workflow.run, and no workflows are listed`}},
		"its own workflows":              {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{}`), Bindings: agent(`{"repos":[{"repo":"octo/web","operations":["github.workflow.run"],"workflows":["lint.yml"]}]}`, "", OpWorkflowRun)}}, nil},
		"two base branches":              {[]scope{{ID: "eng", Entries: entry(`,"base_branch":"develop"`), Routes: route(`{}`), Bindings: agent("", `{}`)}}, []string{`binding agent starts work from the repository's default branch and opens its pull requests into develop`}},
		"a base branch of work":          {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{}`), Bindings: agent("", `{"base_branch":"next"}`)}}, []string{`binding agent starts work from next and opens its pull requests into the repository's default branch`}},
		"its own repository left out":    {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{}`), Bindings: agent(`{"repos":[{"repo":"octo/lib","operations":["github.pr.view"]}]}`, "", OpPRView)}}, []string{`binding agent is started by octo/web, which its access.github doesn't list`}},
		"an operation it isn't granted":  {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{}`), Bindings: agent(both, "", OpPRView)}}, []string{`its access.github allows github.issue.close in octo/web, but the binding isn't granted it`}},
		"an operation for its own issue": {[]scope{{ID: "eng", Entries: entry(""), Routes: route(`{}`), Bindings: agent(`{"repos":[{"repo":"octo/web","operations":["github.pr.view"]},{"repo":"octo/lib","operations":["github.issue.close","@github.author"]}]}`, "", OpPRView, OpIssueClose)}}, []string{`its access.github allows github.issue.close in octo/lib, where it does nothing`}},
	} {
		got := configCheck().Run(t.Context(), protocol.CheckConfig{Connections: []protocol.CheckConnection{{ID: "token", Type: Type, Config: json.RawMessage(`{}`)}}, Scopes: c.scopes})
		ok := len(got.Items) == len(c.want)
		for i := range min(len(got.Items), len(c.want)) {
			ok = ok && regexp.MustCompile(c.want[i]).MatchString(got.Items[i])
		}
		if !ok {
			t.Errorf("%s: %s\nwant %q", name, strings.Join(got.Items, "\n"), c.want)
		}
	}
}

// Every field an entry or a route takes is listed, each with what it is for, and
// nothing else is.
func TestFieldsAreListed(t *testing.T) {
	keys := func(v any) []string {
		var m map[string]json.RawMessage
		data, _ := json.Marshal(v)
		_ = json.Unmarshal(data, &m)
		return slices.Sorted(maps.Keys(m))
	}
	for name, c := range map[string]struct {
		fields []protocol.FieldDecl
		keys   []string
	}{
		"route": {routeFields(), keys(RouteConfig{Claim: "x", Drafts: true, Authors: []string{"x"}, Match: RouteMatch{Labels: []string{"x"}}})},
	} {
		var listed []string
		for _, f := range c.fields {
			listed = append(listed, f.Name)
			if f.Help == "" {
				t.Errorf("%s field %s says nothing of itself", name, f.Name)
			}
		}
		slices.Sort(listed)
		if !slices.Equal(listed, c.keys) {
			t.Errorf("%s lists %q, and takes %q", name, listed, c.keys)
		}
	}
	var listed, takes []string
	for _, f := range entryFields() {
		listed = append(listed, f.Name)
		if f.Help == "" && f.Default == "" {
			t.Errorf("entry field %s says nothing of itself", f.Name)
		}
	}
	for f := range reflect.TypeFor[ExtensionConfig]().Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		takes = append(takes, name)
	}
	slices.Sort(listed)
	slices.Sort(takes)
	if !slices.Equal(listed, takes) {
		t.Errorf("an entry lists %q, and takes %q", listed, takes)
	}
}
