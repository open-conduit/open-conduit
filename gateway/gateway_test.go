package gateway

import (
	"github.com/open-conduit/open-conduit/extension"

	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// upstream is a local HTTP server standing for every outside host: the
// gateway's dialer sends each allowed host there.
func upstream(t *testing.T) (dial func(context.Context, string, string) (net.Conn, error), dialed *[]string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "upstream %s %s", r.Host, r.URL.Path) }))
	}()
	var got []string
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		got = append(got, addr)
		var d net.Dialer
		return d.DialContext(ctx, network, ln.Addr().String())
	}, &got
}

// resolver is a stand-in DNS: names in m resolve as listed, any other to
// a public documentation address, 203.0.113.7.
func resolver(m map[string][]string) func(context.Context, string) ([]net.IP, error) {
	return func(ctx context.Context, host string) ([]net.IP, error) {
		// A lookup, like a real one, takes a moment and fails once its
		// context is cancelled.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		list, ok := m[host]
		if !ok {
			list = []string{"203.0.113.7"}
		}
		var out []net.IP
		for _, a := range list {
			out = append(out, net.ParseIP(a))
		}
		return out, nil
	}
}

func start(t *testing.T, o Options) *Gateway {
	t.Helper()
	o.Listen = "127.0.0.1:0"
	if o.Resolve == nil {
		o.Resolve = resolver(nil)
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	g, err := Start(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	return g
}

// connect sends CONNECT host through the proxy, then a GET through the
// tunnel, and returns the CONNECT status line and what came back.
func connect(t *testing.T, proxy, host string) (string, string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	// All of it at once, then a half-close, as nc sends it: the tunnel
	// must outlast the request.
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\nGET /tunnelled HTTP/1.0\r\nHost: %s\r\n\r\n", host, host, host)
	_ = c.(*net.TCPConn).CloseWrite()
	br := bufio.NewReader(c)
	status, _ := br.ReadString('\n')
	if !strings.Contains(status, " 200 ") {
		return strings.TrimSpace(status), ""
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	body, _ := io.ReadAll(br)
	return strings.TrimSpace(status), string(body)
}

// TestProxyAllowlist: CONNECT and absolute-form HTTP reach only allowed
// hosts, a port-pinned entry only its port, and a denied host gets 403
// with nothing dialled.
func TestProxyAllowlist(t *testing.T) {
	dial, dialed := upstream(t)
	var log bytes.Buffer
	g := start(t, Options{Allow: []string{"api.example.test", "*.allowed.test", "pinned.test:8443"}, Dial: dial, Log: &log})
	for _, c := range []struct {
		host string
		ok   bool
	}{
		{"api.example.test:443", true},
		{"deep.sub.allowed.test:443", true},
		{"pinned.test:8443", true},
		{"pinned.test:443", false},
		{"allowed.test:443", false},
		{"evil.test:443", false},
		{"api.example.test.evil.test:443", false},
		{"127.0.0.1:443", false},
	} {
		status, body := connect(t, g.ProxyAddr(), c.host)
		if c.ok && (!strings.Contains(status, "200") || !strings.Contains(body, "upstream "+c.host+" /tunnelled")) {
			t.Errorf("CONNECT %s: %q %q, want tunnelled", c.host, status, body)
		}
		if !c.ok && !strings.Contains(status, "403") {
			t.Errorf("CONNECT %s: %q, want 403", c.host, status)
		}
	}
	// Only the three allowed CONNECTs dialled, each at its checked address.
	if len(*dialed) != 3 {
		t.Errorf("dialled %v, want the three allowed hosts only", *dialed)
	}
	for _, d := range *dialed {
		if d != "203.0.113.7:443" && d != "203.0.113.7:8443" {
			t.Errorf("dialled %s, not a checked address", d)
		}
	}
	if !strings.Contains(log.String(), "refused CONNECT evil.test:443") {
		t.Errorf("no refusal logged: %q", log.String())
	}

	proxy := func(target string) (*http.Response, string) {
		t.Helper()
		u, _ := http.NewRequest("GET", "http://"+g.ProxyAddr(), nil)
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u.URL)}, Timeout: 10 * time.Second}
		resp, err := client.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	if resp, body := proxy("http://api.example.test/plain"); resp.StatusCode != 200 || body != "upstream api.example.test /plain" {
		t.Errorf("an allowed http request: %d %q", resp.StatusCode, body)
	}
	if resp, _ := proxy("http://evil.test/plain"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a denied http request: %d, want 403", resp.StatusCode)
	}
	// A request that isn't for a proxy is refused.
	resp, err := http.Get("http://" + g.ProxyAddr() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("an origin-form request: %d, want 400", resp.StatusCode)
	}
}

// closing is a connection that says when it is closed.
type closing struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closing) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestProxyClosesServerConnections: the gateway closes its connection to a
// server that would keep it alive once the response is done, and an upgraded
// connection carries both ways until the client closes it.
func TestProxyClosesServerConnections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			fmt.Fprint(w, "plain")
			return
		}
		c, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_, _ = io.Copy(c, buf) // echo
	}))
	defer srv.Close()
	conns := make(chan *closing, 10)
	g := start(t, Options{Allow: []string{"api.example.test"}, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, network, srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		cc := &closing{Conn: c, closed: make(chan struct{})}
		conns <- cc
		return cc, nil
	}})
	wantClosed := func(what string) {
		t.Helper()
		select {
		case <-(<-conns).closed:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the connection to the server was left open", what)
		}
	}

	proxy := &url.URL{Scheme: "http", Host: g.ProxyAddr()}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	const n = 5
	for range n {
		resp, err := client.Get("http://api.example.test/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "plain" {
			t.Fatalf("a plain request: %d %q", resp.StatusCode, body)
		}
	}
	for i := range n {
		wantClosed(fmt.Sprintf("request %d", i+1))
	}

	c, err := net.DialTimeout("tcp", g.ProxyAddr(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprint(c, "GET http://api.example.test/ws HTTP/1.1\r\nHost: api.example.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Upgrade") != "websocket" {
		t.Fatalf("an upgrade: %d %v, want 101", resp.StatusCode, resp.Header)
	}
	for _, msg := range []string{"one\n", "two\n"} {
		_, _ = io.WriteString(c, msg)
		if got, err := br.ReadString('\n'); got != msg {
			t.Fatalf("over the upgraded connection: %q %v, want %q back", got, err, msg)
		}
	}
	c.Close()
	wantClosed("an upgrade")
}

// toolbelt is a stand-in for the execution's toolbelt socket.
func toolbelt(t *testing.T, ln net.Listener) {
	t.Helper()
	t.Cleanup(func() { ln.Close() })
	go func() {
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "toolbelt %s %s", r.Method, r.URL.Path)
		}))
	}()
}

