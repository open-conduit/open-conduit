package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// signInOnly is an MCP server that takes only an OAuth sign-in, and the
// service people sign in at. Every token it gives out starts with
// "fixture-token".
type signInOnly struct {
	*httptest.Server
	mu       sync.Mutex
	n        int
	codes    map[string]url.Values
	access   map[string]bool
	refresh  map[string]bool
	renewals int
	revoked  int
}

func newSignInOnly(t *testing.T) *signInOnly {
	s := &signInOnly{codes: map[string]url.Values{}, access: map[string]bool{}, refresh: map[string]bool{}}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *signInOnly) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource/mcp":
		answer(200, map[string]any{"resource": s.URL + "/mcp", "authorization_servers": []string{s.URL}})
	case "/.well-known/oauth-authorization-server":
		answer(200, map[string]any{"issuer": s.URL, "authorization_endpoint": s.URL + "/authorize", "token_endpoint": s.URL + "/token",
			"registration_endpoint": s.URL + "/register", "revocation_endpoint": s.URL + "/revoke", "code_challenge_methods_supported": []string{"S256"}})
	case "/register":
		answer(201, map[string]any{"client_id": "client-1"})
	case "/authorize":
		// Whoever opens the page agrees.
		q := r.URL.Query()
		s.n++
		code := fmt.Sprintf("code-%d", s.n)
		s.codes[code] = q
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
	case "/token":
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			asked, sum := s.codes[r.Form.Get("code")], sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			delete(s.codes, r.Form.Get("code"))
			if asked == nil || asked.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
				answer(400, map[string]string{"error": "invalid_grant"})
				return
			}
		case "refresh_token":
			s.renewals++
			if !s.refresh[r.Form.Get("refresh_token")] {
				answer(400, map[string]string{"error": "invalid_grant"})
				return
			}
			delete(s.refresh, r.Form.Get("refresh_token"))
		}
		s.n++
		access, refresh := fmt.Sprintf("fixture-token-access-%d", s.n), fmt.Sprintf("fixture-token-refresh-%d", s.n)
		s.access[access], s.refresh[refresh] = true, true
		answer(200, map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": 3600})
	case "/revoke":
		s.revoked++
		clear(s.access)
		clear(s.refresh)
	case "/mcp":
		if !s.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.URL+`/.well-known/oauth-protected-resource/mcp"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		var result any
		switch m.Method {
		case "server/discover":
			result = map[string]any{"supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "lookup", "description": "Look up a customer.", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			result = map[string]any{"resultType": "complete", "content": []any{map[string]string{"type": "text", "text": "Ada, on the team plan"}}}
		}
		answer(200, map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	default:
		http.NotFound(w, r)
	}
}

// expire has the server forget its access tokens, and revoke the whole
// sign-in, as somebody does in the service's settings.
func (s *signInOnly) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
}

func (s *signInOnly) revoke() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
	clear(s.refresh)
}

func (s *signInOnly) counts() (renewals, revoked int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewals, s.revoked
}

// TestMCPSignInThroughTheDaemon uses an MCP server that takes only an OAuth
// sign-in, as an operator does: they sign in with the CLI in a browser, list
// the server's tools and apply an entry. An agent's calls go on working once
// the access token has expired, and after a restart. Once the sign-in is
// revoked at the service, a call says to sign in again, doctor names the entry
// and the command, and signing in again puts it right with no config change.
// Taking the entry out leaves the sign-in for the next entry, and signing out
// revokes and forgets it. No token is in an answer, an output or a log.
func TestMCPSignInThroughTheDaemon(t *testing.T) {
	// The name is one no developer's own keychain would hold.
	const name = "oc-test-mcp-sign-in"
	ctx := context.Background()
	server := newSignInOnly(t)
	d := newDrill(t)
	configured := func(entry bool) []byte {
		ops := []string{"read_context"}
		scope := map[string]any{"id": "drill", "name": "Drill", "routes": []any{}, "secret_refs": map[string]any{}, "extensions": []any{}}
		if entry {
			ops = append(ops, "mcp.crm.lookup")
			scope["secret_refs"] = map[string]any{"crm": "stored:" + name}
			scope["extensions"] = []any{map[string]any{"name": "crm", "type": "mcp-http", "secret_names": []string{"crm"},
				"config": map[string]any{"url": server.URL + "/mcp", "oauth_secret": "crm", "tools": []any{map[string]any{"name": "lookup", "description": "Look up a customer.", "input_schema": map[string]any{"type": "object"}}}}}}
		}
		scope["authorization"] = map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}}
		scope["bindings"] = []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"command": `os call mcp.crm.lookup --request-id lookup --data '{}' > "$DRILL_DIR/answer" 2>&1; true`, "env": map[string]string{"DRILL_DIR": d.root}}}}
		// The file store keeps the test out of the platform's keyring.
		b, err := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"secret_store": map[string]any{"scheme": "file"}}, "connections": []any{}, "scopes": []any{scope}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if err := os.WriteFile(d.config, configured(false), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")

	var shown bytes.Buffer
	signIn := func(args ...string) {
		t.Helper()
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, daemonBinary(t), append([]string{"--data-dir", d.state, "extension", "sign-in", name}, args...)...)
		// With no PATH, it finds no browser to open.
		cmd.Env = append(os.Environ(), "PATH=/nonexistent")
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		opened := false
		for sc := bufio.NewScanner(stderr); sc.Scan(); {
			shown.WriteString(sc.Text() + "\n")
			if page := strings.TrimSpace(sc.Text()); !opened && strings.HasPrefix(page, server.URL+"/authorize?") {
				opened = true
				// The browser follows the service back to the CLI.
				go func() {
					if res, err := http.Get(page); err == nil {
						res.Body.Close()
					}
				}()
			}
		}
		err = cmd.Wait()
		shown.Write(stdout.Bytes())
		if err != nil {
			t.Fatalf("sign-in: %v\n%s", err, shown.String())
		}
	}
	calls := 0
	call := func() string {
		t.Helper()
		calls++
		_ = os.Remove(filepath.Join(d.root, "answer"))
		w, err := d.c.CreateWork(ctx, client.WorkRequest{ScopeID: "drill", Kind: "drill.lookup", Binding: "run"}, fmt.Sprint("lookup-", calls))
		if err != nil {
			t.Fatal(err)
		}
		d.ends(w.Work.ID)
		out, err := os.ReadFile(filepath.Join(d.root, "answer"))
		if err != nil {
			t.Fatal(err)
		}
		shown.Write(out)
		return string(out)
	}
	works := func(when string) {
		t.Helper()
		if out := call(); !strings.Contains(out, "Ada, on the team plan") {
			t.Fatalf("%s, the call answered %s", when, out)
		}
	}
	check := func() client.Check {
		t.Helper()
		got, err := d.c.Doctor(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(got.Checks, func(c client.Check) bool { return c.Name == "mcp-sign-ins" })
		if i < 0 {
			t.Fatal("no mcp-sign-ins check")
		}
		return got.Checks[i]
	}

	signIn("mcp.server", "url="+server.URL+"/mcp")
	offer, err := d.c.RunProbe(ctx, "mcp.server", client.ProbeRequest{Args: map[string]string{"url": server.URL + "/mcp", "oauth_secret": "crm"}, Secrets: map[string]string{"crm": "stored:" + name}})
	if b, _ := json.Marshal(offer); err != nil || !bytes.Contains(b, []byte("Look up a customer.")) {
		t.Fatalf("listing the server with the sign-in: %s %v", b, err)
	}

	apply := func(entry bool) {
		t.Helper()
		if err := os.WriteFile(d.config, configured(entry), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "config", "apply", d.config).CombinedOutput(); err != nil {
			t.Fatalf("apply: %v\n%s", err, out)
		}
	}
	apply(true)
	works("signed in")
	server.expire()
	works("with the access token expired")
	if n, _ := server.counts(); n != 1 {
		t.Fatalf("%d renewals, want 1", n)
	}
	d.kill()
	d.start("")
	works("after a restart")

	server.revoke()
	if out := call(); !strings.Contains(out, "sign_in_needed") || !strings.Contains(out, "sign in to the MCP server again") {
		t.Fatalf("with the sign-in revoked, the call answered %s", out)
	}
	d.until("doctor to name the entry", 30*time.Second, func() bool {
		c := check()
		return c.Status != "ok" && strings.Contains(c.Detail, "crm: ") && strings.Contains(c.Detail, "open-conduit extension sign-in "+name)
	})
	if list, err := d.c.SignIns(ctx); err != nil || len(list.SignIns) != 1 || list.SignIns[0].State != "ended" || len(list.SignIns[0].UsedBy) != 1 {
		t.Fatalf("sign-ins: %+v %v", list, err)
	}

	signIn()
	works("signed in again")
	if c := check(); c.Status != "ok" {
		t.Fatalf("doctor once signed in again: %+v", c)
	}

	signOut := func() (string, error) {
		out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "extension", "sign-out", name).CombinedOutput()
		shown.Write(out)
		return string(out), err
	}
	if out, err := signOut(); err == nil || !strings.Contains(out, "secret_in_use") {
		t.Fatalf("signing out of one in use: %v %s", err, out)
	}
	apply(false)
	d.settle()
	apply(true)
	works("the entry taken out and put back")
	apply(false)
	if _, revoked := server.counts(); revoked != 0 {
		t.Fatal("taking the entry out revoked the sign-in")
	}
	if out, err := signOut(); err != nil {
		t.Fatalf("sign-out: %v %s", err, out)
	}
	if _, revoked := server.counts(); revoked == 0 {
		t.Fatal("the sign-in wasn't revoked at the service")
	}
	if list, err := d.c.SignIns(ctx); err != nil || len(list.SignIns) != 0 {
		t.Fatalf("sign-ins left: %+v %v", list, err)
	}
	if secrets, err := d.c.Secrets(ctx); err != nil || len(secrets) != 0 {
		t.Fatalf("secrets left: %+v %v", secrets, err)
	}

	logs, _ := filepath.Glob(filepath.Join(d.state, "logs", "extensions", "*.log"))
	for _, path := range append(logs, filepath.Join(d.root, "daemon.log"), filepath.Join(d.root, "secrets.json")) {
		b, _ := os.ReadFile(path)
		if bytes.Contains(b, []byte("fixture-token")) {
			t.Errorf("%s holds a token", path)
		}
	}
	if strings.Contains(shown.String(), "fixture-token") {
		t.Errorf("an answer holds a token: %s", shown.String())
	}
}
