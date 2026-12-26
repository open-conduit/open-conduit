package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// work release says when it puts new Work ahead of started Work that is
// waiting, and how much, and says nothing of it otherwise.
func TestReleaseSaysWhatItPasses(t *testing.T) {
	for _, ahead := range []int{0, 2} {
		root, err := os.MkdirTemp("", "oc")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		l, err := net.Listen("unix", filepath.Join(root, "s"))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				fmt.Fprint(w, `{"data":{"id":"w1","revision":"4","state":"ready"}}`)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": client.ControlResult{EventID: "e1", WorkID: "w1", AheadOf: ahead}})
		}))
		srv.Listener = l
		srv.Start()
		t.Cleanup(srv.Close)
		token := filepath.Join(root, "token")
		if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{"HOME": root, "OPEN_CONDUIT_TOKEN_FILE": token, "OPEN_CONDUIT_ENDPOINT": "unix://" + l.Addr().String()}
		var out, errOut bytes.Buffer
		if code := RunOperator("test", "abc", []string{"work", "release", "w1"}, Env{Getenv: func(k string) string { return env[k] }, Cwd: root}, &out, &errOut); code != 0 {
			t.Fatalf("exited %d: %s", code, errOut.String())
		}
		var res client.ControlResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.EventID != "e1" || res.AheadOf != ahead {
			t.Fatalf("printed %q: %v", out.String(), err)
		}
		if said := strings.Contains(errOut.String(), fmt.Sprintf("starts ahead of %d started Work waiting for a slot", ahead)); said != (ahead > 0) {
			t.Fatalf("ahead of %d, it said %q", ahead, errOut.String())
		}
	}
}
