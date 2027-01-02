package cli

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// `config include apply` says which Work the fragment ends before it applies
// it, and applies nothing that didn't validate. A daemon that doesn't know the
// route to ask still takes the fragment.
func TestIncludeApplySaysWhatItEnds(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "oc-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	var status int
	var answer string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/validate") {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"generation":"2","hash":"h2"}}`)
	}))
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	token, fragment := filepath.Join(dir, "token"), filepath.Join(dir, "web.json")
	for path, text := range map[string]string{token: "tok", fragment: `{"version":1,"scopes":[]}`} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOME": dir, "OPEN_CONDUIT_TOKEN_FILE": token, "OPEN_CONDUIT_ENDPOINT": "unix://" + filepath.Join(dir, "d.sock")}
	const validate, apply = "/v1/config/includes/web/validate", "/v1/config/includes/web/apply"
	for name, c := range map[string]struct {
		status int
		answer string
		code   int
		says   string
		asked  []string
	}{
		"ends Work":        {200, `{"data":{"valid":true,"ends_work":[{"work_id":"work/1","scope_id":"old","source":"pagerduty"}]}}`, 0, "This apply ends 1 unfinished Work, because it moves the entry each came from to another scope:\n  work/1 in scope old (from pagerduty)\n", []string{validate, apply}},
		"ends none":        {200, `{"data":{"valid":true}}`, 0, "", []string{validate, apply}},
		"an older daemon":  {404, `{"error":{"code":"not_found","message":"unknown endpoint"}}`, 0, "", []string{validate, apply}},
		"doesn't validate": {422, `{"error":{"code":"invalid_config","message":"refused"}}`, 1, "refused", []string{validate}},
	} {
		asked, status, answer = nil, c.status, c.answer
		var out, errOut bytes.Buffer
		code := RunOperator("test", "abc", []string{"config", "include", "apply", "web", fragment, "--hash", "h1"}, Env{Getenv: func(k string) string { return env[k] }, Cwd: dir}, &out, &errOut)
		if code != c.code || !slices.Equal(asked, c.asked) || !strings.Contains(errOut.String(), c.says) || c.says == "" && errOut.Len() > 0 {
			t.Errorf("%s: exit %d, asked %v, stderr %q", name, code, asked, errOut.String())
		}
	}
}
