#!/bin/sh
# Builds the daemon's image (image/Dockerfile) from the Linux release
# archives GoReleaser wrote into dist/release.
#
#   scripts/publish-image.sh <version>          linux/amd64 and linux/arm64, pushed as
#                                               <version>, <major>.<minor> and latest
#   scripts/publish-image.sh --check <version>  both platforms, built and kept nowhere
#   scripts/publish-image.sh --load <version>   Docker's own platform, loaded as open-conduit:dev
#
# The release (scripts/publish-release.sh) pushes after GoReleaser has published the
# archives; `make image` (which CI runs on the archives `make
# release-snapshot` built, before anything is tagged) checks and loads. The
# Dockerfile runs apt and npm, so building the other platform needs
# emulation: when the builder can't run one of them, this registers QEMU
# with the host's kernel (tonistiigi/binfmt, as docker/setup-qemu-action
# does), which needs a privileged container. A multi-platform build needs a
# docker-container builder, so it uses one of its own (open-conduit-image).
# Pushing needs a login to the registry.
#
# What a build fetches from Docker Hub has a second home, so an outage of one
# registry doesn't fail it (Docker Hub's sign-in service was down for an
# evening in December 2026, and every image build failed before it began).
# The builder's BuildKit and the QEMU installer are pinned by digest and
# come from the first registry that serves the digest
# (scripts/pull-image.sh). The Dockerfile's base image stays a tag, so a
# release takes the base as it is that day, and is taken at the first
# registry that answers for the tag: Docker Hub, then the copies of Docker's
# official images at public.ecr.aws and mirror.gcr.io, whose tag can be
# behind Docker Hub's. The build says so when it used one of them.
#
# To move a pin, see "Images the checks pull" in CONTRIBUTING.md. A builder
# that already exists keeps the BuildKit it was made with until
# `docker buildx rm open-conduit-image`.
set -eu
mode=push
case "${1:-}" in
--check | --load)
	mode=${1#--}
	shift
	;;
esac
version=${1:?usage: publish-image.sh [--check | --load] <version>}
repo=${IMAGE_REPOSITORY:-ghcr.io/open-conduit/open-conduit}
release=${RELEASE_DIR:-dist/release}
context=dist/image
builder=open-conduit-image
# moby/buildkit:buildx-stable-1 on 24 December 2026 (BuildKit v0.35.2), and
# tonistiigi/binfmt:qemu-v9.2.2: each a digest, then the repositories that
# serve it.
buildkit='sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c moby/buildkit mirror.gcr.io/moby/buildkit'
binfmt='sha256:1b804311fe87047a4c96d38b4b3ef6f62fca8cd125265917a9e3dc3c996c39e6 tonistiigi/binfmt mirror.gcr.io/tonistiigi/binfmt'

if [ "$mode" = load ]; then
	arches=$(docker version --format '{{.Server.Arch}}')
	case $arches in
	amd64 | arm64) ;;
	*) echo "publish-image: Docker's architecture $arches has no release archive" >&2; exit 1 ;;
	esac
else
	arches="amd64 arm64"
fi

rm -rf "$context"
mkdir -p "$context"
cp image/entrypoint.sh "$context/"
platforms=
for arch in $arches; do
	archive="$release/open-conduit_${version}_linux_$arch.tar.gz"
	test -f "$archive" || { echo "publish-image: $archive is missing; run GoReleaser first" >&2; exit 1; }
	mkdir -p "$context/linux-$arch"
	tar -xzf "$archive" -C "$context/linux-$arch" open-conduit os extensions LICENSE
	platforms="${platforms:+$platforms,}linux/$arch"
done

# base prints the Dockerfile's base image (its NODE_IMAGE default) at the
# first registry that answers for it. --raw asks for the tag's one manifest;
# the formatted inspect fetches every platform's too, a burst that
# public.ecr.aws has answered with 429. A request is bounded where there is
# a timeout command, so a registry that hangs doesn't hold the build.
base() {
	name=$(sed -n 's/^ARG NODE_IMAGE=//p' image/Dockerfile)
	test -n "$name" || { echo "publish-image: image/Dockerfile has no ARG NODE_IMAGE default" >&2; return 1; }
	bound=
	if command -v timeout >/dev/null 2>&1; then
		bound='timeout 60'
	fi
	failed=
	for ref in "$name" "public.ecr.aws/docker/library/$name" "mirror.gcr.io/library/$name"; do
		# shellcheck disable=SC2086 # bound is a command and its argument, or nothing
		if said=$($bound docker buildx imagetools inspect --raw "$ref" 2>&1 >/dev/null); then
			test -z "$failed" || echo "publish-image: building from $ref after:$failed" >&2
			echo "$ref"
			return 0
		fi
		failed="$failed
  $ref: $(printf '%s' "${said:-no answer in time}" | tr '\n' ' ')"
	done
	echo "publish-image: no registry answered for $name:$failed" >&2
	return 1
}
node=$(base)

if [ "$mode" = load ]; then
	docker build --build-arg "TARGETARCH=$arches" --build-arg "NODE_IMAGE=$node" -f image/Dockerfile -t open-conduit:dev "$context"
	exit 0
fi

# missing prints each platform the builder can't run.
missing() {
	can=$(docker buildx inspect --bootstrap "$builder" | sed -n 's/^Platforms: *//p')
	for arch in $arches; do
		case ", $can," in
		*", linux/$arch,"* | *", linux/$arch*,"*) ;;
		*) echo "linux/$arch" ;;
		esac
	done
}
# create makes the builder on the pinned BuildKit. The driver pulls the
# image it is given again when it starts, from the registry that has just
# answered, and uses the copy pull-image.sh left here if that fails.
create() {
	# shellcheck disable=SC2086 # the pin is a digest and its repositories
	image=$(scripts/pull-image.sh $buildkit)
	docker buildx create --name "$builder" --driver docker-container --driver-opt "image=$image" >/dev/null
}
docker buildx inspect "$builder" >/dev/null 2>&1 || create
if [ -n "$(missing)" ]; then
	echo "publish-image: registering QEMU for $(missing | tr '\n' ' ')" >&2
	# shellcheck disable=SC2086 # the pin is a digest and its repositories
	installer=$(scripts/pull-image.sh $binfmt)
	docker run --privileged --rm "$installer" --install all >&2
	# A builder reads the kernel's emulators when it starts.
	docker buildx rm "$builder" >/dev/null
	create
	left=$(missing)
	test -z "$left" || { echo "publish-image: the builder still can't build $left" >&2; exit 1; }
fi

if [ "$mode" = check ]; then
	docker buildx build --builder "$builder" --platform "$platforms" --build-arg "NODE_IMAGE=$node" -f image/Dockerfile "$context"
	exit 0
fi
minor=$(echo "$version" | cut -d. -f1-2)
docker buildx build --builder "$builder" --platform "$platforms" --build-arg "NODE_IMAGE=$node" -f image/Dockerfile \
	-t "$repo:$version" -t "$repo:$minor" -t "$repo:latest" --push "$context"
