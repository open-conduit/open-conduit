package extensiontest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFakeAntigravityTurns plays a fresh turn and a resumed one without a
// toolbelt: each records its input and arguments, starts or continues the
// conversation and gives its status as its structured output, and a launch past
// the last turn fails.
func TestFakeAntigravityTurns(t *testing.T) {
	dir := t.TempDir()
	a, err := FakeAntigravity(dir, Turn{State: "help", Summary: "asked"}, Turn{State: "finished"})
	if err != nil {
		t.Fatal(err)
	}
	if script, _ := os.ReadFile(a.Path); !strings.Contains(string(script), fakeAntigravityEnv+"=") {
		t.Fatalf("script: %s", script)
	}
	headless := []string{"--output-format", "stream-json", "--json-schema", "{}"}
	for n, tc := range []struct {
		args               []string
		input, state, used string
	}{
		{headless, "start here", "help", `"input_tokens":1`},
		{append(headless, "--conversation", "fake-conversation"), "you were answered", "finished", `"input_tokens":2`},
	} {
		var out, errOut bytes.Buffer
		if code := fakeAntigravityMain(dir, tc.args, strings.NewReader(tc.input), &out, &errOut); code != 0 {
			t.Fatalf("turn %d: %d %s", n+1, code, errOut.String())
		}
		if got := out.String(); !strings.HasPrefix(got, `{"event":"init","conversation_id":"fake-conversation",`) || !strings.Contains(got, `"state":"`+tc.state+`"`) || !strings.Contains(got, tc.used) {
			t.Fatalf("turn %d said: %s", n+1, got)
		}
	}
	if turns := a.Turns(); len(turns) != 2 || turns[0].Input != "start here" || turns[1].Input != "you were answered" {
		t.Fatalf("records: %+v", turns)
	}
	for name, args := range map[string][]string{"past the last turn": headless, "not headless": {"hello"}} {
		var out, errOut bytes.Buffer
		if code := fakeAntigravityMain(dir, args, strings.NewReader("again"), &out, &errOut); code == 0 {
			t.Fatalf("a launch %s succeeded", name)
		}
	}
	var out, errOut bytes.Buffer
	if code := fakeAntigravityMain(dir, []string{"--settings", "{}", "login", "--status"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatal("the fake isn't signed in")
	}
}

// TestAntigravityMCPFolder reads the toolbelt's server from the folder that
// has one, and finds none in another.
func TestAntigravityMCPFolder(t *testing.T) {
	folder := t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, ".agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := `{"mcpServers":{"open-conduit":{"command":"/opt/oc/os","args":["mcp"],"env":{"OS_ENDPOINT":"unix:///tmp/a.sock"},"timeoutSeconds":900}}}`
	if err := os.WriteFile(filepath.Join(folder, ".agents", "mcp_config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	s, ok, err := antigravityMCP([]string{"--add-dir", t.TempDir(), "--add-dir", folder})
	if err != nil || !ok || s.Command != "/opt/oc/os" || len(s.Args) != 1 || s.Env["OS_ENDPOINT"] != "unix:///tmp/a.sock" {
		t.Fatalf("%+v %v %v", s, ok, err)
	}
	if _, ok, _ := antigravityMCP([]string{"--add-dir", t.TempDir()}); ok {
		t.Fatal("found a server in a folder without one")
	}
}
