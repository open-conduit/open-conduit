package management

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// One execution holds at most maxExecutionGitSessions sessions, its oldest
// evicted for a new one, so it can't fill the host's table; another
// execution's are untouched. Reconcile drops an ended execution's sessions.
func TestGitSessionsPerExecution(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	g := NewGitTransport(nil, func() time.Time { return now })
	other, _, err := g.open(gitSession{execution: "exec/b"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := 0; i < maxExecutionGitSessions+3; i++ {
		now = now.Add(time.Second)
		id, _, err := g.open(gitSession{execution: "exec/a"}, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	held := 0
	for _, id := range ids {
		if _, ok := g.session(id, "exec/a"); ok {
			held++
		}
	}
	if held != maxExecutionGitSessions {
		t.Fatalf("exec/a holds %d sessions, want %d", held, maxExecutionGitSessions)
	}
	if _, ok := g.session(ids[0], "exec/a"); ok {
		t.Fatal("the oldest session wasn't the one evicted")
	}
	if _, ok := g.session(ids[len(ids)-1], "exec/a"); !ok {
		t.Fatal("the newest session was evicted")
	}
	if _, ok := g.session(other, "exec/b"); !ok {
		t.Fatal("another execution's session was evicted")
	}
	// A session opened while the sweep asks who is running belongs to an
	// execution it didn't ask about, and stays.
	var late string
	if err := g.Reconcile(func([]domain.ID) (map[domain.ID]bool, error) {
		late, _, _ = g.open(gitSession{execution: "exec/c"}, "")
		return map[domain.ID]bool{"exec/b": true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.session(ids[len(ids)-1], "exec/a"); ok {
		t.Fatal("an ended execution's session outlived reconcile")
	}
	if _, ok := g.session(other, "exec/b"); !ok {
		t.Fatal("reconcile dropped a running execution's session")
	}
	if _, ok := g.session(late, "exec/c"); !ok {
		t.Fatal("reconcile dropped a session opened while it asked")
	}
}

// credentialBelt serves git.credential with one answer.
type credentialBelt string

func (credentialBelt) Serving(context.Context, string, domain.ID, string) ([]string, error) {
	return []string{"codehost.git.credential"}, nil
}

func (b credentialBelt) CallRequest(context.Context, string, string, extension.ToolCall) (extension.ToolResult, error) {
	return extension.ToolResult{Output: domain.Payload{Data: json.RawMessage(b)}}, nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestGitPushRefused: a credential that comes with push_refused signs
// fetches in and no push: neither of a push's requests reaches the
// repository, and each is refused with the extension's reason. Without it,
// the same requests are forwarded.
func TestGitPushRefused(t *testing.T) {
	for _, c := range []struct {
		name, credential string
		refused          bool
	}{
		{"refused", `{"username":"u","password":"p","push_refused":"this is a dry run"}`, true},
		{"allowed", `{"username":"u","password":"p"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var upstream []string
			g := NewGitTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
				upstream = append(upstream, r.Method+" "+r.URL.RequestURI())
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			}), nil)
			h := g.Handler("exec/a", credentialBelt(c.credential))
			do := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "/v1/toolbelt/git"+path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer token")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}
			var opened struct{ Data struct{ Session string } }
			if w := do("POST", "", `{"url":"https://code.example/octo/widgets.git"}`); json.Unmarshal(w.Body.Bytes(), &opened) != nil || opened.Data.Session == "" {
				t.Fatalf("no session: %d %s", w.Code, w.Body)
			}
			for _, method := range []string{"GET", "POST"} {
				if w := do(method, "/"+opened.Data.Session+"/git-upload-pack", ""); w.Code != 200 {
					t.Errorf("%s of a fetch: %d %s", method, w.Code, w.Body)
				}
			}
			fetches := len(upstream)
			if fetches != 2 {
				t.Fatalf("the repository saw %q, want both of a fetch's requests", upstream)
			}
			for _, method := range []string{"GET", "POST"} {
				w := do(method, "/"+opened.Data.Session+"/git-receive-pack", "")
				if c.refused && (w.Code != 403 || !strings.Contains(w.Body.String(), "git_push_refused") || !strings.Contains(w.Body.String(), "this is a dry run")) {
					t.Errorf("%s of a push: %d %s, want git_push_refused with the reason", method, w.Code, w.Body)
				}
				if !c.refused && w.Code != 200 {
					t.Errorf("%s of a push: %d %s", method, w.Code, w.Body)
				}
			}
			if pushes := len(upstream) - fetches; c.refused != (pushes == 0) {
				t.Errorf("the repository saw %q", upstream)
			}
		})
	}
}

// TestGitSessionSSHAddress: an SSH address is asked for as one, and signed in
// to at the https URL the credential names. A credential that names none, or
// none git can use, is none. Without a credential the refusal carries the
// extension's reason, for either kind of address, or else names the repository.
func TestGitSessionSSHAddress(t *testing.T) {
	for _, c := range []struct{ name, url, credential, asked, reached, refused string }{
		{"ssh", "git@code.example:octo/shared.git", `{"username":"u","password":"p","url":"https://code.example:8443/octo/shared.git"}`, `{"host":"code.example","path":"octo/shared.git","protocol":"ssh"}`, "https://code.example:8443/octo/shared.git/info/refs?service=git-upload-pack", ""},
		{"ssh url", "ssh://git@code.example/octo/shared", `{"username":"u","password":"p","url":"https://code.example/octo/shared"}`, `{"host":"code.example","path":"octo/shared","protocol":"ssh"}`, "https://code.example/octo/shared/info/refs?service=git-upload-pack", ""},
		{"https ignores url", "https://code.example/octo/shared.git", `{"username":"u","password":"p","url":"https://other.example/x"}`, `{"host":"code.example","path":"octo/shared.git","protocol":"https"}`, "https://code.example/octo/shared.git/info/refs?service=git-upload-pack", ""},
		{"ssh without a url", "git@code.example:octo/shared.git", `{"username":"u","password":"p"}`, `{"host":"code.example","path":"octo/shared.git","protocol":"ssh"}`, "", "no operation this run is granted gives git a credential for code.example/octo/shared.git"},
		{"ssh with an http url", "git@code.example:octo/shared.git", `{"username":"u","password":"p","url":"http://code.example/octo/shared.git"}`, `{"host":"code.example","path":"octo/shared.git","protocol":"ssh"}`, "", "no operation this run is granted"},
		{"a reason", "https://code.example/octo/other.git", `{"no_credential":"ask for octo/other"}`, `{"host":"code.example","path":"octo/other.git","protocol":"https"}`, "", "ask for octo/other"},
		{"no reason", "https://code.example/octo/other.git", `{}`, `{"host":"code.example","path":"octo/other.git","protocol":"https"}`, "", "gives git a credential for code.example/octo/other.git"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var reached string
			g := NewGitTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
				reached = r.URL.String()
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			}), nil)
			belt := &askedBelt{credentialBelt: credentialBelt(c.credential)}
			h := g.Handler("exec/a", belt)
			do := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, "/v1/toolbelt/git"+path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer token")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}
			w := do("POST", "", `{"url":"`+c.url+`"}`)
			if belt.asked != c.asked {
				t.Errorf("asked %s, want %s", belt.asked, c.asked)
			}
			var opened struct{ Data struct{ Session string } }
			_ = json.Unmarshal(w.Body.Bytes(), &opened)
			if c.refused != "" {
				if w.Code != 403 || !strings.Contains(w.Body.String(), "git_no_credential") || !strings.Contains(w.Body.String(), c.refused) {
					t.Fatalf("opened: %d %s", w.Code, w.Body)
				}
				return
			}
			if do("GET", "/"+opened.Data.Session+"/git-upload-pack", ""); reached != c.reached {
				t.Errorf("reached %q, want %q (%d %s)", reached, c.reached, w.Code, w.Body)
			}
		})
	}
}

// askedBelt is credentialBelt keeping what it was asked for.
type askedBelt struct {
	credentialBelt
	asked string
}

func (b *askedBelt) CallRequest(ctx context.Context, token, id string, c extension.ToolCall) (extension.ToolResult, error) {
	b.asked = string(c.Input.Data)
	return b.credentialBelt.CallRequest(ctx, token, id, c)
}
