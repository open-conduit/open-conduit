#!/bin/sh
# Runs scripts/release.sh with the real semantic-release and .releaserc.json
# against a throwaway repository whose main moves on, with stand-ins for
# everything that publishes. Needs `make release-deps`.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
semantic_release=$root/tools/release/node_modules/.bin/semantic-release
test -x "$semantic_release" || { echo "test-release: run make release-deps first" >&2; exit 1; }
work=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$work"' EXIT
export HOME="$work" TMPDIR="$work" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$work/gitconfig"
unset GITHUB_TOKEN GH_TOKEN GITHUB_EVENT_PATH GITHUB_SHA
# What the release workflow's runner sets; CI runs this for pull requests,
# where semantic-release would refuse.
export GITHUB_ACTIONS=true GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main

origin=$work/remote/acme/widgets
git config --global user.name test
git config --global user.email test@example.com
# Not main, as on a runner.
git config --global init.defaultBranch master
git config --global advice.detachedHead false
# The checkouts name a GitHub URL, as on a runner; it leads to $origin.
git config --global "url.$work/remote/.insteadOf" https://github.com/

die() {
	echo "FAIL: $1" >&2
	cat "$work/log" >&2
	exit 1
}
ok() { echo "ok: $1"; }
commit() { git -C "$work/dev" commit --quiet --allow-empty -m "$1" && git -C "$work/dev" push --quiet origin main; }
# A checkout of main as it is now, in $work/$1, as the workflow makes one.
checkout() {
	git clone --quiet https://github.com/acme/widgets "$work/$1"
	mkdir -p "$work/$1/tools/release"
	ln -s "$root/tools/release/node_modules" "$work/$1/tools/release/node_modules"
}
sha() { git -C "$work/$1" rev-parse HEAD; }
release() {
	dir=$1
	shift
	: >"$work/published"
	(cd "$work/$dir" && PATH="$work/bin:$PATH" PUBLISHED="$work/published" scripts/release.sh "$@") >"$work/log" 2>&1
}
# release_with VAR=value <checkout> [flag]: a subshell, since sh may keep a
# variable set for a function call after it returns.
release_with() (
	export "${1?}"
	shift
	release "$@"
)
said() { grep -qF -- "$1" "$work/log" || die "expected the output to say: $1"; }
tag_at() { git -C "$origin" rev-parse --verify --quiet "refs/tags/$1^{commit}" || true; }

mkdir -p "$work/bin" "$work/dev/scripts"
git init --quiet --bare --initial-branch=main "$origin"
cat >"$work/bin/goreleaser" <<'STUB'
#!/bin/sh
echo "goreleaser $GATEWAY_IMAGE $(git describe --tags --exact-match)" >>"$PUBLISHED"
cp .local/release-notes.md "$PUBLISHED.notes"
test -z "${FAIL_GORELEASER:-}"
STUB
cat >"$work/bin/gh" <<'STUB'
#!/bin/sh
test -z "${NO_GITHUB_RELEASE:-}"
STUB
for name in gateway sdk image; do
	printf '#!/bin/sh\necho "%s $1" >>"$PUBLISHED"\necho %s-ref\n' "$name" "$name" >"$work/dev/scripts/publish-$name.sh"
done
cp "$root/.releaserc.json" "$root/.gitignore" "$work/dev/"
# .gitignore's pattern matches a directory, not the link used here.
echo /tools/release/node_modules >>"$work/dev/.gitignore"
cp "$root/scripts/release.sh" "$root/scripts/publish-release.sh" "$work/dev/scripts/"
chmod +x "$work/bin/"* "$work/dev/scripts/"*
git -C "$work/dev" init --quiet --initial-branch=main
git -C "$work/dev" remote add origin https://github.com/acme/widgets
git -C "$work/dev" add -A
git -C "$work/dev" commit --quiet -m 'feat: first'
git -C "$work/dev" tag v1.0.0
git -C "$work/dev" push --quiet origin main v1.0.0

