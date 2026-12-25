package integration_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// droppingCodex is a codex that ends its first turn as 0.164.0 does when a
// call is slow (#1482): it makes the call through the toolbelt's own MCP
// server, and once the test says to give up it says the call was made, ends
// the turn and takes the server with it. A turn told that the call was dropped
// makes it again. Any other finishes the Work.
const droppingCodex = `#!/bin/sh
cd '%s'
n=1; while ! mkdir "turn-$n" 2>/dev/null; do n=$((n+1)); done
cat > "turn-$n/input"
for a in "$@"; do
  case $a in
    mcp_servers.open-conduit.command=*) os=${a#*'"'}; os=${os%%'"'} ;;
    mcp_servers.open-conduit.env=*)
      OS_ENDPOINT=$(printf '%%s' "$a" | sed 's/.*OS_ENDPOINT="\([^"]*\)".*/\1/')
      OS_TOKEN_FILE=$(printf '%%s' "$a" | sed 's/.*OS_TOKEN_FILE="\([^"]*\)".*/\1/')
      export OS_ENDPOINT OS_TOKEN_FILE ;;
  esac
done
args='{"operation":"github.wait","input":%s}'
request='{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call","arguments":'$args'}}'
item='"item":{"id":"item_1","type":"mcp_tool_call","server":"open-conduit","tool":"call","arguments":'$args
ends() {
  printf '{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"{\\"state\\":\\"%%s\\",\\"summary\\":\\"called github.wait\\",\\"handoff\\":\\"\\",\\"report\\":\\"\\"}"}}\n' "$1"
  echo '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}'
}
[ "$n" = 1 ] && echo '{"type":"thread.started","thread_id":"t1"}'
echo '{"type":"turn.started"}'
if [ "$n" = 1 ]; then
  : > ready
  while [ ! -e release ]; do sleep 0.05; done
  printf '{"type":"item.started",%%s,"status":"in_progress"}}\n' "$item"
  printf '%%s\n' "$request" > request
  "$os" mcp < request > answer 2> said & mcp=$!
  while [ ! -e giveup ]; do sleep 0.05; done
  kill -9 "$mcp"
  ends building
elif grep -q '^## Your last turn ended before these calls were answered' "turn-$n/input"; then
  printf '{"type":"item.started",%%s,"status":"in_progress"}}\n' "$item"
  printf '%%s\n' "$request" | "$os" mcp > "turn-$n/answer"
  printf '{"type":"item.completed",%%s,"status":"completed"}}\n' "$item"
  ends building
else
  ends finished
fi
`

// TestDaemonAwayWhenCodexGivesUpOnAWait (#1482): a codex turn ends saying it
// called github.wait, with no answer to it, while the daemon is away. The Work
// has the one wait all the same, and that wait wakes it. When the call never
// reached a daemon, the next turn is told so and sets the wait. When it was
// recorded and only the answer was lost, the Work waits with no further turn.
func TestDaemonAwayWhenCodexGivesUpOnAWait(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	daemonBinary(t)
	for name, tc := range map[string]struct {
		fault string
		// waits is the turn that sets the wait, and runs how each attempt ends.
		waits int
		runs  []string
	}{
		"away when called":       {"", 2, []string{"completed", "failed"}},
		"killed after it landed": {"kv:after:core.toolbelt.requests", 1, []string{"completed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := githubtest.New("octo/widgets", "tok")
			defer fake.Close()
			other := fake.OpenIssue("Later", "", githubtest.User{Login: "alice", Type: "User"}, "backlog")
			wait := fmt.Sprintf(`{"conditions":["issue:%d:closed"],"reason":"the other issue first"}`, other)
			d := newRestartedAgent(t, fake, fake.URL, tc.fault, func(d *drill, binding map[string]any) {
				bin := filepath.Join(d.root, "codex")
				if err := os.WriteFile(bin, []byte(fmt.Sprintf(droppingCodex, d.root, wait)), 0o700); err != nil {
					t.Fatal(err)
				}
				binding["executor"], binding["requires"] = "codex", map[string]any{"toolbelt": "mcp"}
				binding["config"] = map[string]any{"binary": bin, "playbook": "-"}
			})
			if tc.fault != "" {
				d.release()
				d.killed()
			} else {
				if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				<-d.exited
				d.release()
			}
			d.until("the call finding no daemon", 20*time.Second, func() bool {
				said, _ := os.ReadFile(filepath.Join(d.root, "said"))
				return strings.Contains(string(said), "waiting for it")
			})
			writeFile(t, filepath.Join(d.root, "giveup"), "", 0o600)
			d.until("the turn ended with the daemon away", 20*time.Second, func() bool {
				ended, _ := filepath.Glob(filepath.Join(d.drill.state, "executors", "codex", "runs", "*", "*.records", "exit"))
				return len(ended) == 1
			})
			if answer := readFile(t, filepath.Join(d.root, "answer")); answer != "" {
				t.Fatalf("the call was answered with no daemon to answer it: %s", answer)
			}
			d.start("")
			d.until("parked", 30*time.Second, func() bool { _, s := d.state(); return s == "waiting" })
			if d.has(fmt.Sprintf("turn-%d", tc.waits+1)) || !d.has(fmt.Sprintf("turn-%d", tc.waits)) {
				t.Fatalf("turn %d didn't set the wait", tc.waits)
			}
			if tc.waits == 2 {
				if in := readFile(t, filepath.Join(d.root, "turn-2", "input")); !strings.Contains(in, "\ngithub.wait "+wait+"\n") {
					t.Fatalf("the turn after the dropped call was given:\n%s", in)
				}
			}

			fake.Advance(time.Since(fake.Now()))
			fake.CloseIssue(other, "completed")
			d.until("woken and completed", 30*time.Second, func() bool { _, s := d.state(); return s == "completed" })
			work, _ := d.state()
			waits, err := d.c.Waits(context.Background(), url.Values{"work_id": {work}})
			if err != nil || len(waits.Items) != 1 || waits.Items[0].State != "woken" || waits.Items[0].WakeEventID == "" {
				t.Fatalf("waits %+v %v, want the one, woken", waits.Items, err)
			}
			xs, err := d.c.Executions(context.Background(), url.Values{"work_id": {work}})
			var runs []string
			for _, x := range xs.Items {
				runs = append(runs, x.State)
			}
			slices.Sort(runs)
			if err != nil || !slices.Equal(runs, tc.runs) {
				t.Fatalf("the attempts ended %v %v, want %v", runs, err, tc.runs)
			}
		})
	}
}
