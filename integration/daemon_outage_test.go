package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// outageService is what a drill's Work can't run without.
type outageService struct {
	// name is what the hold calls it, and binding the agent under test.
	name    string
	binding map[string]any
	// down has it stop answering, or answer again.
	down func(bool)
	// metByEach says that only a Work's own launch finds it out, so each meets
	// it once before it waits. Otherwise the account's other Work waits before
	// it starts.
	metByEach bool
}

// outageServices are one service for each executor that tells an outage, a Git
// host and a container provider's engine. While it is down the engine gives no
// answer, and each of the others a 529 or 503.
var outageServices = map[string]func(t *testing.T, d *limitDrill) outageService{
	"claude-code": func(t *testing.T, d *limitDrill) outageService {
		return outageService{name: "Anthropic", binding: claudeBinding(d, "agent", "claude-plan", "CLAUDE_CODE_OAUTH_TOKEN"), down: func(down bool) {
			d.set("away", map[bool]string{true: "plan-one", false: "nobody"}[down])
		}}
	},
	"codex": func(t *testing.T, d *limitDrill) outageService {
		binary := filepath.Join(d.root, "codex")
		if err := os.WriteFile(binary, []byte(limitCodex), 0o755); err != nil {
			t.Fatal(err)
		}
		d.set("free", "")
		return outageService{name: "OpenAI", binding: map[string]any{"name": "agent", "executor": "codex", "requires": map[string]any{"toolbelt": "mcp"}, "operations": outageOps, "secret_names": []any{},
			"config": map[string]any{"binary": binary, "playbook": "-", "env": map[string]string{"FAKE_DIR": d.root, "CODEX_HOME": filepath.Join(d.root, "codex-home")}}},
			down: func(down bool) {
				if down {
					d.set("codex-away", "")
				} else if err := os.Remove(filepath.Join(d.root, "codex-away")); err != nil {
					t.Fatal(err)
				}
			}}
	},
	"antigravity": func(t *testing.T, d *limitDrill) outageService {
		binary := filepath.Join(d.root, "agy")
		if err := os.WriteFile(binary, []byte(outageAgy), 0o755); err != nil {
			t.Fatal(err)
		}
		return outageService{name: "Google", binding: map[string]any{"name": "agent", "executor": "antigravity", "requires": map[string]any{"toolbelt": "mcp"}, "operations": outageOps, "secret_names": []any{},
			"config": map[string]any{"binary": binary, "playbook": "-", "env": map[string]string{"FAKE_DIR": d.root, "HOME": filepath.Join(d.root, "agy-home")}}},
			down: func(down bool) {
				if down {
					d.set("agy-away", "")
				} else if err := os.Remove(filepath.Join(d.root, "agy-away")); err != nil {
					t.Fatal(err)
				}
			}}
	},
	"chat-completions": func(t *testing.T, d *limitDrill) outageService {
		var down atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if down.Load() {
				w.WriteHeader(529)
				_, _ = io.WriteString(w, `{"error":{"message":"Overloaded"}}`)
				return
			}
			_, _ = io.WriteString(w, toolCalls(`{"id":"c1","type":"function","function":{"name":"declare_outcome","arguments":"{\"kind\":\"completed\",\"summary\":\"done\"}"}}`))
		}))
		t.Cleanup(srv.Close)
		return outageService{name: strings.TrimPrefix(srv.URL, "http://"), down: down.Store, binding: map[string]any{"name": "agent", "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"}, "operations": outageOps, "secret_names": []any{},
			"config": map[string]any{"base_url": srv.URL + "/v1", "model": "m"}}}
	},
	"a Git host": func(t *testing.T, d *limitDrill) outageService {
		checkout := workspaceRepo(t, d.root)
		gitCmd(t, filepath.Join(d.root, "origin.git"), "update-server-info")
		var down atomic.Bool
		files := http.FileServer(http.Dir(d.root))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			files.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		gitCmd(t, checkout, "remote", "set-url", "origin", srv.URL+"/origin.git")
		return outageService{name: strings.TrimPrefix(srv.URL, "http://"), down: down.Store, metByEach: true, binding: map[string]any{"name": "agent", "executor": "shell", "requires": map[string]any{"workspace": true}, "operations": []string{"read_context"}, "secret_names": []any{},
			"config":   map[string]any{"command": `test "$(cat a.txt)" = v2`},
			"resource": map[string]any{"provider": "git", "config": map[string]any{"checkout": checkout, "mode": "fresh"}}}}
	},
	"a container engine": func(t *testing.T, d *limitDrill) outageService {
		bin := filepath.Join(d.root, "onepool-extension")
		if out, err := exec.Command("go", "build", "-o", bin, "./testdata/onepool").CombinedOutput(); err != nil {
			t.Fatalf("build: %v\n%s", err, out)
		}
		assemble(t, filepath.Join(d.root, "extensions"), bin)
		away := filepath.Join(d.state, "containers", "onepool", "away")
		return outageService{name: "Onepool", metByEach: true, binding: map[string]any{"name": "agent", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": []string{"read_context"}, "secret_names": []any{},
			"config":    map[string]any{"command": "true"},
			"container": map[string]any{"provider": "onepool", "config": map[string]any{"image": "example.test/pool@sha256:" + strings.Repeat("a", 64), "provider": map[string]any{"places": 3}}}},
			down: func(down bool) {
				if !down {
					if err := os.Remove(away); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := os.MkdirAll(filepath.Dir(away), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(away, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}}
	},
}

// outageAgy is a fake Antigravity CLI, signed in, that can't reach its provider
// while the agy-away file is there.
const outageAgy = `#!/bin/sh
for a in "$@"; do case $a in login|--version) exit 0 ;; esac; done
cat > /dev/null
echo '{"event":"init","conversation_id":"c-1","init":{}}'
echo '{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":0,"state":"DONE","step_type":"user_input"}}'
if [ -e "$FAKE_DIR/agy-away" ]; then
  echo '{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":1,"state":"DONE","step_type":"error_message"}}'
  echo '{"event":"result","result":{"conversation_id":"c-1","status":"ERROR","error":"There was a network issue connecting to the server, please try again."}}'
  exit 3
fi
echo '{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","structured_output":{"state":"finished","summary":"done","handoff":"","report":"","result":""}}}'
`

var outageOps = []string{"read_context", "declare_outcome"}

func claudeBinding(d *limitDrill, name, secret, variable string) map[string]any {
	return map[string]any{"name": name, "executor": "claude-code", "requires": map[string]any{"toolbelt": "mcp"}, "operations": outageOps, "secret_names": []string{secret},
		"config": map[string]any{"binary": filepath.Join(d.root, "claude"), "playbook": "-", "secret_env": map[string]string{secret: variable},
			"env": map[string]string{"FAKE_DIR": d.root, "CLAUDE_CONFIG_DIR": filepath.Join(d.root, "claude-config")}}}
}

// TestOutageIsWaitedOut (#1681, #2072): a model provider, a Git host or a
// container engine that doesn't answer for over an hour, and then does. The three Work that need it are held,
// one tries at a time, on time though the daemon restarts, and all three finish
// with no retry spent and nobody touching them. Work on another account runs all
// the while.
func TestOutageIsWaitedOut(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a daemon")
	}
	for name, service := range outageServices {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &limitDrill{drill: newDrill(t)}
			if err := os.WriteFile(filepath.Join(d.root, "claude"), []byte(limitClaude), 0o755); err != nil {
				t.Fatal(err)
			}
			s := service(t, d)
			cfg, _ := json.Marshal(map[string]any{
				// One retry, which a failure would spend within the drill.
				"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}, "secret_store": map[string]any{"scheme": "file"}}, "connections": []any{},
				"scopes": []any{map[string]any{
					"id": "drill", "name": "Drill",
					"authorization": map[string]any{"connections": []any{}, "operations": outageOps, "read_scopes": []any{}},
					"bindings":      []any{s.binding, claudeBinding(d, "other", "claude-key", "ANTHROPIC_API_KEY")},
					"routes":        []any{},
					"secret_refs":   map[string]any{"claude-plan": "stored:claude-plan", "claude-key": "stored:claude-key"},
				}},
			})
			if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
				t.Fatal(err)
			}
			d.start("")
			d.secret("claude-plan", "plan-one")
			d.secret("claude-key", "key-one")

			s.down(true)
			var works []string
			for _, w := range []string{"first", "second", "third"} {
				works = append(works, d.begin(w, "agent"))
				d.awaits(works[len(works)-1], s.name)
			}
			tries := 1
			if s.metByEach {
				tries = 3
			}
			before := d.outageRuns(works, tries)
			d.completed(d.begin("other", "other"))

			// A restart leaves the hold and the time of its next try.
			d.kill()
			d.start("")
			d.completed(d.begin("restarted", "other"))
			for id, h := range before {
				if again := d.get(id).Hold; again == nil || again.EventID != h.EventID || again.Until != h.Until {
					t.Fatalf("a restart left the hold %+v, want %+v", again, h)
				}
			}
			d.outageRuns(works, tries)

			next := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute}
			for n, gap := range next {
				d.kill()
				passOutage(t, d.state, gap)
				if n == len(next)-1 {
					s.down(false)
					d.start("")
					break
				}
				from := time.Now()
				d.start("")
				tries++
				d.until("another try", 30*time.Second, func() bool { return d.runs(works) == tries })
				for _, id := range works {
					d.awaits(id, s.name)
				}
				for id, h := range d.outageRuns(works, tries) {
					if until, _ := time.Parse(time.RFC3339Nano, h.Until); until.Before(from.Add(next[n+1])) || until.After(time.Now().Add(next[n+1])) {
						t.Fatalf("after try %d %s is tried at %s, want %s from now", n+1, id, h.Until, next[n+1])
					}
				}
			}
			for _, id := range works {
				d.completed(id)
			}
			if n := d.runs(works); n != tries+3 {
				t.Fatalf("%d runs, want the %d that met the outage and one more each", n, tries)
			}
		})
	}
}

