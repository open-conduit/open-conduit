package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A workspace's directory may hold the only copy of an agent's work, and a
// check that says it isn't the lease's workspace any more doesn't say the
// work is worthless. So making a workspace never deletes what is at its path:
// it moves it to <state>/moved/<ref>-<time>, whole, and writes what the lease
// said about it to a .json file beside it. Reconcile reports it as set_aside
// until an operator, who recovers from it by hand, deletes it.

var asideName = regexp.MustCompile(`^((shared|work|fresh|clone)-[0-9a-f]{32})-[0-9]+$`)

// aside is a workspace that was set aside.
type aside struct{ ref, mode, path string }

func (p *Provider) asideDir() string { return filepath.Join(p.o.StateDir, "moved") }

// setAsides lists the workspaces set aside. The directories themselves are
// the record, so deleting one is all an operator has to do.
func (p *Provider) setAsides() ([]aside, error) {
	entries, err := os.ReadDir(p.asideDir())
	if err != nil {
		return nil, unlessMissing(err)
	}
	var out []aside
	for _, e := range entries {
		if m := asideName.FindStringSubmatch(e.Name()); m != nil && e.IsDir() {
			out = append(out, aside{ref: m[1], mode: m[2], path: filepath.Join(p.asideDir(), e.Name())})
		}
	}
	return out, nil
}

// reusable reports whether an existing lease's workspace is still the one it
// made, reattaching one that moved with the state directory. One the ledger
// can't say was finished never is, whatever git finds there. An error means
// that couldn't be found out: the workspace is left as it is, and the
// acquisition fails to be tried again.
func (p *Provider) reusable(ctx context.Context, mode, checkout string, ok bool, l *lease) (bool, error) {
	if !ok || l.Path == "" || !l.whole() {
		return false, nil
	}
	var valid bool
	var err error
	if l.moved {
		valid, err = p.reattach(ctx, checkout, l)
	} else {
		valid, err = p.valid(ctx, mode, checkout, l.Path)
	}
	if err != nil {
		return false, fmt.Errorf("couldn't check the workspace at %s, which was left as it is: %w", l.Path, err)
	}
	return valid, nil
}

// makeWay clears the path a new workspace of ref is made at: what is there is
// set aside, and a checkout's record of a worktree that is no longer there is
// dropped, since git makes no other at its path. l is the lease that held the
// path, when ok. Only a workspace the lease says was still being made is
// removed: no run ever had it, so nothing in it is anyone's.
func (p *Provider) makeWay(ctx context.Context, ref, mode, checkout string, ok bool, l lease, log io.Writer) error {
	if ok && l.Partial == partialMaking {
		if err := p.removeWorkspace(ctx, &l, false); err != nil {
			logf(log, "couldn't clear the workspace an earlier try left unfinished, so it is set aside: %s", firstLine(err.Error()))
		} else {
			logf(log, "cleared the workspace an earlier try left unfinished")
		}
	}
	defer p.lock("repo:" + checkout)()
	path := filepath.Join(p.o.StateDir, "workspaces", ref)
	there, err := present(path)
	if err != nil {
		return err
	}
	if there {
		if !ok {
			l = lease{Ref: ref, Mode: mode, Checkout: checkout}
		}
		l.Path = path
		if err := p.setAside(ctx, checkout, l, log); err != nil {
			return fmt.Errorf("couldn't set aside what is at %s: %w", path, err)
		}
	}
	if mode == ModeClone {
		return nil
	}
	return p.forget(ctx, checkout, path)
}

// setAside moves what is at a lease's path out of the way and records it. An
// empty directory is just removed.
func (p *Provider) setAside(ctx context.Context, checkout string, l lease, log io.Writer) error {
	// Remove fails on a directory that holds anything.
	if info, err := os.Lstat(l.Path); err != nil {
		return err
	} else if info.IsDir() && os.Remove(l.Path) == nil {
		return nil
	}
	reason := ""
	if l.Mode == ModeClone {
		if why, err := notOwn(l.Path); err == nil && why != "" {
			reason = " (" + why + ")"
		}
	}
	if err := os.MkdirAll(p.asideDir(), 0o700); err != nil {
		return err
	}
	to := filepath.Join(p.asideDir(), fmt.Sprintf("%s-%d", l.Ref, p.o.Now().UnixNano()))
	if has, err := present(to); err != nil {
		return err
	} else if has {
		return fmt.Errorf("%s is already there", to)
	}
	if err := os.Rename(l.Path, to); err != nil {
		return err
	}
	logf(log, "what was at %s is no longer this lease's workspace%s; kept it at %s", l.Path, reason, to)
	l.State, l.Code, l.UpdatedAt = stateSetAside, stateSetAside, p.o.Now().UTC()
	l.Path = to
	b, err := json.MarshalIndent(l, "", "  ")
	if err == nil {
		err = os.WriteFile(to+".json", append(b, '\n'), 0o600)
	}
	if err != nil {
		logf(log, "couldn't write what the lease said about it: %s", err)
	}
	// A worktree of another checkout (the config names a new one) still works
	// where it now is once that checkout knows, which keeps its prune from
	// dropping the worktree's record.
	if l.Mode != ModeClone && l.Checkout != "" && l.Checkout != checkout {
		ctx, cancel := afterwards(ctx)
		defer cancel()
		_, _ = p.git(ctx, to, "worktree", "repair")
	}
	return nil
}

