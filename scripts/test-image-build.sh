#!/bin/sh
# Runs scripts/publish-image.sh (with scripts/pull-image.sh) against a
# stand-in docker whose registries can be down: a build of the daemon's
# image must go through an outage of Docker Hub, as on 11 December 2026,
# whether it is a release's push or a check, and fail when no registry has
# what it needs. Nothing is built and no registry is called.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$work"' EXIT
unset OPEN_CONDUIT_DOCKER_CONTEXT PULL_IMAGE_TIMEOUT RELEASE_DIR IMAGE_REPOSITORY

die() {
	echo "FAIL: $1" >&2
	cat "$work/calls" "$work/log" >&2
	exit 1
}
ok() { echo "ok: $1"; }
# fresh: a machine that has no image and no builder yet, as a runner is.
fresh() {
	rm -rf "$work/state"
	mkdir "$work/state"
}
# build <registries that are down> [--check | --load]: version 1.2.3 built,
# and without a mode pushed, as a release does.
build() {
	down=$1
	shift
	: >"$work/calls"
	(cd "$work/repo" && PATH="$work/bin:$PATH" CALLS="$work/calls" STATE="$work/state" DOWN="$down" IMAGE_REPOSITORY=registry.test/daemon scripts/publish-image.sh "$@" 1.2.3) >"$work/log" 2>&1
}
called() { grep -qF -- "$1" "$work/calls" || die "expected docker to be called with: $1"; }
never() { if grep -qF -- "$1" "$work/calls"; then die "docker was called with: $1"; fi; }
said() { grep -qF -- "$1" "$work/log" || die "expected the output to say: $1"; }

mkdir -p "$work/bin" "$work/repo/scripts" "$work/repo/dist/release" "$work/pack/extensions"
cat >"$work/bin/docker" <<'STUB'
#!/bin/sh
# A Docker with no image and no builder, which runs amd64 only until QEMU is
# registered. The registries named in $DOWN don't answer; docker.io is
# Docker Hub, which a reference that names no registry goes to.
echo "$*" >>"$CALLS"
up() {
	case $1 in
	*/*) host=${1%%/*} ;;
	*) host= ;;
	esac
	case $host in
	*.*) ;;
	*) host=docker.io ;;
	esac
	case " $DOWN " in
	*" $host "*)
		echo "Get \"https://$host/v2/\": 504 Gateway Timeout" >&2
		return 1
		;;
	esac
}
case "$1 $2" in
"version --format") echo amd64 ;;
"image inspect") test -e "$STATE/$(echo "$3" | tr '/:@' '___')" ;;
"pull -q") up "$3" && : >"$STATE/$(echo "$3" | tr '/:@' '___')" ;;
"run --privileged") : >"$STATE/qemu" ;;
"buildx create") : >"$STATE/builder" ;;
"buildx rm") rm -f "$STATE/builder" ;;
"buildx inspect")
	test -e "$STATE/builder" || exit 1
	platforms="linux/amd64, linux/amd64/v2"
	if [ -e "$STATE/qemu" ]; then
		platforms="$platforms, linux/arm64"
	fi
	echo "Platforms: $platforms"
	;;
"buildx imagetools") up "$5" ;;
"buildx build" | "build --build-arg") ;;
*)
	echo "docker stand-in: unexpected call: $*" >&2
	exit 64
	;;
esac
STUB
chmod +x "$work/bin/docker"
cp -R "$root/image" "$work/repo/image"
cp "$root/scripts/publish-image.sh" "$root/scripts/pull-image.sh" "$work/repo/scripts/"
for file in open-conduit os LICENSE extensions/one; do
	echo built >"$work/pack/$file"
done
for arch in amd64 arm64; do
	tar -czf "$work/repo/dist/release/open-conduit_1.2.3_linux_$arch.tar.gz" -C "$work/pack" open-conduit os extensions LICENSE
done
: >"$work/calls"
: >"$work/log"

# The pins and the base image, read from where they are kept.
buildkit=$(sed -n "s/^buildkit='\(sha256:[0-9a-f]*\) .*/\1/p" "$root/scripts/publish-image.sh")
binfmt=$(sed -n "s/^binfmt='\(sha256:[0-9a-f]*\) .*/\1/p" "$root/scripts/publish-image.sh")
node=$(sed -n 's/^ARG NODE_IMAGE=//p' "$root/image/Dockerfile")
[ -n "$buildkit" ] && [ -n "$binfmt" ] && [ -n "$node" ] || die "a pin or the base image is not where this test reads it"

fresh
build "" || die "a release's build failed with every registry up"
called "buildx create --name open-conduit-image --driver docker-container --driver-opt image=moby/buildkit@$buildkit"
called "run --privileged --rm tonistiigi/binfmt@$binfmt --install all"
called "--platform linux/amd64,linux/arm64 --build-arg NODE_IMAGE=$node -f image/Dockerfile -t registry.test/daemon:1.2.3 -t registry.test/daemon:1.2 -t registry.test/daemon:latest --push"
ok "a release takes BuildKit, the emulator and the base image from Docker Hub while it answers"

fresh
build docker.io || die "a release's build failed while Docker Hub was down"
called "--driver-opt image=mirror.gcr.io/moby/buildkit@$buildkit"
called "run --privileged --rm mirror.gcr.io/tonistiigi/binfmt@$binfmt --install all"
called "--build-arg NODE_IMAGE=public.ecr.aws/docker/library/$node -f image/Dockerfile -t registry.test/daemon:1.2.3"
never "NODE_IMAGE=$node "
said "building from public.ecr.aws/docker/library/$node after:"
said "504 Gateway Timeout"
build "docker.io public.ecr.aws" --check || die "a check failed with one copy of the base image left"
called "--platform linux/amd64,linux/arm64 --build-arg NODE_IMAGE=mirror.gcr.io/library/$node -f image/Dockerfile dist/image"
never "--push"
build docker.io --load || die "a build for this Docker failed while Docker Hub was down"
called "build --build-arg TARGETARCH=amd64 --build-arg NODE_IMAGE=public.ecr.aws/docker/library/$node -f image/Dockerfile -t open-conduit:dev"
ok "a build goes through an outage of Docker Hub, on the copies other registries serve"

# The machine has its builder by now, so only the base image is missing.
if build "docker.io public.ecr.aws mirror.gcr.io"; then die "a build passed with no base image"; fi
said "no registry answered for $node"
never "buildx build"
fresh
if build "docker.io mirror.gcr.io"; then die "a build passed with no BuildKit"; fi
said "no registry served $buildkit"
never "buildx create"
never "buildx build"
ok "a build fails when no registry has what it needs"
