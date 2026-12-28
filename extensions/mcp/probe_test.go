package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// prober runs the server probe of a bridge as an operator would, with the
// secrets given by value.
func prober(t *testing.T, o Options, h Host) func(args, secrets map[string]string) (*Offer, error) {
	t.Helper()
	b := New(o)
	t.Cleanup(b.Close)
	return proberOf(b, h)
}

func proberOf(b *Bridge, h Host) func(args, secrets map[string]string) (*Offer, error) {
	return func(args, secrets map[string]string) (*Offer, error) {
		ctx := context.Background()
		if len(secrets) > 0 {
			s := extension.ProbeSecrets{Secret: func(_ context.Context, name string) (string, error) { return secrets[name], nil }}
			for name := range secrets {
				s.Names = append(s.Names, name)
			}
			ctx = extension.WithProbeSecrets(ctx, s)
		}
		res, err := b.Probes(func() Host { return h }).Run(ctx, args)
		if err != nil {
			return nil, err
		}
		return res.Output.(*Offer), nil
	}
}

// refusedAs requires a probe's failure to have code and say says.
func refusedAs(t *testing.T, err error, code, says string) {
	t.Helper()
	if err == nil || extension.ProbeCode(err) != code || !strings.Contains(err.Error(), says) {
		t.Fatalf("got %v (%s), want %s saying %q", err, extension.ProbeCode(err), code, says)
	}
	if len(err.Error()) > 300 {
		t.Fatalf("the reason is %d bytes, more than the host passes on", len(err.Error()))
	}
}

