package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// identityKeys are the checkout's own commit identity and signing settings,
// carried into a clone so its commits are made as the checkout's would be.
var identityKeys = []string{"user.name", "user.email", "user.signingkey", "gpg.format", "commit.gpgsign", "tag.gpgsign"}

// createClone makes a clone workspace: a local clone of the checkout with its
// objects copied, never hardlinked (a hardlink is the checkout's own file,
// which a process that can write the clone could rewrite) or borrowed
// through alternates. Nothing in it is the checkout's, so a gc or repack in
// the checkout can't take an object away, and nothing written in it reaches
// the checkout. Its remote is the checkout's configured remote (pushes go there, with
// the operator's own credential helpers), its remote-tracking branches are
// the checkout's, and it is on the Work's branch.
func (p *Provider) createClone(ctx context.Context, cfg Config, checkout, version string, l *lease, log io.Writer) error {
	defer p.lock("repo:" + checkout)()
	var err error
	if l.Base, err = p.base(ctx, cfg, checkout); err != nil {
		return err
	}
	has, err := p.hasRemote(ctx, checkout, cfg.Remote)
	if err != nil {
		return err
	}
	var url, pushURL string
	if has {
		if _, err := p.git(ctx, checkout, "fetch", "-q", cfg.Remote); err != nil {
			if !answered(err) {
				return err
			}
			logf(log, "fetch failed, carrying on: %s", firstLine(err.Error()))
		}
		if url, err = p.setting(ctx, checkout, "remote."+cfg.Remote+".url"); err != nil {
			return err
		}
		if pushURL, err = p.setting(ctx, checkout, "remote."+cfg.Remote+".pushurl"); err != nil {
			return err
		}
		if u, pu := withoutUserinfo(url), withoutUserinfo(pushURL); u != url || pu != pushURL {
			url, pushURL = u, pu
			logf(log, "left the credentials in the remote URL out of the clone; it uses your credential helpers")
		}
	}
	from, err := p.startOf(ctx, cfg, checkout, l)
	if err != nil {
		return err
	}
	// What the branch starts from, as in createWork; local is a branch of the
	// checkout the clone needs too.
	var start, local, tracking, done string
	switch {
	case from.local:
		start, local = l.Branch, l.Branch
		done = fmt.Sprintf("cloned the checkout on its existing branch %s in %s", l.Branch, l.Path)
	case from.remote:
		start = cfg.Remote + "/" + l.Branch
		tracking = start
		done = fmt.Sprintf("cloned the checkout on %s from %s in %s", l.Branch, cfg.Remote, l.Path)
	default:
		start = cfg.Remote + "/" + l.Base
		if !from.remoteBase {
			start, local = l.Base, l.Base
		}
		if version != "" {
			if err := p.hasVersion(ctx, checkout, cfg.Remote, version); err != nil {
				return err
			}
			start = version
		}
		done = fmt.Sprintf("cloned the checkout and created %s from %s in %s", l.Branch, start, l.Path)
	}
	if err := p.roomFor(ctx, cfg, l, start); err != nil {
		return err
	}
	if _, err := p.git(ctx, checkout, "clone", "-q", "--no-hardlinks", "--no-checkout", "--origin", cfg.Remote, "--", checkout, l.Path); err != nil {
		return err
	}
	// The clone's remote names the checkout; point it at the real remote and
	// take the checkout's view of that remote instead of its local branches.
	initial, _ := p.git(ctx, l.Path, "symbolic-ref", "-q", "--short", "HEAD")
	if _, err := p.git(ctx, l.Path, "remote", "remove", cfg.Remote); err != nil {
		return err
	}
	if url != "" {
		if _, err := p.git(ctx, l.Path, "remote", "add", cfg.Remote, url); err != nil {
			return err
		}
		if pushURL != "" {
			if _, err := p.git(ctx, l.Path, "remote", "set-url", "--push", cfg.Remote, pushURL); err != nil {
				return err
			}
		}
	}
	refspecs := []string{"+refs/remotes/" + cfg.Remote + "/*:refs/remotes/" + cfg.Remote + "/*", "+refs/tags/*:refs/tags/*"}
	if local != "" {
		refspecs = append(refspecs, "+refs/heads/"+local+":refs/heads/"+local)
	}
	if _, err := p.git(ctx, l.Path, append([]string{"fetch", "-q", "--no-tags", "--update-head-ok", checkout}, refspecs...)...); err != nil {
		return err
	}
	for _, key := range identityKeys {
		v, err := p.setting(ctx, checkout, key)
		if err != nil {
			return err
		}
		if v != "" {
			if _, err := p.git(ctx, l.Path, "config", key, v); err != nil {
				return err
			}
		}
	}
	args := []string{"checkout", "-q", "--no-track", "-b", l.Branch, start}
	if local == l.Branch {
		args = []string{"checkout", "-q", l.Branch}
	}
	if _, err := p.git(ctx, l.Path, args...); err != nil {
		return err
	}
	if tracking != "" {
		_, _ = p.git(ctx, l.Path, "branch", "-q", "--set-upstream-to", tracking)
	} else if url != "" {
		// A new branch's upstream is set now, as a first `git push -u`
		// would: a sandbox keeps the clone's config read-only (B09), so the
		// push can't record it later.
		_, _ = p.git(ctx, l.Path, "config", "branch."+l.Branch+".remote", cfg.Remote)
		_, _ = p.git(ctx, l.Path, "config", "branch."+l.Branch+".merge", "refs/heads/"+l.Branch)
	}
	if initial != "" && initial != l.Branch && initial != local {
		_, _ = p.git(ctx, l.Path, "branch", "-q", "-D", initial)
	}
	logf(log, "%s", done)
	return nil
}

