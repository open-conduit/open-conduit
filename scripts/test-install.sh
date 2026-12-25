#!/bin/sh
# Runs install.sh with stand-ins for curl, which serves the releases made
# here, and cosign: which releases install without a signature, and which
# never do. Nothing is downloaded, and it installs into a directory of its own.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$work"' EXIT
unset OPEN_CONDUIT_VERSION BIN_DIR INSTALL_DIR

die() {
	echo "FAIL: $1" >&2
	cat "$work/log" >&2
	exit 1
}
ok() { echo "ok: $1"; }
said() { grep -qF -- "$1" "$work/log" || die "expected the output to say: $1"; }

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac

# tools are what install.sh finds on PATH: the machine's own, but for curl
# and cosign, so that a cosign installed here is never the one it runs.
mkdir -p "$work/tools" "$work/cosign" "$work/releases" "$work/pack"
for tool in uname tr sed head mktemp rm grep cut sha256sum shasum perl tar gzip mkdir install cp ln cat; do
	if path=$(command -v "$tool"); then ln -s "$path" "$work/tools/$tool"; fi
done
cat >"$work/tools/curl" <<'STUB'
#!/bin/sh
# curl -fsSL [-o FILE] URL, over $RELEASES: <tag>/<file> for a release's
# files, and latest for the tag GitHub's API calls the latest.
out=
while [ $# -gt 1 ]; do
	case $1 in
	-o) out=$2; shift ;;
	esac
	shift
done
case $1 in
https://api.github.com/repos/open-conduit/open-conduit/releases/latest)
	printf '{\n  "tag_name": "%s",\n  "draft": false\n}\n' "$(cat "$RELEASES/latest")"
	exit ;;
https://github.com/open-conduit/open-conduit/releases/download/*) file=$RELEASES/${1#*/releases/download/} ;;
*) echo "curl stand-in: unexpected URL: $1" >&2; exit 64 ;;
esac
[ -f "$file" ] || { echo "curl: (22) The requested URL returned error: 404" >&2; exit 22; }
cp "$file" "$out"
STUB
cat >"$work/cosign/cosign" <<'STUB'
#!/bin/sh
# cosign verify-blob --bundle BUNDLE --certificate-identity ID
# --certificate-oidc-issuer ISSUER FILE. A bundle made here is the signer,
# the issuer and the bytes signed.
[ "$1 $2 $4 $6" = "verify-blob --bundle --certificate-identity --certificate-oidc-issuer" ] && [ $# -eq 8 ] || { echo "cosign stand-in: unexpected call: $*" >&2; exit 64; }
{ echo "$5"; echo "$7"; cat "$8"; } >"$3.expected"
[ "$(cat "$3")" = "$(cat "$3.expected")" ]
STUB
chmod +x "$work/tools/curl" "$work/cosign/cosign"

workflow=https://github.com/open-conduit/open-conduit/.github/workflows/release.yml@refs/heads/main
# publish <tag> [signer]: a release, signed when a signer is given.
publish() {
	dir=$work/releases/$1
	archive=open-conduit_${1#v}_${os}_$arch.tar.gz
	mkdir -p "$dir"
	for file in open-conduit os; do echo "$file $1" >"$work/pack/$file"; done
	tar -czf "$dir/$archive" -C "$work/pack" open-conduit os
	if command -v sha256sum >/dev/null 2>&1; then sum=$(sha256sum "$dir/$archive"); else sum=$(shasum -a 256 "$dir/$archive"); fi
	echo "${sum%% *}  $archive" >"$dir/checksums.txt"
	if [ $# -gt 1 ]; then
		{ echo "$2"; echo https://token.actions.githubusercontent.com; cat "$dir/checksums.txt"; } >"$dir/checksums.txt.sigstore.json"
	fi
}
latest() { echo "$1" >"$work/releases/latest"; }
# run <cosign's directory, or nothing> [VAR=value...]: install.sh into an
# empty home.
run() {
	path=${1:+$1:}$work/tools
	shift
	rm -rf "${work:?}/home"
	mkdir "$work/home"
	env "$@" HOME="$work/home" PATH="$path" RELEASES="$work/releases" TMPDIR="$work" /bin/sh "$root/install.sh" >"$work/log" 2>&1
}
run_install() { run "$work/cosign" "$@"; }
installed() {
	[ "$(cat "$work/home/.local/bin/open-conduit" 2>/dev/null)" = "open-conduit $1" ] && [ "$(cat "$work/home/.local/lib/open-conduit/os")" = "os $1" ] || die "$1 was not installed"
}
nothing_installed() { [ -z "$(ls -A "$work/home")" ] || die "something was installed"; }
# refuses <what> [VAR=value...]: an install that must stop for want of a
# signature, with nothing in place.
refuses() {
	what=$1
	shift
	if run_install "$@"; then die "installed $what with no signature"; fi
	said "couldn't download the signature for"
	nothing_installed
}
: >"$work/log"

publish v2.3.4 "$workflow"
latest v2.3.4
run_install || die "a signed latest release didn't install"
said "verified the signature on checksums.txt"
installed v2.3.4
publish v1.15.0 "$workflow"
run_install OPEN_CONDUIT_VERSION=v1.15.0 || die "a signed release named by version didn't install"
said "verified the signature on checksums.txt"
installed v1.15.0
ok "a signed release installs, the latest or one named"

publish v2.3.5 https://github.com/someone/fork/.github/workflows/release.yml@refs/heads/main
latest v2.3.5
if run_install; then die "installed a release another workflow signed"; fi
said "is not signed by the open-conduit/open-conduit release workflow"
nothing_installed
ok "a release someone else signed is refused"

for tag in v2.4.0 v1.15.0-rc.1 v1.14.9 v0.1.0; do
	rm -rf "$work/releases/$tag"
	publish "$tag"
	latest "$tag"
	refuses "the version it chose, $tag,"
done
ok "the version it chose is refused without a signature, whatever its number"

# The same number, named, is the one case that needs none.
for tag in v1.14.9 v1.9.20 v0.1.0; do
	publish "$tag"
	run_install "OPEN_CONDUIT_VERSION=$tag" || die "$tag, from before signing, didn't install"
	said "warning: $tag is from before releases were signed (v1.15.0)"
	installed "$tag"
done
ok "a named release from before signing installs with a warning"

rm -rf "$work/releases/v1.15.0"
for tag in v1.15.0 v1.15.1 v1.20.0 v2.0.0 v10.0.0; do
	publish "$tag"
	refuses "$tag" "OPEN_CONDUIT_VERSION=$tag"
done
ok "a named release from after signing began is refused without a signature"

for tag in v1.14.0-rc.1 v1.14.0+build v1.14 v1 v1.14.0.1 v1..0 v.1.0 v1.14. nightly vv1.14.0 v99999999999999999999.0.0; do
	publish "$tag"
	refuses "$tag" "OPEN_CONDUIT_VERSION=$tag"
done
ok "a named version that isn't x.y.z is refused without a signature"

latest v2.4.0
run "" || die "the latest release didn't install without cosign"
said "cosign isn't installed, so the release's signature isn't checked"
installed v2.4.0
echo "0000  open-conduit_2.4.0_${os}_$arch.tar.gz" >"$work/releases/v2.4.0/checksums.txt"
if run ""; then die "installed an archive that doesn't match its checksum"; fi
said "checksum mismatch"
nothing_installed
ok "without cosign it installs on the checksum, and says so"
