package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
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
	src := cloneSource{url: url, pushURL: pushURL, start: start, local: local, tracking: tracking}
	if err := p.copyWhole(ctx, cfg, checkout, src, l, log); err != nil {
		return err
	}
	logf(log, "%s", done)
	return nil
}

// cloneSource is what a clone takes from its checkout: the URLs of its remote,
// what its branch starts from, and the branch of the checkout (local) or of the
// remote (tracking) that is, if any.
type cloneSource struct{ url, pushURL, start, local, tracking string }

// cloneTries is how often a clone is made when the checkout's objects move each
// time. A repack deletes what it replaced at its end, which a second try can
// still run into.
const cloneTries = 3

// copyWhole makes the clone, again if the checkout's objects moved while they
// were copied. Git copies the files one by one, so a repack there, which the
// operator or an agent in a worktree can start at any time, may delete one
// before its turn and leave its objects out. Git may not notice: it only looks
// for those it needs at once. A failure with nothing moved is the checkout's
// own, and is returned as it is.
func (p *Provider) copyWhole(ctx context.Context, cfg Config, checkout string, src cloneSource, l *lease, log io.Writer) error {
	objects, err := p.git(ctx, checkout, "rev-parse", "--git-path", "objects")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(checkout, objects)
	}
	for try := 1; ; try++ {
		before := filesIn(objects)
		err := p.copyCheckout(ctx, cfg, checkout, src, l)
		if err != nil && !answered(err) {
			return err
		}
		if !anyGone(before) && !copyMissed(err) {
			return err
		}
		if err == nil {
			if err = p.gitCheck(ctx, l.Path, "rev-list", "--objects", "--quiet", "--all"); err == nil || !answered(err) {
				return err
			}
		}
		if try == cloneTries {
			return err
		}
		logf(log, "the checkout's objects moved while they were copied, so the clone is made again: %s", firstLine(err.Error()))
		if err := os.RemoveAll(l.Path); err != nil {
			return err
		}
	}
}

// filesIn lists the files under root. What can't be read is left out: git says
// what is wrong with it.
func filesIn(root string) []string {
	var files []string
	_ = filepath.WalkDir(root, func(at string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, at)
		}
		return nil
	})
	return files
}

// anyGone reports whether one of files is no longer there.
func anyGone(files []string) bool {
	return slices.ContainsFunc(files, func(at string) bool {
		_, err := os.Lstat(at)
		return errors.Is(err, fs.ErrNotExist)
	})
}

// copyMissed reports whether err is git clone finding a file gone that it was
// to copy. It may have come and gone since filesIn looked, as a pack being
// written does.
func copyMissed(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "git clone:") && strings.Contains(err.Error(), "No such file or directory")
}

