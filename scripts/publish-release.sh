#!/bin/sh
# Publishes a version semantic-release has tagged in this checkout: the tag,
# the gateway image, the npm SDK, the binaries and the daemon's image, in that
# order. Run by semantic-release (.releaserc.json) under scripts/release.sh.
# Usage: scripts/publish-release.sh <version>
set -eu
version=${1:?usage: publish-release.sh <version>}

# From here on, the repository's URL means the real one (scripts/release.sh).
unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 GIT_CONFIG_KEY_1 GIT_CONFIG_VALUE_1

# The tag goes first, so that GitHub never makes it itself, on main's tip,
# when GoReleaser creates the release. The note is semantic-release's record of
# the tag's channel; a failed release whose tag was deleted leaves its note
# behind, so that is replaced. A tag never is.
git push --atomic origin "refs/tags/v$version" "+refs/notes/semantic-release-v$version"

GATEWAY_IMAGE=$(scripts/publish-gateway.sh "$version")
export GATEWAY_IMAGE
scripts/publish-sdk.sh "$version"
goreleaser release --clean --release-notes .local/release-notes.md
scripts/publish-image.sh "$version"
