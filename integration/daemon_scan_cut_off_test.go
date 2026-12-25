package integration_test

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// TestDaemonScansAgainAfterOneWasCutOff (#1510): a daemon stopped or killed
// while it reads a page of a source leaves that scan's lease, of a minute, in
// the store. The next daemon scans the source as soon as it is due.
func TestDaemonScansAgainAfterOneWasCutOff(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	daemonBinary(t)
	for name, sig := range map[string]syscall.Signal{"stopped": syscall.SIGTERM, "killed": syscall.SIGKILL} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := githubtest.New("octo/widgets", "tok")
			defer fake.Close()
			target, err := url.Parse(fake.URL)
			if err != nil {
				t.Fatal(err)
			}
			// While hold is set, GitHub doesn't answer a page of the issues.
			var hold atomic.Bool
			reading, over := make(chan struct{}, 1), make(chan struct{})
			forward := httputil.NewSingleHostReverseProxy(target)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues") && hold.Load() {
					select {
					case reading <- struct{}{}:
					default:
					}
					select {
					case <-r.Context().Done():
					case <-over:
					}
					return
				}
				forward.ServeHTTP(w, r)
			}))
			defer api.Close()
			defer close(over)

			d := newDrill(t)
			d.environ = []string{"OC_TEST_GITHUB_TOKEN=tok"} // not t.Setenv, which parallel tests can't use
			if err := os.WriteFile(d.config, []byte(strings.Replace(string(githubDaemonConfig(api.URL)), `"settings":{}`, `"settings":{"reconcile_seconds":1}`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			opened := func() int {
				n := 0
				for _, e := range gateEvents(d.c, url.Values{}) {
					if e.Type == "github.issue.open" {
						n++
					}
				}
				return n
			}
			alice := githubtest.User{Login: "alice", Type: "User"}
			fake.OpenIssue("Before", "", alice, "backlog")
			d.start("")
			d.until("the first scan", 30*time.Second, func() bool { return opened() == 1 })

			hold.Store(true)
			select {
			case <-reading:
			case <-time.After(20 * time.Second):
				t.Fatal("no scan to cut off")
			}
			if err := d.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			<-d.exited
			hold.Store(false)

			fake.OpenIssue("While away", "", alice, "backlog")
			d.start("")
			// Well within the lease of the scan that was cut off.
			d.until("a scan by the next daemon", 25*time.Second, func() bool { return opened() == 2 })
		})
	}
}
