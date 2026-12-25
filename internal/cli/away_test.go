package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// awayDaemon is a daemon a test takes away and brings back. Its clock is the
// time the calls under test have waited, so nothing here waits on real time.
type awayDaemon struct {
	t                 *testing.T
	socket, tokenFile string
	env               Env
	errOut            *bytes.Buffer

	mu      sync.Mutex
	srv     *http.Server
	ln      net.Listener
	seen    []string // "<bearer> <operation or path> <request_id> <retry>" per request
	serve   http.HandlerFunc
	waited  time.Duration
	onSleep func(waited time.Duration)
}

func newAwayDaemon(t *testing.T) *awayDaemon {
	t.Helper()
	dir, err := os.MkdirTemp("", "ocaw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	d := &awayDaemon{t: t, socket: filepath.Join(dir, "s"), tokenFile: filepath.Join(dir, "token"), errOut: &bytes.Buffer{}}
	d.env = Env{Getenv: func(k string) string {
		return map[string]string{"OS_ENDPOINT": "unix://" + d.socket, "OS_TOKEN_FILE": d.tokenFile, "OS_TOKEN": "first"}[k]
	}}
	d.token("first")
	d.serve = func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{"wait":{"id":"wait/1"},"output":{"schema":"fixture.v1","data":{"ok":true}},"operations":[],"granted":[]}}`)
	}
	sleep, clock := recoverySleep, awayClock
	t.Cleanup(func() { recoverySleep, awayClock = sleep, clock; d.stop(false) })
	recoverySleep = func(_ context.Context, by time.Duration) error {
		d.waited += by
		if d.onSleep != nil {
			d.onSleep(d.waited)
		}
		return nil
	}
	awayClock = func() time.Time { return time.Unix(0, 0).Add(d.waited) }
	return d
}

func (d *awayDaemon) token(token string) {
	d.t.Helper()
	if err := os.WriteFile(d.tokenFile, []byte(token+"\n"), 0o600); err != nil {
		d.t.Fatal(err)
	}
}

// start serves the socket, as the daemon that adopts the run does.
func (d *awayDaemon) start() {
	d.t.Helper()
	_ = os.Remove(d.socket)
	ln, err := net.Listen("unix", d.socket)
	if err != nil {
		d.t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	d.ln = ln
	d.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var call client.ToolCall
		_ = json.Unmarshal(body, &call)
		what := call.Operation
		if what == "" {
			what = r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1/toolbelt")
		}
		d.mu.Lock()
		d.seen = append(d.seen, strings.TrimSpace(fmt.Sprintf("%s %s %s", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), what, call.RequestID))+map[bool]string{true: " retry"}[call.Retry])
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		d.serve(w, r)
	})}
	go d.srv.Serve(ln)
}

// stop takes the daemon away, leaving its socket behind as a killed one does
// when stale is set.
func (d *awayDaemon) stop(stale bool) {
	if d.srv != nil {
		d.srv.Close()
		d.ln.Close() // in case Serve had not begun
		d.srv = nil
	}
	if !stale {
		_ = os.Remove(d.socket)
	}
}

// backAfter brings the daemon back, with a fresh token, once the calls have
// waited for long enough.
func (d *awayDaemon) backAfter(wait time.Duration) {
	d.onSleep = func(waited time.Duration) {
		if waited >= wait && d.srv == nil {
			d.token("second")
			d.start()
		}
	}
}

func (d *awayDaemon) requests() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.seen)
}

func (d *awayDaemon) os(stdin string, args ...string) (int, string) {
	var out bytes.Buffer
	code := RunToolbelt("t", "c", args, d.env, strings.NewReader(stdin), &out, d.errOut)
	return code, out.String()
}

// answered is an MCP server's answers to calls, by their order.
func (d *awayDaemon) mcp(calls ...string) []string {
	d.t.Helper()
	var in strings.Builder
	for i, call := range calls {
		fmt.Fprintf(&in, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`+"\n", i, call)
	}
	_, out := d.os(in.String(), "mcp")
	return strings.Split(strings.TrimSpace(out), "\n")
}

