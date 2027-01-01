package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var credentialURL = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/@\s]+@`)

// redact strips URL userinfo (tokens embedded in remote URLs) from git output.
func redact(s string) string { return credentialURL.ReplaceAllString(s, "${1}[redacted]@") }

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

type hostEnvKey struct{}

// withHostEnv carries an acquisition's HostEnv to the commands it runs.
func withHostEnv(ctx context.Context, env map[string]string) context.Context {
	if len(env) == 0 {
		return ctx
	}
	return context.WithValue(ctx, hostEnvKey{}, env)
}

// environ is the provider's own environment with the acquisition's HostEnv
// (the binding's pass_env) over it, when ctx carries one.
func (p *Provider) environ(ctx context.Context) []string {
	env := p.o.Environ()
	host, _ := ctx.Value(hostEnvKey{}).(map[string]string)
	if len(host) == 0 {
		return env
	}
	out := make([]string, 0, len(env)+len(host))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := host[name]; !ok {
			out = append(out, kv)
		}
	}
	for name, value := range host {
		out = append(out, name+"="+value)
	}
	return out
}

// gitEnv is the environment of the provider's own git commands: its own
// environment and the acquisition's HostEnv without toolbelt variables, never
// prompting for credentials and with stable messages for parsing.
func (p *Provider) gitEnv(ctx context.Context) []string {
	var env []string
	for _, kv := range p.environ(ctx) {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(name), "OS_") || name == "LC_ALL" || name == "GIT_TERMINAL_PROMPT" || name == "GIT_DIR" || name == "GIT_WORK_TREE" {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
}

// git runs one git command in dir. Errors carry the redacted first line of
// output, never a configured credential. In a clone, whose config the agent
// may have written, it runs distrusted.
func (p *Provider) git(ctx context.Context, dir string, args ...string) (string, error) {
	return p.gitBy(ctx, 0, dir, args...)
}

// gitBy is git that, with a grace, doesn't wait longer than that once ctx has
// ended: a transport git started may outlive it and hold its output open.
func (p *Provider) gitBy(ctx context.Context, grace time.Duration, dir string, args ...string) (string, error) {
	cmd, err := p.gitCommand(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	cmd.WaitDelay = grace
	out, err := cmd.CombinedOutput()
	if err != nil {
		// A fetch from a path is between two directories here.
		if (args[0] == "fetch" || args[0] == "ls-remote") && !slices.ContainsFunc(args, filepath.IsAbs) {
			noteUnanswered(ctx, string(out))
		}
		return "", newGitError(ctx, args[0], string(out), err, cmd.Env)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitCheck is git for a command whose output, which may be large, says nothing
// that its success doesn't.
func (p *Provider) gitCheck(ctx context.Context, dir string, args ...string) error {
	cmd, err := p.gitCommand(ctx, dir, args...)
	if err != nil {
		return err
	}
	var said strings.Builder
	cmd.Stderr = &said
	if err := cmd.Run(); err != nil {
		return newGitError(ctx, args[0], said.String(), err, cmd.Env)
	}
	return nil
}

// attached keeps the maintenance a git command starts in the checkout, such as
// the repack after a fetch, in the foreground. By default it carries on behind
// the command, out of reach of the "repo:" lock, and deletes the files it
// replaced while a clone is copying them. It isn't turned off: a checkout that
// only the provider fetches into would never be tidied. Git before 2.47 reads
// only the first.
var attached = []string{"-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false"}

// gitCommand is one git command in dir, distrusted in a clone and attached
// anywhere else.
func (p *Provider) gitCommand(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	pre, env := []string{"-C", dir}, p.gitEnv(ctx)
	if p.inClone(dir) {
		over, err := p.distrust(ctx, dir)
		if err != nil {
			return nil, fmt.Errorf("git %s: %w", args[0], err)
		}
		transports := noTransport
		if args[0] == "fetch" {
			// Into a clone the provider is making, from the checkout.
			transports += "file"
		}
		pre, env = append(pre, over...), append(append(env, cloneDirs(dir)...), "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", transports)
		if args[0] == "status" {
			// A submodule has a config of its own, which distrust doesn't read.
			args = append([]string{"status", "--ignore-submodules=all"}, args[1:]...)
		}
		if args[0] == "rev-list" && slices.Contains(args, "--objects") {
			// It is to find what is missing (copyWhole), and would take the
			// commit-graph's word for commits that aren't there.
			pre = append(pre, "-c", "core.commitGraph=false")
		}
	} else {
		pre = append(pre, attached...)
	}
	cmd := exec.CommandContext(ctx, p.o.Git, append(pre, args...)...)
	cmd.Env = env
	return cmd, nil
}

// gitError is a git command that didn't succeed. A check that decides to
// remove something, make it again or give up must tell git's own answer
// (answered) from no answer: git was killed, was cancelled or didn't start,
// which says nothing about what was asked.
type gitError struct {
	msg string
	// said is all that git wrote, as it wrote it, for damaged to read.
	said string
	// code is git's exit code, -1 when it gave none of its own.
	code int
	// cause is what kept git from answering, nil when it answered.
	cause error
}

func newGitError(ctx context.Context, name, out string, err error, env []string) *gitError {
	msg := redact(strings.TrimSpace(out))
	if msg == "" {
		msg = err.Error()
	}
	e := &gitError{msg: fmt.Sprintf("git %s: %s%s", name, msg, authHint(msg, env)), said: out, code: -1, cause: err}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		e.cause = ctx.Err()
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		e.code, e.cause = exit.ExitCode(), nil
	}
	return e
}

func (e *gitError) Error() string { return e.msg }
func (e *gitError) Unwrap() error { return e.cause }

// answered reports whether git ran to its end, so err is its own answer.
func answered(err error) bool {
	var e *gitError
	return errors.As(err, &e) && e.code >= 0
}

// gitSilent reports whether err is git giving no answer.
func gitSilent(err error) bool {
	var e *gitError
	return errors.As(err, &e) && e.code < 0
}

// saysNo reports whether git answered a yes-or-no question with the exit
// code that means no. Any other failure is no answer to it.
func saysNo(err error, code int) bool {
	var e *gitError
	return errors.As(err, &e) && e.code == code
}

// errNotRoot is a directory that isn't the root of a git work tree.
var errNotRoot = errors.New("not the root of a git work tree")

// notRepository reports whether err is git saying there is no usable work
// tree where it was run. Git exits 128 for that and for every other fatal
// error (one that ran out of memory or files included), so only its message
// (untranslated under LC_ALL=C) tells them apart. Git 2.56 reworded the one
// for a worktree whose record is gone, from "not a git repository" to
// "gitfile does not point to a valid repository".
func notRepository(err error) bool {
	if errors.Is(err, errNotRoot) {
		return true
	}
	if !saysNo(err, 128) {
		return false
	}
	msg := err.Error()
	for _, s := range []string{"not a git repository", "must be run in a work tree", "invalid gitfile format", "no path in gitfile", "gitfile does not point to a valid repository"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return strings.Contains(msg, "cannot change to") && (strings.Contains(msg, "No such file or directory") || strings.Contains(msg, "Not a directory"))
}

// authHint says how to fix a remote git couldn't authenticate to when the
// provider's environment has no ssh agent: out of process, git sees only the
// daemon variables the binding's resource names in its pass_env.
func authHint(msg string, env []string) string {
	if !strings.Contains(msg, "Permission denied (publickey") && !strings.Contains(msg, "Could not read from remote repository") {
		return ""
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "SSH_AUTH_SOCK=") {
			return ""
		}
	}
	return " (the workspace provider has no ssh agent: name SSH_AUTH_SOCK, or what else git needs, in the binding's resource pass_env)"
}

// distrusted pins off the config that makes the provider's own git commands
// run a program: the fsmonitor, hooks (a reference-transaction or
// post-index-change hook), and automatic gc and maintenance. Filters are
// added per driver by distrust, and transports are closed by noTransport.
var distrusted = []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}

// noTransport closes every transport to git in a clone, whatever its config
// allows, so nothing there reaches core.sshCommand, core.gitProxy, a remote
// helper or the program remote.<name>.uploadpack says serves a remote. Any
// command that reads an object the clone lacks would fetch it, and so run
// one of those. GIT_NO_LAZY_FETCH stops that sooner, but a git from before
// the 2024 security releases (2.45.1, 2.39.4) ignores it. An uploadpack can't
// be overridden with -c: git keeps the first it reads, which is the clone's.
const noTransport = "GIT_ALLOW_PROTOCOL="

// cloneDirs pin a clone's git directory to its own .git, so neither a .git
// file nor a commondir file the agent wrote can point the provider's git at
// another repository's config.
func cloneDirs(dir string) []string {
	gitDir := filepath.Join(dir, ".git")
	return []string{"GIT_DIR=" + gitDir, "GIT_COMMON_DIR=" + gitDir, "GIT_WORK_TREE=" + dir}
}

// inClone reports whether dir is a clone workspace, whose config a sandboxed
// agent can write.
func (p *Provider) inClone(dir string) bool {
	return p.owned(dir) && strings.HasPrefix(filepath.Base(dir), ModeClone+"-")
}

// distrust is the -c overrides for a git command in the clone at dir:
// distrusted, plus every filter driver the repository's own config (with
// what it includes) defines, emptied so status never runs it. Reading config
// runs nothing. A driver name -c can't express makes the command fail.
func (p *Provider) distrust(ctx context.Context, dir string) ([]string, error) {
	env := append(p.gitEnv(ctx), cloneDirs(dir)...)
	cmd := exec.CommandContext(ctx, p.o.Git, "-C", dir, "config", "--show-scope", "--name-only", "--get-regexp", `^filter\.`)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		// Exit 1: no filters. Anything else leaves them unknown, and a
		// command run without turning them off could run one.
		if e := newGitError(ctx, "config", "", err, nil); !saysNo(e, 1) {
			return nil, e
		}
	}
	over := slices.Clone(distrusted)
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		scope, key, ok := strings.Cut(line, "\t")
		if !ok || scope == "global" || scope == "system" || scope == "command" {
			continue
		}
		name := strings.TrimPrefix(key, "filter.")
		if i := strings.LastIndex(name, "."); i > 0 {
			name = name[:i]
		}
		if strings.ContainsAny(name, "=\n") {
			return nil, errors.New("the clone's config names a filter that can't be turned off")
		}
		if !seen[name] {
			seen[name] = true
			for _, k := range []string{"clean", "smudge", "process"} {
				over = append(over, "-c", "filter."+name+"."+k+"=")
			}
			over = append(over, "-c", "filter."+name+".required=false")
		}
	}
	return over, nil
}

// refExists reports whether dir's repository has ref. An error means git
// couldn't say.
func (p *Provider) refExists(ctx context.Context, dir, ref string) (bool, error) {
	_, err := p.git(ctx, dir, "show-ref", "--verify", "-q", ref)
	if saysNo(err, 1) {
		return false, nil
	}
	return err == nil, err
}

// countCommits counts the commits revs select in dir's repository.
func (p *Provider) countCommits(ctx context.Context, dir string, revs ...string) (int, error) {
	out, err := p.git(ctx, dir, append([]string{"rev-list", "--count"}, revs...)...)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		return 0, fmt.Errorf("git rev-list: unexpected count %q", firstLine(out))
	}
	return n, nil
}

// lacks reports whether commit, or one it descends from, is on no branch or
// tag the checkout has, a remote's branches included.
func (p *Provider) lacks(ctx context.Context, checkout, commit string) (bool, error) {
	n, err := p.countCommits(ctx, checkout, commit, "--not", "--branches", "--tags", "--remotes")
	if answered(err) {
		return true, nil // Git fails on a commit it doesn't have.
	}
	return n > 0, err
}

// hasRemote reports whether dir's repository has remote. An error means git
// couldn't say.
func (p *Provider) hasRemote(ctx context.Context, dir, remote string) (bool, error) {
	_, err := p.git(ctx, dir, "remote", "get-url", remote)
	// Exit 2; 128 before git 2.30.
	if saysNo(err, 2) || saysNo(err, 128) && strings.Contains(err.Error(), "No such remote") {
		return false, nil
	}
	return err == nil, err
}

// setting is a config value of dir's repository, "" when it is unset.
func (p *Provider) setting(ctx context.Context, dir, key string) (string, error) {
	v, err := p.git(ctx, dir, "config", "--get", key)
	if err != nil && !answered(err) {
		return "", err
	}
	return v, nil
}

// toplevel is the canonical work-tree root of dir, or an error when dir is not
// the root of a git work tree (notRepository) or git couldn't say. It asks whether git's root and dir name the same
// directory, not whether their spellings match: on a case-insensitive or
// normalising file system a configured path may differ from the on-disk one
// in case or Unicode form and still name the root. The result is the on-disk
// spelling (onDisk), so leases and locks keyed on it agree however the path
// was written. Git's own answer can't be trusted for that: on Linux it repeats
// the caller's spelling.
func (p *Provider) toplevel(ctx context.Context, dir string) (string, error) {
	top, err := p.git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	got, err := filepath.EvalSymlinks(top)
	if err != nil {
		return "", rootError(err)
	}
	a, err := os.Stat(got)
	if err != nil {
		return "", rootError(err)
	}
	b, err := os.Stat(dir)
	if err != nil {
		return "", rootError(err)
	}
	if !os.SameFile(a, b) {
		return "", errNotRoot
	}
	return onDisk(got), nil
}

// rootError is errNotRoot for a path that isn't there, else err.
func rootError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return errNotRoot
	}
	return err
}

// onDisk respells an absolute, symlink-free path with each component's name
// as its parent directory lists it. Where a component is listed under exactly
// its name, or its parent can't be read, it is kept as written.
func onDisk(path string) string {
	vol := filepath.VolumeName(path)
	out := vol + string(filepath.Separator)
	for _, name := range strings.Split(strings.TrimLeft(path[len(vol):], `/\`), string(filepath.Separator)) {
		if name == "" {
			continue
		}
		out = filepath.Join(out, listedName(out, name))
	}
	return out
}

// listedName is the entry of parent that is name: name itself when listed so,
// else the entry naming the same file in another case or normalisation.
func listedName(parent, name string) string {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return name
	}
	for _, e := range entries {
		if e.Name() == name {
			return name
		}
	}
	want, err := os.Stat(filepath.Join(parent, name))
	if err != nil {
		return name
	}
	// Names equal but for case first; then any (a Unicode normalisation).
	for _, fold := range []bool{true, false} {
		for _, e := range entries {
			if strings.EqualFold(e.Name(), name) != fold {
				continue
			}
			if got, err := os.Stat(filepath.Join(parent, e.Name())); err == nil && os.SameFile(got, want) {
				return e.Name()
			}
		}
	}
	return name
}

// validWorktree reports whether path is a work tree of the checkout's
// repository (not some other repository that happens to live there). An
// error means git couldn't say.
func (p *Provider) validWorktree(ctx context.Context, checkout, path string) (bool, error) {
	if _, err := p.toplevel(ctx, path); err != nil {
		return false, unlessNotRepository(err)
	}
	var common [2]string
	for i, dir := range []string{path, checkout} {
		d, err := p.git(ctx, dir, "rev-parse", "--git-common-dir")
		if err != nil {
			return false, unlessNotRepository(err)
		}
		if !filepath.IsAbs(d) {
			d = filepath.Join(dir, d)
		}
		if common[i], err = filepath.EvalSymlinks(d); err != nil {
			return false, unlessMissing(err)
		}
	}
	return common[0] == common[1], nil
}

// unlessNotRepository is nil when err says there is no usable work tree,
// else err.
func unlessNotRepository(err error) error {
	if notRepository(err) {
		return nil
	}
	return err
}

// unlessMissing is nil when err says a path isn't there, else err.
func unlessMissing(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// base is the configured base branch, else the remote's HEAD, else main. An
// error means git couldn't say; a remote that can't be reached is not one.
func (p *Provider) base(ctx context.Context, cfg Config, checkout string) (string, error) {
	if cfg.BaseBranch != "" {
		return cfg.BaseBranch, nil
	}
	ref, err := p.git(ctx, checkout, "symbolic-ref", "-q", "--short", "refs/remotes/"+cfg.Remote+"/HEAD")
	if err == nil {
		if b := strings.TrimPrefix(ref, cfg.Remote+"/"); b != ref && validRef(b) {
			return b, nil
		}
	} else if !answered(err) {
		return "", err
	}
	has, err := p.hasRemote(ctx, checkout, cfg.Remote)
	if err != nil {
		return "", err
	}
	if has {
		out, err := p.git(ctx, checkout, "ls-remote", "--symref", cfg.Remote, "HEAD")
		if err != nil && !answered(err) {
			return "", err
		}
		for _, line := range strings.Split(out, "\n") {
			if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
				if b, _, _ := strings.Cut(rest, "\t"); validRef(b) {
					return b, nil
				}
			}
		}
	}
	return "main", nil
}

// Sync is how a shared checkout stood against the base branch's remote head
// when a run started in it.
type Sync struct {
	// Updated is how many commits it was fast-forwarded by.
	Updated int `json:"updated,omitempty"`
	// Behind is how many commits of the remote head it still lacks, and Stale
	// why ("on branch x", "uncommitted changes ...", "couldn't fetch ...").
	Behind int    `json:"behind,omitempty"`
	Stale  string `json:"stale,omitempty"`
}

// behind fetches the base branch and counts the remote head's commits the
// checkout lacks, changing nothing else. Without the remote there is nothing
// to compare with.
func (p *Provider) behind(ctx context.Context, checkout, remote, base string) Sync {
	var got Sync
	has, err := p.hasRemote(ctx, checkout, remote)
	if err != nil {
		got.Stale = "couldn't read the remote: " + firstLine(err.Error())
	}
	if !has {
		return got
	}
	if _, err := p.git(ctx, checkout, "fetch", "-q", remote, base); err != nil {
		got.Stale = "couldn't fetch: " + firstLine(err.Error())
	}
	head := remote + "/" + base
	has, err = p.refExists(ctx, checkout, "refs/remotes/"+head)
	if has {
		var count string
		if count, err = p.git(ctx, checkout, "rev-list", "--count", "HEAD.."+head); err == nil {
			got.Behind, _ = strconv.Atoi(count)
		}
	}
	if err != nil && got.Stale == "" {
		got.Stale = "couldn't compare with " + head + ": " + firstLine(err.Error())
	}
	return got
}

// catchUp fetches the base branch and fast-forwards the checkout when it is on
// that branch. It never resets, stashes, merges or rebases: uncommitted edits
// stay, and git refuses (reported as stale) when the update would touch one.
func (p *Provider) catchUp(ctx context.Context, checkout, remote, base string) Sync {
	got := p.behind(ctx, checkout, remote, base)
	if got.Behind == 0 || got.Stale != "" {
		return got
	}
	head := remote + "/" + base
	branch, err := p.git(ctx, checkout, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil && !answered(err) {
		got.Stale = "couldn't read the branch: " + firstLine(err.Error())
		return got
	}
	if branch != base {
		if branch == "" {
			branch = "a detached HEAD"
		}
		got.Stale = "on " + branch + ", not " + base
		return got
	}
	if _, err := p.git(ctx, checkout, "merge", "-q", "--ff-only", head); err != nil {
		switch msg := err.Error(); {
		case strings.Contains(msg, "would be overwritten"):
			got.Stale = "uncommitted changes to files the update touches"
		case strings.Contains(msg, "fast-forward") || strings.Contains(msg, "diverg"):
			got.Stale = base + " has commits " + head + " doesn't"
		default:
			got.Stale = "couldn't fast-forward: " + firstLine(msg)
		}
		return got
	}
	got.Updated, got.Behind = got.Behind, 0
	return got
}

// dirty counts uncommitted paths, so a reused workspace explains local edits.
// Files the provider copies in (such as .env) are not the run's edits. An
// error means git didn't answer.
func (p *Provider) dirty(ctx context.Context, dir string, copied []string) (int, error) {
	args := []string{"status", "--porcelain", "--", "."}
	for _, name := range copied {
		args = append(args, ":(exclude,literal)"+name)
	}
	out, err := p.git(ctx, dir, args...)
	if err != nil && !answered(err) {
		return 0, err
	}
	if out == "" {
		return 0, nil
	}
	return len(strings.Split(out, "\n")), nil
}

func (p *Provider) head(ctx context.Context, dir string) string {
	h, _ := p.git(ctx, dir, "rev-parse", "--short", "HEAD")
	return h
}

// snapshot is the version of the repository the work tree at dir holds
// (extension.Resource.Snapshot): the newest commit of the base branch's
// remote that its HEAD contains. Commits made there never move it, and
// fetching doesn't either: a merge, a rebase or a fast-forward does. A
// repository without the remote branch is compared with its own base
// branch. It is empty when git can't say.
func (p *Provider) snapshot(ctx context.Context, dir, remote, base string) string {
	ref := p.baseRef(ctx, dir, remote, base)
	if ref == "" {
		return ""
	}
	at, err := p.git(ctx, dir, "merge-base", "HEAD", ref)
	if err != nil {
		return ""
	}
	return at
}

// baseRef is the ref the work tree at dir has of the base branch: the
// remote's as it was last fetched, or its own without one. It is empty when
// there is neither or git can't say.
func (p *Provider) baseRef(ctx context.Context, dir, remote, base string) string {
	if base == "" {
		return ""
	}
	for _, ref := range []string{"refs/remotes/" + remote + "/" + base, "refs/heads/" + base} {
		if has, err := p.refExists(ctx, dir, ref); err != nil {
			return ""
		} else if has {
			return ref
		}
	}
	return ""
}

// latest is the newest version upstream for a work tree at dir that holds
// snapshot (extension.Resource.Latest): the commit newest, or snapshot itself
// when the work tree contains that. It is empty when git can't say.
func (p *Provider) latest(ctx context.Context, dir, snapshot, newest string) string {
	if snapshot == "" || newest == "" || newest == snapshot {
		return newest
	}
	// A commit git doesn't have is one the work tree doesn't contain.
	if _, err := p.git(ctx, dir, "merge-base", "--is-ancestor", newest, "HEAD"); err == nil {
		return snapshot
	} else if !answered(err) {
		return ""
	}
	return newest
}

// fetched is latest for a base branch that has just been fetched.
func (p *Provider) fetched(ctx context.Context, dir, remote, base, snapshot string) string {
	ref := p.baseRef(ctx, dir, remote, base)
	if ref == "" || snapshot == "" {
		return ""
	}
	newest, _ := p.git(ctx, dir, "rev-parse", "--verify", "-q", ref+"^{commit}")
	return p.latest(ctx, dir, snapshot, newest)
}

// gitDir is a work tree's own git directory, where the setup stamp lives out
// of the work tree.
func (p *Provider) gitDir(ctx context.Context, path string) (string, error) {
	return p.git(ctx, path, "rev-parse", "--absolute-git-dir")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// present is exists for a check that decides to remove or make something:
// an error means the file system couldn't say.
func present(path string) (bool, error) {
	_, err := os.Lstat(path)
	return err == nil, unlessMissing(err)
}
