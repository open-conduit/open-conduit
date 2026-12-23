package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

func TestBesidesDropsWhatTheScopeSays(t *testing.T) {
	for _, x := range []struct{ scope, source, want string }{
		{"Slack", "Slack", ""},
		{"slack", "Slack", ""},
		{"Slack support", "Slack", ""},
		{"Setup assistant", "setup", ""},
		{"Support", "Slack", "Slack"},
		{"Slackers", "Slack", "Slack"},
	} {
		if got := besides(x.scope, x.source); got != x.want {
			t.Errorf("%q beside %q is %q, want %q", x.source, x.scope, got, x.want)
		}
	}
}

// TestScopesGoByName: the Work list, its filters, a Work's page and Jump to
// call a scope by its name and don't repeat it as the source.
func TestScopesGoByName(t *testing.T) {
	f, s, h := setup(t)
	f.scopes = []client.Scope{{ID: "sc-1", Name: "Slack help", Enabled: true}, {ID: "sc-2", Name: "Support", Enabled: true}}
	f.titles = []client.ExtensionTitle{{Name: "slack", Title: "Slack"}}
	f.work, f.runs = map[string]client.Work{}, nil
	for id, scope := range map[string]string{"w-1": "sc-1", "w-2": "sc-2", "w-3": "sc-gone"} {
		f.work[id] = client.Work{ID: id, Kind: "slack.conversation", ScopeID: scope, State: "ready", CorrelationKeys: []client.Key{{Source: "slack/T1", ExternalID: "k"}},
			Display: &client.Display{Title: "Title " + id, Requester: "Alice"}}
	}
	want := map[string][2]string{"w-1": {"Slack help", ""}, "w-2": {"Support", "Slack"}, "w-3": {"sc-gone", "Slack"}}
	rows := 0
	for _, g := range viewAt(t, h, s, "/?scope=").List.Groups {
		for _, r := range g.Rows {
			rows++
			if got := [2]string{r.ScopeName, r.Ref}; got != want[r.ID] || r.Scope != f.work[r.ID].ScopeID {
				t.Errorf("row %s: %q in %s", r.ID, got, r.Scope)
			}
		}
	}
	if rows != len(want) {
		t.Fatalf("%d rows", rows)
	}
	if ts := viewAt(t, h, s, "/?scope=sc-2").List.Tokens; len(ts) != 1 || ts[0].Label != "Scope: Support" {
		t.Errorf("filter %+v", ts)
	}
	if r := viewAt(t, h, s, "/work?id=w-1").Work; r.ScopeName != "Slack help" || r.Ref != "" {
		t.Errorf("Work page: %q %q", r.ScopeName, r.Ref)
	}
	var items []paletteItem
	if err := json.Unmarshal(do(h, "GET", "/palette.json", nil, s).Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	hints := map[string]string{}
	for _, it := range items {
		hints[it.Label] = it.Hint
	}
	for label, prefix := range map[string]string{"Title w-1": "Slack help · ", "Title w-2": "Slack · Support · "} {
		if !strings.HasPrefix(hints[label], prefix) {
			t.Errorf("Jump to says %q for %s, want %q…", hints[label], label, prefix)
		}
	}
}

// TestStartPickerNamesTheScope: each option says its scope, and none is
// chosen for the person unless it is the only one or the URL names it.
func TestStartPickerNamesTheScope(t *testing.T) {
	f, s, h := setup(t)
	agent := []client.Binding{{Name: "agent", Executor: "claude-code"}}
	f.operable = []client.Scope{{ID: "a", Name: "Setup", Bindings: agent}, {ID: "b", Name: "Support", Bindings: agent}, {ID: "c", Name: "Support", Bindings: agent}}
	form := func(path string) string {
		t.Helper()
		w := do(h, "GET", path, nil, s)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return w.Body.String()
	}
	const ask = `<option value="" disabled selected>`
	body := form("/work/start")
	for _, l := range []string{">Setup · agent · claude-code<", ">Support (b) · agent · claude-code<", ">Support (c) · agent · claude-code<"} {
		if !strings.Contains(body, l) {
			t.Errorf("no option %s", l)
		}
	}
	if !strings.Contains(body, ask) || strings.Count(body, " selected>") != 1 {
		t.Error("a choice was made for the person")
	}
	if body = form("/work/start?scope=b&binding=agent"); strings.Contains(body, ask) || !strings.Contains(body, `value="`+attr(startTarget("b", "agent"))+`" selected>`) {
		t.Error("the choice in the URL isn't chosen")
	}
	if body = form("/work/start?scope=gone&binding=agent"); !strings.Contains(body, ask) {
		t.Error("a choice that isn't offered leaves the form on another")
	}
	f.operable = f.operable[:1]
	if body = form("/work/start"); strings.Contains(body, ask) || strings.Count(body, " selected>") != 1 {
		t.Error("the only choice isn't chosen")
	}
}
