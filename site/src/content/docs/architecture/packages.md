---
title: "Go package boundaries"
description: "Decision B01: which side of a boundary each Go package is on, and what it may import."
---

This page records decision B01: which side of a boundary each Go package is on, and what it may import.
[The boundary checker](https://github.com/open-conduit/open-conduit/blob/main/scripts/check-boundaries/main.go) holds the rule for every package and enforces it as part of `make check` ([development checks](../contracts-gate/)).
A new package needs an explicit ownership entry here and in the checker before it can import anything.
[B10](../package-ownership/) later replaced the entry here: the checker alone now holds each package's rule.

## The rules

- **Public contracts** are `domain`, `extension`, `storage`, `observability` and `protocol`.
  `domain` imports nothing else in the project, and the others never import an implementation.
- **The runtime** (`internal/runtime`) uses only the public contracts.
  It never reaches an extension, an executor, SQLite, configuration, the management API or Git workspace code, directly or through another package.
- **Extensions** (`extensions/<name>`) use the public contracts, `client` and the protocol SDK, as a third party's would.
  They never import the runtime, a storage backend or each other.
  An executor is an extension that declares one, so it follows the same rule.
- **Shared kits** are the exceptions: the tracker kit, which Linear, Jira and Bitbucket use, and the model provider kit, which the Chat Completions, Codex, Claude Code and Antigravity executors use.
  A kit itself uses only public contracts.
- **Composition** (`internal/bootstrap` and `cmd/open-conduit`) wires implementations together.
- **Operator interfaces** (`internal/cli`, `internal/tui` and `internal/web`) reach the daemon only through `client`.

Arrows below mean "imports"; implementations point toward contracts.

```mermaid
flowchart TD
  Bootstrap --> Runtime
  Bootstrap --> SQLite
  Bootstrap --> Extensions
  Bootstrap --> Executors
  Bootstrap --> Management
  Operators --> Client
  Management --> Runtime
  Runtime --> Contracts
  SQLite --> Contracts
  Extensions --> Contracts
  Executors --> Contracts
  Contracts --> Domain
```

`Contracts` represents `extension`, `storage` and `observability`.
A public interface never returns a concrete implementation type.

## What stays out of the core

The core is the public contracts and the runtime.

- **No domain types.**
  No issue, pull request, label, process session handle or executor's continuation type belongs in `domain` or the runtime.
  Snapshot diffing works on opaque identities and revisions, retry and outcome decisions use generic policy, and a tracker's status mapping lives in its own extension.
- **No service, executor or workflow words.**
  The core's production source doesn't name one in an identifier or a string.
- **No third-party modules.**
  The core imports only the standard library, and not `database/sql`.
  It reaches a database, a service or a telemetry pipeline only through an implementation the composition root injects.
- **No executor internals.**
  An executor owns its session identity, the choice between resuming and starting afresh, its per-turn telemetry and its opaque adoption state.
  The runtime owns generic authority and execution history.
- **No resource internals.**
  A workspace or a sandbox crosses the contract as an opaque broker.
  What acquiring a Git workspace means is [B07](../workspaces/).

Extensions use storage only through the public transaction and KV surface, never through implementation tables.

## No privileged extensions

Every first-party extension runs as a package, bundled or installed, over the [extension protocol](../extension-protocol/).
Nothing outside an extension's own code, the SDKs that serve it and the integration tests may register one in process, and no production file in `internal/bootstrap` imports one.
So a bundled extension can do nothing an installed one can't.
The setup extension goes further: it lives in [its own module](https://github.com/open-conduit/extension-setup), and nothing here may import it.

## Enforcement

The checker follows Go's resolved dependency graph, tests included, so a helper package or a test import can't bring in an adapter.
Go's own `internal` rule isn't enough to hold these boundaries.
Runtime tests may use the public `conformance` harness and SQLite fixtures, but never the reference doubles or an extension.
Tests that combine real backends and workloads belong in `integration/`.

## Non-goals

The core has no Effect primitive or outbox state machine, DAG, workflow language or remote management.
Adapters reconcile writes and mark messages whose effects cannot be re-derived.
Namespaced KV is mandatory coordination storage, not a second event log or artifact warehouse.

## Related decisions

- lifecycle and storage fencing: [B02](../domain-storage/);
- ingress completeness and push overlap: [B03](../extensions/);
- ordering, wait races and active policy: [B04](../runtime-semantics/);
- config inheritance, reload and authentication: [B05](../config-management/);
- the workspace contract: [B07](../workspaces/);
- the subprocess protocol: [B08](../extension-protocol/).
