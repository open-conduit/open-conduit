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
// claim. With several, the number alone could be any one's issue, so nothing
// is claimed and the error names them.
func TestClaimWithoutScope(t *testing.T) {
	claim := func(provider string) client.Action { return client.Action{Provider: provider, ID: ClaimAction} }
	other := client.Action{Provider: "human", ID: "answer"}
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
