package git

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/open-conduit/open-conduit/extension"
)

// A repository config (Config.Repository) has no checkout on the host:
// its workspace is a clone made at the site the attempt's launch is
// placed at (extension.ResourceAcquisition.Site), through commands run
// there. Its path is the lease's path under the provider's directory, the
// same string at every site, so what the run records about it (a
// session's project key) holds wherever the Work runs next. The ledger
// stays on the host and records the site.
//
// Git there reaches the repository as the run's git does: the host gives
// each command of an acquisition the run's environment layer and the
// execution's toolbelt, so a GitHub App connection's transport signs the
// clone in and no credential crosses to the site. The provider passes on
// none of its own.

// siteTimeout bounds a site command other than setup.
const siteTimeout = 10 * time.Minute

// siteDistrust is the prelude of a script that runs git in a clone the
// agent may have written ($dir): the git directory pinned to its own .git,
// and the config that makes git run a program turned off, filter drivers
// included, as distrust does on the host. No transport is open (as
// noTransport), so objects a partial clone left out are never fetched: the
// clone's config says how, and Reconcile, which has no toolbelt, couldn't
// sign in. g runs git there.
const siteDistrust = `export GIT_DIR="$dir/.git" GIT_COMMON_DIR="$dir/.git" GIT_WORK_TREE="$dir" GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1 ` + noTransport + `
over="-c core.fsmonitor=false -c core.hooksPath=/dev/null -c gc.auto=0 -c maintenance.auto=false"
names=$(git config --show-scope --name-only --get-regexp '^filter\.' 2>/dev/null)
case $? in 0|1) ;; *) echo "git couldn't read the clone's config" >&2; exit 3;; esac
names=$(printf '%s\n' "$names" | awk -F'\t' '$1!="global" && $1!="system" && $1!="command" {print $2}' | sed 's/^filter\.//; s/\.[^.]*$//' | sort -u)
nl='
'
old=$IFS; IFS=$nl
for name in $names; do
	case $name in *[!A-Za-z0-9._-]*) echo "the clone's config names a filter that can't be turned off" >&2; exit 3;; esac
	over="$over -c filter.$name.clean= -c filter.$name.smudge= -c filter.$name.process= -c filter.$name.required=false"
done
IFS=$old
g() { git -C "$dir" $over "$@"; }
`

// siteOwn is notOwn as a condition in a script, true in a clone's directory,
// $dir, while the clone is a repository of its own. The names it asks for one
// by one are for a disk that ignores more than letter case.
var siteOwn = `[ ! -L "$dir" ] && [ -d .git ] && [ ! -L .git ] && [ ! -e .git/commondir ] && [ ! -e .git/objects/info/alternates ] && [ -z "$({
	ls -d .git/` + anyCase("commondir") + `
	ls -AR .git/` + anyCase("objects") + ` | sed -n '/^` + anyCase("alternates") + `$/p'
	ls -dl .git/` + anyCase("head") + ` .git/` + anyCase("packed-refs") + ` | sed -n '/^l/p'
	ls -AlR .git/` + anyCase("objects") + ` .git/` + anyCase("refs") + ` .git/` + anyCase("reftable") + ` | sed -n '/^l/p'
} 2>/dev/null | head -n 1)" ]`