// TestOutageEndsAtTheFirstAnswer: an operator's release has the Work try at once,
// and as soon as the provider answers it the rest go on, while its turn is still
// going.
func TestOutageEndsAtTheFirstAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a daemon")
	}
	d := newLimitDrill(t)
	d.set("away", "plan-one")
	first, second := d.begin("first", "plan"), ""
	d.awaits(first, "Anthropic")
	second = d.begin("second", "plan")
	d.awaits(second, "Anthropic")
	h := d.get(second).Hold
	d.release(first)
	d.until("the release tried", 30*time.Second, func() bool { return d.runs([]string{first}) == 2 })
	d.awaits(first, "Anthropic")
	if again := d.get(second).Hold; again == nil || again.EventID != h.EventID || again.Until != h.Until || again.Account != "claude-plan" {
		t.Fatalf("a release that met the outage again moved the hold from %+v to %+v", h, again)
	}

	d.set("away", "nobody")
	d.set("linger", first)
	d.release(first)
	d.completed(second)
	if w := d.get(first); w.State != "running" {
		t.Fatalf("the Work that got the answer is %s, want its turn still going", w.State)
	}
	d.set("let-go", "")
	d.completed(first)
	if got := d.launches(first); len(got) != 3 || !got[2].resumed || got[2].session != got[0].session {
		t.Fatalf("launches %+v, want the one session carried on", got)
	}
	if n := len(d.launches(second)); n != 1 {
		t.Fatalf("%d launches of the Work that waited, want one", n)
	}
}

