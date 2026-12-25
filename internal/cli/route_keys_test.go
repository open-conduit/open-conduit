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

// A daemon from before the key filter refuses it. route says so, rather than
// that nothing carries the key.
func TestRouteOnADaemonWithoutTheKeyFilter(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "oc-sock")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_filter","message":"unknown or repeated query parameter","request_id":"r1"}}`)
	}))
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	root := t.TempDir()
	token := filepath.Join(root, "operator.token")
	if err := os.WriteFile(token, []byte(`{"token_id":"otok_x","token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": root, "OPEN_CONDUIT_TOKEN_FILE": token, "OPEN_CONDUIT_ENDPOINT": "unix://" + l.Addr().String()}
	var out, stderr bytes.Buffer
	code := RunOperator("test", "abc", []string{"route", "#12"}, Env{Getenv: func(k string) string { return env[k] }, Cwd: root}, &out, &stderr)
	if code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "the daemon is older than this command") {
		t.Fatalf("exit %d, output %q, error %q", code, out.String(), stderr.String())
	}
}

// A number or a name stands for an issue's and a PR's every key, and any
// other KEY for itself.
func TestKeyNames(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{"#12", []string{"#12", "12", "issue/12", "pr/12", "pull_request/12"}},
		{"12", []string{"12", "issue/12", "pr/12", "pull_request/12"}},
		{"eng-12", []string{"eng-12", "issue/eng-12", "issue/ENG-12"}},
		{"issue/ENG-12", []string{"issue/ENG-12"}},
		{"channel/C1/thread/1.2", []string{"channel/C1/thread/1.2"}},
		{"#", []string{"#"}},
	} {
		got := keyNames(tc.key)
		for _, want := range tc.want {
			if !slices.Contains(got, want) {
				t.Errorf("keyNames(%q) = %q, without %q", tc.key, got, want)
			}
		}
		if slices.Contains(got, "") || len(slices.Compact(slices.Sorted(slices.Values(got)))) != len(got) {
			t.Errorf("keyNames(%q) = %q has an empty or repeated name", tc.key, got)
		}
	}
}
