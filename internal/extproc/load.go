package extproc

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-conduit/open-conduit/extension"
)

// Load starts a discovered extension behind its scoped service and returns
// the adapter. Options.Found and Options.Service are set from f and deps.
func Load(ctx context.Context, f Found, deps Deps, o Options) (*Remote, error) {
	svc, err := NewService(f.Manifest, deps)
	if err != nil {
		return nil, err
	}
	o.Found, o.Service = f, svc
	p, err := Start(ctx, o)
	if err != nil {
		return nil, err
	}
	return NewRemote(p, svc), nil
}

// ErrNotRunning is a call to a package that isn't running (NotRunning).
var ErrNotRunning = errors.New("extproc: extension not running")

// NotRunning stands in for a discovered extension that has no process, such
// as one whose first start failed: it declares all the manifest does, so a
// host can compose its routes, operations, gates and timers, and refuses
// every call at once. A caller sees what it would see of an extension that
// has crashed, so nothing it is asked is taken as its answer. It never
// starts a process: the extension that Load returns replaces it.
func NotRunning(f Found, deps Deps) (*Remote, error) {
	svc, err := NewService(f.Manifest, deps)
	if err != nil {
		return nil, err
	}
	name := f.Manifest.Name
	p := newProcess(Options{Found: f, Service: svc})
	p.fatal = fmt.Errorf("%w: %w", ErrNotRunning, &extension.OperationError{Code: "extension_not_running", Message: "the " + name + " extension isn't running, so this can't be done now; open-conduit doctor says why"})
	close(p.exited)
	return NewRemote(p, svc), nil
}
