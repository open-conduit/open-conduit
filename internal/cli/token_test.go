package cli

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The operator token comes from --token-file, then OPEN_CONDUIT_TOKEN,
// then OPEN_CONDUIT_TOKEN_FILE, then the state directory's file; a token
// from the environment is never printed, even when it is malformed.
func TestOperatorTokenFromEnvironment(t *testing.T) {
	dir, err := os.MkdirTemp("", "oc-token")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"state":"ready"}}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	writeToken := func(name, token string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(`{"token_id":"otok_`+name+`","token":"`+token+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	flagFile, envFile := writeToken("flag", "from-flag"), writeToken("env", "from-env-file")
	if err := os.MkdirAll(filepath.Join(dir, "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "private", "operator.token"), []byte(`{"token_id":"otok_state","token":"from-state"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(env map[string]string, args ...string) (string, int) {
		var out, errOut bytes.Buffer
		e := Env{Getenv: func(k string) string { return env[k] }, Cwd: dir}
		code := RunOperator("test", "abc", append([]string{"--data-dir", dir, "--socket", socket}, args...), e, &out, &errOut)
		return out.String() + errOut.String(), code
	}
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 {
			return ""
		}
		return seen[len(seen)-1]
	}
	for _, c := range []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"state file", nil, nil, "from-state"},
		{"token file variable", map[string]string{"OPEN_CONDUIT_TOKEN_FILE": envFile}, nil, "from-env-file"},
		{"token variable over the token file variable", map[string]string{"OPEN_CONDUIT_TOKEN": "from-env", "OPEN_CONDUIT_TOKEN_FILE": envFile}, nil, "from-env"},
		{"token variable holding a token file", map[string]string{"OPEN_CONDUIT_TOKEN": `{"token_id":"otok_ci","token":"from-env-json"}` + "\n"}, nil, "from-env-json"},
		{"flag over the token variable", map[string]string{"OPEN_CONDUIT_TOKEN": "from-env"}, []string{"--token-file", flagFile}, "from-flag"},
	} {
		if out, code := run(c.env, append(c.args, "health")...); code != 0 {
			t.Fatalf("%s: %d %s", c.name, code, out)
		}
		if got := last(); got != "Bearer "+c.want {
			t.Fatalf("%s: sent %q, want the bearer %q", c.name, got, c.want)
		}
	}

	secret := "not a token but a secret"
	out, code := run(map[string]string{"OPEN_CONDUIT_TOKEN": secret}, "health")
	if code == 0 || !strings.Contains(out, "OPEN_CONDUIT_TOKEN is malformed") || strings.Contains(out, "secret") {
		t.Fatalf("malformed token: %d %s", code, out)
	}

	// Rotation writes the replacement to a token file: with the token from
	// the environment there is none, so it refuses before reaching the daemon.
	before := len(seen)
	out, code = run(map[string]string{"OPEN_CONDUIT_TOKEN": "from-env"}, "auth", "rotate")
	if code == 0 || !strings.Contains(out, "came from OPEN_CONDUIT_TOKEN") || strings.Contains(out, "from-env\"") || len(seen) != before {
		t.Fatalf("rotate with the token variable: %d %s", code, out)
	}
}
