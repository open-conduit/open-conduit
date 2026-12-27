package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `work erase` sends whether to erase what is shared, prints the answer, and
// says in words on stderr that an erasure still goes on, what holds it up and
// which extensions weren't asked. One that is done says nothing there.
func TestWorkErase(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "oc-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var asked, answer string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked = r.Method + " " + r.URL.EscapedPath() + " " + strings.TrimSpace(string(body))
		_, _ = io.WriteString(w, `{"data":`+answer+`}`)
	}))
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir, "OPEN_CONDUIT_TOKEN_FILE": token, "OPEN_CONDUIT_ENDPOINT": "unix://" + filepath.Join(dir, "d.sock")}
	run := func(args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		code := RunOperator("test", "abc", append([]string{"work", "erase"}, args...), Env{Getenv: func(k string) string { return env[k] }, Cwd: dir}, &out, &errOut)
		return out.String(), errOut.String(), code
	}

	answer = `{"work_id":"work/1","state":"erased","by":"operator:alice","at":"2026-12-27T00:00:00Z","done_at":"2026-12-27T00:00:01Z"}`
	out, errOut, code := run("work/1")
	if code != 0 || errOut != "" || asked != `POST /v1/work/work%2F1/erase {"shared":false}` {
		t.Fatalf("exit %d, asked %s, stderr %q", code, asked, errOut)
	}
	var printed struct {
		State string `json:"state"`
	}
	if json.Unmarshal([]byte(out), &printed) != nil || printed.State != "erased" {
		t.Fatalf("printed %s", out)
	}

	answer = `{"work_id":"work/1","state":"erasing","by":"operator:alice","at":"2026-12-27T00:00:00Z","waiting":["database"],"not_asked":["shelf"]}`
	_, errOut, code = run("work/1", "--shared")
	if code != 0 || !strings.Contains(asked, `{"shared":true}`) {
		t.Fatalf("exit %d, asked %s", code, asked)
	}
	for _, words := range []string{"isn't all erased yet (held up by database)", "work show work/1", "don't say they erase what they keep: shelf"} {
		if !strings.Contains(errOut, words) {
			t.Errorf("stderr doesn't say %q: %s", words, errOut)
		}
	}
	if _, errOut, code = run(); code != 2 || !strings.Contains(errOut, "work erase ID [--shared]") {
		t.Fatalf("without an ID: %d %s", code, errOut)
	}
}