func call(t *testing.T, socket string) string {
	t.Helper()
	got, err := tryCall(socket)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func tryCall(socket string) (string, error) { return tryCallWith(socket, "{}") }

func tryCallWith(socket, body string) (string, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
	resp, err := client.Post("http://localhost/v1/toolbelt/call", "application/json", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// shortDir is a directory whose socket paths fit the platform limit.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ocgw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// TestForward: the forward socket reaches the toolbelt's socket, and in
// tcp mode the port its file names over mutual TLS, with the files beside
// it read again for each connection; a forward served in cleartext is
// never called.
func TestForward(t *testing.T) {
	t.Run("unix", func(t *testing.T) {
		dir := shortDir(t)
		ln, err := net.Listen("unix", filepath.Join(dir, "toolbelt.sock"))
		if err != nil {
			t.Fatal(err)
		}
		g := start(t, Options{Socket: filepath.Join(dir, "fwd.sock"), Forward: "unix:" + filepath.Join(dir, "toolbelt.sock")})
		// With no daemon behind it, it says so, however big the request, and
		// the run's client waits for the next one.
		ln.Close()
		for _, size := range []int{2, 8 << 20} {
			got, err := tryCallWith(g.o.Socket, strings.Repeat("a", size))
			if err != nil || !strings.Contains(got, `"code":"`+extension.CodeToolbeltUnreachable+`"`) {
				t.Errorf("%d bytes with no daemon: %q %v", size, got, err)
			}
		}
		if ln, err = net.Listen("unix", filepath.Join(dir, "toolbelt.sock")); err != nil {
			t.Fatal(err)
		}
		toolbelt(t, ln)
		if got := call(t, g.o.Socket); got != "toolbelt POST /v1/toolbelt/call" {
			t.Errorf("through the forward: %q", got)
		}
		if fi, err := os.Stat(g.o.Socket); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("forward socket %v %v, want 0600", fi, err)
		}
	})
	t.Run("tcp", func(t *testing.T) {
		dir := shortDir(t)
		port := filepath.Join(dir, extension.ForwardPortFile)
		g := start(t, Options{Socket: filepath.Join(dir, "fwd.sock"), Forward: "tcp:" + port, ForwardHost: "127.0.0.1"})
		serve := func(tls bool) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			if tls {
				// A restarted daemon has a new CA, port and files.
				ca, err := extension.NewForwardAuthority()
				if err != nil {
					t.Fatal(err)
				}
				creds, err := ca.Credentials("execution/gw", net.ParseIP("127.0.0.1"))
				if err != nil {
					t.Fatal(err)
				}
				for name, content := range creds.Files() {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				ln = creds.Listen(ln)
			}
			toolbelt(t, ln)
			_, p, _ := net.SplitHostPort(ln.Addr().String())
			if err := os.WriteFile(port, []byte(p+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 2 {
			serve(true)
			if got := call(t, g.o.Socket); got != "toolbelt POST /v1/toolbelt/call" {
				t.Errorf("pass %d through the forward: %q", i, got)
			}
		}
		serve(false)
		if got, err := tryCall(g.o.Socket); err == nil && got == "toolbelt POST /v1/toolbelt/call" {
			t.Error("the gateway called a forward served in cleartext")
		}
	})
	// Given a host file, the gateway dials the host it names for each
	// connection, so a run follows the forward to a daemon on another
	// address (a successor after a takeover) without restarting; one told
	// a host at its start keeps dialling it, though the host file beside the
	// port names another (the control, and the default without the flag).
	t.Run("tcp follows the host", func(t *testing.T) {
		if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
			t.Skip("no IPv6 loopback to stand in for a second address")
		} else {
			l.Close()
		}
		for _, pinned := range []bool{false, true} {
			dir := shortDir(t)
			port := filepath.Join(dir, extension.ForwardPortFile)
			o := Options{Socket: filepath.Join(dir, "fwd.sock"), Forward: "tcp:" + port, ForwardHostFile: filepath.Join(dir, extension.ForwardHostFile)}
			if pinned {
				o.ForwardHost, o.ForwardHostFile = "::1", ""
			}
			g := start(t, o)
			serve := func(host, answer string) {
				ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
				if err != nil {
					t.Fatal(err)
				}
				ca, err := extension.NewForwardAuthority()
				if err != nil {
					t.Fatal(err)
				}
				creds, err := ca.Credentials("execution/gw", net.ParseIP(host))
				if err != nil {
					t.Fatal(err)
				}
				files := creds.Files()
				_, p, _ := net.SplitHostPort(ln.Addr().String())
				files[extension.ForwardHostFile] = host + "\n"
				files[extension.ForwardPortFile] = p + "\n"
				for name, content := range files {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })}
				go func() { _ = srv.Serve(creds.Listen(ln)) }()
				t.Cleanup(func() { _ = srv.Close() })
			}
			serve("::1", "holder")
			if got, err := tryCall(g.o.Socket); err != nil || got != "holder" {
				t.Fatalf("pinned %v: the holder's forward answered %q %v", pinned, got, err)
			}
			serve("127.0.0.1", "successor")
			got, err := tryCall(g.o.Socket)
			if !pinned && (err != nil || got != "successor") {
				t.Errorf("the gateway didn't follow the forward to its new host: %q %v", got, err)
			}
			if pinned && err == nil && got == "successor" {
				t.Error("a gateway told its host reached another")
			}
		}
	})
	if _, err := Start(Options{Listen: "127.0.0.1:0", Socket: "/tmp/x.sock", Forward: "http://x"}); err == nil {
		t.Error("a forward that is neither unix nor tcp was accepted")
	}
}

func TestParse(t *testing.T) {
	o, err := Parse([]string{"--listen", ":3128", "--allow", "a.test, b.test", "--allow", "c.test:443", "--socket", "/s", "--forward", "unix:/t"})
	if err != nil || o.Listen != ":3128" || strings.Join(o.Allow, " ") != "a.test b.test c.test:443" || o.Socket != "/s" || o.Forward != "unix:/t" {
		t.Fatalf("%+v %v", o, err)
	}
	if o, err := Parse([]string{"--forward", "tcp:/t/toolbelt.port", "--forward-host-file", "/t/toolbelt.host"}); err != nil || o.ForwardHostFile != "/t/toolbelt.host" || o.ForwardHost != "" {
		t.Fatalf("%+v %v", o, err)
	}
	// The host is fixed or read from a file, never both.
	if _, err := Start(Options{Listen: "127.0.0.1:0", Socket: "/tmp/x.sock", Forward: "tcp:/t", ForwardHost: "a", ForwardHostFile: "/t"}); err == nil {
		t.Error("a forward host and a host file were both accepted")
	}
	if _, err := Parse([]string{"--bogus", "x"}); err == nil {
		t.Error("an unknown flag was accepted")
	}
	if _, err := Parse([]string{"--allow"}); err == nil {
		t.Error("a flag without a value was accepted")
	}
	p, err := ParseProbe([]string{"--alias", "gateway", "--outside", "example.com", "--unreachable", "a:1,b:2"})
	if err != nil || p.Alias != "gateway" || p.Outside != "example.com" || len(p.Unreachable) != 2 {
		t.Fatalf("%+v %v", p, err)
	}
}

// TestProbe: each check passes and fails as it should, against local
// names and listeners only.
func TestProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := closed.Addr().String()
	closed.Close()
	var out bytes.Buffer
	if !Probe(context.Background(), ProbeOptions{Alias: "localhost", Outside: "open-conduit-probe.invalid", Unreachable: []string{dead}, Timeout: time.Second}, &out) {
		t.Errorf("a clean probe failed:\n%s", out.String())
	}
	out.Reset()
	if Probe(context.Background(), ProbeOptions{Outside: "localhost", Unreachable: []string{ln.Addr().String()}, Timeout: time.Second}, &out) {
		t.Errorf("a probe that reached a listener and resolved a name passed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "fail no outside DNS") || !strings.Contains(out.String(), "fail can't reach "+ln.Addr().String()) {
		t.Errorf("probe output:\n%s", out.String())
	}
}

// TestProxyRefusesInwardNames: an allowed name that resolves to loopback,
// link-local (a metadata service), private, CGNAT, "this network" or a
// denied address gets 403 with nothing dialled, by CONNECT and by HTTP,
// as does one with any such address among public ones. A listed literal
// address is reached as it is.
func TestProxyRefusesInwardNames(t *testing.T) {
	dial, dialed := upstream(t)
	var log bytes.Buffer
	g := start(t, Options{Allow: []string{"*.allowed.test", "10.1.2.3"}, Dial: dial, Log: &log, Deny: []net.IP{net.ParseIP("198.51.100.1")},
		Resolve: resolver(map[string][]string{
			"loop.allowed.test":   {"127.0.0.1"},
			"meta.allowed.test":   {"169.254.169.254"},
			"lan.allowed.test":    {"192.168.1.20"},
			"ula.allowed.test":    {"fd00::1"},
			"v6loop.allowed.test": {"::1"},
			"cgnat.allowed.test":  {"100.100.1.1"},
			"orb.allowed.test":    {"0.250.250.254"},
			"denied.allowed.test": {"198.51.100.1"},
			"mixed.allowed.test":  {"203.0.113.9", "10.0.0.5"},
			"public.allowed.test": {"203.0.113.9"},
		})})
	for _, name := range []string{"loop", "meta", "lan", "ula", "v6loop", "cgnat", "orb", "denied", "mixed"} {
		host := name + ".allowed.test"
		if status, _ := connect(t, g.ProxyAddr(), host+":443"); !strings.Contains(status, "403") {
			t.Errorf("CONNECT %s: %q, want 403", host, status)
		}
	}
	u, _ := http.NewRequest("GET", "http://"+g.ProxyAddr(), nil)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u.URL)}, Timeout: 10 * time.Second}
	resp, err := client.Get("http://meta.allowed.test/latest/meta-data/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("an http request to a name resolving to the metadata address: %d, want 403", resp.StatusCode)
	}
	if len(*dialed) != 0 {
		t.Errorf("dialled %v for names that resolve inward", *dialed)
	}
	if !strings.Contains(log.String(), "refused CONNECT meta.allowed.test:443") {
		t.Errorf("no refusal logged: %q", log.String())
	}
	if status, body := connect(t, g.ProxyAddr(), "public.allowed.test:443"); !strings.Contains(status, "200") || !strings.Contains(body, "upstream") {
		t.Errorf("a public allowed name: %q %q", status, body)
	}
	if status, _ := connect(t, g.ProxyAddr(), "10.1.2.3:443"); !strings.Contains(status, "200") {
		t.Errorf("a listed literal private address: %q, want reached", status)
	}
	if got := (*dialed)[len(*dialed)-2:]; got[0] != "203.0.113.9:443" || got[1] != "10.1.2.3:443" {
		t.Errorf("dialled %v, want the checked addresses", got)
	}
}

