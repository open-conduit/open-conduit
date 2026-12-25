package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Most of a clone's time goes on indexing what was downloaded, not on the
// download. So where a site has a store (extension.SiteStorer), the provider
// keeps an indexed copy of the repository there, and a new clone starts from
// its packs, copied, and fetches only the rest from the remote.
//
// The copy holds the base branch alone, and that is what makes it safe to
// share. A run is given it only once the remote, asked with the run's own
// sign-in, has shown it that branch at a commit every kept commit leads to. So
// it is given nothing its own clone wouldn't have fetched: not a repository it
// can't reach, a branch it can't see, or a commit the remote has dropped. Git
// names a commit by what is in it, so a copy filled through a remote that lied
// can't pass for the real one either.
//
// Whatever goes wrong with the copy, the clone is made from the remote.

const (
	// storeRetry is how long a copy that couldn't be filled is left alone, so
	// each new clone doesn't pay for another try.
	storeRetry = time.Hour
	// storeTries bounds how often one acquisition asks for the copy: it may be
	// missing, then be behind, and then be moved on by another run.
	storeTries = 4
	// storePacks is how many packs a copy may be in. Each update adds one, a
	// clone is given them all, and git tidies up a repository with 50.
	storePacks = 20
)

// What a script in the store exits with when it gives nothing.
const (
	storeCold    = 10 // there is no copy
	storeBehind  = 11 // the remote has moved on from it
	storeRefused = 12 // the remote didn't show this run the branch
	storeFull    = 13 // the disk has no room to fill it
)

// storePrelude is the start of each script in the store. Git there signs in
// with what the host gives the command and nothing else: an account's own
// config or credentials there would let in a run that has none.
//
// Every fetch there stays a pack, since packs are what is copied out.
//
// ask sets tip to the commit the remote says base is at now, and name to the
// branch: the remote's HEAD when base is empty.
const storePrelude = `umask 077
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_OPTIONAL_LOCKS=0
at=repo.git
g() { git --git-dir="$at" -c gc.auto=0 -c maintenance.auto=false -c fetch.unpackLimit=1 "$@"; }
ask() {
	ref=HEAD
	[ -z "$base" ] || ref=refs/heads/$base
	said=$(git ls-remote --symref -- "$url" "$ref") || exit 12
	tip=$(printf '%s\n' "$said" | awk -v r="$ref" '$2 == r && $1 != "ref:" { print $1; exit }')
	name=$base
	[ -n "$name" ] || name=$(printf '%s\n' "$said" | awk '$1 == "ref:" && $3 == "HEAD" { sub("^refs/heads/", "", $2); print $2; exit }')
	[ -n "$tip" ] && [ -n "$name" ] || { echo "the remote doesn't say what its base branch is" >&2; exit 12; }
}
`