// forget drops a checkout's record of the worktree at path, where there is
// nothing any more. Commits only its detached HEAD had are first given a ref,
// so git doesn't collect them.
func (p *Provider) forget(ctx context.Context, checkout, path string) error {
	known, head, err := p.worktreeAt(ctx, checkout, path)
	if err != nil || !known {
		return err
	}
	if head != "" {
		if err := p.keepCommits(ctx, checkout, head, filepath.Base(path)); err != nil {
			return err
		}
	}
	// Forced twice, since git locks a worktree while it makes one: a record
	// cut off then stays locked, and git makes no other at its path.
	_, err = p.git(ctx, checkout, "worktree", "remove", "--force", "--force", path)
	return err
}

// worktreeAt is a checkout's record of the worktree at path: whether it has
// one, and the commit its HEAD is detached at, "" when it is on a branch or, cut
// off while git made it, at none yet (all zeros). The worktree itself needn't be
// whole, or there.
func (p *Provider) worktreeAt(ctx context.Context, checkout, path string) (known bool, detached string, err error) {
	// git lists the path it resolved when it made the worktree.
	listed := path
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		listed = filepath.Join(dir, filepath.Base(path))
	}
	out, err := p.git(ctx, checkout, "worktree", "list", "--porcelain")
	if err != nil {
		return false, "", err
	}
	for _, record := range strings.Split(out, "\n\n") {
		lines := strings.Split(record, "\n")
		if lines[0] != "worktree "+listed {
			continue
		}
		if slices.Contains(lines, "detached") {
			for _, line := range lines {
				if head, ok := strings.CutPrefix(line, "HEAD "); ok && strings.Trim(head, "0") != "" {
					detached = head
				}
			}
		}
		return true, detached, nil
	}
	return false, "", nil
}

// keepCommits gives head a ref in the checkout, refs/open-conduit/kept/<ref>-
// <time>, when it has commits no branch or tag has.
func (p *Provider) keepCommits(ctx context.Context, checkout, head, ref string) error {
	if lost, err := p.lacks(ctx, checkout, head); err != nil || !lost {
		return err
	}
	_, err := p.git(ctx, checkout, "update-ref", fmt.Sprintf("refs/open-conduit/kept/%s-%d", ref, p.o.Now().UnixNano()), head)
	return err
}

// detachedBranch is the checkout's branch for commits a detached HEAD had in
// the workspace ref.
func detachedBranch(ref string) string { return "detached-" + ref }

// saveDetached keeps the commits only a worktree's detached HEAD has when the
// worktree goes, on the checkout's detached-<ref>. Its branches are the
// checkout's and stay. An error means git couldn't say or the commits couldn't
// be kept, so the worktree must stay.
func (p *Provider) saveDetached(ctx context.Context, l lease) error {
	// The commits are the checkout's own, so they went if it did.
	if has, err := present(l.Checkout); err != nil || !has {
		return err
	}
	_, head, err := p.worktreeAt(ctx, l.Checkout, l.Path)
	if err != nil || head == "" {
		return unlessNotRepository(err)
	}
	if lost, err := p.lacks(ctx, l.Checkout, head); err != nil || !lost {
		return err
	}
	_, err = p.git(ctx, l.Checkout, "branch", "--no-track", detachedBranch(l.Ref), head)
	return err
}

// undoMove puts a worktree back at from when `git worktree move` failed after
// it had renamed the directory, so its own lease still finds it.
func (p *Provider) undoMove(ctx context.Context, checkout, from, to string) error {
	if there, err := present(from); err != nil || there {
		return err
	}
	if there, err := present(to); err != nil || !there {
		return err
	}
	if err := os.Rename(to, from); err != nil {
		return errors.Join(errors.New("the workspace is left at "+to), err)
	}
	// Git may have recorded the new path before it failed.
	ctx, cancel := afterwards(ctx)
	defer cancel()
	_, _ = p.git(ctx, checkout, "worktree", "repair", from)
	return nil
}

// afterwards is a context for finishing up after ctx, which may have ended.
func afterwards(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
}