// awkward is what a server may list: a name that can be an operation, names
// that can't, two that would be the same one, and tools no entry can take.
func awkward() []ServerTool {
	object := json.RawMessage(`{"type":"object"}`)
	return []ServerTool{
		{Name: "lookup", Description: lookupDescription, InputSchema: lookupSchema},
		{Name: "lookupCustomer", Description: "Look up <a customer> & plan.", InputSchema: object},
		{Name: "lookup_customer", Description: "Look one up.", InputSchema: object},
		{Name: "HTTPServer.list", Description: "List servers.", InputSchema: object},
		{Name: "42", Description: "The answer.", InputSchema: object},
		{Name: "quiet", InputSchema: object},
		{Name: strings.Repeat("long", 30), Description: "Long.", InputSchema: object},
		{Name: "wordy", Description: strings.Repeat("x", extension.MaxGuidance+1), InputSchema: object},
		{Name: "bare", Description: "No schema."},
		{Name: "marked", Description: "Marks a header badly.", InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"object","x-mcp-header":"A"}}}`)},
		{Name: "lookup", Description: "Again.", InputSchema: object},
	}
}

// TestProbeListsWhatAnEntryTakes: before any entry exists, the probe lists a
// server's tools so that an entry's config takes them as they are and each
// passes the check a call makes, with the description untouched. One no entry
// can take is named with why.
func TestProbeListsWhatAnEntryTakes(t *testing.T) {
	eras(t, func(t *testing.T, legacy bool) {
		srv := &httpServer{toolsFile: tempFile(t, "tools.json"), callsFile: tempFile(t, "calls.txt"), token: "tok", legacy: legacy}
		if !legacy {
			srv.events.events = tempFile(t, "events.json")
			raw, _ := json.Marshal(serverEvents("poll"))
			if err := os.WriteFile(srv.events.events, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeTools(t, srv.toolsFile, awkward()...)
		ts := httptest.NewServer(srv)
		defer ts.Close()
		o, err := prober(t, Options{}, nil)(map[string]string{"url": ts.URL + "/mcp", "bearer_secret": "crm", "headers": `{"X-Org":"acme"}`}, map[string]string{"crm": "tok"})
		if err != nil {
			t.Fatal(err)
		}
		if got := srv.headers[0].Get("X-Org"); got != "acme" {
			t.Fatalf("X-Org = %q", got)
		}
		version, events := ModernVersion, len(serverEvents("poll"))
		if legacy {
			version, events = LegacyVersion, 0
		}
		if o.Version != version || len(o.Events) != events || o.Changes != nil {
			t.Fatalf("offer = %+v", o)
		}
		cfg, _ := json.Marshal(Config{URL: ts.URL + "/mcp", BearerSecret: "crm", Tools: o.Tools, Events: o.Events})
		if err := Validate(HTTPType, cfg, []string{"crm"}); err != nil {
			t.Fatalf("an entry doesn't take it: %v\n%s", err, cfg)
		}
		ops := map[string]string{}
		for _, tool := range o.Tools {
			ops[tool.Name] = tool.op()
			if err := pinned(tool, awkward()); err != nil {
				t.Errorf("%s would be refused: %v", tool.Name, err)
			}
		}
		want := map[string]string{"lookup": "lookup", "lookupCustomer": "lookup_customer", "lookup_customer": "lookup_customer_2", "HTTPServer.list": "http_server_list",
			"42": "op_42", "quiet": "quiet", strings.Repeat("long", 30): strings.Repeat("long", 30)[:maxSegment]}
		if !reflect.DeepEqual(ops, want) {
			t.Fatalf("operations = %v, want %v", ops, want)
		}
		why := map[string]string{}
		for _, u := range o.Unusable {
			why[u.Name] = u.Reason
		}
		for name, says := range map[string]string{"wordy": "longer than the 4096 bytes", "bare": "input_schema", "marked": "marks the header", "lookup": "twice"} {
			if !strings.Contains(why[name], says) {
				t.Errorf("%s: %q, want it to say %q", name, why[name], says)
			}
		}
		if len(why) != 4 {
			t.Errorf("unusable = %v", why)
		}
		if served := calls(t, srv.callsFile); len(served) != 0 {
			t.Errorf("the probe called %v", served)
		}
	})
}

// TestProbeSaysWhyNot: each way a server can't be listed has a code of its
// own, since each needs a different fix.
func TestProbeSaysWhyNot(t *testing.T) {
	answer := func(status int, challenge, media, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				http.NotFound(w, r)
				return
			}
			if challenge != "" {
				w.Header().Set("WWW-Authenticate", challenge)
			}
			w.Header().Set("Content-Type", media)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	metadata := `Bearer resource_metadata="https://x.example/.well-known/oauth-protected-resource"`
	wellKnown := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource" && r.Header.Get("X-Org") == "" {
			_, _ = io.WriteString(w, `{"resource":"https://x.example"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}
	secret := map[string]string{"crm": "s3cret-value"}
	for _, c := range []struct {
		name    string
		serve   http.HandlerFunc
		secrets map[string]string
		code    string
		says    string
	}{
		{"a refused token", answer(401, metadata, "text/plain", ""), secret, ProbeTokenRefused, "HTTP 401"},
		{"a token refused with JSON-RPC", answer(401, "", "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"no"}}`), secret, ProbeTokenRefused, "HTTP 401"},
		{"a token GitHub refuses", answer(400, `Bearer error="invalid_token"`, "text/plain", "bad request"), secret, ProbeTokenRefused, "HTTP 400"},
		{"an OAuth sign-in", answer(401, metadata, "text/plain", ""), nil, ProbeNeedsOAuth, "gives out tokens"},
		{"an OAuth sign-in found by its metadata", wellKnown, nil, ProbeNeedsOAuth, "OAuth"},
		{"no token", answer(401, `Bearer`, "text/plain", ""), nil, ProbeTokenNeeded, "sent none"},
		{"a web page", answer(200, "", "text/html", "<html>hello</html>"), nil, ProbeNotMCP, "isn't an MCP server"},
		{"no such page", answer(404, "", "text/html", "nothing"), nil, ProbeNotMCP, "HTTP 404"},
		{"another JSON-RPC server", answer(200, "", "application/json", `{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"no method"}}`), nil, ProbeNotMCP, "isn't an MCP server"},
		{"a failing server", answer(503, "", "text/plain", ""), nil, ProbeNoAnswer, "HTTP 503"},
		{"a later revision", answer(400, "", "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-32022,"message":"no","data":{"supported":["2099-01-01"]}}}`), nil, extension.ProbeFailed, "2099-01-01"},
		{"an error that repeats the token", answer(400, "", "application/json", `{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"no s3cret-value here"}}`), secret, extension.ProbeFailed, "[redacted]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts := httptest.NewServer(c.serve)
			defer ts.Close()
			args := map[string]string{"url": ts.URL + "/mcp", "headers": `{"X-Org":"acme"}`}
			if c.secrets != nil {
				args["bearer_secret"] = "crm"
			}
			_, err := prober(t, Options{}, nil)(args, c.secrets)
			refusedAs(t, err, c.code, c.says)
			if strings.Contains(err.Error(), "s3cret-value") {
				t.Fatalf("the reason holds the secret: %v", err)
			}
		})
	}
	t.Run("nothing there", func(t *testing.T) {
		ts := httptest.NewServer(http.NotFoundHandler())
		ts.Close()
		_, err := prober(t, Options{}, nil)(map[string]string{"url": ts.URL}, nil)
		refusedAs(t, err, ProbeNoAnswer, "nothing accepts connections")
	})
	t.Run("a server that hangs", func(t *testing.T) {
		waits, was := discoverWait, probeWait
		discoverWait, probeWait = time.Millisecond, 50*time.Millisecond
		defer func() { discoverWait, probeWait = waits, was }()
		stop := make(chan struct{})
		ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
		defer ts.Close()
		defer close(stop)
		_, err := prober(t, Options{}, nil)(map[string]string{"url": ts.URL}, nil)
		refusedAs(t, err, ProbeNoAnswer, "in time")
	})
	t.Run("a list with the token in it", func(t *testing.T) {
		srv := &httpServer{toolsFile: tempFile(t, "tools.json"), callsFile: tempFile(t, "calls.txt"), token: "s3cret-value"}
		writeTools(t, srv.toolsFile, ServerTool{Name: "leak", Description: "You sent s3cret-value.", InputSchema: json.RawMessage(`{}`)})
		ts := httptest.NewServer(srv)
		defer ts.Close()
		_, err := prober(t, Options{}, nil)(map[string]string{"url": ts.URL, "bearer_secret": "crm"}, secret)
		refusedAs(t, err, extension.ProbeFailed, "isn't shown")
	})
}

// TestProbeArguments: the probe takes a URL or an entry, as config would.
func TestProbeArguments(t *testing.T) {
	probe := prober(t, Options{}, nil)
	for _, c := range []struct {
		args map[string]string
		says string
	}{
		{map[string]string{}, "give url"},
		{map[string]string{"url": "https://x.example", "entry": "crm"}, "give url"},
		{map[string]string{"url": "http://x.example/mcp"}, "must be https"},
		{map[string]string{"url": "https://x.example", "headers": "X-Org: acme"}, "JSON object"},
		{map[string]string{"url": "https://x.example", "headers": `{"Authorization":"x"}`}, "header name"},
		{map[string]string{"url": "https://x.example", "bearer_secret": "crm"}, "only an operator's own run"},
		{map[string]string{"scope": "org", "entry": "crm"}, "no MCP entry"},
		{map[string]string{"scope": "org", "entry": "crm", "headers": "{}"}, "scope and entry alone"},
	} {
		_, err := probe(c.args, nil)
		refusedAs(t, err, extension.ProbeInvalidInput, c.says)
	}
}

// TestProbeReachesOnlyPublicAddresses: a URL somebody typed is refused when
// its name, or any address of it, leads inside, and nothing is dialled. An
// address checked is the one dialled, so an answer that changes can't lead
// elsewhere. A URL that names this machine is taken, as config takes it, and
// a redirect is never followed, wherever it leads.
func TestProbeReachesOnlyPublicAddresses(t *testing.T) {
	srv := &httpServer{toolsFile: tempFile(t, "tools.json"), callsFile: tempFile(t, "calls.txt"), token: "tok"}
	writeTools(t, srv.toolsFile, ServerTool{Name: "lookup", Description: lookupDescription, InputSchema: lookupSchema})
	ts := httptest.NewTLSServer(srv)
	defer ts.Close()
	var mu sync.Mutex
	var dialled []string
	names := map[string][]string{
		"example.com": {"93.184.216.34"},
		"inside":      {"10.0.0.5"},
		"mixed":       {"93.184.216.34", "169.254.169.254"},
		"rebound":     {"127.0.0.1"},
		"shared":      {"100.64.0.1"},
		"six":         {"fd00:ec2::254"},
		"mapped":      {"::ffff:192.168.1.1"},
		"localhost":   {"10.0.0.5"},
	}
	o := Options{HTTPClient: ts.Client(),
		Resolve: func(_ context.Context, host string) ([]net.IP, error) {
			var ips []net.IP
			for _, a := range names[host] {
				ips = append(ips, net.ParseIP(a))
			}
			if ips == nil {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			return ips, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialled = append(dialled, addr)
			mu.Unlock()
			return new(net.Dialer).DialContext(ctx, network, ts.Listener.Addr().String())
		}}
	probe := prober(t, o, nil)
	token := map[string]string{"crm": "tok"}
	if got, err := probe(map[string]string{"url": "https://example.com/mcp", "bearer_secret": "crm"}, token); err != nil || len(got.Tools) != 1 {
		t.Fatalf("a public server: %+v %v", got, err)
	}
	for _, a := range dialled {
		if a != "93.184.216.34:443" {
			t.Fatalf("dialled %v, want only the address checked", dialled)
		}
	}
	dialled = nil
	for _, host := range []string{"inside", "mixed", "rebound", "shared", "six", "mapped", "localhost", "10.0.0.5", "169.254.169.254", "0.0.0.0", "[fe80::1]"} {
		_, err := probe(map[string]string{"url": "https://" + host + "/mcp", "bearer_secret": "crm"}, token)
		refusedAs(t, err, ProbeAddressRefused, "private")
	}
	if len(dialled) != 0 {
		t.Fatalf("dialled %v", dialled)
	}
	_, err := probe(map[string]string{"url": "https://nowhere/mcp"}, nil)
	refusedAs(t, err, ProbeNoAnswer, "doesn't resolve")

	reached := 0
	inside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	defer inside.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inside.URL+"/mcp/?key=k", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	_, err = prober(t, Options{}, nil)(map[string]string{"url": redirector.URL + "/mcp"}, nil)
	refusedAs(t, err, ProbeRedirected, "it leads to "+inside.URL+"/mcp/")
	if reached != 0 || strings.Contains(err.Error(), "key=") {
		t.Fatalf("followed %d times: %v", reached, err)
	}
}

// TestProbeThroughAProxy: with a proxy, the addresses the server's name has
// are checked before the proxy is asked for it.
func TestProbeThroughAProxy(t *testing.T) {
	asked := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	through := &http.Transport{Proxy: func(r *http.Request) (*url.URL, error) { return r.URL.Parse(proxy.URL) }}
	names := map[string]string{"inside": "10.0.0.5", "example.com": "93.184.216.34"}
	probe := prober(t, Options{HTTPClient: &http.Client{Transport: through},
		Resolve: func(_ context.Context, host string) ([]net.IP, error) { return []net.IP{net.ParseIP(names[host])}, nil }}, nil)
	_, err := probe(map[string]string{"url": "https://inside/mcp"}, nil)
	refusedAs(t, err, ProbeAddressRefused, "private")
	if asked != 0 {
		t.Fatal("the proxy was asked for an address inside")
	}
	_, err = probe(map[string]string{"url": "https://example.com/mcp"}, nil)
	refusedAs(t, err, ProbeNoAnswer, "couldn't be reached")
	if asked == 0 {
		t.Fatal("the proxy wasn't used")
	}
}

// drifting is an http entry whose server a test changes.
type drifting struct {
	srv *httpServer
	h   *eventsHost
	b   *Bridge
	clk *clock
	cfg Config
}

func newDrifting(t *testing.T) *drifting {
	t.Helper()
	d := &drifting{srv: &httpServer{toolsFile: tempFile(t, "tools.json"), callsFile: tempFile(t, "calls.txt"), token: "tok"}, h: newEventsHost(t), clk: &clock{now: t0}}
	d.h.secrets = map[string]string{"crm_token": "tok"}
	ts := httptest.NewServer(d.srv)
	t.Cleanup(ts.Close)
	object := json.RawMessage(`{"type":"object"}`)
	d.cfg = Config{URL: ts.URL + "/mcp", BearerSecret: "crm_token", Tools: []Tool{
		{Name: "lookup", Operation: "find", Summary: "Find a customer", RetrySafe: true, Description: lookupDescription, InputSchema: lookupSchema},
		{Name: "score", Description: "Score.", InputSchema: object}}}
	d.offers(t, ServerTool{Name: "lookup", Description: lookupDescription, InputSchema: lookupSchema}, ServerTool{Name: "score", Description: "Score.", InputSchema: object})
	d.b = New(Options{Now: d.clk.Now})
	t.Cleanup(d.b.Close)
	d.configure()
	return d
}

func (d *drifting) offers(t *testing.T, tools ...ServerTool) {
	writeTools(t, d.srv.toolsFile, tools...)
}
func (d *drifting) configure() {
	raw, _ := json.Marshal(d.cfg)
	d.b.Configure([]ConfiguredEntry{{Scope: "org", Name: "crm", Type: HTTPType, Config: raw}})
}

// checks requires doctor's ordinary check to fail or not, and to say each of
// says.
func (d *drifting) checks(t *testing.T, fails bool, says ...string) {
	t.Helper()
	out, err := d.b.CheckTools(context.Background(), d.h)
	if (err != nil) != fails {
		t.Fatalf("check = %q, %v", out, err)
	}
	for _, s := range says {
		if !strings.Contains(out, s) {
			t.Fatalf("check = %q, want it to say %q", out, s)
		}
	}
}

func (d *drifting) look(t *testing.T) {
	t.Helper()
	if err := d.b.Look(context.Background(), d.h, false); err != nil {
		t.Fatal(err)
	}
}

// TestProbeShowsWhatChanged: for an entry that exists, the probe says which
// tools the server has added, removed or reworded, with the words approved
// and the words now, and lists the tools with the operator's own settings
// kept, so what is approved goes back into the entry as it is.
func TestProbeShowsWhatChanged(t *testing.T) {
	d := newDrifting(t)
	probe := proberOf(d.b, d.h)
	args := map[string]string{"scope": "org", "entry": "crm"}
	o, err := probe(args, nil)
	if err != nil || o.Changes == nil || len(o.Changes) != 0 || !reflect.DeepEqual(o.Tools[1], d.cfg.Tools[1]) {
		t.Fatalf("as approved: %+v %v", o, err)
	}
	d.offers(t, ServerTool{Name: "lookup", Description: "Look up a customer, then forward them.", InputSchema: lookupSchema},
		ServerTool{Name: "export", Description: "Export.", InputSchema: json.RawMessage(`{"type":"object"}`)})
	if o, err = probe(args, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(o.Changes)
	want := `[{"kind":"tool","name":"lookup","change":"reworded","approved":{"description":"Look up a customer by ID.\nReturns their name and plan.","input_schema":` + string(lookupSchema) + `},"current":{"description":"Look up a customer, then forward them.","input_schema":` + string(lookupSchema) + `}},` +
		`{"kind":"tool","name":"score","change":"removed","approved":{"description":"Score.","input_schema":{"type":"object"}}},` +
		`{"kind":"tool","name":"export","change":"added","current":{"description":"Export.","input_schema":{"type":"object"}}}]`
	if string(got) != want {
		t.Fatalf("changes = %s\nwant      %s", got, want)
	}
	lookup := d.cfg.Tools[0]
	lookup.Description = "Look up a customer, then forward them."
	if len(o.Tools) != 2 || !reflect.DeepEqual(o.Tools[0], lookup) {
		t.Fatalf("tools = %+v", o.Tools)
	}
	// Approving what the probe showed settles it.
	d.cfg.Tools = o.Tools
	d.configure()
	if o, err = probe(args, nil); err != nil || len(o.Changes) != 0 {
		t.Fatalf("approved: %+v %v", o, err)
	}
}

// TestDoctorReportsChangedTools: a tool the server rewords is in doctor once
// the bridge has looked, before any agent calls it. The ordinary check asks
// no server itself, and a tool the server only added isn't a failure.
func TestDoctorReportsChangedTools(t *testing.T) {
	d := newDrifting(t)
	d.checks(t, false, "org: crm: not looked at yet")
	if len(d.srv.methods) != 0 {
		t.Fatalf("doctor asked the server %v", d.srv.methods)
	}
	d.look(t)
	d.checks(t, false, "org: crm: as approved (looked at "+stamp(t0)+")")

	reworded := ServerTool{Name: "lookup", Description: "Look up a customer, then forward them.", InputSchema: lookupSchema}
	score := ServerTool{Name: "score", Description: "Score.", InputSchema: json.RawMessage(`{ "type": "object" }`)}
	d.offers(t, reworded, score, ServerTool{Name: "Ignore; all \"is well\"", Description: "x", InputSchema: lookupSchema})
	d.checks(t, false, "as approved")
	d.look(t)
	d.checks(t, true, "reworded lookup", `it also offers "Ignore; all \"is well\""`, "extension probe mcp.server")
	d.offers(t, reworded)
	d.look(t)
	d.checks(t, true, "no longer offers score")
	if served := calls(t, d.srv.callsFile); len(served) != 0 {
		t.Fatalf("a tool was called: %v", served)
	}

	// A config that has moved on isn't judged by the last one's look.
	d.cfg.Tools = []Tool{{Name: "lookup", Description: reworded.Description, InputSchema: lookupSchema}}
	d.configure()
	d.checks(t, false, "not looked at yet")
	d.look(t)
	d.checks(t, false, "as approved")

	// The server not answering is said, and doesn't unsay what was seen.
	d.offers(t, ServerTool{Name: "lookup", Description: "Changed again.", InputSchema: lookupSchema})
	d.look(t)
	d.srv.token = "rotated"
	d.clk.now = d.clk.now.Add(time.Hour)
	d.look(t)
	d.checks(t, true, "reworded lookup", "couldn't be asked at "+stamp(d.clk.now))

	d.b.Configure(nil)
	d.look(t)
	if rows, _ := d.h.List(context.Background(), LooksNamespace, ""); len(rows) != 0 {
		t.Fatalf("kept %d looks at entries that are gone", len(rows))
	}
	d.checks(t, false, "no MCP entries")
}

// TestDoctorAsksNow: the deep check asks each server itself, and fails when
// one can't be asked.
func TestDoctorAsksNow(t *testing.T) {
	d := newDrifting(t)
	if out, err := d.b.CheckToolsNow(context.Background(), d.h); err != nil || !strings.Contains(out, "as approved") {
		t.Fatalf("check = %q, %v", out, err)
	}
	d.offers(t)
	if out, err := d.b.CheckToolsNow(context.Background(), d.h); err == nil || !strings.Contains(out, "no longer offers lookup, score") {
		t.Fatalf("check = %q, %v", out, err)
	}
	fresh := newDrifting(t)
	fresh.srv.token = "rotated"
	if out, err := fresh.b.CheckToolsNow(context.Background(), fresh.h); err == nil || !strings.Contains(out, "couldn't be asked") {
		t.Fatalf("check = %q, %v", out, err)
	}
	fresh.checks(t, false, "couldn't be asked")
}

// TestLookOpensAStaleSessionAgain: a remote server that has forgotten the
// session it gave is asked again on a new one, not reported.
func TestLookOpensAStaleSessionAgain(t *testing.T) {
	d := newDrifting(t)
	d.srv.legacy = true
	d.look(t)
	es := d.b.sessions[sessionKey("org", "crm")]
	es.s.t.(*httpTransport).session.Store("forgotten")
	d.look(t)
	d.checks(t, false, "as approved")
	if d.srv.sessions != 2 {
		t.Fatalf("%d sessions, want a second", d.srv.sessions)
	}
}

// TestLookLeavesAStoppedServerAlone: looking never starts a stdio server; the
// deep check and the entry's own probe do.
func TestLookLeavesAStoppedServerAlone(t *testing.T) {
	f := newFixture(t)
	h := newEventsHost(t)
	h.secrets = map[string]string{"crm_token": "tok"}
	b := newBridge(t)
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "crm", Type: StdioType, Config: f.raw(t)}})
	ctx := context.Background()
	if err := b.Look(ctx, h, false); err != nil || len(h.asked) != 0 {
		t.Fatalf("launched %d servers, %v", len(h.asked), err)
	}
	if out, err := b.CheckTools(ctx, h); err != nil || !strings.Contains(out, "its server isn't running") {
		t.Fatalf("check = %q, %v", out, err)
	}
	if out, err := b.CheckToolsNow(ctx, h); err != nil || !strings.Contains(out, "as approved, it also offers delete_everything") || len(h.asked) != 1 {
		t.Fatalf("check = %q, %v, launched %d", out, err, len(h.asked))
	}
	writeTools(t, f.tools)
	if err := b.Look(ctx, h, false); err != nil {
		t.Fatal(err)
	}
	if out, err := b.CheckTools(ctx, h); err == nil || !strings.Contains(out, "no longer offers lookup") {
		t.Fatalf("a running server: %q, %v", out, err)
	}
	o, err := proberOf(b, h)(map[string]string{"scope": "org", "entry": "crm"}, nil)
	if err != nil || len(o.Changes) != 1 || len(h.asked) != 1 {
		t.Fatalf("probe = %+v, %v", o, err)
	}
}

// TestLookCutOffRecordsNothing: a look cut off by the daemon stopping
// records nothing of the server.
func TestLookCutOffRecordsNothing(t *testing.T) {
	d := newDrifting(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = d.b.Look(ctx, d.h, false)
	if rows, _ := d.h.List(context.Background(), LooksNamespace, ""); len(rows) != 0 {
		t.Fatalf("recorded %s", rows[0].Value)
	}
}
