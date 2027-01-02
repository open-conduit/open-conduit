package cli

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// config export and apply take the state from the data directory or a store's
// location with --offline, and never without it.
func TestConfigOffline(t *testing.T) {
	root := t.TempDir()
	type call struct {
		op, dir string
		at      StoreLocation
		data    string
		o       OfflineApply
	}
	var calls []call
	var failure error
	var problems []ConfigEntry
	var ends MovedWork
	run := func(args ...string) (string, string, int) {
		calls = nil
		var out, errOut bytes.Buffer
		e := Env{Getenv: func(k string) string {
			return map[string]string{"OPEN_CONDUIT_DATA_DIR": filepath.Join(root, "state"), "OPEN_CONDUIT_POLICY": "policy.json", "OPEN_CONDUIT_CONFIG": "config.json"}[k]
		}, Cwd: root, State: &StateOps{
			ExportConfig: func(_ context.Context, dir string, at StoreLocation) (StoredConfig, error) {
				calls = append(calls, call{op: "export", dir: dir, at: at})
				return StoredConfig{Generation: "7", Text: []byte("{}\n")}, failure
			},
			ApplyConfig: func(_ context.Context, dir string, at StoreLocation, data []byte, o OfflineApply, ending func(MovedWork)) (OfflineApplied, error) {
				ending(ends)
				calls = append(calls, call{"apply", dir, at, string(data), o})
				return OfflineApplied{Generation: "8", Hash: "h", ReplacedGeneration: "7", Problems: problems}, failure
			},
		}}
		code := RunOperator("test", "abc", args, e, &out, &errOut)
		return out.String(), errOut.String(), code
	}
	state, file := filepath.Join(root, "state"), filepath.Join(root, "stored.json")

	if out, msg, code := run("config", "export", "--offline", "stored.json"); code != 0 || !strings.Contains(out, "stored generation 7") || !reflect.DeepEqual(calls, []call{{op: "export", dir: state}}) {
		t.Fatalf("export: %d %q %q %+v", code, out, msg, calls)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the exported file: %v %v", info, err)
	}
	if _, msg, code := run("config", "export", "--offline", "stored.json"); code != 1 || !strings.Contains(msg, "exists") || len(calls) != 0 {
		t.Fatalf("export over a file: %d %q", code, msg)
	}
	at := StoreLocation{Backend: "postgres", Location: "host=db", Password: &PasswordSource{Command: "/bin/p", Args: []string{"--host", "db"}}}
	store := []string{"--database-backend", "postgres", "--database-location", "host=db", "--database-password-command", "/bin/p", "--database-password-arg", "--host", "--database-password-arg", "db"}
	if out, msg, code := run(append([]string{"config", "export", "-", "--offline"}, store...)...); code != 0 || out != "{}\n" || len(calls) != 1 || !reflect.DeepEqual(calls[0].at, at) {
		t.Fatalf("export from a location: %d %q %q %+v", code, out, msg, calls)
	}
	want := call{"apply", state, at, "{}\n", OfflineApply{ConfigPath: filepath.Join(root, "other.json"), PolicyPath: filepath.Join(root, "policy.json"), Generation: "7"}}
	if out, msg, code := run(append([]string{"config", "apply", "--offline", "stored.json", "--generation", "7", "--config", "other.json"}, store...)...); code != 0 || !strings.Contains(out, `"replaced_generation": "7"`) || !reflect.DeepEqual(calls, []call{want}) {
		t.Fatalf("apply: %d %q %q %+v", code, out, msg, calls)
	}
	if _, _, code := run("config", "apply", "stored.json", "--offline"); code != 0 || calls[0].o.ConfigPath != filepath.Join(root, "config.json") {
		t.Fatalf("apply with the default config path: %d %+v", code, calls)
	}

	// What the apply ends is said even when the publish then fails.
	ends, failure = MovedWork{Ends: []client.EndedWork{{WorkID: "work/1", ScopeID: "old", Source: "pagerduty"}}}, errors.New("held")
	if _, msg, code := run("config", "apply", "--offline", "stored.json"); code != 1 || !strings.Contains(msg, "This apply ends 1 unfinished Work") || !strings.Contains(msg, "work/1 in scope old (from pagerduty)") || strings.Index(msg, "work/1") > strings.Index(msg, "held") {
		t.Fatalf("an apply that ends Work: %d %q", code, msg)
	}
	ends, failure = MovedWork{}, nil

	problems = []ConfigEntry{{Path: "scopes/1/type", Code: "unknown_registration", Message: "not registered"}}
	if out, msg, code := run("config", "apply", "--offline", "stored.json"); code != 1 || out != "" || !strings.Contains(msg, "scopes/1/type  unknown_registration  not registered") || !strings.Contains(msg, "unchanged") {
		t.Fatalf("a document with problems: %d %q %q", code, out, msg)
	}
	problems, failure = nil, errors.New("held")
	for _, sub := range []string{"export", "apply"} {
		target := map[string]string{"export": "-", "apply": "stored.json"}[sub]
		if out, msg, code := run("config", sub, "--offline", target); code != 1 || out != "" || !strings.Contains(msg, "held") {
			t.Fatalf("%s failing: %d %q %q", sub, code, out, msg)
		}
	}
	failure = nil
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"config", "export", "--offline"}, "FILE"},
		{[]string{"config", "apply", "--offline"}, "FILE"},
		{[]string{"config", "export", "--offline", "-", "--generation", "7"}, "expected config export"},
		{[]string{"config", "apply", "--offline", "stored.json", "--database-backend", "postgres"}, "go with --database-location"},
		// Without --offline neither touches the state.
		{[]string{"config", "apply", "stored.json", "--database-location", "host=db"}, "expected config apply FILE"},
		{[]string{"config", "export", "-"}, "open-conduit: "},
	} {
		if _, msg, code := run(c.args...); code == 0 || !strings.Contains(msg, c.want) || len(calls) != 0 {
			t.Errorf("%v: %d %q %+v, want it refused with %q", c.args, code, msg, calls, c.want)
		}
	}
}

