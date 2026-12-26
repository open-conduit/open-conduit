#!/usr/bin/env bash
# Runs a command that uses Docker and fails if it leaves a volume behind that
# no container uses: each is disk that nothing takes back. The usual cause is
# a container removed with `docker rm -f` and no -v, which leaves the
# anonymous volumes its image declares, even when it was run with --rm.
#
# It compares every unused volume on the Docker daemon before and after, so
# it is for a daemon nothing else is using: CI's runners, not a shared
# machine.
#
# Usage: scripts/no-volumes-left.sh COMMAND [ARG...]
set -euo pipefail

unused() { docker volume ls --quiet --filter dangling=true | sort; }
count() { printf '%s' "$1" | grep -c . || true; }

before=$(unused)
"$@"
after=$(unused)
echo "unused Docker volumes: $(count "$before") before, $(count "$after") after"
left=$(comm -13 <(printf '%s\n' "$before") <(printf '%s\n' "$after"))
if [ -n "$left" ]; then
	echo "left behind by $*:" >&2
	printf '%s\n' "$left" >&2
	exit 1
fi
