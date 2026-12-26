package antigravityext_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/antigravity"
	antigravityext "github.com/open-conduit/open-conduit/extensions/antigravity/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

func binding(name string, cfg map[string]any, isolation string, secrets ...string) protocol.CheckBinding {
	raw, _ := json.Marshal(cfg)
	return protocol.CheckBinding{Name: name, Executor: antigravity.Name, Config: raw, SecretNames: secrets, Isolation: isolation}
}

func scoped(bindings ...protocol.CheckBinding) protocol.CheckConfig {
	return protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: bindings}}}
}

// TestInstalledCheck: doctor's antigravity check asks the CLI each binding runs
// on this host for its version and whether it is signed in, and says what to do
// when it isn't there or isn't signed in. A binding with a key needs no
// sign-in, and one in a container needs no CLI here, so it is named and never
// fails the check.
func TestInstalledCheck(t *testing.T) {
	if !slices.ContainsFunc(antigravityext.Manifest().Provides.Checks, func(c protocol.CheckDecl) bool {
		return c.Name == antigravity.InstalledCheckName && c.Offline && !c.Deep
	}) {
		t.Fatalf("checks %+v, want antigravity, run with no daemon and without secrets", antigravityext.Manifest().Provides.Checks)
	}
	dir := t.TempDir()
	// A home with a file called signed-in is signed in.
	here, gone, in, out := filepath.Join(dir, "agy"), filepath.Join(dir, "nowhere", "agy"), filepath.Join(dir, "in"), filepath.Join(dir, "out")
	script := `#!/bin/sh
case "$*" in
  --version) echo 1.6.4 ;;
  "login --status") [ -e "$HOME/signed-in" ] || { echo "Error: not signed in; run 'agy login' to sign in" >&2; exit 1; } ;;
  *) exit 2 ;;
esac
`
	for _, d := range []string{in, out} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.WriteFile(here, []byte(script), 0o755), os.WriteFile(filepath.Join(in, "signed-in"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	probed := binding("probed", map[string]any{"binary": gone}, protocol.IsolationContainer)
	probed.Probed = true
	remote := binding("remote", map[string]any{"binary": gone}, protocol.IsolationContainer)
	h := sdktest.New(t, antigravityext.Build())
	run := func(bindings ...protocol.CheckBinding) protocol.CheckRunResult {
		t.Helper()
		got, err := h.CheckRun(context.Background(), protocol.CheckRunParams{Check: antigravity.InstalledCheckName, Config: scoped(bindings...)})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	agent := binding("agent", map[string]any{"binary": here, "env": map[string]string{"HOME": in}}, "")
	keyed := binding("keyed", map[string]any{"binary": here, "secret_env": map[string]string{"gemini": "GEMINI_API_KEY"}, "env": map[string]string{"HOME": out}}, "", "gemini")
	got := run(agent, keyed, probed, remote, protocol.CheckBinding{Name: "other", Executor: "shell"})
	want := []string{"agy: 1.6.4", "sign-in in " + in + ": signed in", "in their container images, not on the host: eng/probed",
		"not checked: in containers whose provider tests no version, not on the host: eng/remote"}
	if !got.OK || got.Status != "ok" || got.Code != "installed" || !slices.Equal(got.Items, want) {
		t.Errorf("installed: %+v, want items %q", got, want)
	}

	got = run(agent, binding("lost", map[string]any{"binary": gone}, ""))
	if got.OK || got.Status != "fail" || got.Code != "agy_missing" || len(got.Items) != 3 ||
		!strings.Contains(strings.Join(got.Items, "\n"), "agy (bindings eng/lost): not runnable; install the Antigravity CLI") {
		t.Errorf("one missing: %+v", got)
	}

	// A sandbox hides the daemon's own sign-in, whatever the CLI says out here.
	got = run(binding("boxed", map[string]any{"binary": here, "env": map[string]string{"HOME": in}}, protocol.IsolationSandbox))
	if !got.OK || got.Status != "warn" || len(got.Items) != 2 || !strings.Contains(got.Items[1], "eng/boxed") || !strings.Contains(got.Items[1], "GEMINI_API_KEY") {
		t.Errorf("sandboxed without a key: %+v", got)
	}

	if got = run(probed, remote); !got.OK || got.Status != "info" || got.Code != "in_container" {
		t.Errorf("containers only: %+v", got)
	}
	if got = run(); !got.OK || got.Status != "info" || got.Code != "not_configured" {
		t.Errorf("no antigravity bindings: %+v", got)
	}
}

// TestSignedOutCheck: a CLI that isn't signed in fails the check with how to
// sign it in. On Linux it may be signed in where doctor can't see, so there it
// is a warning, or no more than a note once the binding's runs are given the
// session bus. One that couldn't say isn't taken for signed out.
func TestSignedOutCheck(t *testing.T) {
	bus := binding("agent", nil, "")
	bus.PassEnv = []string{"DBUS_SESSION_BUS_ADDRESS"}
	daemons := binding("agent", nil, "")
	daemons.PassEnv = []string{"GEMINI_API_KEY"}
	for name, c := range map[string]struct {
		binding            protocol.CheckBinding
		goos               string
		status             error
		level, code, wants string
	}{
		"mac":                     {binding("agent", nil, ""), "darwin", antigravity.ErrSignedOut, "fail", "signed_out", "not signed in; run agy login"},
		"linux":                   {binding("agent", nil, ""), "linux", antigravity.ErrSignedOut, "warn", "sign_in_not_seen", "add DBUS_SESSION_BUS_ADDRESS to the binding's pass_env"},
		"linux with the bus":      {bus, "linux", antigravity.ErrSignedOut, "info", "not_checked", "run agy login --status"},
		"couldn't say":            {binding("agent", nil, ""), "darwin", errors.New("exit status 2"), "warn", "sign_in_not_seen", "couldn't say whether it is signed in"},
		"with the daemon's key":   {daemons, "darwin", antigravity.ErrSignedOut, "ok", "installed", ""},
		"with Google Cloud's own": {binding("agent", map[string]any{"env": map[string]string{"AGY_ADC_AUTH": "true"}}, ""), "darwin", antigravity.ErrSignedOut, "ok", "installed", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := antigravity.CheckInstalled(context.Background(), scoped(c.binding), antigravity.CLI{GOOS: c.goos,
				Version: func(context.Context, string) (string, error) { return "1.6.4", nil },
				Status:  func(context.Context, string, map[string]string) error { return c.status }})
			if got.Status != c.level || got.Code != c.code || got.OK != (c.level != "fail") || !strings.Contains(strings.Join(got.Items, "\n"), c.wants) || c.wants == "" && len(got.Items) != 1 {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// fakeAPI is the Gemini API's list of models for one key, and records each
// request. It refuses any other as Google does, with a 400 whose text must
// never reach doctor.
func fakeAPI(t *testing.T, key string) (*httptest.Server, func() []string) {
	var mu sync.Mutex
	var seen []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.Header.Get("X-Goog-Api-Key") != key {
			http.Error(w, "provider says: key-wrong is not valid", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	t.Cleanup(s.Close)
	return s, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(seen) }
}

// TestAuthCheck: antigravity-auth, which only doctor --check-secrets runs,
// resolves each binding's secrets over the protocol and lists the models of the
// endpoint the binding reaches with its key, which it never puts in a URL. A
// wrong key is unauthorised, with no value and no provider text, and a binding
// with no key says how it signs in instead.
func TestAuthCheck(t *testing.T) {
	api, seen := fakeAPI(t, "key-good")
	h := sdktest.New(t, antigravityext.Build(),
		sdktest.WithBindingSecrets("eng", "good", map[string]string{"gemini": "key-good"}),
		sdktest.WithBindingSecrets("eng", "wrong", map[string]string{"gemini": "key-wrong"}),
		sdktest.WithBindingSecrets("eng", "misnamed", map[string]string{"gemini": "key-good"}),
		sdktest.WithBindingSecrets("eng", "boxed", map[string]string{"gemini": "key-good"}))
	m := antigravityext.Manifest()
	if !slices.ContainsFunc(m.Provides.Checks, func(c protocol.CheckDecl) bool {
		return c.Name == antigravity.AuthCheckName && c.Deep && !c.Offline
	}) {
		t.Fatalf("checks %+v, want a deep antigravity-auth", m.Provides.Checks)
	}
	key := map[string]any{"env": map[string]string{"GOOGLE_GEMINI_BASE_URL": api.URL}, "secret_env": map[string]string{"gemini": "GEMINI_API_KEY"}}
	daemons := binding("daemons", nil, "")
	daemons.PassEnv = []string{"GEMINI_API_KEY"}
	got, err := h.CheckRun(context.Background(), protocol.CheckRunParams{Check: antigravity.AuthCheckName, Deep: true, Config: scoped(
		binding("good", key, "", "gemini"),
		binding("wrong", key, "", "gemini"),
		binding("boxed", key, protocol.IsolationContainer, "gemini"),
		binding("unresolved", key, "", "gemini"),
		binding("misnamed", map[string]any{"secret_env": map[string]string{"gemini": "GOOGLE_API_KEY"}}, "", "gemini"),
		binding("login", nil, ""),
		daemons,
		binding("cloud", map[string]any{"env": map[string]string{"AGY_ADC_AUTH": "true"}}, ""),
		binding("bare-box", nil, protocol.IsolationContainer),
		binding("sandboxed", nil, protocol.IsolationSandbox),
		protocol.CheckBinding{Name: "other", Executor: "shell"},
	)})
	if err != nil {
		t.Fatal(err)
	}
	if got.OK || got.Status != "fail" || got.Code != "unauthorised" {
		t.Fatalf("check %+v, want an unauthorised failure", got)
	}
	host := strings.TrimPrefix(api.URL, "http://")
	want := []string{
		"eng/good: ok (" + host + ", GEMINI_API_KEY)",
		"eng/wrong: unauthorised (" + host + ", GEMINI_API_KEY)",
		"eng/boxed: ok (" + host + ", GEMINI_API_KEY)",
		"eng/unresolved: secret_unresolved (a selected secret didn't resolve)",
		"eng/misnamed: not_checked (signs in with a Google account, which the antigravity check looks for; the Antigravity CLI doesn't read GOOGLE_API_KEY, so map the key to GEMINI_API_KEY)",
		"eng/login: not_checked (signs in with a Google account, which the antigravity check looks for)",
		"eng/daemons: not_checked (its key is the daemon's own GEMINI_API_KEY, which pass_env gives its runs and not this check)",
		"eng/cloud: not_checked (signs in with Google Cloud's application default credentials, which have no free check)",
		"eng/bare-box: not_configured (no credential: a container binding signs in with a selected secret, mapped to GEMINI_API_KEY)",
		"eng/sandboxed: not_checked (a sandboxed binding signs in with a selected secret, mapped to GEMINI_API_KEY, never the daemon's own sign-in; this one selects none)",
	}
	if !slices.Equal(got.Items, want) {
		t.Errorf("items\n%s\nwant\n%s", strings.Join(got.Items, "\n"), strings.Join(want, "\n"))
	}
	if text := strings.Join(got.Items, "\n"); strings.Contains(text, "key-") || strings.Contains(text, "provider says") {
		t.Errorf("the items carry a value or the provider's text:\n%s", text)
	}
	if o := seen(); !slices.Equal(o, []string{"/v1beta/models", "/v1beta/models", "/v1beta/models"}) {
		t.Errorf("the endpoint saw %q, want good, wrong and boxed only", o)
	}
}