// withoutUserinfo drops a token or password embedded in a remote URL.
func withoutUserinfo(url string) string { return credentialURL.ReplaceAllString(url, "${1}") }

// validClone reports whether path is a clone that can be used again: the root
// of its work tree, and a repository of its own (notOwn). An error means that
// couldn't be found out.
func (p *Provider) validClone(ctx context.Context, path string) (bool, error) {
	// Both are asked before git, which gives no answer where there is no
	// directory, or where .git is a file that leads nowhere.
	if there, err := present(path); err != nil || !there {
		return false, err
	}
	if why, err := notOwn(path); err != nil || why != "" {
		return false, err
	}
	if _, err := p.toplevel(ctx, path); err != nil {
		return false, unlessNotRepository(err)
	}
	return true, nil
}

// notOwn says why the clone at path is no longer a repository of its own, ""
// when it is one or nothing is there. Its .git must be a directory, and what
// is in it the clone's: with a commondir file, alternates or a link among its
// objects, git takes another repository's commits for this one's. siteOwn is
// the same check at a site. It asks the file system and not git, which would
// follow what it is to find. An error means the file system couldn't say.
func notOwn(path string) (string, error) {
	dir := filepath.Join(path, ".git")
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if entries, err := os.ReadDir(path); err != nil || len(entries) == 0 {
			return "", unlessMissing(err)
		}
		return "it has no .git", nil
	case err != nil:
		return "", err
	case !info.IsDir():
		return "its .git is not a directory", nil
	}
	if has, err := present(filepath.Join(dir, "commondir")); err != nil {
		return "", err
	} else if has {
		return "its .git has a commondir file", nil
	}
	var why string
	objects := filepath.Join(dir, "objects")
	err = filepath.WalkDir(objects, func(at string, d fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil // Git packed it meanwhile.
		case err != nil:
			return err
		case d.Type()&fs.ModeSymlink != 0:
			why = "its .git has a link among its objects"
		case at == filepath.Join(objects, "info", "alternates"):
			why = "its .git borrows objects through alternates"
		default:
			return nil
		}
		return filepath.SkipAll
	})
	return why, err
}

// notOwnError is a clone nothing is saved from, since it is no longer a
// repository of its own.
type notOwnError struct{ why string }

func (e *notOwnError) Error() string {
	return "the clone is no longer a repository of its own: " + e.why
}

// retainNotOwn retains a clone nothing can be saved from, and logs which and
// why. Only once that retention is over is it removed.
func (p *Provider) retainNotOwn(l *lease, why string, retain func(string) error) error {
	if err := retain(keptNotOwn); err != nil {
		return err
	}
	p.o.Log(fmt.Sprintf("the clone of work %s is no longer a repository of its own (%s), so its commits aren't saved; it is kept at %s until %s, then removed", l.Owner.WorkID, why, l.Path, l.RetainUntil.Format(time.RFC3339)))
	return nil
}

func isClone(l lease) bool {
	return l.Mode == ModeClone || strings.HasPrefix(l.Ref, ModeClone+"-")
}

