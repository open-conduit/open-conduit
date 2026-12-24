#!/bin/sh
# Builds the daemon's image from the Linux archives in dist/release (what
# `make release-snapshot` writes) and checks it: `make image` runs this.
#
# It builds both platforms as a release does, without keeping them
# (scripts/publish-image.sh --check), then loads Docker's own as
# open-conduit:dev and checks it: the daemon and os report the archives'
# version, claude, git and the bundled packages are there, it runs as the
# conduit user (uid 10001), and the entry point installs a mounted config
# owner-only and removes it once it is no longer mounted.
#
# IMAGE_PLATFORMS=own leaves out the build of both platforms, which takes
# minutes (one of them is emulated) and reads only how the image is built,
# not what the binaries do. CI sets it when that build has passed for these
# files already (scripts/checked.py).
#
# It is a script, not a recipe in the Makefile, so that what decides how the
# image is built and checked is a short list of files: this one,
# scripts/publish-image.sh and image/ among them (IMAGE_FILES in
# scripts/checked.py).
set -eu
platforms=${IMAGE_PLATFORMS:-both}
case $platforms in
both | own) ;;
*)
	echo "image: IMAGE_PLATFORMS is both or own, not $platforms" >&2
	exit 2
	;;
esac
release=${RELEASE_DIR:-dist/release}
archive=
for file in "$release"/open-conduit_*_linux_amd64.tar.gz; do
	if [ -f "$file" ]; then
		archive=$file
		break
	fi
done
test -n "$archive" || { echo "image: no release archive in $release; run make release-snapshot first" >&2; exit 1; }
version=$(basename "$archive" _linux_amd64.tar.gz)
version=${version#open-conduit_}

built="Docker's own platform builds"
if [ "$platforms" = both ]; then
	scripts/publish-image.sh --check "$version"
	built="both platforms build"
fi
scripts/publish-image.sh --load "$version"
docker run --rm open-conduit:dev --version | grep -q "^open-conduit $version "
docker run --rm --entrypoint /opt/open-conduit/os open-conduit:dev --version | grep -q "^os $version "
docker run --rm --entrypoint id open-conduit:dev -u | grep -qx 10001
docker run --rm --entrypoint claude open-conduit:dev --version >/dev/null
docker run --rm --entrypoint git open-conduit:dev --version >/dev/null
docker run --rm open-conduit:dev extension list | grep -q '^  claude-code .*(bundled with open-conduit)'

# A config and secrets to mount. The container copies them to a directory it
# can change, which stands for the mount coming and going.
mkdir -p dist/image/mount
printf '{}\n' >dist/image/mount/config.json
printf '{"k": "v"}\n' >dist/image/mount/secrets.json
chmod 0755 dist/image/mount
chmod 0644 dist/image/mount/*.json
# shellcheck disable=SC2016 # the container's shell expands these
docker run --rm -v "$PWD/dist/image/mount:/mnt/oc:ro" --entrypoint sh open-conduit:dev -c '
	set -e
	d=.config/open-conduit
	mkdir -p /tmp/now
	export OPEN_CONDUIT_CONFIG_SOURCE=/tmp/now
	cp /mnt/oc/config.json /mnt/oc/secrets.json /tmp/now/
	open-conduit-entrypoint version >/dev/null 2>&1
	test "$(stat -c %a:%u $d/config.json)" = 600:10001
	test "$(stat -c %a:%u $d/secrets.json)" = 600:10001
	rm /tmp/now/secrets.json
	open-conduit-entrypoint version >/dev/null 2>&1
	test -f $d/config.json
	test ! -e $d/secrets.json
	test ! -e $d/secrets.json.from-mount
	rm /tmp/now/config.json
	printf "{}\n" >$d/secrets.json
	chmod 0600 $d/secrets.json
	open-conduit-entrypoint version >/dev/null 2>&1
	test ! -e $d/config.json
	test -f $d/secrets.json
'
echo "image open-conduit:dev: $built; open-conduit and os $version, claude, git, uid 10001, mounted config installed 0600 and removed once unmounted"
