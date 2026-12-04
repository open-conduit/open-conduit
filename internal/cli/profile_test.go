package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type profileFixture struct {
	t    *testing.T
	root string
	env  map[string]string
}

func newProfileFixture(t *testing.T, cliJSON string) *profileFixture {
	t.Helper()
	root := t.TempDir()
	f := &profileFixture{t: t, root: root, env: map[string]string{"HOME": filepath.Join(root, "home"), "XDG_CONFIG_HOME": filepath.Join(root, "config"), "XDG_STATE_HOME": filepath.Join(root, "state")}}
	if cliJSON != "" {
		if err := os.MkdirAll(filepath.Join(root, "config", "open-conduit"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.cliPath(), []byte(cliJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *profileFixture) cliPath() string {
	return filepath.Join(f.root, "config", "open-conduit", "cli.json")
}

func (f *profileFixture) operator(args ...string) *operator {
	o := &operator{env: Env{Getenv: func(k string) string { return f.env[k] }, Cwd: f.root}}
	for i := 0; i+1 < len(args); i += 2 {
		switch args[i] {
		case "--profile":
			o.profile = args[i+1]
		case "--endpoint":
			o.endpoint = args[i+1]
		case "--token-file":
			o.tokenFile = args[i+1]
		case "--ca-file":
			o.caFile = args[i+1]
		}
	}
	return o
}

func (f *profileFixture) conn(args ...string) connection {
	f.t.Helper()
	c, err := f.operator(args...).connection()
	if err != nil {
		f.t.Fatalf("connection %v: %v", args, err)
	}
	return c
}

func (f *profileFixture) run(args ...string) (string, string, int) {
	var out, errOut bytes.Buffer
	code := RunOperator("test", "abc", args, Env{Getenv: func(k string) string { return f.env[k] }, Cwd: f.root}, &out, &errOut)
	return out.String(), errOut.String(), code
}

const twoProfiles = `{
  "profiles": {
    "prod": {"endpoint": "https://prod.example:8443", "token_file": "~/prod.token", "ca_file": "prod-ca.pem", "client_cert": "/abs/prod.crt", "client_key": "/abs/prod.key"},
    "ci": {"endpoint": "https://ci.example:8443", "token_env": "CI_CONDUIT_TOKEN"}
  }
}
`

// With no profile selected, the CLI reaches the local daemon as before.
func TestProfileNoneIsLocalDaemon(t *testing.T) {
	f := newProfileFixture(t, twoProfiles)
	c := f.conn()
	state := filepath.Join(f.root, "state", "open-conduit")
	if c.endpoint != "unix://"+filepath.Join(state, "management.sock") || c.tokenPath != filepath.Join(state, "private", "operator.token") || c.tls.CAFile != "" {
		t.Fatalf("default connection: %+v", c)
	}
	// And with no cli.json at all.
	if c := newProfileFixture(t, "").conn(); !strings.HasPrefix(c.endpoint, "unix://") {
		t.Fatalf("no config: %+v", c)
	}
}

// A selected profile supplies the endpoint, token source and TLS files,
// with paths resolved against $HOME and the config's directory; --profile
// beats OPEN_CONDUIT_PROFILE, which beats profile use.
func TestProfileSelection(t *testing.T) {
	f := newProfileFixture(t, twoProfiles)
	if _, errOut, code := f.run("profile", "use", "ci"); code != 0 {
		t.Fatalf("use: %d %s", code, errOut)
	}
	if c := f.conn(); c.endpoint != "https://ci.example:8443" || c.tokenEnv != "CI_CONDUIT_TOKEN" || c.tokenPath != "" {
		t.Fatalf("profile use ci: %+v", c)
	}
	f.env["OPEN_CONDUIT_PROFILE"] = "prod"
	c := f.conn()
	if c.endpoint != "https://prod.example:8443" || c.tokenPath != filepath.Join(f.root, "home", "prod.token") ||
		c.tls.CAFile != filepath.Join(f.root, "config", "open-conduit", "prod-ca.pem") || c.tls.ClientCertFile != "/abs/prod.crt" || c.tls.ClientKeyFile != "/abs/prod.key" {
		t.Fatalf("OPEN_CONDUIT_PROFILE=prod: %+v", c)
	}
	if c := f.conn("--profile", "ci"); c.endpoint != "https://ci.example:8443" {
		t.Fatalf("--profile ci: %+v", c)
	}
	if _, err := f.operator("--profile", "nope").connection(); err == nil || !strings.Contains(err.Error(), `no profile named "nope"`) {
		t.Fatalf("unknown profile: %v", err)
	}
}

// Flags and environment variables still win field by field, and an
// endpoint from either sets the whole profile aside, so its credential is
// never sent to another daemon.
func TestProfilePrecedence(t *testing.T) {
	f := newProfileFixture(t, twoProfiles)
	f.env["OPEN_CONDUIT_PROFILE"] = "prod"
	if c := f.conn("--token-file", "/x/flag.token"); c.tokenPath != "/x/flag.token" || c.endpoint != "https://prod.example:8443" {
		t.Fatalf("--token-file: %+v", c)
	}
	f.env["OPEN_CONDUIT_CA_FILE"] = "/x/env-ca.pem"
	if c := f.conn(); c.tls.CAFile != "/x/env-ca.pem" || c.tls.ClientCertFile != "/abs/prod.crt" {
		t.Fatalf("OPEN_CONDUIT_CA_FILE: %+v", c)
	}
	if c := f.conn("--ca-file", "/x/flag-ca.pem"); c.tls.CAFile != "/x/flag-ca.pem" {
		t.Fatalf("--ca-file: %+v", c)
	}
	f.env["OPEN_CONDUIT_TOKEN"] = "from-env"
	if c := f.conn(); c.tokenEnv != "OPEN_CONDUIT_TOKEN" || c.tokenPath != "" || c.endpoint != "https://prod.example:8443" {
		t.Fatalf("OPEN_CONDUIT_TOKEN: %+v", c)
	}
	delete(f.env, "OPEN_CONDUIT_TOKEN")
	delete(f.env, "OPEN_CONDUIT_CA_FILE")
	for _, override := range []func() (connection, string){
		func() (connection, string) {
			return f.conn("--endpoint", "https://other.example"), "https://other.example"
		},
		func() (connection, string) {
			f.env["OPEN_CONDUIT_SOCKET"] = "/x/s.sock"
			defer delete(f.env, "OPEN_CONDUIT_SOCKET")
			return f.conn(), "unix:///x/s.sock"
		},
	} {
		c, want := override()
		if c.endpoint != want || c.tokenPath != filepath.Join(f.root, "state", "open-conduit", "private", "operator.token") || c.tls.CAFile != "" || c.tls.ClientCertFile != "" {
			t.Fatalf("endpoint override %s: %+v", want, c)
		}
	}
	out, _, code := f.run("--endpoint", "https://other.example", "profile", "show")
	if code != 0 || !strings.Contains(out, "overrides it") {
		t.Fatalf("show under an override: %d %s", code, out)
	}
}

// token_env names the variable holding the token, which is read as a bare
// bearer credential or the JSON a token file holds.
func TestProfileTokenEnv(t *testing.T) {
	f := newProfileFixture(t, twoProfiles)
	c := f.conn("--profile", "ci")
	if _, err := c.token(func(k string) string { return f.env[k] }); err == nil || !strings.Contains(err.Error(), "CI_CONDUIT_TOKEN is unset") {
		t.Fatalf("unset: %v", err)
	}
	f.env["CI_CONDUIT_TOKEN"] = "bearer-abc\n"
	if tok, err := c.token(func(k string) string { return f.env[k] }); err != nil || tok.Token != "bearer-abc" || tok.TokenID != "" {
		t.Fatalf("bare: %+v %v", tok, err)
	}
	f.env["CI_CONDUIT_TOKEN"] = `{"token_id":"otok_1","token":"s"}`
	if tok, err := c.token(func(k string) string { return f.env[k] }); err != nil || tok.Token != "s" || tok.TokenID != "otok_1" {
		t.Fatalf("json: %+v %v", tok, err)
	}
	f.env["CI_CONDUIT_TOKEN"] = "two words"
	if _, err := c.token(func(k string) string { return f.env[k] }); err == nil {
		t.Fatal("malformed token accepted")
	}
	// A profile's missing token file is reported as the profile's, not as
	// the local daemon never having started.
	f.env["HOME"] = filepath.Join(f.root, "nohome")
	if _, errOut, code := f.run("--profile", "prod", "work", "list"); code != 1 || !strings.Contains(errOut, "profile prod's token_file "+filepath.Join(f.root, "nohome", "prod.token")) || strings.Contains(errOut, "serve") {
		t.Fatalf("missing profile token file: %d %s", code, errOut)
	}
	// auth rotate can't rewrite a variable, so it refuses before calling.
	if _, errOut, code := f.run("--profile", "ci", "auth", "rotate"); code != 1 || !strings.Contains(errOut, "cannot rewrite") {
		t.Fatalf("rotate: %d %s", code, errOut)
	}
}

// The file never holds a token, and a malformed profile is refused with
// the file's path.
func TestProfileConfigRefused(t *testing.T) {
	for name, doc := range map[string]string{
		"token in file":    `{"profiles":{"p":{"endpoint":"https://h","token":"secret"}}}`,
		"both sources":     `{"profiles":{"p":{"endpoint":"https://h","token_file":"a","token_env":"B"}}}`,
		"http":             `{"profiles":{"p":{"endpoint":"http://h","token_env":"T"}}}`,
		"no token source":  `{"profiles":{"p":{"endpoint":"https://h"}}}`,
		"half a cert":      `{"profiles":{"p":{"endpoint":"https://h","client_cert":"a","token_env":"T"}}}`,
		"tls on a socket":  `{"profiles":{"p":{"endpoint":"unix:///s","ca_file":"a","token_env":"T"}}}`,
		"env not a name":   `{"profiles":{"p":{"endpoint":"https://h","token_env":"$TOKEN"}}}`,
		"current missing":  `{"current":"gone","profiles":{}}`,
		"bad profile name": `{"profiles":{"a b":{"endpoint":"https://h","token_env":"T"}}}`,
	} {
		f := newProfileFixture(t, doc)
		if _, err := f.operator().connection(); err == nil || !strings.Contains(err.Error(), f.cliPath()) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A refused file stops daemon commands rather than falling back.
	f := newProfileFixture(t, `{"profiles":{"p":{"endpoint":"https://h","token":"secret"}}}`)
	if _, errOut, code := f.run("work", "list"); code != 1 || !strings.Contains(errOut, `unknown field "token"`) {
		t.Fatalf("work list: %d %s", code, errOut)
	}
}

// profile list, show, use and path.
func TestProfileCommands(t *testing.T) {
	f := newProfileFixture(t, twoProfiles)
	out, _, code := f.run("profile", "list")
	if code != 0 || !strings.Contains(out, "ci") || !strings.Contains(out, "https://prod.example:8443") || strings.Contains(out, "*") {
		t.Fatalf("list: %d %s", code, out)
	}
	if out, _, _ = f.run("profile", "path"); strings.TrimSpace(out) != f.cliPath() {
		t.Fatalf("path: %s", out)
	}
	if _, errOut, code := f.run("profile", "use", "nope"); code != 1 || !strings.Contains(errOut, `no profile named "nope"`) {
		t.Fatalf("use unknown: %d %s", code, errOut)
	}
	if _, errOut, code := f.run("profile", "use", "prod"); code != 0 {
		t.Fatalf("use: %d %s", code, errOut)
	}
	// use edits only "current": the rest of the file stays as written.
	b, _ := os.ReadFile(f.cliPath())
	if !strings.Contains(string(b), `"current": "prod"`) || !strings.Contains(string(b), `"token_file": "~/prod.token"`) || strings.Index(string(b), `"prod"`) > strings.Index(string(b), `"ci"`) {
		t.Fatalf("file after use:\n%s", b)
	}
	if info, err := os.Stat(f.cliPath()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", info, err)
	}
	out, _, _ = f.run("profile", "list", "--json")
	var rows []struct {
		Name   string `json:"name"`
		Active bool   `json:"active"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 2 || rows[0].Name != "ci" || rows[0].Active || !rows[1].Active {
		t.Fatalf("list --json: %s %v", out, err)
	}
	out, _, code = f.run("profile", "show")
	var shown map[string]any
	if err := json.Unmarshal([]byte(out), &shown); code != 0 || err != nil || shown["name"] != "prod" || shown["selected_by"] != "profile use" || shown["token_file"] != filepath.Join(f.root, "home", "prod.token") {
		t.Fatalf("show: %d %s", code, out)
	}
	out, _, _ = f.run("profile", "show", "ci")
	if !strings.Contains(out, `"token_env": "CI_CONDUIT_TOKEN"`) || strings.Contains(out, "selected_by") {
		t.Fatalf("show ci: %s", out)
	}
	f.env["OPEN_CONDUIT_PROFILE"] = "ci"
	if _, errOut, _ := f.run("profile", "use", "prod"); !strings.Contains(errOut, "OPEN_CONDUIT_PROFILE=ci still takes precedence") {
		t.Fatalf("use under OPEN_CONDUIT_PROFILE: %s", errOut)
	}
	delete(f.env, "OPEN_CONDUIT_PROFILE")
	if _, errOut, code := f.run("profile", "use", "--none"); code != 0 {
		t.Fatalf("use --none: %d %s", code, errOut)
	}
	if b, _ = os.ReadFile(f.cliPath()); strings.Contains(string(b), "current") {
		t.Fatalf("file after --none:\n%s", b)
	}
	if c := f.conn(); !strings.HasPrefix(c.endpoint, "unix://") {
		t.Fatalf("after --none: %+v", c)
	}
	if out, _, _ = f.run("profile", "show"); !strings.Contains(out, "no profile is in use") {
		t.Fatalf("show with none: %s", out)
	}
	for _, bad := range [][]string{{"profile", "use"}, {"profile", "use", "a", "--none"}, {"profile", "list", "x"}, {"profile", "frob"}} {
		if _, _, code := f.run(bad...); code != 2 {
			t.Errorf("%v: %d", bad, code)
		}
	}
}
