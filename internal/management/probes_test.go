package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// An admin's run reaches the probe as asked, and each way it can fail is told
// apart, with the probe's own code. A value in place of a reference is
// refused without being repeated, before any probe runs.
func TestRunProbe(t *testing.T) {
	var asked *ProbeRun
	var failure error
	s := &Server{o: Options{Probe: func(_ context.Context, r ProbeRun) (extension.ProbeResult, error) {
		asked = &r
		return extension.ProbeResult{Command: "look", Output: map[string]any{"tools": []string{"a"}}}, failure
	}}}
	run := func(s *Server, body string) (string, error) {
		asked = nil
		in := &wireProbeRequest{}
		if err := json.Unmarshal([]byte(body), in); err != nil {
			t.Fatal(err)
		}
		_, out, err := s.runProbe(&call{ctx: context.Background(), r: httptest.NewRequest("POST", "/v1/probes/acme.look", nil), params: []string{"acme.look"}, body: []byte(body), in: in}, in)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	}
	got, err := run(s, `{"args":{"url":"https://x.example"},"secrets":{"t":"stored:t"},"scope_id":"eng"}`)
	if err != nil || got != `{"command":"look","output":{"tools":["a"]}}` {
		t.Fatalf("ran: %s %v", got, err)
	}
	if want := (ProbeRun{Name: "acme.look", Scope: "eng", Args: map[string]string{"url": "https://x.example"}, Secrets: map[string]string{"t": "stored:t"}}); !reflect.DeepEqual(*asked, want) {
		t.Fatalf("asked %+v", asked)
	}
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{&extension.ProbeError{Code: "token_refused", Reason: "refused"}, http.StatusBadGateway, "token_refused"},
		{&extension.ProbeError{Code: "Not A Code", Reason: "refused"}, http.StatusBadGateway, "failed"},
		{&extension.ProbeError{Code: extension.ProbeInvalidInput, Reason: "url"}, 422, "invalid_input"},
		{&extension.OperationError{Code: "secret_unavailable", Message: "t"}, 422, "secret_unavailable"},
		{storage.ErrNotFound, 404, "not_found"},
		{errors.New("something with a secret in it"), 503, "unavailable"},
	} {
		failure = c.err
		if _, err := run(s, `{}`); err == nil || mapError(err).status != c.status || mapError(err).code != c.code {
			t.Errorf("%v: %v, want %d %s", c.err, err, c.status, c.code)
		}
	}
	failure = nil
	if _, err := run(s, `{"secrets":{"t":"ghp_pasted"}}`); err == nil || mapError(err).code != "not_a_reference" || strings.Contains(err.Error(), "ghp_pasted") || asked != nil {
		t.Errorf("a value: %v, asked %+v", err, asked)
	}
	if _, err := run(&Server{}, `{}`); mapError(err).status != 404 {
		t.Errorf("a host with no probes: %v", err)
	}
}

// Running a probe can send a secret to a URL the caller names, so it takes
// the role that may apply a configuration, and is on the audit ledger.
func TestRunProbeNeedsAdmin(t *testing.T) {
	for i := range routes {
		if rt := &routes[i]; strings.Join(rt.pattern, "/") == "probes/*" {
			if role := requiredRole(rt, []string{"probes", "acme.look"}, nil); role != RoleAdmin || !audited(rt) {
				t.Fatalf("role %s, audited %v", role, audited(rt))
			}
			return
		}
	}
	t.Fatal("no route")
}
