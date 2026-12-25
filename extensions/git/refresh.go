package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// lookTimeout bounds a look upstream (extension.ResourceRefresh.Look). It asks
// only which commit a branch is at, so a remote that takes longer isn't
// answering.
const lookTimeout = 5 * time.Second

// Refresh fetches the base branch, and says what its newest commit is and
// which one the owner's workspace contains (extension.ResourceRefresher).
//
// It fetches in the checkout, with the checkout's own remote and credentials,
// which moves only the remote-tracking branch. A worktree shares that branch,
// so its owner has only to merge or rebase. While a launch waits (Look) it
// only asks the remote, which takes as long however much is new.
//
// Nothing is written in a clone, whose owner fetches there too. A sandboxed
// agent can write all of its clone but the config, hooks and info, and is
// running: a link it put in place of a directory of .git would have the host
// write outside the sandbox. A clone at a site is the same, and there is no
// checkout to learn the newest commit from (refreshAtSite).
func (p *Provider) Refresh(ctx context.Context, r extension.ResourceRefresh) (extension.ResourceVersion, error) {
	ctx = withHostEnv(ctx, r.HostEnv)
	cfg, err := ParseConfig(r.Config.Data)
	if err != nil {
		return extension.ResourceVersion{}, errors.Join(extension.ErrInvalid, err)
	}
	if r.Ref == "" {
		return p.newest(ctx, cfg, r)
	}
	l, err := p.heldLease(r.Owner, r.Ref)
	if err != nil {
		return extension.ResourceVersion{}, err
	}
	if l.Site != "" {
		return p.refreshAtSite(ctx, cfg, l, r)
	}
	find := p.fetchBase
	if r.Look {
		find = p.lookBase
	}
	ref, latest, err := find(ctx, l.Checkout, l.Remote, l.Base)
	remote := strings.HasPrefix(ref, "refs/remotes/")
	if err == nil && l.Mode == ModeClone && !remote {
		err = fmt.Errorf("the checkout has no remote %s for a clone to fetch from", l.Remote)
	}
	// Read after the fetch: git finds what the workspace contains by comparing
	// it with the remote-tracking branch.
	v := extension.ResourceVersion{Snapshot: p.snapshot(ctx, l.Path, l.Remote, l.Base)}
	if err != nil {
		if ctx.Err() != nil {
			return extension.ResourceVersion{}, ctx.Err()
		}
		v.Next = "A newer version couldn't be looked for: " + firstLine(err.Error())
		return v, nil
	}
	if v.Latest = p.latest(ctx, l.Path, v.Snapshot, latest); v.Latest == "" || v.Latest == v.Snapshot {
		return v, nil
	}
	name, bring := l.Base, "It is fetched. Bring"
	if remote {
		name = l.Remote + "/" + l.Base
	}
	if l.Mode == ModeClone || r.Look && remote {
		bring = fmt.Sprintf("Run `git fetch %s %s`, then bring", l.Remote, l.Base)
	}
	v.Next = fmt.Sprintf("%s it in with `git merge %s` or `git rebase %[2]s`.", bring, name)
	return v, nil
}

// refreshAtSite is Refresh for a clone at a site. The repository can be asked
// for its newest commit only as a launch there waits: git signs in through the
// launch's toolbelt, whose socket at the site is the run's own once it has
// started, while git in the run can already fetch.
func (p *Provider) refreshAtSite(ctx context.Context, cfg Config, l lease, r extension.ResourceRefresh) (extension.ResourceVersion, error) {
	fetch := fmt.Sprintf("`git fetch %s %s`", l.Remote, l.Base)
	bring := fmt.Sprintf("bring it in with `git merge %s/%s` or `git rebase %[1]s/%[2]s`", l.Remote, l.Base)
	if r.Look && r.Site != nil && r.Site.ID() == l.Site {
		ctx, cancel := p.boundLook(ctx)
		defer cancel()
		out, err := siteRun(ctx, r.Site, lookTimeout, nil, siteScriptLook, l.Path, l.Remote, l.Base, cfg.Repository)
		if err != nil {
			return extension.ResourceVersion{}, &extension.OperationError{Code: "look_failed", Message: "the newest version couldn't be looked up: " + firstLine(err.Error())}
		}
		var v extension.ResourceVersion
		for _, line := range strings.Split(out, "\n") {
			switch k, value, _ := strings.Cut(line, "="); k {
			case "snapshot":
				v.Snapshot = value
			case "latest":
				v.Latest = value
			}
		}
		if v.Latest != v.Snapshot {
			v.Next = "Run " + fetch + ", then " + bring + "."
		}
		return v, nil
	}
	info, ok := p.lookAtSite(ctx, l)
	if !ok {
		return extension.ResourceVersion{}, &extension.OperationError{Code: "site_unavailable", Message: "the machine your clone is on didn't answer, so nothing was looked up; try again"}
	}
	return extension.ResourceVersion{Snapshot: info.snapshot, Next: "Open Conduit can't look for a newer version on the machine your clone is on, but git in your clone can. " +
		"If " + fetch + " brings anything, " + bring + ", and refresh again."}, nil
}