// saveClone keeps what was committed in a clone when the clone goes: the
// commits no remote-tracking branch has, on any of its branches or on a
// detached HEAD, are fetched into the checkout. Nil means nothing is lost by
// removing the clone: an error, that git couldn't say or the commits couldn't
// be kept, so the clone must stay. It is a notOwnError when what is there is
// no longer the clone's own, and nothing was read from it.
func (p *Provider) saveClone(ctx context.Context, l lease) error {
	if why, err := notOwn(l.Path); err != nil {
		return err
	} else if why != "" {
		return &notOwnError{why}
	}
	if l.Checkout == "" {
		return nil
	}
	// Without a git directory there are no commits to keep.
	if has, err := present(filepath.Join(l.Path, ".git")); err != nil || !has {
		return err
	}
	if err := p.saveBranch(ctx, l); err != nil {
		return err
	}
	// The checkout's branch with the name of any other is someone else's, so
	// each goes to <branch>-<ref>, and a detached HEAD to detached-<ref>. No
	// refspec forces: what an earlier removal saved there isn't replaced.
	var refspecs []string
	out, err := p.git(ctx, l.Path, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		commit, ref, _ := strings.Cut(line, " ")
		if !strings.HasPrefix(ref, "refs/heads/") {
			// A warning, of a branch git can't read.
			return fmt.Errorf("git for-each-ref: %s", firstLine(line))
		}
		if ref == "refs/heads/"+l.Branch {
			continue
		}
		if lost, err := p.onlyInClone(ctx, l, commit); err != nil {
			return err
		} else if lost {
			refspecs = append(refspecs, ref+":"+ref+"-"+l.Ref)
		}
	}
	// HEAD has commits of its own only when it is on no branch.
	head, err := p.git(ctx, l.Path, "rev-parse", "-q", "--verify", "HEAD")
	if err == nil {
		var lost bool
		if lost, err = p.onlyInClone(ctx, l, head, "--branches"); lost {
			refspecs = append(refspecs, "HEAD:refs/heads/"+detachedBranch(l.Ref))
		}
	} else if saysNo(err, 1) {
		err = nil // It has no commit yet.
	}
	if err != nil || len(refspecs) == 0 {
		return err
	}
	return p.fetchFromClone(ctx, l, refspecs...)
}

// saveBranch keeps the Work's own branch, as a worktree's is kept: in the
// checkout's branch of that name, or, when that can't take it (it has moved
// on, or is checked out), in <branch>-<ref>.
func (p *Provider) saveBranch(ctx context.Context, l lease) error {
	src := "refs/heads/" + l.Branch
	if has, err := p.refExists(ctx, l.Path, src); err != nil || !has {
		return err
	}
	if n, err := p.countCommits(ctx, l.Path, src, "--not", "--remotes"); err != nil || n == 0 {
		return err
	}
	if err := p.fetchFromClone(ctx, l, src+":"+src); err == nil || !answered(err) {
		return err
	}
	return p.fetchFromClone(ctx, l, "+"+src+":"+src+"-"+l.Ref)
}

// onlyInClone reports whether commit, or one it descends from, would go with
// the clone: no remote-tracking branch there has it, nor does what but selects
// (such as --branches), nor the checkout.
func (p *Provider) onlyInClone(ctx context.Context, l lease, commit string, but ...string) (bool, error) {
	n, err := p.countCommits(ctx, l.Path, append([]string{commit, "--not", "--remotes"}, but...)...)
	if err != nil || n == 0 {
		return false, err
	}
	return p.lacks(ctx, l.Checkout, commit)
}

// fetchFromClone fetches refspecs from a clone into its checkout. This git
// trusts its config, the checkout's, but the upload-pack it starts reads the
// clone's.
func (p *Provider) fetchFromClone(ctx context.Context, l lease, refspecs ...string) error {
	_, err := p.git(ctx, l.Checkout, append([]string{"fetch", "-q", "--no-tags", "--upload-pack", noTransport + " git-upload-pack", l.Path}, refspecs...)...)
	return err
}

// cloneObjects is what a clone of the checkout adds to the workspace's disk
// besides its files: a copy of all the checkout's objects.
func (p *Provider) cloneObjects(ctx context.Context, checkout string) uint64 {
	out, err := p.git(ctx, checkout, "count-objects", "-v")
	if err != nil {
		return 0
	}
	var kib uint64
	for _, line := range strings.Split(out, "\n") {
		name, value, _ := strings.Cut(line, ": ")
		if name == "size" || name == "size-pack" {
			n, _ := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			kib += n
		}
	}
	return kib << 10
}
