#!/usr/bin/env bash
# Runs a TypeScript package's tests (npm test), and once more if all that went
# wrong is that Node itself crashed.
#
# Usage: scripts/ts-test.sh DIR
#
# The packages have no native code, so a test process killed by SIGSEGV is
# Node's fault and not the change's. Node 22.18.0 did it in one of about 1,800
# CI jobs and in none of 17,000 runs of the same test in a loop, so its cause
# isn't known, nor a release that fixes it (#1547). A failed test is never run
# again: one that fails now and then is a bug to fix. So every failure the run
# counts has to be a crash, and a crash in the second run fails.
set -euo pipefail

cd "$1"
report=$(mktemp)
trap 'rm -f "$report"' EXIT

# The readable report goes to the terminal. Only the TAP one names the signal
# a test file died of, so that goes to a file for this script to read.
run() {
	NODE_OPTIONS="${NODE_OPTIONS:-} --test-reporter=spec --test-reporter-destination=stdout --test-reporter=tap --test-reporter-destination=$report" \
		npm test --silent
}

status=0
run || status=$?
[ "$status" -ne 0 ] || exit 0

failed=$(sed -nE 's/^# fail ([0-9]+)$/\1/p' "$report")
crashed=$(grep -cE "^ *signal: 'SIG(SEGV|BUS|ILL)'" "$report" || true)
if [ "$crashed" -eq 0 ] || [ "$crashed" != "$failed" ]; then
	exit "$status"
fi

message="Node $(node --version) crashed running $crashed of $1's test files, and no test failed. Running them once more."
if [ -n "${GITHUB_ACTIONS:-}" ]; then
	echo "::warning title=Node crashed::$message The job's last step has the native stack."
else
	echo "$message" >&2
fi
run
