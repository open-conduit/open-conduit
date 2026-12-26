package cli

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// However an agent makes a call, it reads <, > and & in the result as
// themselves, though the host's answer escapes them for HTML. The rest is as
// it was sent: a large number, the order of an object, and text that only
// looks like one of those escapes.
func TestResultsReadPlainly(t *testing.T) {
	// A short directory: a Unix socket's path has a small limit.
	dir, err := os.MkdirTemp("", "ocpr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	const data = `{"patch":"+<b>a && b</b> \\u003c","id":12345678901234567890}`
	payload := map[string]any{"schema": "fixture.v1", "data": json.RawMessage(data)}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		answer, err := json.Marshal(map[string]any{"data": map[string]any{"output": payload, "context": payload}})
		if err != nil || !bytes.Contains(answer, []byte(`+\u003cb\u003ea \u0026\u0026 b`)) {
			t.Errorf("the host answers %s, %v, which has nothing to show plainly", answer, err)
		}
		_, _ = w.Write(answer)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	env := Env{Getenv: func(k string) string {
		return map[string]string{"OS_ENDPOINT": "unix://" + socket, "OS_TOKEN": "tok"}[k]
	}}
	run := func(stdin string, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := RunToolbelt("t", "c", args, env, strings.NewReader(stdin), &out, &errOut); code != 0 {
			t.Fatalf("os %v exited %d: %s", args, code, errOut.String())
		}
		return strings.TrimSuffix(out.String(), "\n")
	}
	tool := func(name, arguments string) string {
		t.Helper()
		var resp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		answer := run(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+arguments+"}}\n", "mcp")
		if err := json.Unmarshal([]byte(answer), &resp); err != nil || len(resp.Result.Content) != 1 {
			t.Fatalf("%s answered %s, %v", name, answer, err)
		}
		return resp.Result.Content[0].Text
	}

	const whole = `{
  "schema": "fixture.v1",
  "data": {
    "patch": "+<b>a && b</b> \\u003c",
    "id": 12345678901234567890
  }
}`
	for _, tc := range []struct{ name, got, want string }{
		{"the call tool", tool("call", `{"operation":"fixture.read"}`), whole},
		{"the read_context tool", tool("read_context", `{}`), whole},
		{"os call", run("", "call", "fixture.read"), whole},
		{"os context", run("", "context"), whole},
		{"os call --output data", run("", "call", "fixture.read", "--output", "data"), data},
	} {
		if tc.got != tc.want {
			t.Errorf("%s shows\n%s\nwant\n%s", tc.name, tc.got, tc.want)
		}
	}
}