// anyCase is a pattern, for a shell or sed, of a lower-case name in any case.
func anyCase(name string) string {
	var b strings.Builder
	for _, r := range name {
		if unicode.IsLetter(r) {
			fmt.Fprintf(&b, "[%c%c]", r, unicode.ToUpper(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// siteBaseline sets, in a script after siteDistrust, snapshot to the version
// the clone holds, as Provider.snapshot has it, and upstream to the commit the
// base branch was at when it was last fetched. Either is empty when git can't
// say.
const siteBaseline = `snapshot= upstream=
if [ -n "$base" ]; then
	for ref in "refs/remotes/$remote/$base" "refs/heads/$base"; do
		g show-ref --verify -q "$ref" || continue
		snapshot=$(g merge-base HEAD "$ref" 2>/dev/null) || snapshot=
		upstream=$(g rev-parse -q --verify "$ref^{commit}") || upstream=
		break
	done
fi
`

// Scripts run as `sh -c <script> open-conduit <args>`.
const (
	// siteScriptCreate <dir> <url> <remote> <branch> <base> <filter>
	// <version> <seeded> <to>: a clone of url, made at dir and moved to to once
	// it is whole. It is on branch, which follows remote's branch of that name
	// when it has one and otherwise starts at base (the remote's HEAD, else
	// main, when empty), or at the commit version when that isn't empty (exit 6
	// when the remote no longer has it). With filter, the clone leaves out what
	// it names (Config.CloneFilter), and the checkout fetches what it needs of
	// that in one go; a server that can't filter sends everything. With
	// seeded, dir already has much of the repository (siteScriptTake), and
	// the rest is fetched into it, which leaves it as a clone would. A
	// checkout then must have every file: git says nothing went wrong when it
	// can't read one from a damaged pack. It prints the base it used.
	siteScriptCreate = `set -eu
dir=$1 url=$2 remote=$3 branch=$4 base=$5 filter=$6 version=$7 seeded=$8 to=$9
if [ -n "$seeded" ]; then
	cd -- "$dir"
	git remote add "$remote" "$url"
	if [ -n "$filter" ]; then
		git config "remote.$remote.promisor" true
		git config "remote.$remote.partialclonefilter" "$filter"
	fi
	git -c gc.auto=0 -c maintenance.auto=false fetch -q --tags --prune ${filter:+"--filter=$filter"} "$remote"
	git remote set-head "$remote" --auto >/dev/null 2>&1 || true
else
	rm -rf -- "$dir"
	mkdir -p -- "${dir%/*}"
	git clone -q --no-checkout ${filter:+"--filter=$filter"} --origin "$remote" -- "$url" "$dir"
	cd -- "$dir"
fi
initial=$(git symbolic-ref -q --short HEAD || true)
if [ -z "$base" ]; then
	base=$(git symbolic-ref -q --short "refs/remotes/$remote/HEAD" || true)
	base=${base#"$remote/"}
	[ -n "$base" ] || base=main
fi
if git show-ref --verify -q "refs/remotes/$remote/$branch"; then
	git checkout -q -B "$branch" --track "$remote/$branch"
elif git show-ref --verify -q "refs/remotes/$remote/$base"; then
	start=$remote/$base
	if [ -n "$version" ]; then
		git cat-file -e "$version^{commit}" 2>/dev/null || said=$(git fetch -q "$remote" "$version" 2>&1) || case $said in
			*"not our ref"*|*"unadvertised object"*|*"couldn't find remote ref"*) exit 6;;
			*) printf '%s\n' "$said" >&2; exit 4;;
		esac
		start=$version
	fi
	git checkout -q -B "$branch" --no-track "$start"
	git config "branch.$branch.remote" "$remote"
	git config "branch.$branch.merge" "refs/heads/$branch"
else
	git checkout -q --orphan "$branch"
fi
if [ -n "$seeded" ] && [ -n "$(git ls-files --deleted | head -n 1)" ]; then
	echo "files are missing from the checkout" >&2
	exit 4
fi
if [ -n "$initial" ] && [ "$initial" != "$branch" ]; then git branch -q -D "$initial" 2>/dev/null || true; fi
mkdir -p .git/hooks .git/info
cd /
if [ -e "$to" ] || [ -L "$to" ]; then
	echo "something else was put where the clone goes" >&2
	exit 4
fi
mv -- "$dir" "$to"
printf '%s\n' "$base"
`
	// siteScriptLook <dir> <remote> <base> <url>: the version the clone holds
	// (snapshot) and the newest upstream (latest), the same one when the clone
	// contains it. It asks url outside the clone, whose config the agent may
	// have written, and fetches nothing.
	siteScriptLook = `dir=$1 remote=$2 base=$3 url=$4
cd / || exit 4
latest=$(git ls-remote -- "$url" "refs/heads/$base") || exit 4
latest=${latest%%[!0-9a-f]*}
[ -n "$latest" ] || { echo "the repository has no branch $base" >&2; exit 4; }
` + siteDistrust + siteBaseline + `if g merge-base --is-ancestor "$latest" HEAD 2>/dev/null; then latest=$snapshot; fi
printf 'snapshot=%s\nlatest=%s\n' "$snapshot" "$latest"
`
	// siteScriptNewest <url> <base>: the commit base (the remote's HEAD, when
	// empty) is at, from the repository alone.
	siteScriptNewest = `url=$1 base=$2
cd / || exit 4
ref=HEAD
[ -z "$base" ] || ref=refs/heads/$base
latest=$(git ls-remote -- "$url" "$ref") || exit 4
latest=${latest%%[!0-9a-f]*}
[ -n "$latest" ] || { echo "the repository has no ${base:-default} branch" >&2; exit 4; }
printf '%s\n' "$latest"
`
	// siteScriptFiles <url> <commit> <files>...: files of the commit, from
	// the repository alone. It fetches the commit without what its files
	// hold, then what the files asked for hold, into a repository of its own
	// that goes with the script. Git asks for each file it still lacks, one a
	// link leads to, by itself. It prints the name of each file, those beneath
	// a name that ends in / among them, a blank line, and what cat-file says
	// of each. A repository that isn't there or won't give the commit is git's
	// own message, with exit code 4.
	siteScriptFiles = `url=$1 version=$2; shift 2
cd / && d=$(mktemp -d) || exit 4
trap 'rm -rf -- "$d"' EXIT
g() { git -C "$d/r" -c core.quotePath=false "$@"; }
if [ ${#version} -eq 64 ]; then git init -q --bare --object-format=sha256 "$d/r"; else git init -q --bare "$d/r"; fi || exit 4
g remote add origin "$url" && g fetch -q --no-tags --depth 1 --filter=blob:none origin "$version" || exit 4
g ls-tree -r "$version" -- "$@" | while read -r mode type id name; do [ "$type" != blob ] || printf '%s\n' "$id"; done > "$d/ids"
[ ! -s "$d/ids" ] || g -c fetch.negotiationAlgorithm=noop fetch -q --no-tags --no-write-fetch-head --filter=blob:none --stdin origin < "$d/ids" 2>/dev/null || :
for f; do
	case $f in
	*/) tree=$(printf '%s\n' "$version:${f%/}" | g cat-file --batch-check='%(objecttype) %(objectname)' --follow-symlinks) || exit 4
		case $tree in
		"tree "*) g ls-tree -r --name-only "${tree#tree }" | while IFS= read -r n; do printf '%s%s\n' "$f" "$n"; done ;;
		esac ;;
	*) printf '%s\n' "$f" ;;
	esac
done > "$d/names"
[ -s "$d/names" ] || exit 0
cat "$d/names"
echo
sed "s/^/$version:/" "$d/names" | g cat-file --batch --follow-symlinks || exit 4
`
	// siteScriptRepoint <dir> <remote> <old> <new>: remote's URL changed
	// from old to new in the clone's own config, and nothing else. It
	// prints moved, same when it is new already, or left when the remote
	// isn't as the provider made it (another URL, several, a push URL or
	// gone). Any exit code but 0 means git couldn't say, and the remote is
	// as it was.
	siteScriptRepoint = `dir=$1 remote=$2 from=$3 to=$4
` + siteDistrust + `url=$(g config --local --get-all "remote.$remote.url") || [ $? -eq 1 ] || exit 4
push=$(g config --local --get-all "remote.$remote.pushurl") || [ $? -eq 1 ] || exit 4
if [ "$url" = "$to" ]; then echo same
elif [ "$url" != "$from" ] || [ -n "$push" ]; then echo left
else g config --local "remote.$remote.url" "$to" && echo moved
fi
`
	// siteScriptAside <dir> <to>: what is at dir moved to to. It prints
	// moved when there was anything.
	siteScriptAside = `[ -e "$1" ] || [ -L "$1" ] || exit 0
rmdir -- "$1" 2>/dev/null && exit 0
[ ! -e "$2" ] && mv -- "$1" "$2" && echo moved
`
	// siteScriptRemove <dir>: the workspace gone, with what was left of any
	// being made or removed there (partialAt). It is moved first, so that one
	// cut off never leaves part of a workspace at dir.
	siteScriptRemove = `dir=$1
if [ -e "$dir" ] || [ -L "$dir" ]; then mv -- "$dir" "$dir` + partialAt + `$$" || exit; fi
rm -rf -- "$dir"` + partialAt + `*
`
	// siteScriptDisk <path>: the size and free space, in KiB, of the
	// filesystem path (or its nearest parent that exists) is on.
	siteScriptDisk = `p=$1
while [ ! -e "$p" ]; do p=${p%/*}; [ -n "$p" ] || p=/; done
df -Pk -- "$p" | awk 'NR==2 {print $2, $4}'
`
	// siteScriptSetupState <dir> <files>...: the setup stamp, then each
	// file of setup_when present in dir, NUL-separated from its blob ID.
	siteScriptSetupState = `dir=$1; shift
cat -- "$dir/.git/` + setupStamp + `" 2>/dev/null || echo
for f; do
	if [ -f "$dir/$f" ] && [ ! -L "$dir/$f" ]; then printf '%s\0%s\n' "$f" "$(git hash-object --no-filters -- "$dir/$f")"; fi
done
`
	// siteScriptSetup <dir> <command>: setup, in dir. No earlier success holds
	// until it is done again (runSetup).
	siteScriptSetup = `cd -- "$1" && rm -f .git/` + setupStamp + ` && exec /bin/sh -c "$2"`
	// siteScriptStamp <dir> <sum>: the setup stamp written.
	siteScriptStamp = `printf '%s\n' "$2" > "$1/.git/` + setupStamp + `"`
	// siteScriptRead <dir> <file>: a regular file within dir (exit 1 when
	// it isn't one).
	siteScriptRead = `f="$1/$2"
[ -f "$f" ] && [ ! -L "$f" ] || exit 1
cat -- "$f"`
)

// partialAt comes between a workspace's path at a site and a name of its own,
// in the path it is made at and the one it is removed from. A site may go on
// with a command after the daemon that gave it has ended, and git removes what is
// at the path it was cloning to when it then fails. That must never be the path
// a later run works at.
const partialAt = ".partial."

// siteScriptInfo <dir> <remote> <base>: whether dir is still a clone of
// its own (exit 2 when nothing is there, 5 when something else is), and
// its head, branch, uncommitted paths, commits on HEAD or any branch
// that no remote-tracking branch has, and siteBaseline's two.
// Any other exit code means git couldn't say, never that there is
// nothing. Renames aren't looked for: finding one compares contents,
// which a partial clone may not have.
var siteScriptInfo = `dir=$1 remote=$2 base=$3
[ -d "$dir" ] || exit 2
cd -- "$dir" 2>/dev/null || exit 4
` + siteOwn + ` || {
	[ -n "$(ls -A . 2>&1)" ] || exit 2
	exit 5
}
` + siteDistrust + `mkdir -p .git/hooks .git/info
head=$(g rev-parse -q --verify --short HEAD)
case $? in 0) ;; 1) head= ;; *) exit 4;; esac
branch=$(g symbolic-ref -q --short HEAD || true)
changes=$(g status --porcelain --no-renames --ignore-submodules=all -- .) || exit 4
if [ -n "$changes" ]; then dirty=$(printf '%s\n' "$changes" | wc -l | tr -d ' '); else dirty=0; fi
unpushed=$(g rev-list --count ${head:+HEAD} --branches --not --remotes) || exit 4
` + siteBaseline + `printf 'head=%s\nbranch=%s\ndirty=%s\nunpushed=%s\nsnapshot=%s\nupstream=%s\n' "$head" "$branch" "$dirty" "$unpushed" "$snapshot" "$upstream"
`

// UseSites gives the provider the host's site resolver
// (extension.ResourceSiteUser), through which Reconcile reaches the
// workspaces it made at sites.
func (p *Provider) UseSites(sites extension.SiteResolver) {
	p.mu.Lock()
	p.sites = sites
	p.mu.Unlock()
}

// NeedsSite is NeedsSite (extension.ResourceSiteUser).
func (*Provider) NeedsSite(raw json.RawMessage) bool { return NeedsSite(raw) }

var _ extension.ResourceSiteUser = (*Provider)(nil)

// resolve is the site a lease is at, through the host.
func (p *Provider) resolve(ctx context.Context, id string) (extension.Site, error) {
	p.mu.Lock()
	sites := p.sites
	p.mu.Unlock()
	if sites == nil {
		return nil, fmt.Errorf("%w: the host gave the git provider no site resolver", extension.ErrSiteUnavailable)
	}
	return sites(ctx, id)
}

// siteRun runs one script at a site and returns its output. A script that
// ran and failed is an error carrying the redacted first line it wrote.
func siteRun(ctx context.Context, site extension.Site, timeout time.Duration, env []string, script string, args ...string) (string, error) {
	res, err := siteResult(ctx, site, timeout, env, script, args...)
	return string(res.Stdout), err
}

// siteResult is siteRun for output that may be cut short.
func siteResult(ctx context.Context, site extension.Site, timeout time.Duration, env []string, script string, args ...string) (extension.SiteResult, error) {
	cmd := extension.SiteCommand{Argv: append([]string{"/bin/sh", "-c", script, "open-conduit"}, args...), Env: append([]string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}, env...), Timeout: timeout}
	res, err := site.Run(ctx, cmd)
	if err != nil {
		return extension.SiteResult{}, err
	}
	if res.ExitCode != 0 {
		noteUnanswered(ctx, string(res.Stderr))
		msg := firstLine(redact(string(res.Stderr)))
		if msg == "" {
			msg = "exit status " + strconv.Itoa(res.ExitCode)
		}
		return extension.SiteResult{}, &siteError{code: res.ExitCode, msg: msg}
	}
	return res, nil
}

// siteError is a script that ran at a site and failed.
type siteError struct {
	code int
	msg  string
}

func (e *siteError) Error() string { return "at the site: " + e.msg }

func exitCode(err error) int {
	var e *siteError
	if errors.As(err, &e) {
		return e.code
	}
	return 0
}

// siteInfo is what siteScriptInfo reports of a workspace at a site.
type siteInfo struct {
	head, branch      string
	snapshot          string
	upstream          string
	dirty, unpushed   int
	valid, unreadable bool
}

// siteLookTimeout bounds the look Lookup takes at a workspace at a site: it
// only says which version is there, so a site that is slow to answer costs
// the launch no more than this, and never fails it.
const siteLookTimeout = 20 * time.Second

// lookAtSite is what a lease's workspace at its site holds, for Lookup,
// which has the site from the host rather than an acquisition. It reports
// false when that can't be told now.
func (p *Provider) lookAtSite(ctx context.Context, l lease) (siteInfo, bool) {
	ctx, cancel := context.WithTimeout(ctx, siteLookTimeout)
	defer cancel()
	site, err := p.resolve(ctx, l.Site)
	if err != nil {
		return siteInfo{}, false
	}
	info, err := p.info(ctx, site, l)
	return info, err == nil && info.valid && !info.unreadable
}

// info reads a lease's workspace at a site. An error means the site couldn't be
// reached; a workspace that isn't a clone of its own is !valid, and one
// git can't read is unreadable. What is there but isn't the clone is both:
// it may hold work, and nothing can say what.
func (p *Provider) info(ctx context.Context, site extension.Site, l lease) (siteInfo, error) {
	out, err := siteRun(ctx, site, siteTimeout, nil, siteScriptInfo, l.Path, l.Remote, l.Base)
	switch exitCode(err) {
	case 2:
		return siteInfo{}, nil
	case 5:
		return siteInfo{unreadable: true}, nil
	case 0:
		if err != nil {
			return siteInfo{}, err
		}
	default:
		return siteInfo{valid: true, unreadable: true}, nil
	}
	got := siteInfo{valid: true}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "head":
			got.head = v
		case "branch":
			got.branch = v
		case "dirty":
			got.dirty, _ = strconv.Atoi(v)
		case "unpushed":
			got.unpushed, _ = strconv.Atoi(v)
		case "snapshot":
			got.snapshot = v
		case "upstream":
			got.upstream = v
		}
	}
	return got, nil
}

// kept is why a workspace at a site must stay, as keep says of one on the
// host: uncommitted paths, commits no remote has, or git can't read it.
func (i siteInfo) kept() string {
	switch {
	case i.unreadable:
		return keptUnreadable
	case i.dirty > 0:
		return keptUncommitted
	case i.unpushed > 0:
		return keptUnpushed
	}
	return ""
}

// keeps is why a lease's workspace at a site must stay, given what it holds: as
// kept says, or "" when nothing in it is work to keep (lease.ReadOnly).
func (l *lease) keeps(i siteInfo) string {
	if l.ReadOnly {
		return ""
	}
	return i.kept()
}

// atSite makes or reuses the Work's clone of the repository at the
// acquisition's site. An existing one is never reset: local edits and
// commits stay, and the run is told about them. One the Work had at
// another site is left to Reconcile's rules there: removed when it holds
// nothing unpushed, otherwise kept and logged.
func (p *Provider) atSite(ctx context.Context, cfg Config, prm params, a extension.ResourceAcquisition) (extension.Resource, error) {
	site := a.Site
	ref := refFor(ModeClone, a.Owner)
	defer p.lock(ref)()
	log := a.Request.Log
	l, ok, err := p.load(ref)
	if err != nil {
		return extension.Resource{}, err
	}
	branch := prm.Branch
	if branch == "" {
		branch = strings.NewReplacer("{work}", sanitize(string(a.Owner.WorkID)), "{scope}", sanitize(string(a.Owner.ScopeID))).Replace(cfg.BranchTemplate)
	}
	var w workspace
	var info siteInfo
	if ok && l.Site == site.ID() && l.Path != "" && l.whole() {
		if info, err = p.info(ctx, site, l); err != nil {
			return extension.Resource{}, err
		}
	}
	if !info.valid {
		// The Work is back at a site where its clone was left: take it
		// back, with its edits and commits.
		if back, got, err := p.takeBack(ctx, site, ref, log); err != nil {
			return extension.Resource{}, err
		} else if got.valid {
			if ok && l.Site != "" && l.Site != site.ID() {
				p.leaveAt(ctx, l, log)
			}
			l, info = back, got
		}
	}
	if info.valid {
		w.Reused, w.unused = true, l.Unused
		if branch != l.Branch {
			logf(log, "keeping the existing branch %s (requested %s)", l.Branch, branch)
		}
		logf(log, "reusing %s on %s at %s", l.Path, l.Branch, site.ID())
		l.Owner = a.Owner
		l.ReadOnly = l.ReadOnly && a.ReadOnly
		// What it holds is the run's to change from here.
		l.forgetLook()
		l.Leaving, l.SiteGone, l.RetentionOver, l.Attempts, l.NextAttempt = false, false, false, 0, time.Time{}
		if err = p.repointAtSite(ctx, cfg, site, &l, log); err != nil {
			return extension.Resource{}, err
		}
	} else {
		if ok && l.Site != "" && l.Site != site.ID() {
			p.leaveAt(ctx, l, log)
		}
		if ok && l.Site == site.ID() && l.Partial != "" {
			if err = p.clearAtSite(ctx, site, l, log); err != nil {
				return extension.Resource{}, err
			}
		}
		if err = p.setAsideAt(ctx, cfg, site, ref, a.Owner, ok && l.Site == site.ID(), l, log); err != nil {
			return extension.Resource{}, err
		}
		l = newLease(ref, ModeClone, cfg, "", a.Owner)
		l.Repository, l.Site, l.Branch, l.ReadOnly = cfg.Repository, site.ID(), branch, a.ReadOnly
		l.Path = filepath.Join(p.o.StateDir, "workspaces", ref)
		l.Checked = &siteCheck{} // Until a run has it, nothing goes with it.
		if err = p.making(&l); err != nil {
			return extension.Resource{}, err
		}
		step(a.Request, cloningStep)
		if w.Seeded, err = p.createAtSite(ctx, cfg, site, p.storeAt(cfg, a), a.Request.Version, &l, log); err != nil {
			p.abandonAtSite(ctx, site, &l, log, err)
			return extension.Resource{}, err
		}
		if info, err = p.info(ctx, site, l); err != nil || !info.valid {
			cause := errors.New("the new clone at the site couldn't be read")
			if err != nil {
				cause = err
			}
			p.abandonAtSite(ctx, site, &l, log, cause)
			return extension.Resource{}, cause
		}
		l.forgetLook()
		if err = p.made(&l); err != nil {
			p.abandonAtSite(ctx, site, &l, log, err)
			return extension.Resource{}, err
		}
		// What git just cloned is the newest there is.
		w.created, w.latest = true, info.upstream
	}
	if !slices.Contains(l.Holders, a.Owner.ExecutionID) {
		l.Holders = append(l.Holders, a.Owner.ExecutionID)
	}
	l.Sign, l.RetainSeconds = cfg.Sign, cfg.RetainFailedSeconds
	w.Dirty, w.Head, w.snapshot = info.dirty, info.head, info.snapshot
	if w.Dirty > 0 && w.Reused {
		logf(log, "the workspace has %d uncommitted path(s) from earlier runs; they were kept", w.Dirty)
	}
	ran, setupErr := p.setupAtSite(ctx, cfg, site, l.Path, a.Request)
	w.SetupRan = ran
	if setupErr != nil && ctx.Err() != nil {
		return extension.Resource{}, setupCutOff(ctx)
	}
	if ran && setupErr == nil {
		if info, err := p.info(ctx, site, l); err == nil && info.valid {
			w.Head, w.snapshot = info.head, info.snapshot
		}
	}
	res := resource(l, w)
	res.Files = p.readAtSite(ctx, site, l.Path, a.Request.Files)
	if setupErr != nil {
		logf(log, "%s; the workspace is kept for inspection", setupErr)
		l.State, l.Code, l.Unused = stateSetupFailed, "setup_failed", false
		if err := p.save(&l); err != nil {
			return extension.Resource{}, err
		}
		return res, fmt.Errorf("%w: %s", extension.ErrResourceSetup, setupErr)
	}
	l.State, l.Code, l.Unused = stateActive, "", false
	if err := p.save(&l); err != nil {
		return extension.Resource{}, err
	}
	return res, nil
}

// repointAtSite makes a reused clone's remote follow the config's
// repository when that is no longer the one the lease records, as after a
// rename. Only the remote's URL changes, and only while it is still the one
// the provider set: a remote someone changed is theirs. The lease keeps the
// old repository until the remote has the new one, so a clone that couldn't
// be changed is tried again at the next acquisition. An error means the site
// couldn't be reached.
func (p *Provider) repointAtSite(ctx context.Context, cfg Config, site extension.Site, l *lease, log io.Writer) error {
	if l.Repository == cfg.Repository {
		return nil
	}
	out, err := siteRun(ctx, site, siteTimeout, nil, siteScriptRepoint, l.Path, l.Remote, l.Repository, cfg.Repository)
	if err != nil {
		if exitCode(err) == 0 {
			return err
		}
		logf(log, "couldn't point the remote %s at %s, carrying on: %s", l.Remote, cfg.Repository, err)
		return nil
	}
	switch strings.TrimSpace(out) {
	case "moved":
		logf(log, "the repository is now %s (was %s); pointed the clone's remote %s at it", cfg.Repository, l.Repository, l.Remote)
	case "same":
	default:
		logf(log, "the repository is now %s, but the clone's remote %s was changed since it was cloned; left it as it is", cfg.Repository, l.Remote)
		return nil
	}
	l.Repository = cfg.Repository
	return p.save(l)
}

// setAsideAt is makeWay at a site: what is at the path a new clone of ref is
// made at, but isn't the Work's clone any more, is moved beside it. It gets a
// lease of its own, retained for retain_failed_seconds as set_aside, so
// Reconcile reports it and removes it as any workspace at a site. l is the
// lease that held the path, when held.
func (p *Provider) setAsideAt(ctx context.Context, cfg Config, site extension.Site, ref string, o extension.ResourceOwner, held bool, l lease, log io.Writer) error {
	path := filepath.Join(p.o.StateDir, "workspaces", ref)
	now := p.o.Now()
	left := newLease(leftRef(ref, fmt.Sprintf("%s\x00%d", site.ID(), now.UnixNano())), ModeClone, cfg, "", o)
	left.Repository, left.Site = cfg.Repository, site.ID()
	if held {
		left.Owner, left.Branch, left.Base, left.Repository, left.CreatedAt, left.ReadOnly = l.Owner, l.Branch, l.Base, l.Repository, l.CreatedAt, l.ReadOnly
	}
	left.Path = filepath.Join(p.o.StateDir, "workspaces", left.Ref)
	left.State, left.Code = stateRetained, stateSetAside
	left.RetainUntil = now.Add(time.Duration(left.RetainSeconds) * time.Second).UTC()
	defer p.lock(left.Ref)()
	// Recorded first, so an answer that never came leaves it findable.
	if err := p.save(&left); err != nil {
		return err
	}
	out, err := siteRun(ctx, site, siteTimeout, nil, siteScriptAside, path, left.Path)
	if err != nil {
		return fmt.Errorf("couldn't set aside what is at %s: %w", path, err)
	}
	if strings.TrimSpace(out) != "moved" {
		return p.drop(left.Ref)
	}
	logf(log, "what was at %s at %s is no longer this Work's clone; kept it at %s until %s", path, site.ID(), left.Path, left.RetainUntil.Format(time.RFC3339))
	return nil
}

// cloningStep is what an acquisition says it is doing while it makes a
// clone.
const cloningStep = "cloning the repository"

// createAtSite clones the repository at the site, after checking its disk
// has room: from the copy its store keeps when it can, which it reports, and
// otherwise from the remote alone.
func (p *Provider) createAtSite(ctx context.Context, cfg Config, site extension.Site, kept *storeUse, version string, l *lease, log io.Writer) (seeded bool, err error) {
	if err := p.roomAtSite(ctx, cfg, site, kept, l); err != nil {
		return false, err
	}
	dir := l.Path + partialAt + rand.Text()
	create := func(seeded string) (string, error) {
		return siteRun(ctx, site, siteTimeout, nil, siteScriptCreate, dir, cfg.Repository, cfg.Remote, l.Branch, cfg.BaseBranch, cfg.CloneFilter, version, seeded, l.Path)
	}
	var out string
	if seeded = kept.seed(ctx, dir); seeded {
		out, err = create("seeded")
		if code := exitCode(err); code != 0 && code != 6 {
			// The copy may be what is wrong, so it goes.
			logf(log, "couldn't finish the clone from the kept copy, so cloning without it: %s", err)
			kept.distrust(ctx)
			seeded = false
		}
	}
	if !seeded {
		out, err = create("")
	}
	if exitCode(err) == 6 {
		return false, fmt.Errorf("%w: commit %s", extension.ErrResourceVersion, version)
	}
	if err != nil {
		return false, fmt.Errorf("couldn't clone the repository at %s: %w", site.ID(), err)
	}
	if base := strings.TrimSpace(out); validRef(base) {
		l.Base = base
	}
	what := cfg.Repository
	if cfg.CloneFilter != "" {
		what += " (partially, with " + cfg.CloneFilter + ")"
	}
	logf(log, "cloned %s on %s at %s in %s", what, l.Branch, site.ID(), l.Path)
	return seeded, nil
}

// roomAtSite is roomFor at the site: with no checkout to measure, it
// refuses a clone only when the site's disk is already past its share. A
// copy kept on the same disk makes way for the clone first.
func (p *Provider) roomAtSite(ctx context.Context, cfg Config, site extension.Site, kept *storeUse, l *lease) error {
	if cfg.DiskFullPercent <= 0 || cfg.DiskFullPercent >= 100 {
		return nil
	}
	out, err := siteRun(ctx, site, siteTimeout, nil, siteScriptDisk, l.Path)
	if err != nil {
		if errors.Is(err, extension.ErrSiteUnavailable) {
			return err
		}
		return nil // a disk the site can't read doesn't stop it
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return nil
	}
	totalK, err1 := strconv.ParseUint(f[0], 10, 64)
	freeK, err2 := strconv.ParseUint(f[1], 10, 64)
	if err1 != nil || err2 != nil || totalK == 0 {
		return nil
	}
	total, free := totalK<<10, freeK<<10
	keep := min(uint64(float64(total)*(100-cfg.DiskFullPercent)/100), cfg.DiskReserveBytes)
	if free >= keep {
		return nil
	}
	if dropped, _ := kept.drop(ctx, f[0]); dropped {
		logf(kept.log, "the disk at %s is running out, so the copy of the repository kept there was removed", site.ID())
		return p.roomAtSite(ctx, cfg, site, nil, l)
	}
	e := &NoSpaceError{Path: site.ID() + ":" + l.Path, Free: free, Keep: keep}
	e.Workspaces, e.Spare = p.spareFor(l.Owner.ScopeID, l.Ref)
	return e
}

// setupAtSite runs setup at the site when the command or a setup_when
// file changed since it last succeeded there, as runSetup does on the
// host. It runs where the agent runs, with the provider layer.
func (p *Provider) setupAtSite(ctx context.Context, cfg Config, site extension.Site, path string, r extension.ResourceRequest) (bool, error) {
	log := r.Log
	if cfg.Setup == "" {
		return false, nil
	}
	out, err := siteRun(ctx, site, siteTimeout, nil, siteScriptSetupState, append([]string{path}, cfg.SetupWhen...)...)
	if err != nil {
		return false, fmt.Errorf("couldn't read the setup state: %w", err)
	}
	stamp, files, _ := strings.Cut(out, "\n")
	h := sha256.New()
	h.Write([]byte(cfg.Setup))
	found := false
	for _, line := range strings.Split(strings.TrimSuffix(files, "\n"), "\n") {
		if name, oid, ok := strings.Cut(line, "\x00"); ok {
			h.Write([]byte{0})
			h.Write([]byte(name))
			h.Write([]byte{0})
			h.Write([]byte(oid))
			found = true
		}
	}
	if len(cfg.SetupWhen) > 0 && !found {
		logf(log, "skipping setup: none of %s is in the workspace", strings.Join(cfg.SetupWhen, ", "))
		return false, nil
	}
	sum := "site:" + hex.EncodeToString(h.Sum(nil))
	if strings.TrimSpace(stamp) == sum {
		return false, nil
	}
	logf(log, "running setup at %s", site.ID())
	step(r, "running setup")
	var env []string
	for k, v := range environment("", false, cfg.Sign) {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	timeout := time.Duration(cfg.SetupTimeoutSeconds) * time.Second
	res, err := site.Run(ctx, extension.SiteCommand{Argv: []string{"/bin/sh", "-c", siteScriptSetup, "open-conduit", path, cfg.Setup}, Env: env, Timeout: timeout})
	if err != nil {
		return true, fmt.Errorf("setup couldn't run: %v", err)
	}
	if log != nil {
		_, _ = log.Write(res.Stdout)
		_, _ = log.Write(res.Stderr)
	}
	if res.ExitCode != 0 {
		return true, fmt.Errorf("setup command failed: exit status %d", res.ExitCode)
	}
	if _, err := siteRun(ctx, site, siteTimeout, nil, siteScriptStamp, path, sum); err != nil {
		return true, fmt.Errorf("couldn't record setup: %w", err)
	}
	return true, nil
}

// readAtSite reads the files an executor asked for (ResourceRequest.Files)
// from the workspace at the site: those that are regular files within it.
func (p *Provider) readAtSite(ctx context.Context, site extension.Site, path string, names []string) map[string]string {
	var out map[string]string
	for _, name := range names {
		if !relativeFile(name) {
			continue
		}
		res, err := site.Run(ctx, extension.SiteCommand{Argv: []string{"/bin/sh", "-c", siteScriptRead, "open-conduit", path, name}, Timeout: siteTimeout})
		if err != nil || res.ExitCode != 0 || res.Truncated || bytes.IndexByte(res.Stdout, 0) >= 0 {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = string(res.Stdout)
	}
	return out
}

// abandonAtSite clears a clone that failed before it was usable, as
// abandon does on the host, and drops the lease; one it can't clear is
// recorded as cleanup_failed for Reconcile.
func (p *Provider) abandonAtSite(ctx context.Context, site extension.Site, l *lease, log io.Writer, cause error) {
	logf(log, "%s", cause)
	ctx, cancel := afterwards(ctx)
	defer cancel()
	if _, err := siteRun(ctx, site, siteTimeout, nil, siteScriptRemove, l.Path); err != nil && !errors.Is(err, extension.ErrSiteGone) {
		// No run ever had it, so nothing of anyone's goes with it.
		l.Partial, l.Checked = partialMaking, &siteCheck{}
		l.State, l.Code = stateCleanupFailed, "cleanup_failed"
		_ = p.save(l)
		logf(log, "couldn't clear the unfinished workspace; it will be removed later")
		return
	}
	_ = p.drop(l.Ref)
}

// clearAtSite removes what an acquisition that was cut off was making at a
// site, as makeWay does on the host. What can't be removed there is left to be
// set aside. An error means the site couldn't be reached.
func (p *Provider) clearAtSite(ctx context.Context, site extension.Site, l lease, log io.Writer) error {
	_, err := siteRun(ctx, site, siteTimeout, nil, siteScriptRemove, l.Path)
	switch {
	case err == nil:
		logf(log, "cleared the workspace an earlier try left unfinished at %s", site.ID())
	case exitCode(err) != 0:
		logf(log, "couldn't clear the workspace an earlier try left unfinished, so it is set aside: %s", err)
	default:
		return err
	}
	return nil
}

// leaveAt deals with the workspace a lease had at another site before
// the Work's lease moves to a new one: removed when it holds nothing a
// remote lacks. Otherwise it keeps a lease of its own (leftRef), so
// Reconcile reports it and removes it as any other workspace at a site:
// retained for retain_failed_seconds under why it was kept, or, when its
// site couldn't be reached, cleanup_failed and retried. One whose site is
// gone went with it, and Reconcile reports what that lost, unless it has.
func (p *Provider) leaveAt(ctx context.Context, l lease, log io.Writer) {
	if l.SiteGone {
		logf(log, "the workspace at %s went with its machine", l.Site)
		return
	}
	kept, err := p.removeAtSite(ctx, &l, false)
	if err == nil && kept == "" {
		logf(log, "removed the workspace at %s", l.Site)
		return
	}
	left := l
	left.Ref, left.Holders = leftRef(l.Ref, l.Site), nil
	defer p.lock(left.Ref)()
	now := p.o.Now()
	if errors.Is(err, extension.ErrSiteGone) {
		// Due at once: Reconcile settles it.
		left.State, left.Code, left.Attempts, left.NextAttempt = stateCleanupFailed, "cleanup_failed", 0, time.Time{}
		logf(log, "the workspace at %s went with its machine", l.Site)
	} else if err != nil {
		left.State, left.Code, left.Attempts, left.NextAttempt = stateCleanupFailed, "cleanup_failed", 1, now.Add(siteBackoff(1)).UTC()
		logf(log, "the workspace at %s couldn't be reached and is left there, to be removed later: %s", l.Site, firstLine(err.Error()))
	} else {
		left.State, left.Code = stateRetained, kept
		left.RetainUntil = now.Add(time.Duration(l.RetainSeconds) * time.Second).UTC()
		logf(log, "the workspace at %s is left there (%s) until %s", l.Site, kept, left.RetainUntil.Format(time.RFC3339))
	}
	if err := p.save(&left); err != nil {
		logf(log, "couldn't record the workspace left at %s: %s", l.Site, err)
	}
}

// leftRef is the ref of the lease of a workspace a Work's lease ref left
// at site.
func leftRef(ref, site string) string {
	sum := sha256.Sum256([]byte("left\x00" + ref + "\x00" + site))
	return ModeClone + "-" + hex.EncodeToString(sum[:16])
}

// takeBack is the workspace the Work's lease ref left at site, when it is
// still there: its lease, as the Work's again, and what it holds. The
// left lease is dropped once taken back.
func (p *Provider) takeBack(ctx context.Context, site extension.Site, ref string, log io.Writer) (lease, siteInfo, error) {
	left := leftRef(ref, site.ID())
	defer p.lock(left)()
	l, ok, err := p.load(left)
	if err != nil || !ok || l.Site != site.ID() {
		return lease{}, siteInfo{}, err
	}
	if l.Partial != "" {
		// It was still being made when the Work moved on.
		if err := p.clearAtSite(ctx, site, l, log); err != nil {
			return lease{}, siteInfo{}, err
		}
		return lease{}, siteInfo{}, p.drop(left)
	}
	info, err := p.info(ctx, site, l)
	if err != nil {
		return lease{}, siteInfo{}, err
	}
	if !info.valid {
		return lease{}, siteInfo{}, p.drop(left)
	}
	l.forgetLook()
	l.Leaving = false
	l.Ref, l.State, l.Code, l.Attempts, l.NextAttempt, l.RetentionOver, l.RetainUntil = ref, statePreparing, "", 0, time.Time{}, false, time.Time{}
	if err := p.save(&l); err != nil {
		return lease{}, siteInfo{}, err
	}
	logf(log, "took back the workspace left at %s", site.ID())
	return l, info, p.drop(left)
}

// siteReconcileTimeout bounds the site commands Reconcile runs for one
// lease, together. Each lease has its own, so a site that hangs doesn't
// hold up the others for long or spend their time.
const siteReconcileTimeout = time.Minute

// boundReconcile is the context for one lease's site commands in Reconcile.
func (p *Provider) boundReconcile(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.reconcileBound != nil {
		return p.reconcileBound(ctx)
	}
	return context.WithTimeout(ctx, siteReconcileTimeout)
}

// siteBackoff is how long a site lease whose cleanup failed for the nth
// time waits before the next try: a minute, doubling to an hour, so a site
// that is down doesn't cost every pass a connection attempt.
func siteBackoff(n int) time.Duration {
	d := time.Minute
	for i := 1; i < n && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}

// removeAtSite removes a lease's workspace at its site. Unless force, one
// with uncommitted paths or unpushed commits stays, and kept says why. What
// it held is kept on l (Checked). One that was still being made goes unseen.
func (p *Provider) removeAtSite(ctx context.Context, l *lease, force bool) (string, error) {
	if !p.owned(l.Path) {
		return "", nil
	}
	var site extension.Site
	var err error
	if force || l.Partial != "" {
		if site, err = p.resolve(ctx, l.Site); err != nil {
			return "", err
		}
	} else {
		var info siteInfo
		if site, info, err = p.look(ctx, l); err != nil {
			return "", err
		}
		// With nothing there any more, part of one may still be beside it.
		if kept := l.keeps(info); kept != "" {
			return kept, nil
		}
	}
	_, err = siteRun(ctx, site, siteTimeout, nil, siteScriptRemove, l.Path)
	return "", err
}

// siteSandboxNeeds is CloneSandboxNeeds for a clone at a site, whose
// hooks and info directories the site's own scripts made.
func siteSandboxNeeds(dir string) *extension.SandboxNeeds {
	git := filepath.Join(dir, ".git")
	return &extension.SandboxNeeds{Write: []string{dir}, ReadOnly: []string{
		filepath.Join(git, "config"), filepath.Join(git, "hooks"), filepath.Join(git, "info")}}
}

// reconcileAtSite removes a lease's workspace at its site when Reconcile
// would remove it on the host, unless it holds uncommitted paths or
// unpushed commits: then it is retained for retain_failed_seconds under
// that reason, and removed when that is over.
func (p *Provider) reconcileAtSite(ctx context.Context, l *lease, retain func(string) error, report *extension.ResourceReport) error {
	return p.removeLeaseAtSite(ctx, l, false, retain, report)
}

func (p *Provider) removeLeaseAtSite(ctx context.Context, l *lease, force bool, retain func(string) error, report *extension.ResourceReport) error {
	ctx, cancel := p.boundReconcile(ctx)
	defer cancel()
	kept, err := p.removeAtSite(ctx, l, force)
	if errors.Is(err, extension.ErrSiteGone) {
		if force {
			// Its retention had ended, so nothing went that was to stay.
			l.Checked = &siteCheck{}
		}
		return p.siteGone(l, false, report)
	}
	if err != nil {
		l.State, l.Code = stateCleanupFailed, "cleanup_failed"
		l.Attempts++
		// A removal that retention ended stays forced when retried.
		l.RetentionOver = l.RetentionOver || force
		l.NextAttempt = p.o.Now().Add(siteBackoff(l.Attempts)).UTC()
		report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: l.Ref, Mode: l.Mode, State: l.State, Code: l.Code})
		return errors.Join(err, p.save(l))
	}
	if kept != "" {
		l.Attempts, l.NextAttempt = 0, time.Time{}
		return retain(kept)
	}
	report.Removed++
	return p.drop(l.Ref)
}