const (
	// storeScriptGive <url> <base> <proven>: the copy's commit and branch on
	// a line, then a tar of its packs. proven is a commit the same run has
	// just fetched itself, "" for none: unless the copy leads to it, the
	// remote is asked. A copy with a pack that was cut short goes: each must
	// end with the checksum its index has for it, as git requires. A pack
	// with no index yet is one a fetch is still adding.
	storeScriptGive = `url=$1 base=$2 proven=$3
` + storePrelude + `have=$(g rev-parse -q --verify "refs/heads/base^{commit}" 2>/dev/null) || exit 10
kept=$(cat "$at/name") || exit 10
! g show-ref --verify -q refs/heads/next || exit 11
if [ -z "$proven" ] || { [ "$have" != "$proven" ] && ! g merge-base --is-ancestor "$have" "$proven" 2>/dev/null; }; then
	ask
	[ "$have" = "$tip" ] && [ "$kept" = "$name" ] || exit 11
fi
cd "$at/objects/pack" || exit 10
set -- pack-*.idx
[ -f "$1" ] || exit 10
for i; do
	[ "$(tail -c 20 "${i%.idx}.pack" | od -An -tx1)" = "$(tail -c 40 "$i" | head -c 20 | od -An -tx1)" ] || { rm -rf -- ../../../repo.git; exit 10; }
done
printf '%s %s\n' "$have" "$kept"
COPYFILE_DISABLE=1 tar -cf - pack-*
`
	// storeScriptFill <url> <base> <filter> <full percent> <reserve KiB>
	// <most packs>: the copy made, or brought up to the remote, and its
	// commit.
	//
	// Packs are only added while a copy is in use, so a run copying it out
	// meanwhile is never given half of one. One the remote no longer leads to
	// (its history was rewritten) goes at once, so nothing the remote dropped
	// stays, and one git can't add to goes once another is made. next is what
	// was fetched and not yet checked: while there is one, the copy isn't
	// given, and one a fill left behind is checked by the next.
	//
	// With a filter, the copy also holds the files of its newest commit, which
	// a checkout needs.
	storeScriptFill = `url=$1 base=$2 filter=$3 full=$4 reserve=$5 most=$6
` + storePrelude + `ask
df -Pk . | awk -v full="$full" -v reserve="$reserve" 'NR == 2 { keep = $2 * (100 - full) / 100; if (keep > reserve) keep = reserve; exit !($4 >= keep) }' || exit 13
find . -maxdepth 1 \( -name 'new.*' -o -name 'old.*' \) -mtime +0 -exec rm -rf {} + 2>/dev/null
fetch() { g fetch -q --no-tags --no-write-fetch-head ${filter:+"--filter=$filter"} origin "+refs/heads/$name:refs/heads/next"; }
files() {
	[ -n "$filter" ] || return 0
	for pass in 1 2 3 4; do
		g rev-list --objects --no-walk --missing=print refs/heads/next 2>/dev/null | sed -n 's/^?//p' > "$at/want"
		[ -s "$at/want" ] || return 0
		g -c fetch.negotiationAlgorithm=noop fetch -q --no-tags --no-write-fetch-head --recurse-submodules=no --filter=blob:none --stdin origin < "$at/want" 2>/dev/null || return 0
	done
}
publish() {
	tip=$(g rev-parse -q --verify "refs/heads/next^{commit}") && printf '%s\n' "$name" > "$at/name" && g update-ref refs/heads/base "$tip" && g update-ref -d refs/heads/next
}
# The packs that updates added, made one: all but the largest.
roll() (
	cd "$at/objects/pack" || exit 0
	set -- $(ls -S pack-*.pack)
	[ "$#" -gt "$most" ] || exit 0
	shift
	for p; do git show-index < "${p%.pack}.idx"; done | cut -d' ' -f2 | sort -u > ../roll
	made=$(git --git-dir=../.. pack-objects -q pack < ../roll)
	rm -f ../roll
	[ -f "pack-$made.idx" ] || exit 0
	[ -z "$filter" ] || true > "pack-$made.promisor" || exit 0
	for p; do [ "$p" = "pack-$made.pack" ] || rm -f -- "${p%.pack}".*; done
)
if have=$(g rev-parse -q --verify "refs/heads/base^{commit}" 2>/dev/null); then
	left=$(g rev-parse -q --verify refs/heads/next)
	if [ -z "$left" ] && [ "$have" = "$tip" ] && [ "$(cat "$at/name")" = "$name" ]; then echo "$tip"; exit 0; fi
	rm -f "$at"/objects/pack/tmp_*
	if fetch 2>/dev/null; then
		if ! g merge-base --is-ancestor "$have" refs/heads/next || { [ -n "$left" ] && ! g merge-base --is-ancestor "$left" refs/heads/next; }; then
			rm -rf -- "$at"
		elif files && publish; then
			roll 2>/dev/null
			echo "$tip"
			exit 0
		fi
	fi
fi
new=new.$$ old=old.$$ at=new.$$
drop() { rm -rf -- "$new"; exit 4; }
git init -q --bare "$new" && g remote add origin "$url" || drop
if [ -n "$filter" ]; then
	g config remote.origin.promisor true && g config remote.origin.partialclonefilter "$filter" || drop
fi
fetch && files && publish || drop
[ ! -e repo.git ] || mv -- repo.git "$old" || drop
mv -- "$new" repo.git || drop
rm -rf -- "$old" "repo.git/$new"
echo "$tip"
`
	// storeScriptDrop <disk KiB>: the copy gone; with a size, only when it is
	// on a disk of that size, as the site's own is.
	storeScriptDrop = `[ -d repo.git ] || exit 1
[ -z "$1" ] || [ "$(df -Pk . | awk 'NR == 2 { print $2 }')" = "$1" ] || exit 1
rm -rf -- repo.git new.* old.*
`
	// siteScriptTake <dir> <remote>, with storeScriptGive's output on its
	// standard input: a repository at dir that has those packs, and the
	// remote's branch at the commit they lead to. siteScriptCreate does the
	// rest. It reads all of its input, whatever tar leaves of the padding at
	// the end, so that the store's command is never cut off.
	siteScriptTake = `set -eu
dir=$1 remote=$2
read -r tip name
rm -rf -- "$dir"
mkdir -p -- "$dir"
git init -q -- "$dir"
cd -- "$dir/.git/objects/pack"
tar -xof -
cat >/dev/null
cd -- "$dir"
git update-ref "refs/remotes/$remote/$name" "$tip"
`
)

