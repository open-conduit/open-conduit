#!/usr/bin/env bash
# Runs the integration package's tests under -race from a pool of test
# processes (scripts/test-pool, which says how the pool and its slices
# work). The package's tests run one after another inside a process (most
# start a real daemon and use t.Setenv, so they can't take t.Parallel),
# which made it about 8 minutes of make check on its own.
#
# What is the integration package's own is here:
#
#   - The performance budget tests (TestInTransactionRPCBudget*, #428) time
#     calls, so they are not in the pool. They run alone once it has
#     finished, in the run that takes slice 1, and print what they measured.
#   - The binaries the tests build and share are built once and kept for
#     the whole run by one process (keepBuildsMain, in the package's
#     TestMain).
#   - The docs tests (TestDocs*) are make docs-check, which make check and
#     CI run on their own, so they are left out here.
#
# Usage: scripts/test-integration.sh [test-pool flags]
#   -slice 2/3   this run's share of the package (CI spreads it this way)
#   -procs 4     test processes at a time (one for each processor if unset)
#   -record integration/testdata/durations.txt
#                rewrite what each test costs, which evens the slices
# GO and TEST_TIMEOUT come from the environment (the Makefile sets them).
set -euo pipefail

go=${GO:-go}
cd "$(dirname "$0")/.."
exec "$go" run ./scripts/test-pool -go "$go" -race -timeout "${TEST_TIMEOUT:-20m}" \
	-alone '^TestInTransactionRPCBudget' -skip '^TestDocs' -keeper OC_TEST_KEEP_BUILDS \
	"$@" ./integration