checkout quiet
release quiet || die "a run with nothing to release failed"
said "Nothing to release"
if release_with "NO_GITHUB_RELEASE=1" quiet; then die "a tag with no GitHub release passed as nothing to release"; fi
said "delete its tag"
ok "nothing to release passes, unless the last release never went out"

commit 'feat: checked'
checkout checked
checked=$(sha checked)
commit 'feat!: merged during the checks'

# The control: semantic-release by itself gives up here, and exits 0.
(cd "$work/checked" && "$semantic_release" --dry-run) >"$work/log" 2>&1 || die "semantic-release alone failed"
said "is behind the remote one"

release checked --dry-run || die "the dry run failed"
said "would release v1.1.0 from $checked"
[ -z "$(tag_at v1.1.0)" ] && [ ! -s "$work/published" ] || die "the dry run published something"
ok "a dry run says what it would release, and publishes nothing"

# As the workflow checks out a branch: with no main beside it.
checkout branch
git -C "$work/branch" checkout --quiet -b other
git -C "$work/branch" branch --quiet -D main
git -C "$work/branch" commit --quiet --allow-empty -m 'feat: not merged yet'
release_with "GITHUB_REF=refs/heads/other" branch --dry-run || die "a dry run of a branch failed"
said "would release v2.0.0 from $(sha branch)"
if release_with "GITHUB_REF=refs/heads/other" branch; then die "released a branch"; fi
said "$(sha branch) is not on main"
[ -z "$(tag_at v2.0.0)" ] && [ ! -s "$work/published" ] || die "a branch published something"
checkout own
main=$(sha own)
git -C "$work/own" checkout --quiet -b other
git -C "$work/own" commit --quiet --allow-empty -m 'feat: not merged yet'
if release_with "GITHUB_ACTIONS=" own --dry-run; then die "a dry run of a branch passed outside the workflow"; fi
said "$(sha own) is not on main"
[ "$(git -C "$work/own" rev-parse main)" = "$main" ] || die "a dry run moved someone's own main"
ok "a branch gets a dry run in the workflow only, and no release"

if release_with "GITHUB_REF=refs/heads/other" checked; then die "a run semantic-release refused passed"; fi
said "stopped before it read the commits"
if release_with "GITHUB_SHA=$(sha quiet)" checked; then die "released a commit that wasn't checked"; fi
said "but the checks ran on"
[ -z "$(tag_at v1.1.0)" ] || die "a refused run left a tag"
ok "a run that can't release fails"

release_with "GITHUB_SHA=$checked" checked || die "the release failed after main moved on"
said "Released v1.1.0 from $checked"
[ "$(tag_at v1.1.0)" = "$checked" ] || die "v1.1.0 is not at the checked commit"
[ "$(cat "$work/published")" = "gateway 1.1.0
sdk 1.1.0
goreleaser gateway-ref v1.1.0
image 1.1.0" ] || die "published: $(cat "$work/published")"
grep -q checked "$work/published.notes" || die "the notes leave out the checked commit"
if grep -q 'merged during' "$work/published.notes"; then die "the notes have a commit that wasn't released"; fi
grep -q 'https://github.com/acme/widgets/compare/v1.0.0...v1.1.0' "$work/published.notes" || die "the notes link to the wrong place: $(cat "$work/published.notes")"
ok "a release goes out for the checked commit after main has moved on"

checkout next
if release_with "FAIL_GORELEASER=1" next; then die "a failed publish passed"; fi
said "The release failed"
git -C "$origin" tag -d v2.0.0 >/dev/null
rm -rf "$work/next"
checkout next
release next || die "the next release failed"
[ "$(tag_at v2.0.0)" = "$(sha next)" ] || die "the next release did not take the commit merged during the checks"
ok "the next release takes what merged during the checks"

git -C "$origin" tag -d v1.1.0 >/dev/null
git -C "$work/checked" tag -d v1.1.0 >/dev/null
if release checked; then die "released a commit older than the last release"; fi
said "a later commit already has v2.0.0"
ok "an old run can't release behind a newer version"