// copyCheckout makes the clone at the lease's path, on its branch.
func (p *Provider) copyCheckout(ctx context.Context, cfg Config, checkout string, src cloneSource, l *lease) error {
	if _, err := p.git(ctx, checkout, "clone", "-q", "--no-hardlinks", "--no-checkout", "--origin", cfg.Remote, "--", checkout, l.Path); err != nil {
		return err
	}
	// The clone's remote names the checkout; point it at the real remote and
	// take the checkout's view of that remote instead of its local branches.
	initial, _ := p.git(ctx, l.Path, "symbolic-ref", "-q", "--short", "HEAD")
	if _, err := p.git(ctx, l.Path, "remote", "remove", cfg.Remote); err != nil {
		return err
	}
	if src.url != "" {
		if _, err := p.git(ctx, l.Path, "remote", "add", cfg.Remote, src.url); err != nil {
			return err
		}
		if src.pushURL != "" {
			if _, err := p.git(ctx, l.Path, "remote", "set-url", "--push", cfg.Remote, src.pushURL); err != nil {
				return err
			}
		}
	}
	refspecs := []string{"+refs/remotes/" + cfg.Remote + "/*:refs/remotes/" + cfg.Remote + "/*", "+refs/tags/*:refs/tags/*"}
	if src.local != "" {
		refspecs = append(refspecs, "+refs/heads/"+src.local+":refs/heads/"+src.local)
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
	args := []string{"checkout", "-q", "--no-track", "-b", l.Branch, src.start}
	if src.local == l.Branch {
		args = []string{"checkout", "-q", l.Branch}
	}
	if _, err := p.git(ctx, l.Path, args...); err != nil {
		return err
	}
	if src.tracking != "" {
		_, _ = p.git(ctx, l.Path, "branch", "-q", "--set-upstream-to", src.tracking)
	} else if src.url != "" {
		// A new branch's upstream is set now, as a first `git push -u`
		// would: a sandbox keeps the clone's config read-only (B09), so the
		// push can't record it later.
		_, _ = p.git(ctx, l.Path, "config", "branch."+l.Branch+".remote", cfg.Remote)
		_, _ = p.git(ctx, l.Path, "config", "branch."+l.Branch+".merge", "refs/heads/"+l.Branch)
	}
	if initial != "" && initial != l.Branch && initial != src.local {
		_, _ = p.git(ctx, l.Path, "branch", "-q", "-D", initial)
	}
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
// when it is one or nothing is there. It and its .git must be directories, and
// what is in .git the clone's: with a commondir file, alternates, or a link
// among its objects or refs, git takes another repository's commits for this
// one's. siteOwn is the same check at a site. It asks the file system and not
// git, which would follow what it is to find. An error means the file system
// couldn't say.
func notOwn(path string) (string, error) {
	info, err := os.Lstat(path)
	switch {
	case err != nil:
		return "", unlessMissing(err)
	case info.Mode()&fs.ModeSymlink != 0:
		return "it is a link", nil
	case !info.IsDir():
		return "it is not a directory", nil
	}
	dir := filepath.Join(path, ".git")
	info, err = os.Lstat(dir)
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
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		var why string
		var err error
		at, link := filepath.Join(dir, e.Name()), e.Type()&fs.ModeSymlink != 0
		switch {
		case sameName(e.Name(), "commondir"):
			why = "its .git has a commondir file"
		case link && (sameName(e.Name(), "HEAD") || sameName(e.Name(), "packed-refs")):
			why = "its .git has a link for its " + e.Name()
		case sameName(e.Name(), "objects"):
			why, err = notOwnWithin(at, "objects")
		// A repository keeps its refs in one or the other.
		case sameName(e.Name(), "refs"), sameName(e.Name(), "reftable"):
			why, err = notOwnWithin(at, "refs")
		}
		if why != "" || err != nil {
			return why, err
		}
	}
	return "", nil
}

// notOwnWithin is notOwn for the directory at root, which holds a clone's
// objects or refs (what).
func notOwnWithin(root, what string) (string, error) {
	var why string
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil // Git packed it meanwhile.
		case err != nil:
			return err
		case d.Type()&fs.ModeSymlink != 0:
			why = "its .git has a link among its " + what
		case what == "objects" && sameName(d.Name(), "alternates"):
			why = "its .git borrows objects through alternates"
		default:
			return nil
		}
		return filepath.SkipAll
	})
	return why, err
}

// sameName reports whether some disk opens a file listed as name when git asks
// for want: a Mac's ignores letter case, and an older one's (HFS+) characters
// that don't show too. It says the same on every disk, since nothing of git's
// own has these names spelled another way.
func sameName(name, want string) bool {
	return strings.EqualFold(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name), want)
}

// unsavableError is a clone with commits that can't be saved, now or later:
// it is no longer a repository of its own (keptNotOwn), and nothing was read
// from it, or git can't read them there (keptUnreadable), and what it can read
// was saved.
type unsavableError struct{ code, why string }

func (e *unsavableError) Error() string {
	if e.code == keptNotOwn {
		return "the clone is no longer a repository of its own: " + e.why
	}
	return "git can't read all of the clone: " + e.why
}

// signOfDamage is a line in which git says that an object or a ref is missing or
// damaged. A file it was kept from it can report in the same words (readable).
var signOfDamage = regexp.MustCompile(`^(?:error|fatal|warning): (?:` + strings.Join([]string{
	`object file .+ is empty`,
	`(?:loose|packed) object .+ is corrupt`,
	`inflate: data stream error.*`,
	`unable to unpack [0-9a-f]+ header`,
	`unable to read [0-9a-f]+`,
	`unknown object type \d+ at offset \d+ in .+`,
	`packfile .+ does not match index`,
	`file .+ is far too short to be a packfile`,
	`index file .+ is too small`,
	`bad (?:tree )?object .+`,
	`git show-ref: bad ref .+`,
	`Could not read [0-9a-f]+`,
	`Failed to traverse parents of commit [0-9a-f]+`,
	`ignoring broken ref .+`,
}, "|") + `)$`)

// damaged reports whether what git wrote says that commits are past reading:
// each line of it does. One that says anything else, of a format this git
// doesn't know or a machine short of memory, may be the reason for the rest,
// and can be put right.
func damaged(said string) bool {
	found := false
	for _, line := range strings.Split(strings.TrimSpace(said), "\n") {
		if signOfDamage.MatchString(line) {
			found = true
		} else if line != "error: pack-objects died" { // Of what it said before.
			return false
		}
	}
	return found
}

