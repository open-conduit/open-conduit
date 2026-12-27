package git

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/open-conduit/open-conduit/extension"
)

// EraseWork removes the Work's workspaces now, whatever time they had left and
// whatever they hold: its leases', and those set aside. What was committed in
// one is the project's: it is kept in the checkout, as it is whenever a
// workspace goes, when git can read it.
func (p *Provider) EraseWork(ctx context.Context, e extension.WorkErasure) error {
	var refs []string
	for _, mode := range []string{extension.ResourceWork, ModeClone} {
		refs = append(refs, refFor(mode, extension.ResourceOwner{ScopeID: e.Scope, WorkID: e.Work}))
	}
	for _, x := range e.Executions {
		refs = append(refs, refFor(extension.ResourceFresh, extension.ResourceOwner{ScopeID: e.Scope, WorkID: e.Work, ExecutionID: x}))
	}
	var errs []error
	for _, ref := range refs {
		errs = append(errs, p.eraseLease(ctx, ref))
	}
	aside, err := p.setAsides()
	errs = append(errs, err)
	for _, a := range aside {
		if slices.Contains(refs, a.ref) {
			errs = append(errs, p.eraseAside(ctx, a))
		}
	}
	return errors.Join(errs...)
}

func (p *Provider) eraseLease(ctx context.Context, ref string) error {
	defer p.lock(ref)()
	l, ok, err := p.load(ref)
	if err != nil {
		return err
	}
	if !ok {
		return os.RemoveAll(filepath.Join(p.o.StateDir, "workspaces", ref))
	}
	if l.Site != "" {
		var report extension.ResourceReport
		if err := p.removeLeaseAtSite(ctx, &l, true, func(string) error { return nil }, &report); err != nil {
			return err
		}
		return unlessMissing(p.drop(ref)) // a site that has gone took the workspace with it
	}
	err = p.removeWorkspace(ctx, &l, true)
	if lost := (*unsavableError)(nil); errors.As(err, &lost) {
		err = p.removeWorkspace(ctx, &l, false)
	}
	if err != nil {
		return err
	}
	return p.drop(ref)
}

func (p *Provider) eraseAside(ctx context.Context, a aside) error {
	p.stopWithin(a.path)
	var l lease
	if b, err := os.ReadFile(a.path + ".json"); err == nil && json.Unmarshal(b, &l) == nil && a.mode != ModeClone && exists(l.Checkout) {
		defer p.lock("repo:" + l.Checkout)()
		_ = p.forget(ctx, l.Checkout, a.path)
	}
	return errors.Join(os.RemoveAll(a.path), unlessMissing(os.Remove(a.path+".json")))
}
