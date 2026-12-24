#!/bin/sh
# Makes an image a check runs present on this machine's Docker, and prints
# the reference it is under there.
#
#   scripts/pull-image.sh <digest> <repository>...
#
# The image is pinned by digest, and the repositories are the registries that
# serve that digest: Docker Hub's, then the mirrors of it that need no Docker
# Hub sign-in (public.ecr.aws/docker/library/<name> and
# mirror.gcr.io/library/<name> for an official image, mirror.gcr.io/<name>
# for any other). The digest holds every one of them to the same image, so
# which registry answered changes nothing the check sees.
#
# A copy already here is used as it is, with no call to a registry: a second
# run on the same machine needs no network. Otherwise each repository is
# pulled from in turn and the first that answers is used, so a check runs
# through an outage of any one registry (Docker Hub's sign-in service was
# down for an evening in December 2026, and every job that pulled from it
# failed). It only fails when none of them has the image.
#
# OPEN_CONDUIT_DOCKER_CONTEXT names the Docker context (the CLI's current one
# when unset). PULL_IMAGE_TIMEOUT bounds one pull, in seconds (120), where
# there is a timeout command to bound it with: a registry that stops
# answering mid-pull would otherwise hold the caller. In that outage a pull
# failed within a minute, and a CI runner pulls the largest of these images
# in a few seconds; raise it on a slow connection.
set -eu
if [ $# -lt 2 ]; then
	echo "usage: pull-image.sh <digest> <repository>..." >&2
	exit 2
fi
digest=$1
shift
case $digest in
sha256:*) ;;
*) echo "pull-image: $digest is not a sha256 digest" >&2; exit 2 ;;
esac

# docker_on runs the docker CLI on the context named, under $bound when it
# is set (a pull's timeout).
bound=
docker_on() {
	if [ -n "${OPEN_CONDUIT_DOCKER_CONTEXT:-}" ]; then
		set -- --context "$OPEN_CONDUIT_DOCKER_CONTEXT" "$@"
	fi
	$bound docker "$@"
}

for repo in "$@"; do
	if docker_on image inspect "$repo@$digest" >/dev/null 2>&1; then
		echo "$repo@$digest"
		exit 0
	fi
done
if command -v timeout >/dev/null 2>&1; then
	bound="timeout ${PULL_IMAGE_TIMEOUT:-120}"
fi
failed=
for repo in "$@"; do
	if said=$(docker_on pull -q "$repo@$digest" 2>&1 >/dev/null); then
		if [ -n "$failed" ]; then
			echo "pull-image: pulled $repo@$digest after:$failed" >&2
		fi
		echo "$repo@$digest"
		exit 0
	fi
	failed="$failed
  $repo: $(printf '%s' "${said:-no answer in time}" | tr '\n' ' ')"
done
echo "pull-image: no registry served $digest:$failed" >&2
exit 1