// storable reports whether a repository's copy may be kept. Its sign-in must
// come from the run, through what the host gives each command. Another
// scheme's comes from the account git runs as (an SSH key, a file's
// permissions), and the store's account isn't the run's.
func storable(repository string) bool {
	return strings.HasPrefix(repository, "https://") || strings.HasPrefix(repository, "http://")
}

// storeKey names the copy a config's clones start from.
func storeKey(cfg Config) string {
	sum := sha256.Sum256([]byte(cfg.Repository + "\x00" + cfg.BaseBranch + "\x00" + cfg.CloneFilter))
	return "repository-" + hex.EncodeToString(sum[:])
}

// storeUse is one acquisition's use of the copy in its site's store.
type storeUse struct {
	p       *Provider
	cfg     Config
	site    extension.SiteStorer
	key, id string
	packs   int
	log     io.Writer
	step    func(string)
}

// storeAt is the use of the copy an acquisition's site keeps, nil when it
// can keep none.
func (p *Provider) storeAt(cfg Config, a extension.ResourceAcquisition) *storeUse {
	site, ok := extension.StoreAt(a.Site)
	if !ok || !storable(cfg.Repository) {
		return nil
	}
	key := storeKey(cfg)
	return &storeUse{p: p, cfg: cfg, site: site, key: key, id: site.Store() + "\x00" + string(a.Owner.ScopeID) + "\x00" + key, packs: storePacks, log: a.Request.Log,
		step: func(s string) { step(a.Request, s) }}
}

func storeCommand(script string, args ...string) extension.SiteCommand {
	return extension.SiteCommand{Argv: append([]string{"/bin/sh", "-c", script, "open-conduit"}, args...), Env: []string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}, Timeout: siteTimeout}
}

// seed starts the clone at dir from the kept copy, filling that first when
// it is missing or behind. It reports whether dir has it: when not, the log
// says why and the clone is made without.
func (u *storeUse) seed(ctx context.Context, dir string) bool {
	if u == nil {
		return false
	}
	proven := ""
	for range storeTries {
		take := storeCommand(siteScriptTake, dir, u.cfg.Remote)
		res, err := u.site.StoreRun(ctx, extension.StoreCommand{Key: u.key, From: storeCommand(storeScriptGive, u.cfg.Repository, u.cfg.BaseBranch, proven), To: &take})
		switch {
		case err != nil:
			logf(u.log, "couldn't use the copy of the repository kept for %s, so cloning without it: %s", u.site.ID(), firstLine(err.Error()))
			return false
		case res.From.ExitCode == 0 && res.To != nil && res.To.ExitCode == 0:
			logf(u.log, "started from the copy of the repository kept for %s", u.site.ID())
			return true
		case res.From.ExitCode == storeCold || res.From.ExitCode == storeBehind:
			if proven, err = u.fill(ctx); err != nil {
				logf(u.log, "couldn't keep a copy of the repository for %s, so cloning without it: %s", u.site.ID(), err)
				return false
			}
		case res.From.ExitCode == storeRefused:
			logf(u.log, "the remote didn't show this run its base branch, so the copy kept for %s wasn't used: %s", u.site.ID(), said(res.From))
			return false
		default:
			// When the site's command fails first, the store's fails for
			// want of a reader, and has nothing to say.
			failed := res.From
			if res.To != nil && (failed.ExitCode == 0 || len(failed.Stderr) == 0) {
				failed = *res.To
			}
			logf(u.log, "couldn't copy out the repository kept for %s, so cloning without it: %s", u.site.ID(), said(failed))
			return false
		}
	}
	logf(u.log, "the copy of the repository kept for %s kept changing, so cloning without it", u.site.ID())
	return false
}

