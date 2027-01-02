package shell

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Name is the shell executor's registration name.
const Name = "shell"

// Extension registers the shell executor through the in-process contract
// (#357): a job, in the jobs capacity pool. Before Start (configuration
// validation) the executor validates and describes config but runs
// nothing; Start opens it with the host's state directory, artifacts and
// toolbelt.
type Extension struct {
	extension.NoWords // an attempt's output goes with the attempt (Forget)

	exec *Executor
}

// NewExtension returns the extension, its executor not yet opened.
func NewExtension() *Extension { return &Extension{exec: &Executor{}} }

var (
	_ inproc.Executing = (*Extension)(nil)
	_ inproc.Starter   = (*Extension)(nil)
	_ inproc.Checker   = (*Extension)(nil)
)

func (*Extension) Name() string { return Name }

// ConfigCheckName is what in a binding's config does nothing.
const ConfigCheckName = Name + "-config"

// Checks are shell-config (inproc.Checker), which config check runs too.
func (*Extension) Checks() []inproc.Check {
	return []inproc.Check{inproc.ConfigCheck(func(_ protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
		for _, b := range scope.Bindings {
			if b.Executor != Name || b.Inherited || b.TimeoutSeconds == 0 {
				continue
			}
			if c, err := ParseConfig(b.Config); err == nil && c.TimeoutSeconds > int64(b.TimeoutSeconds) {
				n.Add(scope.ID, "binding %s: config.timeout_seconds (%d) is never reached: a run of this binding is stopped after %d seconds; to let runs last longer, set timeout_seconds on the binding itself, beside config", b.Name, c.TimeoutSeconds, b.TimeoutSeconds)
			}
		}
	})}
}

func (x *Extension) Executors() map[string]inproc.Executor {
	return map[string]inproc.Executor{Name: {Executor: x.exec, Pool: inproc.PoolJobs, Fields: []protocol.FieldDecl{
		{Name: "command", Help: "a shell command"},
		{Name: "argv", Help: "or an argument vector"},
		{Name: "dir"},
		{Name: "env"},
		{Name: "secret_env"},
		{Name: "timeout_seconds"},
	}}}
}

func (x *Extension) Start(_ context.Context, h inproc.Host) error {
	var dir string
	if h.ExecutorDir != nil {
		dir = h.ExecutorDir(Name)
	}
	if dir == "" && h.StateDir != "" {
		dir = filepath.Join(h.StateDir, "executors", Name)
	}
	if dir == "" {
		return errors.New("shell: the host named no state directory")
	}
	return x.exec.Open(Options{StateDir: dir, Artifacts: h.Artifacts, ToolbeltDir: h.ToolbeltDir, Now: h.Now})
}