func TestDefaultRoutes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "route")
	table := "Iface\tDestination\tGateway \tFlags\n" +
		"eth1\t00000000\t010012AC\t0003\n" +
		"eth0\t000012AC\t00000000\t0001\n"
	if err := os.WriteFile(file, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultRoutes(file); len(got) != 1 || !got[0].Equal(net.ParseIP("172.18.0.1")) {
		t.Errorf("default routes %v, want 172.18.0.1", got)
	}
	if defaultRoutes(file+".missing") != nil {
		t.Error("a missing table gave routes")
	}
}

// TestProxyEarlyAnswer: a server that answers as soon as it is connected
// to, before it has read the request (one shedding load with a 503, say),
// has its answer passed on, never replaced by the gateway's own 502.
func TestProxyEarlyAnswer(t *testing.T) {
	// In memory, so that many requests don't use up the local ports.
	dial := func(context.Context, string, string) (net.Conn, error) {
		c, server := net.Pipe()
		go func() {
			defer server.Close()
			_, _ = io.WriteString(server, "HTTP/1.0 503 Service Unavailable\r\nContent-Length: 4\r\n\r\nbusy")
			_, _ = http.ReadRequest(bufio.NewReader(server))
		}()
		// Hand the connection over with the answer already on it, which is
		// when the transport is most likely to read it too soon.
		b := bufio.NewReader(c)
		_, err := b.Peek(1)
		return peeked{c, b}, err
	}
	resolve := func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("203.0.113.7")}, nil }
	g := start(t, Options{Allow: []string{"busy.test"}, Dial: dial, Resolve: resolve})
	u, err := url.Parse("http://" + g.ProxyAddr())
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 10 * time.Second}
	wrong := map[string]int{}
	const n = 3000 // each loses the race only now and then
	for range n {
		res, err := client.Get("http://busy.test/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusServiceUnavailable || string(body) != "busy" {
			wrong[fmt.Sprintf("%d %s", res.StatusCode, body)]++
		}
	}
	if len(wrong) > 0 {
		t.Errorf("of %d requests, want the server's 503 for all, got %v", n, wrong)
	}
}

// peeked is a connection some of whose bytes are already buffered.
type peeked struct {
	net.Conn
	b *bufio.Reader
}

func (p peeked) Read(b []byte) (int, error) { return p.b.Read(b) }
