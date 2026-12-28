package cli

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// runClaim runs the CLI against a daemon whose scopes offer the actions
// given, a page of one scope at a time, and returns the claims it invoked.
func runClaim(t *testing.T, scopes []string, offers map[string][]client.Action, args ...string) (claims []string, errOut string, code int) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "oc-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/scopes":
			q := r.URL.Query()
			if q.Get("enabled") != "true" || q.Get("may") != "operate" {
				t.Errorf("scopes asked %s, want only the enabled ones the caller may operate", r.URL.RawQuery)
			}
			var page client.Page[client.Scope]
			for i, id := range scopes {
				if q.Get("cursor") == "" && i == 0 || q.Get("cursor") == id {
					page.Items = []client.Scope{{ID: id, Enabled: true}}
					if i+1 < len(scopes) {
						page.NextCursor = scopes[i+1]
					}
				}
			}
			reply(w, page)
		case r.Method == http.MethodGet && len(path) == 3 && path[0] == "scopes" && path[2] == "actions":
			reply(w, map[string]any{"actions": offers[path[1]]})
		case r.Method == http.MethodPost && len(path) >= 5 && path[0] == "scopes" && path[2] == "actions":
			var in struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			claims = append(claims, path[1]+" "+path[len(path)-1]+" "+in.Input)
			reply(w, client.ActionResult{Message: "claimed"})
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	root := t.TempDir()
	token := filepath.Join(root, "operator.token")
	if err := os.WriteFile(token, []byte(`{"token_id":"otok_x","token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": root, "OPEN_CONDUIT_TOKEN_FILE": token, "OPEN_CONDUIT_ENDPOINT": "unix://" + l.Addr().String()}
	var out, stderr bytes.Buffer
	code = RunOperator("test", "abc", append([]string{"claim"}, args...), Env{Getenv: func(k string) string { return env[k] }, Cwd: root}, &out, &stderr)
	return claims, stderr.String(), code
}

// TestClaimWithoutScope: `claim 12` needs no scope while only one offers a
// claim of such an item, and `claim ENG-12` none while only one tracker reads
// that team. With several, the item alone could be any one's, so nothing is
// claimed and the error names them.
func TestClaimWithoutScope(t *testing.T) {
	claim := func(provider string) client.Action { return client.Action{Provider: provider, ID: ClaimAction} }
	other := client.Action{Provider: "human", ID: "answer"}
	numbers := func(provider string) client.Action {
		return client.Action{Provider: provider, ID: ClaimAction, Prompt: "issue number", Pattern: "#?[0-9]+"}
	}
	keys := func(provider, teams string) client.Action {
		return client.Action{Provider: provider, ID: ClaimAction, Prompt: "issue key", Pattern: "(?i:" + teams + ")-[0-9]+"}
	}
	mixed := map[string][]client.Action{"web": {numbers("github")}, "eng": {keys("linear", "ENG")}, "ops": {keys("linear", "OPS|SRE")}}
	repos := func(provider, names string) client.Action {
		return client.Action{Provider: provider, ID: ClaimAction, Prompt: "issue number", Pattern: "(?:(?i:" + names + ")?#)?[0-9]+"}
	}
	named := map[string][]client.Action{"web": {repos("github", "acme/web|acme/tracker")}, "api": {repos("github", "acme/api")}}
	shared := map[string][]client.Action{"web": {numbers("github"), keys("linear", "ENG")}}
	one := map[string][]client.Action{"web": {other, claim("github/web/web")}, "support": {other}}
	two := map[string][]client.Action{"web": {claim("github/web/web")}, "api": {claim("github/api/api")}}
	for _, c := range []struct {
		name   string
		scopes []string
		offers map[string][]client.Action
		args   []string
		claims string
		errs   []string
	}{
		{name: "the only scope", scopes: []string{"support", "web"}, offers: one, args: []string{"12"}, claims: "web claim 12"},
		{name: "a hash", scopes: []string{"support", "web"}, offers: one, args: []string{"#12"}, claims: "web claim 12"},
		{name: "several", scopes: []string{"api", "web"}, offers: two, args: []string{"12"}, errs: []string{"api, web", "claim api#12"}},
		{name: "several, one named", scopes: []string{"api", "web"}, offers: two, args: []string{"web#12"}, claims: "web claim 12"},
		{name: "several, one with the entry", scopes: []string{"api", "web"}, offers: two, args: []string{"12", "--entry", "web"}, claims: "web claim 12"},
		{name: "none", scopes: []string{"support"}, offers: one, args: []string{"12"}, errs: []string{"no enabled scope", "offers a claim"}},
		{name: "a number beside keys", scopes: []string{"eng", "ops", "web"}, offers: mixed, args: []string{"12"}, claims: "web claim 12"},
		{name: "a key beside numbers", scopes: []string{"eng", "ops", "web"}, offers: mixed, args: []string{"ENG-12"}, claims: "eng claim ENG-12"},
		{name: "a key of another team", scopes: []string{"eng", "ops", "web"}, offers: mixed, args: []string{"sre-12"}, claims: "ops claim sre-12"},
		{name: "a key of nobody's team", scopes: []string{"eng", "ops", "web"}, offers: mixed, args: []string{"HR-12"}, errs: []string{"no scope's claim takes HR-12", "web: issue number", "eng: issue key"}},
		{name: "a key the only scope doesn't take", scopes: []string{"eng"}, offers: mixed, args: []string{"HR-12"}, claims: "eng claim HR-12"},
		{name: "a number, two trackers in a scope", scopes: []string{"web"}, offers: shared, args: []string{"#12"}, claims: "web claim 12"},
		{name: "a key, two trackers in a scope", scopes: []string{"web"}, offers: shared, args: []string{"web#ENG-12"}, claims: "web claim ENG-12"},
		{name: "neither's, two trackers in a scope", scopes: []string{"web"}, offers: shared, args: []string{"HR-12"}, errs: []string{"several claim actions", "github: issue number", "linear: issue key", "--entry"}},
		{name: "a repository only one scope reads", scopes: []string{"api", "web"}, offers: named, args: []string{"acme/tracker#12"}, claims: "web claim acme/tracker#12"},
		{name: "a scope and a repository", scopes: []string{"api", "web"}, offers: named, args: []string{"web#acme/tracker#12"}, claims: "web claim acme/tracker#12"},
		{name: "none with the entry", scopes: []string{"web"}, offers: one, args: []string{"12", "--entry", "api"}, errs: []string{"offers a claim from api"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			claims, errOut, code := runClaim(t, c.scopes, c.offers, c.args...)
			if got := strings.Join(claims, "; "); got != c.claims || (code == 0) != (c.claims != "") {
				t.Fatalf("claimed %q, exit %d: %s", got, code, errOut)
			}
			for _, want := range c.errs {
				if !strings.Contains(errOut, want) {
					t.Errorf("error lacks %q: %s", want, errOut)
				}
			}
		})
	}
}
