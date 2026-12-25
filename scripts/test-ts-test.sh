#!/usr/bin/env bash
# Tests scripts/ts-test.sh on the Node that is about to run the packages'
# tests, since what it reads is that Node's own report of a crash. Each case is
# a package whose test files crash or fail, and says how many times its tests
# should run and whether they should pass in the end.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# The crashes here are deliberate: leave no core for CI to report.
ulimit -c 0

crash="process.kill(process.pid, 'SIGSEGV'); setInterval(() => {}, 1000);"
fail="require('node:test')('fails', () => { throw new Error('no'); });"
pass="require('node:test')('passes', () => {});"
first="require('node:fs').readFileSync('runs', 'utf8').length === 1"

# check NAME RUNS pass|fail FILE...: each FILE is a test file's source.
check() {
	local name=$1 runs=$2 want=$3 dir=$tmp/$1 got=pass n=0 source
	shift 3
	mkdir "$dir"
	echo '{"scripts": {"test": "printf x >>runs && node --test"}}' >"$dir/package.json"
	for source in "$@"; do
		n=$((n + 1))
		echo "$source" >"$dir/$n.test.js"
	done
	"$here/ts-test.sh" "$dir" >"$dir/out" 2>&1 || got=fail
	if [ "$got" != "$want" ] || [ "$(wc -c <"$dir/runs")" -ne "$runs" ]; then
		echo "ts-test.sh, $name: want $want after $runs runs, got $got after $(wc -c <"$dir/runs"):" >&2
		cat "$dir/out" >&2
		return 1
	fi
}

pids=()
check passes 1 pass "$pass" & pids+=($!)
check crashes-once 2 pass "$pass" "if ($first) { $crash } else { $pass }" & pids+=($!)
check crashes-twice 2 fail "$pass" "$crash" & pids+=($!)
check fails 1 fail "$pass" "$fail" & pids+=($!)
# The failure would pass a second time, which must not hide it.
check fails-beside-a-crash 1 fail "if ($first) { $fail }" "if ($first) { $crash }" & pids+=($!)
bad=0
for pid in "${pids[@]}"; do wait "$pid" || bad=1; done
exit "$bad"
