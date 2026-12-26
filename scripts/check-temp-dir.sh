#!/usr/bin/env bash
# Runs a command with TMPDIR set to a new, empty directory, and fails if the
# command leaves anything in it: tests must not leave files behind in the
# operator's temp directory, where a binary built once per test binary
# and never removed added up to tens of gigabytes (#445). It fails too if the
# command leaves a process running that names the directory in its arguments,
# as a detached run or a script in it does: one that waits for a file there
# would wait for good (#1667). Whatever is left is stopped and removed.
#
# Usage: scripts/check-temp-dir.sh command [arg...]
set -euo pipefail

if [ $# -eq 0 ]; then
	echo "usage: $0 command [arg...]" >&2
	exit 2
fi

# Under /tmp rather than $TMPDIR: a short path, since tests put Unix sockets
# (104 bytes at most on macOS) in their temp directories.
tmp=$(mktemp -d /tmp/oc-tmpcheck.XXXXXX)

# running lists the processes that name the directory, each by its ID and its
# arguments. awk is given the name in its environment, so as not to list itself.
# The name alone is matched, since macOS resolves /tmp to /private/tmp.
running() {
	ps -A -ww -o pid= -o args= | NAME="/${tmp##*/}/" awk 'index($0, ENVIRON["NAME"])'
}

clean() {
	running | while read -r pid _; do kill -KILL "$pid" 2>/dev/null || true; done
	chmod -R u+w "$tmp" 2>/dev/null || true
	rm -rf "$tmp"
}
trap clean EXIT

status=0
TMPDIR=$tmp "$@" || status=$?

# A process that was told to stop as the command ended has a moment to go.
for _ in 1 2 3 4 5 6 7 8 9 10; do
	procs=$(running)
	[ -n "$procs" ] || break
	sleep 0.5
done
if [ -n "$procs" ]; then
	echo "--- left running by: $*" >&2
	echo "$procs" >&2
	echo "Tests must stop every process they start (a cleanup that waits for it, or a script that ends once its folder is gone)." >&2
	if [ "$status" -eq 0 ]; then
		status=1
	fi
fi

left=$(ls -A "$tmp")
if [ -n "$left" ]; then
	echo "--- left in the temp directory by: $*" >&2
	(cd "$tmp" && du -sh -- $left) >&2 || true
	echo "Tests must remove what they create in the temp directory (t.TempDir, or a cleanup after the run)." >&2
	if [ "$status" -eq 0 ]; then
		status=1
	fi
fi
exit $status
