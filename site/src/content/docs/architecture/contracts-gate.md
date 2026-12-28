---
title: "Development checks and the contracts gate"
description: "Decision B06: the reproducible checks every change passes, and how they hold the package boundaries and contracts."
---

This page records decision B06: every change passes the same reproducible checks, which enforce the [B01](../packages/) package boundaries and the B02 to B05 contracts.
[CONTRIBUTING.md](https://github.com/open-conduit/open-conduit/blob/main/CONTRIBUTING.md) says how to run them and what each needs, and the [Makefile](https://github.com/open-conduit/open-conduit/blob/main/Makefile) and [CI workflow](https://github.com/open-conduit/open-conduit/blob/main/.github/workflows/ci.yml) say what each runs.

## One entrypoint

`make check` is what a change must pass.
It changes no source file, installs nothing and uses no network, so its result depends only on the checkout and the toolchain.
Installing what it needs is a separate, explicit step:

```sh
make config-deps
make check
```

CI runs the same targets, spread over parallel jobs behind one required `check` job.
On a pull request it skips what the changed files can't affect, and a push to `main` checks everything.
CI verifies runtime behaviour on Linux, and on macOS only the process sandbox's isolation, on a push to `main` and before a release.
Cross-builds prove only that the other targets compile, so the rest of macOS and the minimum Go version are checked locally.

## Supported platforms and toolchains

Open Conduit targets Darwin and Linux on amd64 and arm64.
It deliberately does not support Windows, because [B05](../config-management/) specifies Unix sockets and enforces file ownership and modes.
Windows would first need a decision on local transport, authentication and permissions, with equivalent tests.

The minimum Go version, the `go` line in `go.mod`, is a compatibility floor and not a claim that an old toolchain is still secure.
Releases are built with the current stable Go for that reason.

## Contract negative controls

A shared suite proves a contract only if a broken implementation fails it.
So each suite also runs against deliberately weakened implementations, and those tests pass only when the weakened ones are rejected.
A green run therefore doesn't mean a broken implementation conforms.
To see each control's verdict:

```sh
go test -race -count=1 -v ./conformance -run 'TestWeakened'
```

A defect found later in a primitive is fixed in the contract and its negative controls first, and then every workload is checked again.
