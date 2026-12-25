package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// restartedCallScript makes one toolbelt call in its first turn, once the test
// lets it, and records how it went. Any later turn completes the Work.
const restartedCallScript = `set -e
cd "$DRILL_DIR"
if [ -e ready ]; then exec os outcome completed --summary "woken by $OS_TRIGGER_TYPE" --request-id done >/dev/null; fi
: > ready
while [ ! -e release ]; do sleep 0.05; done
if os call %s > answer 2> said; then echo ok > made; else echo "exit $?" > made; fi
`

type restartedCall struct {
	*drill
	fake  *githubtest.Server
	issue int
}

// newRestartedCall is a daemon working one issue with an agent that makes call.
// api is the GitHub it is told of, the fake itself unless given.
func newRestartedCall(t *testing.T, fake *githubtest.Server, api, call, fault string) *restartedCall {
	t.Helper()
	return newRestartedAgent(t, fake, api, fault, func(d *drill, binding map[string]any) {
		binding["config"] = map[string]any{"command": fmt.Sprintf(restartedCallScript, call), "env": map[string]string{"DRILL_DIR": d.root}}
	})
}

// newRestartedAgent is newRestartedCall with the agent bind makes the binding
// run, which says it is ready to make its call.
func newRestartedAgent(t *testing.T, fake *githubtest.Server, api, fault string, bind func(*drill, map[string]any)) *restartedCall {
	t.Helper()
	d := &restartedCall{drill: newDrill(t), fake: fake}
	d.environ = []string{"OC_TEST_GITHUB_TOKEN=tok"} // not t.Setenv, which parallel tests can't use
	d.issue = fake.OpenIssue("Header wobbles", "", githubtest.User{Login: "alice", Type: "User"}, "bug")
	var cfg map[string]any
	if err := json.Unmarshal(githubDaemonConfig(api), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["settings"] = map[string]any{"reconcile_seconds": 1}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	binding := scope["bindings"].([]any)[0].(map[string]any)
	ops := []string{"read_context", "declare_outcome", "github.wait", "github.issue.comment"}
	scope["authorization"].(map[string]any)["operations"], binding["operations"] = ops, ops
	bind(d.drill, binding)
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start(fault)
	d.until("the agent's turn", 30*time.Second, func() bool { return d.has("ready") })
	return d
}

func (d *restartedCall) has(name string) bool {
	_, err := os.Stat(filepath.Join(d.root, name))
	return err == nil
}

func (d *restartedCall) release() {
	d.t.Helper()
	writeFile(d.t, filepath.Join(d.root, "release"), "", 0o600)
}

// made is how the agent's call went: "ok" or its exit, what it was answered
// and what os said beside that.
func (d *restartedCall) made() (how, answer, said string) {
	d.t.Helper()
	d.until("the agent's call answered", 45*time.Second, func() bool { return fileHasLine(filepath.Join(d.root, "made")) })
	return strings.TrimSpace(readFile(d.t, filepath.Join(d.root, "made"))), readFile(d.t, filepath.Join(d.root, "answer")), readFile(d.t, filepath.Join(d.root, "said"))
}

func (d *restartedCall) state() (id, state string) {
	page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"eng"}})
	if err != nil || len(page.Items) != 1 {
		return "", ""
	}
	return page.Items[0].ID, page.Items[0].State
}

