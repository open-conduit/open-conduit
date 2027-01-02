package jsonrpc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// pair connects two peers over pipes.
func pair(t *testing.T, a, b jsonrpc.Handler, o jsonrpc.Options) (*jsonrpc.Conn, *jsonrpc.Conn) {
	t.Helper()
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	ca := jsonrpc.NewConn(ar, aw, a, o)
	cb := jsonrpc.NewConn(br, bw, b, o)
	t.Cleanup(func() { _ = ca.Close(); _ = cb.Close() })
	return ca, cb
}

func none(context.Context, string, json.RawMessage) (any, error) {
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, "none")
}

func TestNestedCallbacksAndErrors(t *testing.T) {
	var host, ext2 *jsonrpc.Conn
	ext := func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
		switch method {
		case "echo":
			// A nested callback to the host while serving its request.
			var out string
			if err := ext2.Call(ctx, "kv.get", nil, &out); err != nil {
				return nil, err
			}
			return out, nil
		case "refuse":
			return nil, &extension.OperationError{Code: "already_merged", Message: "carry on"}
		case "own":
			// Its own refusal, in a code the protocol also has.
			var p struct{ Code string }
			if err := jsonrpc.Params(raw, &p); err != nil {
				return nil, err
			}
			return nil, &extension.OperationError{Code: p.Code, Message: "no such item"}
		case "adopt":
			return nil, extension.ErrNotAdoptable
		case "leak":
			return nil, errors.New("password=hunter2")
		case "config":
			return nil, extension.Invalid("/jobs/1/cron", "invalid_cron", "cron must be a five-field schedule")
		}
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, method)
	}
	hostHandler := func(context.Context, string, json.RawMessage) (any, error) { return "value", nil }
	var unauthored []string
	host, ext2 = pair(t, hostHandler, ext, jsonrpc.Options{OnUnauthored: func(method string, _ error) { unauthored = append(unauthored, method) }})
	var out string
	if err := host.Call(context.Background(), "echo", nil, &out); err != nil || out != "value" {
		t.Fatalf("nested callback: %q %v", out, err)
	}
	var oe *extension.OperationError
	if err := host.Call(context.Background(), "refuse", nil, nil); !errors.As(err, &oe) || oe.Code != "already_merged" {
		t.Fatalf("operation error: %v", err)
	}
	for _, code := range []string{protocol.CodeNotFound, protocol.CodeUndeclared, protocol.CodeUnsupported, protocol.CodeMethodNotFound, protocol.CodeCancelled, protocol.CodeInternal} {
		if err := host.Call(context.Background(), "own", map[string]string{"code": code}, nil); !errors.As(err, &oe) || oe.Code != code || oe.Message != "no such item" {
			t.Fatalf("an extension's own %s: %v", code, err)
		}
	}
	if len(unauthored) != 0 {
		t.Fatalf("authored refusals logged as unauthored: %v", unauthored)
	}
	if err := host.Call(context.Background(), "adopt", nil, nil); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("sentinel: %v", err)
	}
	if err := host.Call(context.Background(), "leak", nil, nil); protocol.ErrorCode(err) != protocol.CodeInternal || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("unauthored error: %v", err)
	}
	if err := host.Call(context.Background(), "missing", nil, nil); protocol.ErrorCode(err) != protocol.CodeMethodNotFound {
		t.Fatalf("unknown method: %v", err)
	}
	// A config refusal's diagnostics cross (issue #576).
	err := host.Call(context.Background(), "config", nil, nil)
	ds := extension.ConfigDiagnostics(err)
	if !errors.Is(err, extension.ErrInvalid) || len(ds) != 1 || ds[0] != (extension.ConfigDiagnostic{Path: "/jobs/1/cron", Code: "invalid_cron", Message: "cron must be a five-field schedule"}) {
		t.Fatalf("config diagnostics: %v %+v", err, ds)
	}
}

