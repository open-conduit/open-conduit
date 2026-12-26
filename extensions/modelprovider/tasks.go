package modelprovider

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/open-conduit/open-conduit/extension"
)

// TaskSetup is `open-conduit init <executor>` for an executor that runs a
// coding agent's CLI on this machine: a scope whose one binding does the
// tasks a person gives it by hand, in a folder. It has no connection, source
// or route, so nothing but a person starts an agent, and `open-conduit try`
// can run it before anything is connected (extension.SetupInfo.Trial).
type TaskSetup struct {
	// Executor is the binding's executor, and the setup's type.
	Executor string
	// Title is the agent's name to a person, such as Claude Code.
	Title string
	// LoginEnv is the variable that says where the CLI keeps its login when
	// that isn't the default. The binding passes the daemon's own on.
	LoginEnv string
}

var _ extension.Setup = TaskSetup{}

// TaskScope is the scope TaskSetup writes unless it is given another ID, and
// TaskBinding the binding in it.
const (
	TaskScope   = "tasks"
	TaskBinding = "agent"
)

// taskOperations are the core's own, which let the agent read what it was
// asked, wait and say how it went. There is no service to act on.
var taskOperations = []string{"read_context", "wait", "declare_outcome"}

var scopeID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

const taskSynopsis = "[--dir DIR] [--scope ID]"

// taskFlags are the setup's flags as given.
type taskFlags struct{ dir, scope string }

// set is the FlagSet that reads f, with each flag's help.
func (f *taskFlags) set() *flag.FlagSet {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.dir, "dir", "", "the folder the agent works in: a `DIR` that exists; left out, the current directory")
	fs.StringVar(&f.scope, "scope", TaskScope, "the `ID` to give the scope this adds")
	return fs
}

func (s TaskSetup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: s.Executor, Summary: "add a scope where " + s.Title + " does tasks you give it by hand, in a folder",
		Usage: taskSynopsis, Flags: extension.SetupFlags(new(taskFlags).set(), taskSynopsis), Trial: true}
}

func (s TaskSetup) Setup(_ context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	usage := func(format string, a ...any) (extension.SetupResult, error) {
		return extension.SetupResult{}, fmt.Errorf("%w: "+format, append([]any{extension.ErrSetupUsage}, a...)...)
	}
	var f taskFlags
	fs := f.set()
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return usage("init %s %s", s.Executor, taskSynopsis)
	}
	if !scopeID.MatchString(f.scope) {
		return usage("--scope must match [a-z][a-z0-9_-]*")
	}
	dir := f.dir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(host.Cwd(), dir)
	}
	dir = filepath.Clean(dir)
	if fi, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) || err == nil && !fi.IsDir() {
		return usage("--dir must be a folder that exists: %s isn't one", dir)
	} else if err != nil {
		return extension.SetupResult{}, fmt.Errorf("the folder can't be read: %w", err)
	}
	raw, err := json.Marshal(s.scope(f.scope, dir))
	if err != nil {
		return extension.SetupResult{}, err
	}
	return extension.SetupResult{Scope: raw,
		Summary: []string{
			"scope      " + f.scope,
			"agent      " + s.Title,
			"folder     " + dir,
			"may do     anything you can. It runs as you, with no sandbox, and doesn't ask first:",
			"           it can read, change and run things in that folder and outside it."},
		Next: []string{
			"open-conduit service install  run the daemon in the background",
			`open-conduit work create --scope ` + f.scope + ` --binding ` + TaskBinding + ` --title "Say what this folder is for"`,
			"open-conduit tui              watch it work",
		}}, nil
}

// scope is the scope the setup writes. The executor's own defaults decide
// everything the setup doesn't ask about.
func (s TaskSetup) scope(id, dir string) map[string]any {
	type obj = map[string]any
	return obj{"id": id, "name": "Tasks",
		"authorization": obj{"connections": []string{}, "operations": taskOperations, "read_scopes": []string{}},
		"extensions":    []any{},
		"routes":        []any{},
		"bindings": []any{obj{"name": TaskBinding, "executor": s.Executor, "requires": obj{"toolbelt": "mcp", "inject": true, "resume": true},
			"operations": taskOperations, "secret_names": []string{}, "pass_env": []string{s.LoginEnv}, "config": obj{"dir": dir}}},
		"secret_refs": obj{}}
}