// boundLook is the context for one look upstream.
func (p *Provider) boundLook(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.lookBound != nil {
		return p.lookBound(ctx)
	}
	return context.WithTimeout(ctx, lookTimeout)
}

// lookBase is fetchBase that fetches nothing: it asks the remote which commit
// base is at, which the checkout may not have.
func (p *Provider) lookBase(ctx context.Context, checkout, remote, base string) (ref, commit string, err error) {
	has, err := p.hasRemote(ctx, checkout, remote)
	if err != nil {
		return "", "", err
	}
	if !has {
		ref = "refs/heads/" + base
		commit, err = p.git(ctx, checkout, "rev-parse", "--verify", "-q", ref+"^{commit}")
		return ref, commit, err
	}
	ask, cancel := p.boundLook(ctx)
	defer cancel()
	out, err := p.gitBy(ask, time.Second, checkout, "ls-remote", remote, "refs/heads/"+base)
	if err != nil {
		return "", "", err
	}
	// A transport may have written warnings beside it.
	for _, line := range strings.Split(out, "\n") {
		if id, name, _ := strings.Cut(line, "\t"); name == "refs/heads/"+base {
			return "refs/remotes/" + remote + "/" + base, id, nil
		}
	}
	return "", "", fmt.Errorf("the remote %s has no branch %s", remote, base)
}

// newest is Refresh for an owner with no workspace yet. A repository is asked
// from the site of the launch that waits, as refreshAtSite says.
func (p *Provider) newest(ctx context.Context, cfg Config, r extension.ResourceRefresh) (extension.ResourceVersion, error) {
	if cfg.Repository != "" {
		if r.Look && r.Site != nil {
			ctx, cancel := p.boundLook(ctx)
			defer cancel()
			out, err := siteRun(ctx, r.Site, lookTimeout, nil, siteScriptNewest, cfg.Repository, cfg.BaseBranch)
			if err != nil {
				return extension.ResourceVersion{}, &extension.OperationError{Code: "look_failed", Message: "the newest version couldn't be looked up: " + firstLine(err.Error())}
			}
			latest := strings.TrimSpace(out)
			return extension.ResourceVersion{Snapshot: latest, Latest: latest}, nil
		}
		return extension.ResourceVersion{}, &extension.OperationError{Code: "no_clone", Message: "the repository is cloned on the machine a run executes on, so its newest version can't be looked up while there is no clone"}
	}
	checkout, err := p.checkout(ctx, cfg)
	if err != nil {
		return extension.ResourceVersion{}, err
	}
	base, err := p.base(ctx, cfg, checkout)
	if err != nil {
		return extension.ResourceVersion{}, err
	}
	find := p.fetchBase
	if r.Look {
		find = p.lookBase
	}
	_, latest, err := find(ctx, checkout, cfg.Remote, base)
	if err != nil {
		return extension.ResourceVersion{}, &extension.OperationError{Code: "fetch_failed", Message: "the newest version couldn't be looked up: " + firstLine(err.Error())}
	}
	return extension.ResourceVersion{Snapshot: latest, Latest: latest}, nil
}

// fetchBase brings the checkout's remote-tracking branch of base up to date,
// and returns that ref and its commit. A checkout without the remote has
// nothing newer than its own base branch.
func (p *Provider) fetchBase(ctx context.Context, checkout, remote, base string) (ref, commit string, err error) {
	defer p.lock("repo:" + checkout)()
	has, err := p.hasRemote(ctx, checkout, remote)
	if err != nil {
		return "", "", err
	}
	ref = "refs/heads/" + base
	if has {
		ref = "refs/remotes/" + remote + "/" + base
		if _, err := p.git(ctx, checkout, "fetch", "-q", remote, "+refs/heads/"+base+":"+ref); err != nil {
			return "", "", err
		}
	}
	commit, err = p.git(ctx, checkout, "rev-parse", "--verify", "-q", ref+"^{commit}")
	return ref, commit, err
}

// heldLease is the lease ref of a workspace owner holds and can use, as Lookup
// hands one out. A lease in use is neither removed nor moved, so what follows
// needn't hold its lock and keep Reconcile waiting on a fetch.
func (p *Provider) heldLease(o extension.ResourceOwner, ref string) (lease, error) {
	if !refName.MatchString(ref) {
		return lease{}, extension.ErrResourceNotFound
	}
	defer p.lock(ref)()
	l, ok, err := p.load(ref)
	if err != nil {
		return lease{}, err
	}
	if !ok || !l.usableBy(o) {
		return lease{}, extension.ErrResourceNotFound
	}
	return l, nil
}

var _ extension.ResourceRefresher = (*Provider)(nil)