func TestCancellationReachesTheHandler(t *testing.T) {
	seen := make(chan struct{})
	ext := func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		<-ctx.Done()
		close(seen)
		return nil, ctx.Err()
	}
	host, _ := pair(t, none, ext, jsonrpc.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- host.Call(ctx, "slow", nil, nil) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled call: %v", err)
	}
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation never reached the handler")
	}
}

func TestOverloadRefusesWithoutBlockingTheReader(t *testing.T) {
	release := make(chan struct{})
	ext := func(ctx context.Context, method string, _ json.RawMessage) (any, error) {
		if method == "block" {
			<-release
		}
		return "ok", nil
	}
	host, _ := pair(t, none, ext, jsonrpc.Options{MaxInflight: 2})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = host.Call(context.Background(), "block", nil, nil) }()
	}
	time.Sleep(50 * time.Millisecond)
	if err := host.Call(context.Background(), "quick", nil, nil); protocol.ErrorCode(err) != protocol.CodeOverloaded {
		t.Fatalf("over the bound: %v, want overloaded", err)
	}
	close(release)
	wg.Wait()
	if err := host.Call(context.Background(), "quick", nil, nil); err != nil {
		t.Fatal(err)
	}
}

// handover is a pipe whose peer has each line before the write of it
// returns, which it does only once the test closes returned.
type handover struct {
	lines    chan string
	returned chan struct{}
}

func (h handover) Write(b []byte) (int, error) {
	h.lines <- string(b)
	<-h.returned
	return len(b), nil
}

// next is the next line the peer has been handed.
func (h handover) next(t *testing.T) string {
	t.Helper()
	select {
	case line := <-h.lines:
		return line
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
		return ""
	}
}

// laned serves ext, with the lanes an extension has and room for bound
// requests outside them, to a peer that sends with send and is answered
// through the handover. send returns once the request has been taken on or
// refused.
func laned(t *testing.T, bound int, ext jsonrpc.Handler) (send func(method string), out handover) {
	t.Helper()
	in, feed := io.Pipe()
	out = handover{make(chan string, 1000), make(chan struct{})}
	c := jsonrpc.NewConn(in, out, ext, jsonrpc.Options{MaxInflight: bound, Lane: protocol.LaneOf})
	t.Cleanup(func() { _ = c.Close(); _ = feed.Close() })
	id := 0
	return func(method string) {
		id++
		_, _ = fmt.Fprintf(feed, `{"jsonrpc":"2.0","id":%d,"method":%q}`+"\n", id, method)
		// The reader takes this empty line only when it is done with the
		// one before.
		_, _ = feed.Write([]byte("\n"))
	}, out
}

// A peer at the bound of either lane that has an answer can send its next
// request at once (#1363), even while the write of that answer has still to
// return.
func TestAnAnsweredRequestHoldsNoSlot(t *testing.T) {
	const bound = 2
	for _, method := range []string{"executor.run", "executor.stop"} {
		t.Run(method, func(t *testing.T) {
			finish := map[string]chan struct{}{"executor.run": make(chan struct{}), "executor.stop": make(chan struct{})}
			var started sync.WaitGroup
			started.Add(bound + protocol.MaxControlInflight)
			var arrived atomic.Int32
			send, out := laned(t, bound, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if arrived.Add(1) <= bound+protocol.MaxControlInflight {
					started.Done()
				}
				<-finish[method]
				return "ok", nil
			})
			// Both lanes are full, so only the answered request's own slot
			// can take the next one.
			for range bound {
				send("executor.run")
			}
			for range protocol.MaxControlInflight {
				send("executor.stop")
			}
			started.Wait()

			finish[method] <- struct{}{}
			if line := out.next(t); !strings.Contains(line, `"ok"`) {
				t.Fatalf("the first answer: %s", line)
			}
			send(method)

			close(out.returned)
			for _, c := range finish {
				close(c)
			}
			for range bound + protocol.MaxControlInflight {
				if line := out.next(t); !strings.Contains(line, `"ok"`) {
					t.Fatalf("a request sent after an answer was refused: %s", line)
				}
			}
		})
	}
}