func broken(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

// A call made while the daemon is away is answered by the next one, however
// the daemon is missing and whichever way the call is made, even when the
// start takes longer than a call may (#1453). It is carried out once, with the
// token the next daemon wrote.
func TestCallsWaitForTheNextDaemon(t *testing.T) {
	file := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(file, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	surfaces := map[string]struct {
		run  func(d *awayDaemon) string
		want []string
	}{
		"os call": {func(d *awayDaemon) string {
			_, out := d.os("", "call", "fixture.wait", "--request-id", "r1")
			return out
		}, []string{"second fixture.wait r1"}},
		"os call --output data": {func(d *awayDaemon) string {
			code, _ := d.os("", "call", "fixture.wait", "--output", "data", "--request-id", "r1")
			return fmt.Sprint("ok", code)
		}, []string{"second fixture.wait r1"}},
		"os wait": {func(d *awayDaemon) string {
			_, out := d.os("", "wait", "--type", "a.b", "--request-id", "r1")
			return strings.ReplaceAll(out, "wait/1", "ok")
		}, []string{"second wait r1"}},
		"mcp call": {func(d *awayDaemon) string {
			return d.mcp(`{"name":"call","arguments":{"operation":"fixture.wait","request_id":"r1"}}`)[0]
		}, []string{"second fixture.wait r1"}},
		"mcp guide": {func(d *awayDaemon) string {
			return strings.ReplaceAll(d.mcp(`{"name":"guide","arguments":{}}`)[0], "granted no operations", "ok")
		}, []string{"second GET /guidance"}},
		"a file": {func(d *awayDaemon) string {
			d.serve = func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"data":{"id":"f1","size":2,"output":{"schema":"fixture.v1","data":{"ok":true}}}}`)
			}
			_, out := d.os("", "call", "fixture.send", "--data", `{"file_path":"`+file+`"}`, "--request-id", "r1")
			return out
		}, []string{"second POST /files", "second fixture.send r1"}},
	}
	missing := map[string]func(d *awayDaemon){
		"no socket":    func(d *awayDaemon) { d.stop(false) },
		"stale socket": func(d *awayDaemon) { d.start(); d.stop(true) },
	}
	for name, s := range surfaces {
		for how, away := range missing {
			t.Run(name+"/"+how, func(t *testing.T) {
				d := newAwayDaemon(t)
				away(d)
				d.backAfter(callTimeout + 2*time.Minute)
				got := s.run(d)
				if !strings.Contains(got, "ok") {
					t.Fatalf("answered %q after %s: %s", got, d.waited, d.errOut)
				}
				if seen := d.requests(); !slices.Equal(seen, s.want) {
					t.Fatalf("requests %q, want %q", seen, s.want)
				}
				if n := strings.Count(d.errOut.String(), "waiting for it"); n != 1 {
					t.Fatalf("said it was waiting %d times: %s", n, d.errOut)
				}
			})
		}
	}
	// What answers in the daemon's place, for as long as it isn't there.
	for _, code := range []string{client.CodeStarting, extension.CodeToolbeltUnreachable} {
		t.Run("answers "+code, func(t *testing.T) {
			d := newAwayDaemon(t)
			serve := d.serve
			d.serve = func(w http.ResponseWriter, r *http.Request) {
				if d.waited < 2*callTimeout {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprintf(w, `{"error":{"code":%q,"message":"taking a bundle"}}`, code)
					return
				}
				serve(w, r)
			}
			d.start()
			if code, out := d.os("", "call", "fixture.wait", "--request-id", "r1"); code != 0 || !strings.Contains(out, "ok") {
				t.Fatalf("exit %d: %s %s", code, out, d.errOut)
			}
		})
	}
}

// A daemon that stays away fails the call in the end, saying for how long and
// that nothing was refused. Calls made with it don't each wait that long, and
// a call made when the daemon goes away another time waits in full.
func TestCallsGiveUpOnADaemonThatStaysAway(t *testing.T) {
	d := newAwayDaemon(t)
	const call = `{"name":"call","arguments":{"operation":"fixture.wait"}}`
	for i, got := range d.mcp(call, call) {
		for _, want := range []string{`"isError":true`, "couldn't be reached for 10m0s", "no such file or directory", "not a refusal", "was not carried out", "Hand your turn back as unfinished"} {
			if !strings.Contains(got, want) {
				t.Fatalf("call %d lacks %q: %s", i, want, got)
			}
		}
	}
	if d.waited > awayBudget || d.waited < awayBudget-5*time.Second {
		t.Fatalf("two calls made together waited %s, want one wait of nearly %s", d.waited, awayBudget)
	}

	tb := &toolbelt{env: d.env, errOut: d.errOut}
	one := func() time.Duration {
		before := d.waited
		_, _ = tb.toolbeltCall(client.ToolCall{Operation: "fixture.wait"})
		return d.waited - before
	}
	first, again := one(), one()
	d.waited += 2 * newOutage
	if later := one(); again != 0 || later != first {
		t.Fatalf("waited %s, then %s straight after, then %s in a later outage", first, again, later)
	}
}

// What waiting can't help is answered at once: a refusal, a socket this
// process may not open, and an execution that has ended, though its first
// token is still in the environment.
func TestCallsThatWaitingWouldNotHelp(t *testing.T) {
	d := newAwayDaemon(t)
	serve := d.serve
	d.serve = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"code":"forbidden","message":"execution authority rejected"}}`)
	}
	d.start()
	if code, _ := d.os("", "context"); code != 1 || !strings.Contains(d.errOut.String(), "403 forbidden") {
		t.Fatalf("exit %d: %s", code, d.errOut)
	}
	d.serve = serve
	d.stop(false)
	if err := os.Remove(d.tokenFile); err != nil {
		t.Fatal(err)
	}
	if code, _ := d.os("", "context"); code != 1 || !strings.Contains(d.errOut.String(), "this execution has ended") {
		t.Fatalf("exit %d: %s", code, d.errOut)
	}
	if d.waited != 0 {
		t.Fatalf("waited %s", d.waited)
	}
	dial := func(errno syscall.Errno) error {
		return fmt.Errorf("%w: %w", client.ErrUnreachable, &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", errno)})
	}
	if daemonAway(dial(syscall.EACCES)) || daemonAway(dial(syscall.EPERM)) || !daemonAway(dial(syscall.ECONNREFUSED)) {
		t.Fatal("only a socket that is missing or refuses the connection is a daemon that is away")
	}
}

// An MCP client holds its agent back until it has the instructions, so those
// don't wait for the daemon as a call does.
func TestInstructionsDoNotWaitForTheDaemon(t *testing.T) {
	d := newAwayDaemon(t)
	bounded := false
	recoverySleep = func(ctx context.Context, _ time.Duration) error {
		at, ok := ctx.Deadline()
		bounded = ok && time.Until(at) <= guideTimeout
		return context.DeadlineExceeded
	}
	if _, out := d.os(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n", "mcp"); !strings.Contains(out, "call the `guide` tool") || !bounded {
		t.Fatalf("bounded %v: %s", bounded, out)
	}
}

// A connection that breaks before the answer is a daemon that stopped with the
// call under way, which may have been carried out. Every try carries the same
// request ID, and one without says that it is a retry, for the host to decide.
func TestCallsCutOffAreMadeAgain(t *testing.T) {
	cut := func(t *testing.T, times int) *awayDaemon {
		d := newAwayDaemon(t)
		serve := d.serve
		d.serve = func(w http.ResponseWriter, r *http.Request) {
			if len(d.requests()) <= times {
				broken(w)
				return
			}
			serve(w, r)
		}
		d.start()
		return d
	}
	t.Run("an operation given an ID", func(t *testing.T) {
		d := cut(t, 1)
		code, _ := d.os("", "call", "fixture.send", "--request-id", "r1")
		if seen := d.requests(); code != 0 || !slices.Equal(seen, []string{"first fixture.send r1", "first fixture.send r1"}) {
			t.Fatalf("exit %d, requests %q", code, seen)
		}
	})
	t.Run("an operation without one", func(t *testing.T) {
		d := cut(t, 1)
		code, _ := d.os("", "call", "fixture.send")
		if seen := d.requests(); code != 0 || !slices.Equal(seen, []string{"first fixture.send", "first fixture.send retry"}) {
			t.Fatalf("exit %d, requests %q", code, seen)
		}
	})
	t.Run("a builtin without one", func(t *testing.T) {
		d := cut(t, 1)
		code, _ := d.os("", "work", "create", "--kind", "k")
		seen := d.requests()
		if code != 0 || len(seen) != 2 || seen[0] != seen[1] || !strings.HasPrefix(seen[0], "first create_work os-") {
			t.Fatalf("exit %d, requests %q", code, seen)
		}
	})
	t.Run("every time", func(t *testing.T) {
		d := cut(t, 99)
		code, _ := d.os("", "call", "fixture.send", "--request-id", "r1")
		if seen := d.requests(); code != 1 || len(seen) != maxInterruptions || !strings.Contains(d.errOut.String(), "may have been carried out") {
			t.Fatalf("exit %d after %d requests: %s", code, len(seen), d.errOut)
		}
	})
	t.Run("and the daemon stays away", func(t *testing.T) {
		d := newAwayDaemon(t)
		d.serve = func(w http.ResponseWriter, _ *http.Request) {
			_ = os.Remove(d.socket)
			broken(w)
		}
		d.start()
		if code, _ := d.os("", "call", "fixture.send", "--request-id", "r1"); code != 1 || !strings.Contains(d.errOut.String(), "check whether it was carried out") {
			t.Fatalf("exit %d: %s", code, d.errOut)
		}
	})
}

// The daemon that comes back knows no git session, so git's command goes on in
// a new one. A push is sent again only while none of its pack has been read,
// and never once it may have landed.
func TestGitGoesOnWithTheNextDaemon(t *testing.T) {
	const (
		sha   = "1111111111111111111111111111111111111111"
		zero  = "0000000000000000000000000000000000000000"
		fetch = "connect git-upload-pack\n0009abcde0000" + "0000"
	)
	pkt := func(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
	push := "connect git-receive-pack\n" + pkt(zero+" "+sha+" refs/heads/b\x00report-status") + "0000" + "PACK"
	unknown := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"code":"git_session_unknown","message":"unknown"}}`)
	}
	cut := func(w http.ResponseWriter, _ *http.Request) { broken(w) }
	for name, tc := range map[string]struct {
		stdin string
		// first answers git's first exchange.
		first          http.HandlerFunc
		code           int
		says           string
		sessions, sent int
	}{
		"fetch, session gone": {fetch, unknown, 0, "", 2, 1},
		"push, session gone":  {push, unknown, 0, "", 2, 1},
		"fetch, cut off":      {fetch, cut, 0, "", 1, 1},
		"push, cut off":       {push, cut, 1, "may or may not have reached", 1, 0},
		"push, pack read": {push, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			unknown(w, r)
		}, 1, "nothing reached the repository", 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			d := newAwayDaemon(t)
			var mu sync.Mutex
			sessions, exchanges := 0, 0
			var bodies []string
			ln, err := net.Listen("unix", d.socket)
			if err != nil {
				t.Fatal(err)
			}
			// Served without start, which reads each body before its handler.
			d.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/toolbelt/git":
					sessions++
					fmt.Fprintf(w, `{"data":{"session":"gs_%d"}}`, sessions)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "upload-pack"):
					fmt.Fprint(w, "000eversion 2\n0000")
				case r.Method == http.MethodGet:
					fmt.Fprint(w, pkt(sha+" refs/heads/main\x00report-status")+"0000")
				case r.Method == http.MethodPost:
					exchanges++
					if exchanges == 1 {
						tc.first(w, r)
						return
					}
					body, _ := io.ReadAll(r.Body)
					bodies = append(bodies, string(body))
					fmt.Fprint(w, "0000")
				default:
					fmt.Fprint(w, `{"data":{}}`)
				}
			})}
			d.ln = ln
			go d.srv.Serve(ln)
			code, _ := d.os(tc.stdin, "git-remote", "origin", "https://github.com/octo/widgets.git")
			mu.Lock()
			defer mu.Unlock()
			if code != tc.code || !strings.Contains(d.errOut.String(), tc.says) || sessions != tc.sessions || len(bodies) != tc.sent {
				t.Fatalf("exit %d, %d sessions, bodies %q: %s", code, sessions, bodies, d.errOut)
			}
			// All of the request, once: git's commands or wants, and the pack.
			if want := strings.SplitN(tc.stdin, "\n", 2)[1]; tc.sent == 1 && !strings.HasPrefix(want, bodies[0]) {
				t.Fatalf("sent %q of %q", bodies[0], want)
			}
			if tc.sent == 1 && strings.HasSuffix(tc.stdin, "PACK") && !strings.HasSuffix(bodies[0], "PACK") {
				t.Fatalf("sent %q without its pack", bodies[0])
			}
		})
	}
}