// config check lists the Work an apply would end from a stopped daemon's state,
// and is still a pass when it can't tell.
func TestConfigCheckListsEndedWork(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := 0
	var ends MovedWork
	var failure error
	run := func(args ...string) (string, string, int) {
		asked = 0
		var out, errOut bytes.Buffer
		e := Env{Getenv: func(k string) string {
			return map[string]string{"HOME": root, "OPEN_CONDUIT_CONFIG": "config.json"}[k]
		}, Cwd: root, State: &StateOps{EndsWork: func(_ context.Context, dir, path string, data []byte) (MovedWork, error) {
			asked++
			if dir != filepath.Join(root, ".local", "state", "open-conduit") || path != filepath.Join(root, "config.json") || string(data) != "{}" {
				t.Errorf("asked of %s, %s, %s", dir, path, data)
			}
			return ends, failure
		}}}
		code := RunOperator("test", "abc", args, e, &out, &errOut)
		return out.String(), errOut.String(), code
	}
	if out, msg, code := run("config", "check"); code != 0 || out != "valid\n" || msg != "" || asked != 1 {
		t.Fatalf("nothing ends: %d %q %q, asked %d times", code, out, msg, asked)
	}
	ends.Ends = []client.EndedWork{{WorkID: "work/1", ScopeID: "old", Source: "pagerduty"}}
	if out, msg, code := run("config", "check"); code != 0 || out != "valid\n" || !strings.Contains(msg, "Applying this config ends 1 unfinished Work") || !strings.Contains(msg, "work/1 in scope old (from pagerduty)") {
		t.Fatalf("one Work ends: %d %q %q", code, out, msg)
	}
	ends = MovedWork{Unheard: []client.UnheardWork{{WorkID: "work/2", ScopeID: "old", Source: "github/w"}}}
	if out, msg, code := run("config", "check"); code != 0 || out != "valid\n" || strings.Contains(msg, "ends") || !strings.Contains(msg, "Applying this config leaves 1 unfinished Work without news it follows") || !strings.Contains(msg, "work/2 in scope old (no longer hears from github/w)") {
		t.Fatalf("one Work is told: %d %q %q", code, out, msg)
	}
	ends, failure = MovedWork{}, errors.New("held")
	if out, msg, code := run("config", "check"); code != 0 || out != "valid\n" || !strings.Contains(msg, "could not tell which unfinished Work applying this config would end: held") {
		t.Fatalf("it can't tell: %d %q %q", code, out, msg)
	}
}

// config check is about this machine's config file, so it asks nothing of a
// daemon that a profile, a flag or the environment names, and nothing of the
// state here on that daemon's behalf. It says which command does ask.
func TestConfigCheckAsksOnlyThisMachinesDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "oc-check-") // Short enough for a socket's path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})}
	go func() { _ = server.Serve(l) }()
	t.Cleanup(func() { _ = server.Close() })

	for name, c := range map[string]struct {
		cli  string
		env  map[string]string
		args []string
	}{
		"profile":     {cli: `{"current":"there","profiles":{"there":{"endpoint":"unix://` + socket + `","token_env":"THERE_TOKEN"}}}`},
		"flag":        {args: []string{"--socket", socket}},
		"environment": {env: map[string]string{"OPEN_CONDUIT_ENDPOINT": "unix://" + socket}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newProfileFixture(t, c.cli)
			f.env["THERE_TOKEN"], f.env["OPEN_CONDUIT_TOKEN"], f.env["OPEN_CONDUIT_CONFIG"] = "oc-there", "oc-there", "config.json"
			maps.Copy(f.env, c.env)
			path := filepath.Join(f.root, "config.json")
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			requests.Store(0)
			asked := 0
			var out, errOut bytes.Buffer
			code := RunOperator("test", "abc", append(c.args, "config", "check"), Env{Getenv: func(k string) string { return f.env[k] }, Cwd: f.root,
				State: &StateOps{EndsWork: func(context.Context, string, string, []byte) (MovedWork, error) { asked++; return MovedWork{}, nil }}}, &out, &errOut)
			if n := requests.Load(); n != 0 || asked != 0 {
				t.Errorf("it asked the other daemon %d times and the state here %d times", n, asked)
			}
			if code != 0 || out.String() != "valid\n" || !strings.Contains(errOut.String(), "open-conduit config validate "+path) {
				t.Errorf("check: %d %q %q", code, out.String(), errOut.String())
			}
		})
	}
}
