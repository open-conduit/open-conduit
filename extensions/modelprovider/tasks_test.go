package modelprovider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// taskHost answers a setup's working directory and nothing else: a call of any
// other method panics, so the setup can ask, open, store and run nothing.
type taskHost struct {
	extension.SetupHost
	cwd string
}

func (h taskHost) Cwd() string { return h.cwd }

var beaver = TaskSetup{Executor: "beaver", Title: "Beaver", LoginEnv: "BEAVER_HOME"}

// The setup needs only a folder: its scope reaches no service, starts nothing
// by itself, and has one binding that runs in the folder with the core's own
// operations. What the agent may do there is said in the summary.
func TestTaskSetup(t *testing.T) {
	cwd := t.TempDir()
	sub := filepath.Join(cwd, "bees")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	info := beaver.SetupInfo()
	if info.Type != "beaver" || !info.Trial || info.FirstRun || len(info.Flags) != 2 {
		t.Fatalf("info: %+v", info)
	}
	for _, c := range []struct {
		args       []string
		scope, dir string
	}{
		{nil, "tasks", cwd},
		{[]string{"--dir", "bees", "--scope", "hive"}, "hive", sub},
		{[]string{"--dir", sub + "/"}, "tasks", sub},
	} {
		r, err := beaver.Setup(context.Background(), taskHost{cwd: cwd}, c.args)
		if err != nil {
			t.Fatalf("%q: %v", c.args, err)
		}
		var s struct {
			ID            string
			Extensions    []any
			Routes        []any
			Authorization struct{ Connections, Operations []string }
			Bindings      []struct {
				Name, Executor string
				Operations     []string
				PassEnv        []string `json:"pass_env"`
				Config         map[string]any
			}
		}
		if err := json.Unmarshal(r.Scope, &s); err != nil {
			t.Fatal(err)
		}
		if len(r.Connections)+len(s.Authorization.Connections)+len(s.Extensions)+len(s.Routes) != 0 {
			t.Errorf("%q: the scope reaches something: %s", c.args, r.Scope)
		}
		if s.ID != c.scope || len(s.Bindings) != 1 {
			t.Fatalf("%q: %s", c.args, r.Scope)
		}
		b := s.Bindings[0]
		if b.Name != TaskBinding || b.Executor != "beaver" || len(b.Config) != 1 || b.Config["dir"] != c.dir || strings.Join(b.PassEnv, ",") != "BEAVER_HOME" || strings.Join(b.Operations, ",") != "read_context,wait,declare_outcome" {
			t.Errorf("%q: binding %+v", c.args, b)
		}
		if said := strings.Join(r.Summary, "\n"); !strings.Contains(said, c.dir) || !strings.Contains(said, "no sandbox") || !strings.Contains(said, "outside it") {
			t.Errorf("%q: the summary doesn't say what the agent may do: %s", c.args, said)
		}
	}
	file := filepath.Join(cwd, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--dir", "missing"}, {"--dir", file}, {"--scope", "No"}, {"--nope"}, {"stray"}} {
		if _, err := beaver.Setup(context.Background(), taskHost{cwd: cwd}, args); !errors.Is(err, extension.ErrSetupUsage) {
			t.Errorf("%q: %v, want a usage error", args, err)
		}
	}
}