// unreadable is err, which a git command in a clone failed with, as an
// unsavableError when git says why the commits are past reading.
func unreadable(err error) error {
	var e *gitError
	if !errors.As(err, &e) || e.code < 0 || !damaged(e.said) {
		return err
	}
	return &unsavableError{keptUnreadable, firstLine(err.Error())}
}

// readable makes sure every file in the .git at dir can be opened. Git may say
// no more of a pack it isn't allowed to open than that its commits are bad.
func readable(dir string) error {
	return filepath.WalkDir(dir, func(at string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return unlessMissing(err)
		}
		f, err := os.Open(at)
		if err != nil {
			return unlessMissing(err)
		}
		return f.Close()
	})
}

// mend puts back what the .git at dir must have for git to take it for a
// repository, so that the branches that are left can be saved, and returns
// what was missing. HEAD is put on branch.
func mend(dir, branch string) ([]string, error) {
	var missing []string
	for _, name := range []string{"objects", "refs"} {
		if has, err := present(filepath.Join(dir, name)); err != nil {
			return nil, err
		} else if !has {
			missing = append(missing, "its .git has no "+name)
			if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
				return nil, err
			}
		}
	}
	head := filepath.Join(dir, "HEAD")
	info, err := os.Lstat(head)
	if unlessMissing(err) != nil {
		return nil, err
	}
	if err != nil || info.Mode().IsRegular() && info.Size() == 0 {
		missing = append(missing, "its .git has no HEAD")
		if err := os.WriteFile(head, []byte("ref: refs/heads/"+branch+"\n"), 0o644); err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// retainUnsavable retains a clone with commits that can't be saved, and logs
// which and why. Only once that retention is over is it removed.
func (p *Provider) retainUnsavable(l *lease, e *unsavableError, retain func(string) error) error {
	if err := retain(e.code); err != nil {
		return err
	}
	what := fmt.Sprintf("the clone of work %s is no longer a repository of its own (%s), so its commits aren't saved", l.Owner.WorkID, e.why)
	if e.code == keptUnreadable {
		what = fmt.Sprintf("git can't read all of the clone of work %s (%s), so only the commits it can read are saved", l.Owner.WorkID, e.why)
	}
	p.o.Log(fmt.Sprintf("%s; it is kept at %s until %s, then removed", what, l.Path, l.RetainUntil.Format(time.RFC3339)))
	return nil
}

func isClone(l lease) bool {
	return l.Mode == ModeClone || strings.HasPrefix(l.Ref, ModeClone+"-")
}

// saveClone keeps what was committed in a clone when the clone goes: the
// commits no remote-tracking branch has, on any of its branches or on a
// detached HEAD, are fetched into the checkout. Nil means nothing is lost by
// removing the clone. An unsavableError means that what is lost can't be
// helped, which takes git's word that it is missing or damaged. Any other error
// may be put right, by whoever has the checkout or the machine, so the clone
// must stay.
func (p *Provider) saveClone(ctx context.Context, l lease) error {
	if why, err := notOwn(l.Path); err != nil {
		return err
	} else if why != "" {
		return &unsavableError{keptNotOwn, why}
	}
	if l.Checkout == "" {
		return nil
	}
	// Without a git directory there are no commits to keep.
	dir := filepath.Join(l.Path, ".git")
	if has, err := present(dir); err != nil || !has {
		return err
	}
	lost, err := mend(dir, l.Branch)
	if err != nil {
		return err
	}
	// A branch that can't be saved doesn't keep the others from it.
	var refused []error
	failed := func(err error) {
		if e := (*unsavableError)(nil); errors.As(err, &e) {
			lost = append(lost, e.why)
		} else if err != nil {
			refused = append(refused, err)
		}
	}
	err = p.saveBranch(ctx, l)
	if gitSilent(err) {
		return err
	}
	failed(err)
	// The checkout's branch with the name of any other is someone else's, so
	// each goes to <branch>-<ref>, and a detached HEAD to detached-<ref>. No
	// refspec forces: what an earlier removal saved there isn't replaced.
	var refspecs []string
	out, err := p.git(ctx, l.Path, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads")
	failed(unreadable(err))
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		commit, ref, _ := strings.Cut(line, " ")
		if !strings.HasPrefix(ref, "refs/heads/") {
			// A warning, of a branch git can't read.
			failed(unreadable(&gitError{msg: "git for-each-ref: " + line, said: line}))
			continue
		}
		if ref == "refs/heads/"+l.Branch {
			continue
		}
		if has, err := p.onlyInClone(ctx, l, commit); err != nil {
			failed(err)
		} else if has {
			refspecs = append(refspecs, ref+":"+ref+"-"+l.Ref)
		}
	}
	// HEAD has commits of its own only when it is on no branch.
	head, err := p.git(ctx, l.Path, "rev-parse", "-q", "--verify", "HEAD")
	if err == nil {
		has, err := p.onlyInClone(ctx, l, head, "--branches")
		if has {
			refspecs = append(refspecs, "HEAD:refs/heads/"+detachedBranch(l.Ref))
		}
		failed(err)
	} else if !saysNo(err, 1) { // That it has no commit yet.
		failed(unreadable(err))
	}
	if len(refspecs) > 0 {
		// Git takes all or none, so only when it won't is each tried alone.
		if err := p.fetchFromClone(ctx, l, refspecs...); gitSilent(err) {
			failed(err)
		} else if err != nil {
			for _, refspec := range refspecs {
				failed(p.saveRef(ctx, l, refspec))
			}
		}
	}
	if len(refused) > 0 {
		return errors.Join(refused...)
	}
	if len(lost) == 0 {
		return nil
	}
	if err := readable(dir); err != nil {
		return err
	}
	return &unsavableError{keptUnreadable, strings.Join(lost, "; ")}
}

// saveBranch keeps the Work's own branch, as a worktree's is kept: in the
// checkout's branch of that name, or, when that can't take it (it has moved
// on, or is checked out), in <branch>-<ref>.
func (p *Provider) saveBranch(ctx context.Context, l lease) error {
	src := "refs/heads/" + l.Branch
	if has, err := p.refExists(ctx, l.Path, src); err != nil || !has {
		return unreadable(err)
	}
	// One git can't count is saved, or found to be unreadable, all the same.
	if n, err := p.countCommits(ctx, l.Path, src, "--not", "--remotes"); gitSilent(err) || err == nil && n == 0 {
		return err
	}
	return p.saveRef(ctx, l, src+":"+src, "+"+src+":"+src+"-"+l.Ref)
}

// saveRef fetches one ref of a clone into the checkout, by the first of the
// refspecs, all of that ref, that it takes. When it takes none, the error is
// an unsavableError if the clone can't give the ref's commits to anyone.
func (p *Provider) saveRef(ctx context.Context, l lease, refspecs ...string) error {
	var err error
	for _, refspec := range refspecs {
		if err = p.fetchFromClone(ctx, l, refspec); err == nil || gitSilent(err) {
			return err
		}
	}
	src, _, _ := strings.Cut(strings.TrimPrefix(refspecs[0], "+"), ":")
	if why := p.gives(ctx, l.Path, src); why != nil {
		return why
	}
	return err
}

// gives reports whether the clone at dir can give the commits only its ref src
// has, by packing them for no one, as it would for a fetch. It tells a clone
// that is broken from a checkout that won't take them.
func (p *Provider) gives(ctx context.Context, dir, src string) error {
	err := p.gitCheck(ctx, dir, "bundle", "create", "-", src, "--not", "--remotes")
	if err != nil && !gitSilent(err) {
		// It may be a remote-tracking branch that can't be read.
		err = p.gitCheck(ctx, dir, "bundle", "create", "-", src)
	}
	return unreadable(err)
}

// onlyInClone reports whether commit, or one it descends from, would go with
// the clone: no remote-tracking branch there has it, nor does what but selects
// (such as --branches), nor the checkout. When git can't read what is there
// to compare with, the checkout alone says.
func (p *Provider) onlyInClone(ctx context.Context, l lease, commit string, but ...string) (bool, error) {
	n, err := p.countCommits(ctx, l.Path, append([]string{commit, "--not", "--remotes"}, but...)...)
	if gitSilent(err) || err == nil && n == 0 {
		return false, err
	}
	return p.lacks(ctx, l.Checkout, commit)
}

// fetchFromClone fetches refspecs from a clone into its checkout. This git
// trusts its config, the checkout's, but the upload-pack it starts reads the
// clone's. That is this git's own, by its full path: git looks for one by name
// wherever PATH says.
func (p *Provider) fetchFromClone(ctx context.Context, l lease, refspecs ...string) error {
	git, err := exec.LookPath(p.o.Git)
	if err == nil {
		git, err = filepath.Abs(git)
	}
	if err != nil {
		return newGitError(ctx, "fetch", "", err, nil)
	}
	serve := noTransport + " '" + strings.ReplaceAll(git, "'", `'\''`) + "' upload-pack"
	_, err = p.git(ctx, l.Checkout, append([]string{"fetch", "-q", "--no-tags", "--upload-pack", serve, l.Path}, refspecs...)...)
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
