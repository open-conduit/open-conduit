#!/usr/bin/env bash
# Prints the native stacks of the Node processes that left a core in DIR, for
# a CI job. It installs gdb only when there is a core to read.
#
# Usage: scripts/node-stacks.sh DIR
set -euo pipefail
shopt -s nullglob

cores=("$1"/core.*)
if [ "${#cores[@]}" -eq 0 ]; then
	echo "Node didn't crash."
	exit 0
fi
command -v gdb >/dev/null || { sudo apt-get update -qq && sudo apt-get install -y -qq gdb >/dev/null; }
node=$(command -v node)
# The first few say where it is; a Node that always crashes would leave dozens.
for core in "${cores[@]:0:3}"; do
	echo "== $core, of ${#cores[@]}: Node $(node --version) on $(uname -m)"
	# shellcheck disable=SC2016 # gdb's own variables
	gdb -batch -nx -ex 'p $_siginfo' -ex 'bt 60' -ex 'info registers' -ex 'x/12i $pc' -ex 'thread apply all bt 30' "$node" "$core" 2>&1 | grep -v '^\[New LWP'
done