// awaits waits for id to be held until service answers, with nothing trying it.
func (d *limitDrill) awaits(id, service string) {
	d.t.Helper()
	d.until(id+" held for the outage", 30*time.Second, func() bool {
		h := d.get(id).Hold
		return h != nil && h.Kind == client.HoldOutage && strings.HasPrefix(h.Reason, "Waiting for "+service+" to answer. Next try at ")
	})
}

func (d *limitDrill) runs(works []string) (n int) {
	d.t.Helper()
	for _, id := range works {
		runs, err := d.c.Runs(context.Background(), url.Values{"work_id": {id}})
		if err != nil {
			d.t.Fatal(err)
		}
		n += len(runs.Items)
	}
	return n
}

// outageRuns requires that works, all held, have made want runs between them,
// each stopped by the outage with no retry spent, and gives their holds.
func (d *limitDrill) outageRuns(works []string, want int) map[string]client.Hold {
	d.t.Helper()
	n, holds := 0, map[string]client.Hold{}
	for _, id := range works {
		runs, err := d.c.Runs(context.Background(), url.Values{"work_id": {id}})
		if err != nil {
			d.t.Fatal(err)
		}
		for _, r := range runs.Items {
			if n++; r.State != "failed" || !r.Unanswered() || r.Retry != nil {
				d.t.Fatalf("a run that met the outage reads %s %q, retry %+v", r.State, r.LaunchState, r.Retry)
			}
		}
		w := d.get(id)
		if w.Hold == nil || w.State != "ready" || w.Inputs == nil || *w.Inputs == 0 {
			d.t.Fatalf("%s is %s with hold %+v, want it ready with what it was sent", id, w.State, w.Hold)
		}
		holds[id] = *w.Hold
	}
	if n != want {
		d.t.Fatalf("%d runs met the outage, want %d", n, want)
	}
	return holds
}

// passOutage has a stopped daemon's outages, and their next try, be by longer
// ago, as if it had been down for as long.
func passOutage(t *testing.T, state string, by time.Duration) {
	t.Helper()
	store, err := sqlite.Open(context.Background(), filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	moved := 0
	if err = store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		moved = 0
		rows, err := tx.List("core.outage.services", "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var o map[string]any
			if err = json.Unmarshal(row.Value, &o); err != nil {
				return err
			}
			for _, k := range []string{"since", "met", "next_at"} {
				at, err := time.Parse(time.RFC3339Nano, o[k].(string))
				if err != nil {
					return err
				}
				o[k] = at.Add(-by)
			}
			b, _ := json.Marshal(o)
			if err = tx.Put("core.outage.services", row.Key, b); err != nil {
				return err
			}
		}
		timers, err := tx.ListTimers()
		if err != nil {
			return err
		}
		for _, timer := range timers {
			if timer.Event.Type != "core.outage.due" {
				continue
			}
			if err = tx.DeleteTimer(timer.ID, timer.Revision); err != nil {
				return err
			}
			timer.FireAt, timer.Revision = timer.FireAt.Add(-by), domain.Revision(0)
			timer.Event.OccurredAt, timer.Event.ReceivedAt = timer.FireAt, timer.FireAt
			if err = tx.PutTimer(timer, 0); err != nil {
				return err
			}
			moved++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if moved != 1 {
		t.Fatalf("%d outage timers were armed, want one", moved)
	}
}