// fill makes the copy or brings it up to date, and returns the commit this
// run fetched for it. One run does at a time: any other waits for it, then
// is given "" and asks for the copy again, with its own sign-in.
func (u *storeUse) fill(ctx context.Context) (string, error) {
	p := u.p
	p.mu.Lock()
	if at, ok := p.storeFailed[u.id]; ok {
		if p.o.Now().Before(at.Add(storeRetry)) {
			p.mu.Unlock()
			return "", errors.New("it couldn't be filled lately")
		}
		delete(p.storeFailed, u.id)
	}
	if filling, ok := p.storeFills[u.id]; ok {
		p.mu.Unlock()
		u.step("waiting for another run to fetch the repository")
		select {
		case <-filling:
			u.step(cloningStep)
			return "", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	done := make(chan struct{})
	p.storeFills[u.id] = done
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.storeFills, u.id)
		p.mu.Unlock()
		close(done)
	}()
	res, err := u.site.StoreRun(ctx, extension.StoreCommand{Key: u.key, From: storeCommand(storeScriptFill, u.cfg.Repository, u.cfg.BaseBranch, u.cfg.CloneFilter,
		strconv.FormatFloat(u.cfg.DiskFullPercent, 'f', -1, 64), strconv.FormatUint(u.cfg.DiskReserveBytes>>10, 10), strconv.Itoa(u.packs))})
	tip := strings.TrimSpace(string(res.From.Stdout))
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil:
		u.failed()
		return "", errors.New(firstLine(err.Error()))
	case res.From.ExitCode == storeRefused:
		// It says something of this run, not of the copy: the next may fill it.
		return "", errors.New("the remote didn't show this run its base branch: " + said(res.From))
	case res.From.ExitCode == storeFull:
		u.failed()
		return "", errors.New("its disk is too full")
	case res.From.ExitCode != 0 || !commitID.MatchString(tip):
		u.failed()
		return "", errors.New(said(res.From))
	}
	logf(u.log, "brought the copy of the repository kept for %s up to date", u.site.ID())
	return tip, nil
}

// failed leaves the copy alone for a while.
func (u *storeUse) failed() {
	u.p.mu.Lock()
	u.p.storeFailed[u.id] = u.p.o.Now()
	u.p.mu.Unlock()
}

// distrust drops a copy a clone couldn't be made from, and leaves it alone
// for a while.
func (u *storeUse) distrust(ctx context.Context) {
	u.failed()
	_, _ = u.drop(ctx, "")
}

// drop removes the copy, only when it is on a disk of totalK KiB if that is
// given, and reports whether it did.
func (u *storeUse) drop(ctx context.Context, totalK string) (bool, error) {
	if u == nil {
		return false, nil
	}
	res, err := u.site.StoreRun(ctx, extension.StoreCommand{Key: u.key, From: storeCommand(storeScriptDrop, totalK)})
	return err == nil && res.From.ExitCode == 0, err
}

// said is what a command that failed said of it, on one line.
func said(r extension.SiteResult) string {
	if msg := firstLine(redact(string(r.Stderr))); msg != "" {
		return msg
	}
	return fmt.Sprintf("exit status %d", r.ExitCode)
}
