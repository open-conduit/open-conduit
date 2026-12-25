#!/bin/sh
# Releases the commit that is checked out, whatever has merged to main since.
#
#   scripts/release.sh            tag and publish the next version
#   scripts/release.sh --dry-run  only print the next version and its notes;
#                                 in the workflow, of a branch too
#
# The release workflow runs this on the commit its checks passed on
# (GITHUB_SHA). semantic-release only releases the tip of a branch: once main
# has moved on it publishes nothing and exits 0 (#1267). So it is given a copy
# of the repository in which main ends at this commit, and everything it reads
# or pushes goes there. Its tag reaches the real repository as the first step
# of publishing (scripts/publish-release.sh).
#
# It exits 0 only when it released (or, in a dry run, would release) or when
# there is nothing to release. semantic-release exits 0 for other reasons too,
# so .releaserc.json has it record how far it got in .local/release: analysed
# once it has read the commits, version once it has picked one.
set -eu
dry_run=
case "${1:-}" in
--dry-run) dry_run=yes ;;
'') ;;
*) echo "usage: release.sh [--dry-run]" >&2; exit 2 ;;
esac

fail() {
	echo "::error::$1"
	exit 1
}
say() {
	echo "::notice::$1"
}

cd "$(git rev-parse --show-toplevel)"
head=$(git rev-parse HEAD)
[ "$head" = "${GITHUB_SHA:-$head}" ] || fail "Not released: $head is checked out, but the checks ran on $GITHUB_SHA."

git fetch --quiet --tags origin +refs/heads/main:refs/release/main
if [ -n "$dry_run" ] && [ "${GITHUB_ACTIONS:-}" = true ]; then
	# The workflow's dry run may be of a branch: that is how a change to the
	# release is tried before it merges. semantic-release releases only main,
	# by the name the run gives and by the local branch, so the runner's
	# checkout becomes main. Nobody else's does: this would move their main.
	export GITHUB_REF=refs/heads/main
	git checkout --quiet -B main
else
	git merge-base --is-ancestor "$head" refs/release/main || fail "Not released: $head is not on main."
fi
# Only a rerun of an old run gets here: its version would be out of order.
newer=$(git tag --list 'v*' --merged refs/release/main --no-merged "$head" | tr '\n' ' ')
[ -z "$newer" ] || fail "Not released: a later commit already has ${newer% }. Start a new run instead."

state=$PWD/.local/release
rm -rf "$state"
mkdir -p "$state"
git init --quiet --bare --initial-branch=main "$state/mirror.git"
git push --quiet "$state/mirror.git" "$head:refs/heads/main" 'refs/tags/*:refs/tags/*'

# Git swaps the repository's URL for the copy's, with or without .git, for
# semantic-release alone. semantic-release still sees the real URL, which the
# links in its notes need.
url=$(git config --get remote.origin.url)
url=${url%.git}
GIT_CONFIG_COUNT=2 \
	GIT_CONFIG_KEY_0="url.$state/mirror.git.insteadOf" GIT_CONFIG_VALUE_0="$url" \
	GIT_CONFIG_KEY_1="url.$state/mirror.git.insteadOf" GIT_CONFIG_VALUE_1="$url.git" \
	tools/release/node_modules/.bin/semantic-release ${dry_run:+--dry-run} ||
	fail "The release failed; semantic-release's output above says why."

[ -e "$state/analysed" ] || fail "Not released: semantic-release stopped before it read the commits; its output above says why."
if [ ! -s "$state/version" ]; then
	last=$(git describe --tags --abbrev=0 --match 'v*' "$head")
	# A release that failed after tagging leaves a tag that hides its commits.
	gh release view "$last" --json tagName >/dev/null ||
		fail "Not released: no commit since $last needs a release, but no GitHub release was found for $last. If that release failed, delete its tag (git push origin :refs/tags/$last) and run this again."
	say "Nothing to release: no feat, fix, perf or breaking commit since $last."
	exit 0
fi
tag=v$(cat "$state/version")
if [ -n "$dry_run" ]; then
	say "Dry run: would release $tag from $head."
	exit 0
fi
tagged=$(git ls-remote origin "refs/tags/$tag" | cut -f1)
[ "$tagged" = "$head" ] || fail "Not released: $tag is at ${tagged:-no commit} on GitHub, not $head."
say "Released $tag from $head."
