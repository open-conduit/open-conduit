package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// secretDaemon is a daemon's PUT /v1/secrets/{name} in memory: it records
// each write's name, store and value and answers a provider reference.
type secretDaemon struct {
	writes []map[string]string
	// refreshed are the names it was told were changed elsewhere, and
	// refuse the status it answers that with (0 for success).
	refreshed []string
	refuse    int
}

func (d *secretDaemon) serve(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "oc-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutPrefix(r.URL.Path, "/v1/secrets/")
		if changed, refresh := strings.CutSuffix(name, "/refresh"); refresh && ok && r.Method == http.MethodPost {
			d.refreshed = append(d.refreshed, changed)
			if d.refuse != 0 {
				w.WriteHeader(d.refuse)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "forbidden_role", "message": "needs admin"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"name": changed, "refreshed": true}})
			return
		}
		if r.Method != http.MethodPut || !ok {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		body["name"] = name
		d.writes = append(d.writes, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"name": name, "store": body["store"], "reference": body["store"] + ":kv/" + name}})
	}))
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return "unix://" + l.Addr().String()
}

// secretStoreEnv is a CLI with a config file that sets
// settings.secret_store to store, the entrypoint's local store recorded in
// local, and the daemon at endpoint ("" for none running).
func secretStoreEnv(t *testing.T, store string) (run func(endpoint string, args ...string) (string, string, int), local *[]string, secrets string) {
	t.Helper()
	root := t.TempDir()
	cfg := filepath.Join(root, "cfg", "open-conduit")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := `{}`
	if store != "" {
		settings = `{"secret_store":{"scheme":"` + store + `"}}`
	}
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"version":1,"settings":`+settings+`,"connections":[],"scopes":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(root, "operator.token")
	if err := os.WriteFile(token, []byte(`{"token_id":"otok_x","token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	local = &[]string{}
	run = func(endpoint string, args ...string) (string, string, int) {
		env := map[string]string{"XDG_CONFIG_HOME": filepath.Join(root, "cfg"), "HOME": root, "OPEN_CONDUIT_TOKEN_FILE": token,
			"OPEN_CONDUIT_SOCKET": "/nonexistent-open-conduit/none.sock"}
		if endpoint != "" {
			env["OPEN_CONDUIT_ENDPOINT"] = endpoint
		}
		var out, errOut bytes.Buffer
		e := Env{Getenv: func(k string) string { return env[k] }, Cwd: root, Stdin: strings.NewReader("the-value\n"), Setups: []extension.Setup{&fakeSetup{}},
			StoreSecret: func(_ context.Context, _, name, value, store string) (string, bool, error) {
				if value != "the-value" {
					t.Errorf("local store got another value")
				}
				*local = append(*local, name+"@"+store)
				if store == "" {
					store = "keyring"
				}
				return store + ":" + name, false, nil
			}}
		code := RunOperator("test", "abc", args, e, &out, &errOut)
		return out.String(), errOut.String(), code
	}
	return run, local, filepath.Join(cfg, "secrets.json")
}

// secret set and init's prompt follow the config file's
// settings.secret_store: a provider store is written through the running
// daemon, and the keyring and the file locally.
func TestSecretSetFollowsTheSecretStore(t *testing.T) {
	run, local, secrets := secretStoreEnv(t, "vault")
	d := &secretDaemon{}
	endpoint := d.serve(t)
	out, errOut, code := run(endpoint, "secret", "set", "api")
	if code != 0 || !strings.Contains(out, "vault:kv/api") || strings.Contains(out+errOut, "the-value") {
		t.Fatalf("secret set: %d %s %s", code, out, errOut)
	}
	if len(d.writes) != 1 || d.writes[0]["name"] != "api" || d.writes[0]["store"] != "vault" || d.writes[0]["value"] != "the-value" {
		t.Fatalf("daemon writes: %v", d.writes)
	}
	if len(*local) != 0 {
		t.Fatalf("a provider write went to the local store: %v", *local)
	}
	// init's prompt stores the same way.
	if out, errOut, code := run(endpoint, "init", "fake", "--repo", "acme/web", "--token", "prompt:", "--force", "--dry-run"); code != 0 {
		t.Fatalf("init dry run: %d %s %s", code, out, errOut)
	}
	if len(d.writes) != 1 {
		t.Fatalf("a dry run stored: %v", d.writes)
	}
	if out, errOut, code := run(endpoint, "init", "fake", "--repo", "acme/web", "--token", "prompt:", "--force"); code != 0 {
		t.Fatalf("init: %d %s %s", code, out, errOut)
	}
	if len(d.writes) != 2 || d.writes[1]["name"] != "fake-token" || d.writes[1]["store"] != "vault" || len(*local) != 0 {
		t.Fatalf("init's prompt: %v, local %v", d.writes, *local)
	}
	// An explicit local store is written here, not through the daemon.
	if out, errOut, code := run(endpoint, "secret", "set", "api", "--store", "file"); code != 0 || !strings.Contains(out, "file:api") || len(d.writes) != 2 {
		t.Fatalf("--store file: %d %s %s %v", code, out, errOut, d.writes)
	}
	// With no daemon running, a provider store can't be written, and
	// nothing falls back to a local store.
	_, errOut, code = run("", "secret", "set", "api")
	if code == 0 || !strings.Contains(errOut, "only the running daemon") {
		t.Fatalf("no daemon: %d %s", code, errOut)
	}
	if len(*local) != 1 {
		t.Fatalf("fell back to the local store: %v", *local)
	}
	if _, err := os.Stat(secrets); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a secrets file was written: %v", err)
	}
}

// Negative control: with settings.secret_store on the keyring, or unset,
// secret set writes locally, naming the store the config does.
func TestSecretSetWritesALocalStoreLocally(t *testing.T) {
	for store, want := range map[string]string{"": "api@", "keyring": "api@keyring", "file": "api@file"} {
		run, local, _ := secretStoreEnv(t, store)
		d := &secretDaemon{}
		endpoint := d.serve(t)
		if out, errOut, code := run(endpoint, "secret", "set", "api"); code != 0 || len(d.writes) != 0 || len(*local) != 1 || (*local)[0] != want {
			t.Fatalf("store %q: %d %s %s, daemon %v, local %v", store, code, out, errOut, d.writes, *local)
		}
	}
}

// A secret stored here tells the running daemon, which may hold the value it
// replaces. One stored through the daemon needn't. With no daemon, or one too
// old to hold anything, there is nothing to tell; one that refuses is said,
// and the secret is stored all the same.
func TestSecretSetTellsTheRunningDaemon(t *testing.T) {
	run, local, _ := secretStoreEnv(t, "")
	d := &secretDaemon{}
	endpoint := d.serve(t)
	if out, errOut, code := run(endpoint, "secret", "set", "hook"); code != 0 || !strings.Contains(out, "keyring:hook") || strings.Contains(errOut, "couldn't be told") {
		t.Fatalf("secret set: %d %s %s", code, out, errOut)
	}
	if len(d.refreshed) != 1 || d.refreshed[0] != "hook" {
		t.Fatalf("told of %v", d.refreshed)
	}
	for status, said := range map[int]bool{http.StatusNotFound: false, http.StatusForbidden: true} {
		d.refuse = status
		if _, errOut, code := run(endpoint, "secret", "set", "hook"); code != 0 || strings.Contains(errOut, "couldn't be told") != said {
			t.Fatalf("a daemon answering %d: %d %s", status, code, errOut)
		}
	}
	if _, errOut, code := run("", "secret", "set", "hook"); code != 0 || strings.Contains(errOut, "couldn't be told") {
		t.Fatalf("no daemon: %d %s", code, errOut)
	}
	if len(*local) != 4 {
		t.Fatalf("stored %v", *local)
	}
	provider, _, _ := secretStoreEnv(t, "vault")
	d = &secretDaemon{}
	if _, errOut, code := provider(d.serve(t), "secret", "set", "hook"); code != 0 || len(d.writes) != 1 || len(d.refreshed) != 0 {
		t.Fatalf("a provider write: %d %s, told of %v", code, errOut, d.refreshed)
	}
}