// TestDaemonRestartedUnderAWait: an agent's github.wait succeeds though the
// daemon is restarted under it, whether the call finds no daemon or loses the
// one it had on either side of the wait being recorded. The Work has the one
// wait, which wakes it (#1453).
func TestDaemonRestartedUnderAWait(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	daemonBinary(t)
	for name, fault := range map[string]string{
		"away when called":        "",
		"killed before it landed": "kv:before:core.toolbelt.requests",
		"killed after it landed":  "kv:after:core.toolbelt.requests",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := githubtest.New("octo/widgets", "tok")
			defer fake.Close()
			other := fake.OpenIssue("Later", "", githubtest.User{Login: "alice", Type: "User"}, "backlog")
			d := newRestartedCall(t, fake, fake.URL, fmt.Sprintf(`github.wait --data '{"conditions":["issue:%d:closed"],"reason":"the other issue first"}'`, other), fault)
			if fault != "" {
				d.release()
				d.killed()
			} else {
				if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				<-d.exited
				d.release()
				d.until("the call finding no daemon", 20*time.Second, func() bool {
					said, _ := os.ReadFile(filepath.Join(d.root, "said"))
					return strings.Contains(string(said), "waiting for it")
				})
			}
			if d.has("made") {
				t.Fatal("the call was answered with no daemon to answer it")
			}
			d.start("")
			if how, answer, said := d.made(); how != "ok" || !strings.Contains(answer, "end your turn now") {
				t.Fatalf("the wait was answered %q: %s%s", how, answer, said)
			}
			d.until("parked", 30*time.Second, func() bool { _, s := d.state(); return s == "waiting" })
			// The daemon looks for comments newer than its last look, by its own
			// clock, which the fake's starts well behind.
			fake.Advance(time.Since(fake.Now()))
			fake.AddComment(d.issue, githubtest.User{Login: "alice", Type: "User"}, "Go on.")
			d.until("woken and completed", 30*time.Second, func() bool { _, s := d.state(); return s == "completed" })
			work, _ := d.state()
			waits, err := d.c.Waits(context.Background(), url.Values{"work_id": {work}})
			if err != nil || len(waits.Items) != 1 || waits.Items[0].State != "woken" || waits.Items[0].WakeEventID == "" {
				t.Fatalf("waits %+v %v, want the one, woken", waits.Items, err)
			}
		})
	}
}

// TestDaemonRestartedUnderAComment: a comment GitHub has, but whose agent the
// daemon died before answering, is never posted again. With a request ID the
// call succeeds; without one nothing can say whether it was carried out, so
// the agent is told that.
func TestDaemonRestartedUnderAComment(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	daemonBinary(t)
	for name, tc := range map[string]struct {
		flags, fault, how, says string
	}{
		"posted, with an ID":   {"--request-id once", "", "ok", ""},
		"posted, without one":  {"", "", "exit 1", extension.CodeCallInterrupted},
		"recorded, with an ID": {"--request-id once", "kv:after:core.toolbelt.requests", "ok", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := githubtest.New("octo/widgets", "tok")
			defer fake.Close()
			target, err := url.Parse(fake.URL)
			if err != nil {
				t.Fatal(err)
			}
			// Without a fault, GitHub's answer to the comment is held until
			// the daemon that asked is dead.
			posted, dead := make(chan struct{}), make(chan struct{})
			hold := tc.fault == ""
			forward := httputil.NewSingleHostReverseProxy(target)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !hold || r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/comments") {
					forward.ServeHTTP(w, r)
					return
				}
				answer := httptest.NewRecorder()
				forward.ServeHTTP(answer, r)
				select {
				case <-dead:
				default:
					close(posted)
					<-dead
				}
				w.WriteHeader(answer.Code)
				_, _ = w.Write(answer.Body.Bytes())
			}))
			defer api.Close()
			d := newRestartedCall(t, fake, api.URL, `github.issue.comment --data '{"body":"Said once."}' `+tc.flags, tc.fault)
			d.release()
			if hold {
				select {
				case <-posted:
				case <-time.After(30 * time.Second):
					t.Fatal("no comment was posted")
				}
				d.kill()
				close(dead)
			} else {
				d.killed()
			}
			d.start("")
			how, answer, said := d.made()
			if how != tc.how || !strings.Contains(said, tc.says) {
				t.Fatalf("answered %q, want %q: %s%s", how, tc.how, answer, said)
			}
			n := 0
			for _, c := range fake.Comments(d.issue) {
				if strings.Contains(c.Body, "Said once.") {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("the comment was posted %d times", n)
			}
		})
	}
}