// A peer that sends requests and reads no answers is served only as many as
// there are slots, and one more whose answer is being written. The rest are
// refused, and pipe.Writer.Answer limits the refusals.
func TestUnreadAnswersKeepTheirSlots(t *testing.T) {
	const bound, refused = 2, 100
	for method, slots := range map[string]int{
		"executor.run":  bound,
		"executor.stop": bound + protocol.MaxControlInflight,
	} {
		t.Run(method, func(t *testing.T) {
			send, out := laned(t, bound, func(context.Context, string, json.RawMessage) (any, error) { return "ok", nil })
			send(method)
			first := out.next(t) // its write returns only once the peer reads
			for range slots + refused {
				send(method)
			}

			close(out.returned)
			served := 0
			for line, left := first, slots+refused; ; line, left = out.next(t), left-1 {
				if strings.Contains(line, `"ok"`) {
					served++
				} else if !strings.Contains(line, protocol.CodeOverloaded) {
					t.Fatalf("neither served nor refused: %s", line)
				}
				if left == 0 {
					break
				}
			}
			if served != slots+1 {
				t.Fatalf("%d requests were served with no answer read, want %d", served, slots+1)
			}
		})
	}
}

// A malformed, truncated or oversized message closes the connection and
// fails pending calls with ErrTransport, never a result or a hang.
func TestMalformedStreamsCloseTheConnection(t *testing.T) {
	for name, line := range map[string]string{
		"invalid_json": "not json\n",
		"truncated":    `{"jsonrpc":"2.0","id":1,"res`,
		"oversized":    `{"jsonrpc":"2.0","method":"x","params":"` + strings.Repeat("a", 2048) + `"}` + "\n",
		"not_jsonrpc":  `{"id":1,"result":1}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			pr, pw := io.Pipe()
			_, sink := io.Pipe()
			var protocolErr error
			var mu sync.Mutex
			c := jsonrpc.NewConn(pr, sink, none, jsonrpc.Options{MaxMessage: 1024, OnProtocolError: func(err error) { mu.Lock(); protocolErr = err; mu.Unlock() }})
			done := make(chan error, 1)
			go func() { done <- c.Call(context.Background(), "pending", nil, nil) }()
			time.Sleep(10 * time.Millisecond)
			go func() { _, _ = pw.Write([]byte(line)); _ = pw.Close() }()
			select {
			case err := <-done:
				if !errors.Is(err, protocol.ErrTransport) {
					t.Fatalf("pending call: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("hung")
			}
			<-c.Done()
			mu.Lock()
			defer mu.Unlock()
			if name != "truncated" && protocolErr == nil {
				t.Fatal("protocol error not reported")
			}
		})
	}
}

// A held request takes no slot and a control request has reserved capacity,
// so a full extension still starts and stops attempts. Without Lane (the
// host's side, and the negative control) the same requests are refused.
func TestLanesKeepAFullExtensionReachable(t *testing.T) {
	const bound = 2
	for _, tc := range []struct {
		name string
		lane func(string) protocol.Lane
		want string
	}{
		{"extension", protocol.LaneOf, ""},
		{"no lanes", nil, protocol.CodeOverloaded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var started sync.WaitGroup
			started.Add(bound)
			ext := func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method == "executor.wait" {
					started.Done()
					<-release
				}
				return "ok", nil
			}
			ar, bw := io.Pipe()
			br, aw := io.Pipe()
			host := jsonrpc.NewConn(ar, aw, none, jsonrpc.Options{})
			peer := jsonrpc.NewConn(br, bw, ext, jsonrpc.Options{MaxInflight: bound, Lane: tc.lane})
			t.Cleanup(func() { _ = host.Close(); _ = peer.Close() })
			var wg sync.WaitGroup
			for i := 0; i < bound; i++ {
				wg.Add(1)
				go func() { defer wg.Done(); _ = host.Call(context.Background(), "executor.wait", nil, nil) }()
			}
			started.Wait()
			for _, method := range []string{"executor.run", "executor.stop"} {
				err := host.Call(context.Background(), method, nil, nil)
				if got := protocol.ErrorCode(err); got != tc.want && (tc.want != "" || err != nil) {
					t.Fatalf("%s: %v, want code %q", method, err, tc.want)
				}
			}
			close(release)
			wg.Wait()
		})
	}
}

// Only a host-to-extension method has a lane: an extension naming one to the
// host gets the ordinary bound.
func TestLaneOfIsOnlyForHostRequests(t *testing.T) {
	for method, want := range map[string]protocol.Lane{
		"executor.wait":  protocol.LaneHeld,
		"executor.stop":  protocol.LaneControl,
		"executor.run":   protocol.LaneBounded,
		"executor.known": protocol.LaneBounded,
		"no.such.method": protocol.LaneBounded,
	} {
		if got := protocol.LaneOf(method); got != want {
			t.Fatalf("%s: lane %d, want %d", method, got, want)
		}
	}
}

// A cancel that arrives straight after its request reaches it (#1178): the
// reader knows of the request before it reads the next message.
func TestCancelRightBehindItsRequestIsHonoured(t *testing.T) {
	const n = 500
	in, feed := io.Pipe()
	replies, out := io.Pipe()
	ext := func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c := jsonrpc.NewConn(in, out, ext, jsonrpc.Options{MaxInflight: n})
	t.Cleanup(func() { _ = c.Close(); _ = feed.Close(); _ = replies.Close() })
	go func() {
		for i := range n {
			_, _ = fmt.Fprintf(feed, `{"jsonrpc":"2.0","id":%d,"method":"slow"}`+"\n"+`{"jsonrpc":"2.0","method":"$/cancel","params":{"id":%d}}`+"\n", i, i)
		}
	}()
	answered := make(chan int, 1)
	go func() {
		got := 0
		for s := bufio.NewScanner(replies); got < n && s.Scan(); {
			if strings.Contains(s.Text(), "-32800") {
				got++
			}
		}
		answered <- got
	}()
	select {
	case got := <-answered:
		if got != n {
			t.Fatalf("%d of %d requests were cancelled", got, n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a cancel was lost: its request is still being served")
	}
}

// A call whose context has already ended sends nothing.
func TestCallWithAnEndedContextIsNotSent(t *testing.T) {
	var served atomic.Int32
	ext := func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == "ended" {
			served.Add(1)
		}
		return "ok", nil
	}
	host, _ := pair(t, none, ext, jsonrpc.Options{MaxInflight: 1000})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 500 {
		if err := host.Call(ctx, "ended", nil, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("an ended call: %v", err)
		}
	}
	if err := host.Call(context.Background(), "after", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := served.Load(); n != 0 {
		t.Fatalf("%d calls were served whose context had already ended", n)
	}
}

// slowPipe is a pipe whose peer isn't reading until release closes.
type slowPipe struct {
	*io.PipeWriter
	entered chan struct{}
	release chan struct{}
}

func (p slowPipe) Write(b []byte) (int, error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	<-p.release
	return p.PipeWriter.Write(b)
}

// A call returns when its context ends even when the peer has stopped
// reading and the pipe is full (#1178), and so does one queued behind it.
// The connection outlives them: once the peer reads again, the call that was
// partly written is cancelled, the queued one was never sent, and later ones
// are served.
func TestAFullPipeDoesNotOutlastTheContext(t *testing.T) {
	var mu sync.Mutex
	served := map[string]int{}
	ext := func(ctx context.Context, method string, _ json.RawMessage) (any, error) {
		mu.Lock()
		served[method]++
		mu.Unlock()
		if method == "first" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return "ok", nil
	}
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	full := slowPipe{aw, make(chan struct{}, 1), make(chan struct{})}
	host := jsonrpc.NewConn(ar, full, none, jsonrpc.Options{})
	peer := jsonrpc.NewConn(br, bw, ext, jsonrpc.Options{MaxInflight: 1})
	t.Cleanup(func() { _ = host.Close(); _ = peer.Close() })

	call := func(ctx context.Context, method string) chan error {
		done := make(chan error, 1)
		go func() { done <- host.Call(ctx, method, nil, nil) }()
		return done
	}
	returned := func(what string, done chan error) {
		t.Helper()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s call: %v", what, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the %s call outlasted its context", what)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := call(ctx, "first")
	<-full.entered
	queued := call(ctx, "queued")
	cancel()
	returned("first", first)
	returned("queued", queued)

	close(full.release)
	// The first call's slot, the only one, is free once its cancel arrives.
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := host.Call(context.Background(), "later", nil, nil)
		if err == nil {
			break
		}
		if protocol.ErrorCode(err) != protocol.CodeOverloaded || time.Now().After(deadline) {
			t.Fatalf("a call once the peer reads again: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if served["queued"] != 0 {
		t.Fatal("a call withdrawn before it was written was served")
	}
}

// TestAPanicFailsOnlyItsOwnCall: a handler that panics while it serves one
// request answers that request with an error that says nothing of why, and
// the connection serves the next. Whoever serves it is given the panic with
// its stack, even when the caller has gone or, for a notification, never
// asked for an answer.
func TestAPanicFailsOnlyItsOwnCall(t *testing.T) {
	started := make(chan struct{})
	ext := func(ctx context.Context, method string, _ json.RawMessage) (any, error) {
		switch method {
		case "nil":
			var none *jsonrpc.Options
			return none.MaxInflight, nil
		case "authored":
			panic(&extension.OperationError{Code: "already_merged", Message: "password=hunter2"})
		case "late":
			close(started)
			<-ctx.Done()
			panic("too late")
		case "note":
			panic("unasked")
		case "relay":
			return nil, &protocol.Error{Code: protocol.CodeInternal, Panicked: true}
		}
		return "ok", nil
	}
	logged := make(chan string, 1)
	host, _ := pair(t, none, ext, jsonrpc.Options{MaxInflight: 1, OnUnauthored: func(method string, err error) { logged <- method + ": " + err.Error() }})
	ctx := context.Background()
	said := func(method, why string) {
		t.Helper()
		select {
		case got := <-logged:
			if !strings.HasPrefix(got, method+": panic: ") || !strings.Contains(got, why) || !strings.Contains(got, "conn_test.go:") {
				t.Fatalf("%s was logged as %q, want why and the stack", method, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the panic serving %s was never logged", method)
		}
	}
	serves := func(after string) {
		t.Helper()
		var out string
		if err := host.Call(ctx, "quick", nil, &out); err != nil || out != "ok" {
			t.Fatalf("the next call after %s: %q %v", after, out, err)
		}
	}
	for method, why := range map[string]string{"nil": "nil pointer dereference", "authored": "hunter2"} {
		if err := host.Call(ctx, method, nil, nil); protocol.ErrorCode(err) != protocol.CodeInternal || !protocol.Panicked(err) || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("%s: %v, want an internal error that says it panicked and no more", method, err)
		}
		said(method, why)
		serves(method)
	}
	// The panic of a peer this handler asked isn't a panic of its own.
	if err := host.Call(ctx, "relay", nil, nil); protocol.ErrorCode(err) != protocol.CodeInternal || protocol.Panicked(err) {
		t.Fatalf("relay: %v, want an internal error that isn't a panic", err)
	}
	if got := <-logged; !strings.HasPrefix(got, "relay: ") {
		t.Fatalf("the relayed error was logged as %q", got)
	}
	if err := host.Notify("note", nil); err != nil {
		t.Fatal(err)
	}
	said("note", "unasked")
	serves("note")
	// Last, because nothing tells the caller when a call it gave up on has
	// let go of the one slot, so its next call could still be refused.
	cx, cancel := context.WithCancel(ctx)
	go func() { <-started; cancel() }()
	if err := host.Call(cx, "late", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled call: %v", err)
	}
	said("late", "too late")
}
