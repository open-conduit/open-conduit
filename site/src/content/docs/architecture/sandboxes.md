---
title: "Process sandboxes and the srt provider"
description: "Decision B09: how a binding runs its executor in a process sandbox, what the host protects whatever the policy says, how a plan is pinned and proved on recovery, and how the srt provider enforces it on macOS and Linux. Also the container contract, with its host-owned lifecycle, the Docker provider with its gateway, and the SSH provider that runs a launch on another machine."
---

:::tip
To set up a sandbox, see [Sandbox your agents](../../guides/sandboxes/).
This page is the design record.
:::

This page records decision B09: a binding may run its executor's process in a local process sandbox.
The resource says where the agent works ([B07](../workspaces/)), the executor how it runs, and the sandbox what it may reach.
The contract is [`extension/sandbox.go`](https://github.com/open-conduit/open-conduit/blob/main/extension/sandbox.go), and the container contract [`extension/container.go`](https://github.com/open-conduit/open-conduit/blob/main/extension/container.go).
Their comments define each type and call.
The [shell](../shell-executor/), [Claude Code](../claude-code-executor/), [Codex](../codex-executor/#in-a-process-sandbox) and [Antigravity](../antigravity-executor/#in-a-process-sandbox) executors use both.

A sandbox provider is an extension like any other.
The [srt provider](#the-srt-provider) runs as a package bundled with the release, and any installed package can declare a provider of its own (manifest `sandboxes`, [extension protocol](../extension-protocol/)).
The host keeps the authority either way.
It merges its protected set into the needs before the provider sees them, computes and pins the plan's digest itself, and fails closed.
A refusal, a provider that isn't running or any other failure means nothing runs.

A sandbox here is local and process-scoped: it is the process tree the executor starts.
Containers and remote sandboxes are not providers of this contract.
They fail it on stopping, adoption, the stray-process sweep, host sockets and credentials.
[Containers](#containers) have a contract of their own, with a lifecycle the host owns, which shares this one's rules and path checks.
A remote machine is a provider of that contract ([the SSH provider](#the-ssh-provider)).

## What core knows

Core knows nothing about sandboxes.

- **The host binds the sandbox** after the resource and immediately before each launch, recovery or resume, outside coordination transactions.
  A binding failure fails the attempt as `sandbox unavailable` before any executor call.
- **Core stores a plan's digest and summary** with the attempt's open segment, fenced by the lease, and never reads them.
  A recovered segment carries the pin of the process it adopts.
- **Core asks whether the scope requires isolation** only when neither a sandbox nor a container is bound and the executor runs processes.
  It fails the attempt closed if a scope does ([requiring isolation](#requiring-isolation)).

## The contract

- **Needs** are the paths, hosts and sockets a process needs.
  Where paths overlap, the most specific decides.
  A read-only path is readable but never writable, even beneath a write grant.
  A denied path is neither, whatever the policy grants.
- **The attempt's paths are the host's.**
  The workspace, the run directory, the toolbelt socket and a host-owned directory for the provider's records are set by the host and never by the executor.
  Overrides an executor gives for the sandbox tool's own environment never reach the child.
- **The digest is the host's**, computed from the plan's command line and effective policy.
- **A resource says what a sandbox needs to use it.**
  One that says nothing can't be used in a sandbox.

An executor plans its launch before it runs it, and proves a live segment before it adopts it.
Nothing else in it is about sandboxes.
A failed plan ends the segment as `sandbox_denied` or `sandbox_unavailable` with no process, and a failed proof is `ErrNotAdoptable`.
A proof the provider couldn't attempt, because it didn't answer, is `ErrAdoptionUnavailable`: the run is left going and [asked about again](../runtime-semantics/).

The executor's wrapper, its pid stamp and its exit file stay on the host side, and only the command it runs is wrapped.
That command is still in the executor's process group, so `Stop`, `Interrupt` and `Inject` work unchanged.
An executor that supports this declares the `Sandbox` capability.

## Invariants

### 1. The operator's policy is the grant

The binding's sandbox config is exactly what a sandboxed process is granted.
The executor's needs, the resource's and the host's are only checked against it.
A need outside it fails the launch as `sandbox_denied` and nothing runs.
The network is denied unless the policy lists a host.
Placeholders name this attempt's paths without the operator knowing them: `{workspace}` is the launch's working directory, `{run}` the segment's run directory and `{toolbelt}` its toolbelt socket.
The one grant the host makes itself is the segment's own run directory, which holds only this attempt's files.

### 2. The host merges needs from three places

The host merges the executor's needs with the acquired resource's and its own protected set, then hands the provider the result.

The protected set is not operator config, and a policy can't lift it:

- **Denied:**
  - the state directory (the operator token, `management.sock`, the database, every other execution's run directory and workspace);
  - the fallback toolbelt socket root (`/tmp/open-conduit-<uid>`);
  - the config file, with what the daemon keeps beside it: its last-good copy (`config.json.last-good`), the secrets file `file:` references read in plaintext (`secrets.json`) and the installed packages root (`extensions/`), whose packages the daemon starts unconfined.

  Each is denied whether or not it exists yet, so a run can't create one.
  Each is named, rather than the config directory as a whole, since the config file can live anywhere.
- **The only exceptions:** this attempt's run directory and workspace (read and write), and, read-only, the execution's toolbelt directory (its token and socket), the published playbooks and the daemon's stable copy of `os` (`<state>/toolbelt`, first on a run's PATH).

The host refuses, as `sandbox_denied`, an executor need beneath the protected set outside those exceptions, a socket there other than the execution's toolbelt, and a run directory or workspace that would contain a protected path.

The provider refuses a policy whose write grant is a protected path, reaches into one, or contains one with something writable beneath it (the state directory, which holds the workspace).
It also refuses a read exception that reaches into one.
The exceptions above are allowed.
A protected path inside a write grant with nothing writable beneath it (the fallback socket root under a granted `/tmp`) is denied inside the grant.

An [included folder's](../../guides/configuration/#config-in-a-working-folder) configuration is held read-only instead, so that a run can work in the folder around it:

- **Its `.open-conduit` directory**, whatever the policy grants.
- **The playbook directories its bindings name** (`plugin_dir`), unless the policy's `write` names that exact directory.
  A broader grant doesn't lift it.

The host works these out at each launch, for every executor, from the applied config and from the files as they are now, so an edit that isn't applied yet is held too.
They hold in a container and under srt, and however the run rearranges the folder.
They say nothing about reading, which stays the policy's to allow or deny.
Where a path can't be held, the launch is refused with a message that names the folder and what to do: the path is missing, is reached through a symbolic link inside a write grant, holds a file with another name outside it (a hard link), or is where the run itself works.
It is refused too while the config file can't be read, since that could include any folder, or while the config of a folder the run may write to can't be.
A run that is already going isn't stopped by either.

### 3. Fail closed

A declared sandbox that can't be enforced runs nothing.
Each of these ends the segment with a structured failure and no process:

- no provider, or an executor without the `Sandbox` capability (refused at config load as well);
- a missing `srt`, an older one than the provider knows, or `bwrap`, `socat` or `rg` missing on Linux;
- an unsupported platform;
- a failed preflight: `srt` runs `/usr/bin/true` under the real policy before every launch, so a kernel that won't make namespaces (Ubuntu 24.04's AppArmor restriction on unprivileged user namespaces) fails here;
- srt degrading: a preflight that warns (seccomp unavailable leaves unix sockets open) is refused;
- a policy srt can't express ([below](#how-the-policy-maps-to-srt));
- a resource without sandbox needs, a launch outside the acquired workspace, and a git workspace in `work`, `fresh` or `shared` mode or with `setup` (refused at config load, and refused by the provider before it makes or runs anything).

### 4. Pinned per attempt

Before a plan reaches the executor, the host records it in `<state>/runs/<execution>/sandbox/<segment>/plan.json`, read-only and outside every grant, and pins its digest with the segment.
History shows each segment's pin, so it shows the policy each segment ran under.
The binding's sandbox is read from the current config at each launch, so a policy change applies from the next segment, which is a new launch with a new digest.
The provider never changes a running process's policy.

### 5. Signals

A plan declares what a stop can deliver.
srt on macOS runs the command in the executor's process group, so TERM reaches it and its handler runs (`term`).
On Linux bubblewrap starts it in a new session, so the executor's TERM stops srt and the sandbox dies with it (`kill`).
An interrupted segment's result says which it got: `interrupt: term` or `interrupt: kill`, and "killed: its sandbox delivers no TERM" in the summary.

## Recovery proves the boundary

Matching the record's digest is not enough.
Every plan starts through a stub of the host's that records the sandbox root's pid where the sandbox can't write.
On recovery the host:

1. refuses a segment launched without a sandbox when its binding now declares one, and any pin it has no record for;
2. reads the pinned record and checks it still hashes to the pin;
3. asks the provider to prove the process tree.

srt proves that:

- the executor's wrapper runs nothing but the recorded root;
- the root is the wrapper's child and runs srt with this plan's policy file;
- it started no earlier than the plan was recorded, so a reused pid can't stand in for it;
- on Linux, a process under it is in mount, network, pid and user namespaces that all differ from the host's.

A root that has exited, or a wrapper that runs nothing yet, leaves nothing running outside a sandbox and is adopted.
Anything else is `ErrNotAdoptable`, never adoption, except a process table that can't be read, which is `ErrAdoptionUnavailable`.
On macOS the proof is the ancestry and the start time: Seatbelt is applied before the command runs and is inherited by everything it starts.

## The filesystem policy survives symlinks, aliases and mounts

- **Canonical paths.**
  The host and the provider resolve the symbolic links in every path's longest existing prefix before granting or checking it.
  Every path srt receives is marked literal, so a directory name never reads as a pattern.
- **Write grants are real paths.**
  A grant is the directory the policy names, for every launch, so srt refuses a launch (`sandbox_unavailable`) when a `write` entry is a symbolic link, or is reached through one inside another `write` entry or the run directory.
  The run could replace such a link, and the next launch would follow it.
  A link above every entry, such as macOS's `/tmp` and `/var`, is followed.
  The refusal names the link and the real path to put in the policy.
  What a path leads to is the machine's, not the config's, so the config stays valid: `config check` and doctor's `sandboxes` check warn instead.
- **Granted directories stay in place.**
  A run may change anything inside a granted directory, but can't move, remove or replace the directory itself.
  On Linux each is a mount.
  On macOS the plan denies writing one name in each (`.open-conduit-kept-in-place`), because srt keeps every directory above a denied path where it is.
  That covers directories that exist at launch: a run may be the first to make one that doesn't.
- **Aliases.**
  On Linux the host adds every bind mount of a protected path to the denies.
  Seatbelt and bubblewrap resolve symlinks, `..` and, on macOS, case variants on case-insensitive APFS to the real path.
  A link in the workspace to `~/.ssh` or the state directory, `..` out of the workspace and `/proc/self/root/…` therefore all land on the deny.
- **Hard links.**
  A hard link is the same file under another path, and no path policy can tell them apart.
  The host refuses (`sandbox_denied`) a workspace that holds a hard link to a file outside it.
  It checks up to 1,000,000 entries, and a larger workspace is refused.
  A process inside can't make a new one to a denied file.
- **The run directory** must be beneath the executor's runs directory and reached without symbolic links, so a linked run directory can't stand for the state directory.

Process sandboxes and [containers](#containers) share these checks and those of [invariant 2](#2-the-host-merges-needs-from-three-places).

## The srt provider

`srt` (Anthropic's [sandbox-runtime](https://github.com/anthropic-experimental/sandbox-runtime), version 0.0.81 or later) is Seatbelt on macOS and bubblewrap with a seccomp filter on Linux, with an allowlisting HTTP and SOCKS proxy on both.
It needs Node, and on Linux `bwrap`, `socat` and `rg` (ripgrep).
The child's environment stays the process environment, so a secret never enters a command line or a file.

CI runs the isolation tests against the real srt.
On Linux they run on every pull request that changes code.
On macOS they run on a push to `main` and before a release, not on a pull request, so a release can't go out on a commit they fail on.

### The policy

```json
{
  "write": ["{workspace}", "/srv/open-conduit/claude"],
  "read": {"deny": ["~/.config/op"], "allow": ["~/.ssh/known_hosts"]},
  "network": {"allow": ["api.anthropic.com", "github.com", "*.githubusercontent.com"]},
  "sockets": ["{toolbelt}"],
  "unix_sockets": "all"
}
```

| Field | Meaning |
| --- | --- |
| `write` | Paths the process may write and read, as [real paths](#the-filesystem-policy-survives-symlinks-aliases-and-mounts). The run directory is always writable. |
| `read.deny`, `read.allow` | Paths it may not read (srt reads broadly by default), on top of the [default denies](#default-denies), and exceptions beneath them. `read.allow` naming a default deny exactly lifts it. |
| `network.allow` | Host names or `*.domain` it may reach through srt's proxy. Everything else is refused before it is resolved. |
| `sockets` | Unix sockets it may connect to. Listing a hidden socket ([default denies](#default-denies)) lifts it. |
| `unix_sockets` | `"all"` accepts that Linux can't allow a socket by path (seccomp blocks `socket(AF_UNIX)` wholesale or not at all), so any socket the filesystem policy leaves visible is reachable; the escape sockets are then hidden ([default denies](#default-denies)). Without it a socket on Linux is refused as unenforceable. The execution's own toolbelt socket makes "all" reach nothing else of the daemon's. |
| `terminal` | `true` lets the process open terminals on macOS, for an executor that runs its commands in one ([Antigravity](../antigravity-executor/#in-a-process-sandbox)). Seatbelt can't tell the process's own terminals from yours, so it can then read and write any you have open. Without it such an executor is refused with `sandbox_denied`. On Linux a process always has terminals, and only its own. |
| `network.loopback` | `true` lets the process listen on ports and connect to loopback ones on macOS, for an executor that talks to itself over one (Antigravity again). Seatbelt can't tell its ports from any other, so it can then reach every service listening on your machine's loopback, and others on your network can reach the ports it listens on. Without it such an executor is refused with `sandbox_denied`. On Linux a process always has a loopback, and only its own. |

Paths are absolute, `~/…` or start with a placeholder, and patterns are refused.
The config is checked strictly at load, with a fixed, secret-free message.

### Default denies

srt reads everything it isn't told to deny, so the provider denies these unless the policy lifts one:

- **Credentials, on both platforms:** `~/.ssh`, `~/.gnupg`, `~/.aws`, `~/.azure`, `~/.config/gcloud`, `~/.kube`, `~/.config/gh`, `~/.docker/config.json`, `~/.netrc` and `~/.git-credentials`.
- **The login keychain, on macOS:** `~/Library/Keychains`.
  srt's Seatbelt profile lets a process ask securityd for keychain items, and `security find-generic-password -w` hands back any item whose access list trusts `security` itself without a prompt.
  That includes gh's token and every `keyring:` secret Open Conduit keeps.
  Hiding the keychain files is what stops it.
- **Escape sockets, on Linux once every unix socket is allowed.**
  Each of these that exists is hidden:
  - the operator's runtime directory (`$XDG_RUNTIME_DIR` and `/run/user/<uid>`), which holds the user bus (`systemd-run --user` runs a command outside the sandbox), the Secret Service, rootless Docker and podman and gpg-agent;
  - `$SSH_AUTH_SOCK`;
  - the root Docker, containerd and podman sockets, `~/.docker/run/docker.sock`, `~/.docker/desktop/docker.sock` and the system bus.

  On macOS srt allows sockets by path, so nothing else is reachable.

How a default is lifted:

- **Only by naming that exact path** in `read.allow` (a credential) or `sockets` (a socket), so a broad allow such as `~/.config` never lifts `~/.config/gh` that nobody named.
  An allow that holds a default beneath a deny of its own is refused, and the error names the default.
- **A path beneath a default is an exception like any other**, so `"sockets": ["{toolbelt}"]` with a toolbelt in the runtime directory keeps the rest of it hidden.
- **A write grant never lifts one.**
  A default deny inside a grant stays unreadable and unwritable there, so granting `/tmp` doesn't expose an ssh agent under it.
- **An executor's or a resource's need beneath a default deny is refused**, as one beneath the policy's own.
- **No policy lifts the state directory**, `private/` included, which is the host's to deny.

The toolbelt can't be given its own path through the seccomp filter instead of `"all"`.
The filter refuses `socket(AF_UNIX)` without seeing a path, and a TCP toolbelt would need srt's proxy opened to the host's loopback.
So the filesystem policy is what keeps the other sockets out of reach.

### How the policy maps to srt

These combinations can't be expressed, so they are refused:

- a read exception that holds a deeper deny;
- a read-only path that holds a write grant;
- on Linux, a write grant beneath a read exception that isn't itself writable, since srt binds the exception over it.

A read exception is passed to srt only beneath a deny, since a broader one would lift the denies inside it.
On Linux a deny on a path that doesn't exist is masked, and a grant on one is ignored, so a grant should name a path that exists.
Local binding is off unless `network.loopback` grants it: on macOS that refuses loopback TCP, and on Linux the sandbox has its own network namespace.

### Doctor

The `srt` check runs when a binding declares an srt sandbox.
It reports `srt <version> at <path>` and, as `fail`:

- `srt_unavailable`: srt, bwrap, socat or rg missing, or srt too old
- `userns_unavailable`: `kernel.apparmor_restrict_unprivileged_userns=1`, `unprivileged_userns_clone=0` or `user.max_user_namespaces=0`
- `seccomp_unavailable`
- `preflight_failed`: `/usr/bin/true` under an empty policy failed or warned

A version newer than the tested one is a `warn` (`untested_version`).
Sandboxed bindings, which the check lists, run nothing until a failure is fixed.

## Executors

- **Shell** needs its workspace, its outputs and inbox directories, its input file, its token directory and its toolbelt socket.
  The `os` toolbelt binary runs inside the sandbox.
- **Claude Code** needs its workspace, its own config directory, its MCP config, the playbooks, its token directory and toolbelt socket, and `api.anthropic.com`, its provider's host or its [cloud's](../claude-code-executor/#workspace-and-environment).
  The policy must grant the config directory and the hosts the work needs (GitHub, a package registry).
  Its temporary files go in the segment's own directory, while srt keeps `/tmp` for its own sockets, whose paths would otherwise pass the platform's limit.
- **Claude Code's config directory is the binding's own.**
  Host-side claude loads user-level hooks, MCP servers and plugins from `~/.claude` and `~/.claude.json` in every session the operator starts, so an agent that could write them would run code as the operator outside the sandbox.
  Making them read-only doesn't work, because claude writes its sessions and state there.
  - A sandboxed claude-code binding must set `CLAUDE_CONFIG_DIR` in its `env` to an absolute path that is not, doesn't hold and isn't inside `~/.claude` or `~/.claude.json`, or it is refused at load as `sandbox_config`.
  - The launch checks the resolved directory again, symbolic links followed, and refuses it as `sandbox_denied`.
  - Its needs also deny `~/.claude` and `~/.claude.json`, under the daemon's home and under any `HOME` the binding's `env` sets in its place.
    A policy that still grants them is refused, and their credentials aren't readable inside.
- **Claude signs in separately there.**
  On macOS its Keychain entry is named for the directory, so the operator's own sign-in isn't shared, and the default keychain deny hides a login kept in the keychain.
  A sandboxed claude on macOS therefore signs in with a token (`CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY` from the binding's secrets).
  A one-off `CLAUDE_CONFIG_DIR=<dir> claude` with `/login`, or a `claude setup-token` token selected as a secret mapped to `CLAUDE_CODE_OAUTH_TOKEN`, signs it in.
- **Codex** runs its segment's driver in the sandbox, with a `CODEX_HOME` of the binding's own and the operator's `~/.codex` denied, as Claude Code's config directory is.
  Its own sandbox can't nest in srt on macOS, so there a sandboxed binding must leave `sandbox` at `danger-full-access` (on Linux this is not yet verified) ([Codex in a process sandbox](../codex-executor/#in-a-process-sandbox)).
- **Antigravity** runs its segment's driver in the sandbox too, with a `HOME` of the binding's own and the operator's `~/.gemini` denied.
  It runs commands in terminals and talks to itself over a loopback port, which the policy must grant on macOS ([Antigravity in a process sandbox](../antigravity-executor/#in-a-process-sandbox)).
- **Claude Code's own sandbox** (`sandbox.*` in its settings) is executor config, not a provider.
  It wraps only Claude's Bash tool.
  Under the executor's default `bypassPermissions` its network allowlist doesn't hold, and Open Conduit can't see, pin or verify it.
  Inside an srt sandbox it can still be turned on with `extra_args: ["--settings", "<file>"]` as defence in depth.

## Entry processes

A package can also run processes of its own for a config entry, and some of those run code the operator didn't write: the [MCP bridge](../mcp-bridge/) starts a stdio MCP server for each `mcp-stdio` entry.
Such a process isn't an attempt, so it has no binding and no segment, but it is confined by the same contract.

- **The entry names the sandbox.**
  An extension entry takes a `sandbox`, `{provider, config}`, as a binding does.
  Its type declares whether one is `required` or `optional` (manifest `extensions[].sandbox`).
  Config check refuses a missing required sandbox (`sandbox_required`) and a sandbox on a type that declares none (`unsupported_sandbox`), since nothing would confine.
  It checks the provider and its policy as it does a binding's (`unknown_registration`, `invalid_config`).
  Only a process sandbox confines an entry's processes; a container can't yet.
- **The host plans the launch.**
  The package asks with `sandbox.entry_plan`, naming the scope, the entry and its command and environment.
  The host finds the entry's sandbox in that scope, never the package's, so a package can't choose a wider policy than the operator wrote.
  It makes a fresh directory for the process, as both its working and run directory, and plans it with the host's protected set denied, as for an attempt.
  An entry with no sandbox, an entry of a type the package declares none for, or a scope that doesn't use the package is refused, and nothing may run.
- **Not pinned to a segment.**
  The plan is recorded beneath `<state>/entries/<package>` and logged with its digest and summary.
  It is never adopted: the process belongs to the package that launched it and ends with it, so a restarted daemon removes `<state>/entries` and the package launches again.

## Requiring isolation

A sandbox or container is opt-in per binding.
An operator who runs several teams' scopes on one daemon can say that none of them runs on the host: a scope's `authorization` takes `isolation: "required"`.

- **Inherited, never dropped.**
  A descendant scope has the requirement whether it writes an `authorization` of its own or not, so a scope that an included folder adds under it can't widen it.
  The scope that set it is recorded with the effective scope.
- **Config check refuses an unconfined binding.**
  In such a scope, every enabled binding, its own or inherited, must declare a `sandbox` or a `container`, or config check refuses it as `isolation_required`, naming the scope that set the requirement.
  A binding's grants run under the binding's own sandbox or container, so they need nothing more.
- **Executors that run no process.**
  An executor whose turns run in its own package and reach the world only through the toolbelt, such as [chat completions](../chat-completions-executor/) and the GitHub hold, declares it (manifest `no_process`).
  Its bindings pass without a sandbox or container.
  An executor that doesn't declare it, or isn't registered, is refused.
  The packages themselves are trusted code and stay outside the rule.
- **The launch checks again.**
  The host asks the current config before the executor is called, so an attempt queued or parked before the requirement was added doesn't start unconfined.
  A launch fails as `ErrIsolationRequired` with nothing run.
  A recovered segment that ran unconfined isn't adopted: the attempt fails unconfirmed, and the host stops what it left ([recovery and relaunch](../execution-scheduling/#recovery-and-relaunch)).

Entry processes keep their own rule (`sandbox: required` on the entry's type), and `work attach` is already refused for Work that ran in a sandbox.

## Workspaces

A sandboxed binding may only take a git workspace in `clone` mode, without `setup`.
A worktree commits through the main checkout's `.git`, and setup runs on the host, outside the sandbox, in files the agent wrote.
A clone keeps its `.git/config`, `.git/hooks` and `.git/info` read-only, so the agent can't give the host-side git a hook or fsmonitor to run.
[Sandboxed bindings](../workspaces/#sandboxed-bindings) has the whole rule.
`git push -u` can't record an upstream in the clone's read-only config.
Such a push still pushes and exits 0, printing that it couldn't write the config, and the provider has already set a new branch's upstream.

## Attach

`open-conduit work attach` runs the executor's session on the host as the operator, outside any sandbox.
For claude-code that is `claude --resume` in the workspace, and host-side claude loads the workspace's project config: hooks, `apiKeyHelper` and `statusLine` in `.claude/settings.json` and `.claude/settings.local.json`, and the servers in `.mcp.json`.
A sandboxed agent can write all of these, so a hook it planted would run as the operator on attach.

So the management server refuses attach, as `attach_sandboxed`, for Work any of whose segments was launched in a sandbox, before the executor is asked for a command.
It looks at every attempt, not just the latest, because the workspace outlives them: a binding that has since dropped its sandbox still has the files its sandboxed runs wrote.
Unsandboxed Work can be attached, since its agent already ran as the operator.
Running the attach itself under the binding's policy is not built.

Refusing attach doesn't protect Claude Code's own config directory, which every claude session on the host loads.
That is why a sandboxed claude-code binding must have [one of its own](#executors).

## Limitations

- Only macOS and Linux, through srt.
  Remote sandboxes need a contract of their own; [containers](#containers) have one.
- On Linux, `"unix_sockets": "all"` makes every unix socket the filesystem policy leaves visible reachable; only the [escape sockets](#default-denies) are hidden.
  A service listening somewhere else (`/tmp`, a project directory) is reachable unless the policy denies it.
- The default denies are a list of common credential paths.
  A credential kept elsewhere is readable unless the policy denies it.
- The hard-link check covers the workspace, not the policy's other write grants.
  A package manager that hard-links from a store outside the workspace (pnpm) is refused until it is set to copy (`package-import-method=copy`).
- On Linux srt grants only paths that exist when the segment starts.
- srt itself runs as the operator, outside its sandbox, and is trusted.
- Attach to Work that ran sandboxed is refused, not sandboxed ([attach](#attach)).
  Work that ran in a container attaches in one ([attach in a container](#attach-in-a-container)).

## Containers

A binding may instead run its executor in a container.
It declares `container: {provider, config}` in place of `sandbox`, and a binding with both is refused at load (`sandbox_conflict`).
The [Docker provider](#the-docker-provider) ships with [its gateway](#the-gateway), which carries the network allowlist and the toolbelt, and [the SSH provider](#the-ssh-provider) runs a launch on another machine.

**Providers are packages.**
Both run out of process, bundled with the release, and the core imports neither.
A package declares its container types (manifest `containers`, [the extension protocol](../extension-protocol/#manifest)), so a third-party provider gets exactly what these two do.

**The host keeps its authority.**

- It merges its protected set into the needs, pins the plan's digest and the container, and stops, reconciles and removes containers itself.
- A provider that is down fails closed.
  A launch is `sandbox_unavailable`, and an inspection that can't be answered is an error, never "gone", so nothing is confirmed stopped on a guess.
- The host's listing keeps only what carries the owner's execution label, whatever the package says.
- A toolbelt forward is served only on a literal loopback or private IP the provider names, and anything else refuses the launch as `sandbox_unavailable`.
  It is always mutual TLS ([the toolbelt forward](#the-toolbelt-forward)).

**What a provider package gets.**

- It keeps its files in the directory the host names for its type, `<state>/containers/<type>`.
- It labels and lists only this host's containers, by [the host label](#the-host-label).
- It learns the contexts or remotes the enabled bindings use when it is configured.
- Its own `run` subcommand starts a container (`open-conduit extension-run docker run`).
  The older `open-conduit container run` and `remote run` still work, since a segment recovered after an upgrade may have them pinned.
- It runs with the package's sanitised environment plus the variables the operator grants it (`settings.extensions.<name>.pass_env`), never a binding's `pass_env`, which reaches the run.
  The ssh provider needs `SSH_AUTH_SOCK` granted to use an agent, and the docker CLI any of `DOCKER_CONFIG` or `XDG_RUNTIME_DIR` it relies on.
  Each provider's error names the grant when a missing one is the likely cause.
- The host sets its own container switches, `OPEN_CONDUIT_GATEWAY_IMAGE`, `OPEN_CONDUIT_GATEWAY_PULL` and `OPEN_CONDUIT_CONTAINER_FORWARD`, in that environment itself, and no grant can name them.
- A provider that reaches an API with a credential takes it from a [connection](#credentials-from-a-connection).
- It reports doctor's view as a check of its own (`docker`, `ssh`).

### The config is the grant

```json
"container": {
  "provider": "docker",
  "config": {
    "image": "ghcr.io/acme/agent@sha256:…",
    "write": ["{workspace}"],
    "read": ["~/.gitconfig"],
    "network": {"allow": ["api.anthropic.com", "github.com"]},
    "limits": {"cpus": 4, "memory": "8g", "pids": 2048},
    "provider": {"context": "orbstack"}
  }
}
```

The host checks its shape whatever the provider, and refuses at load and at launch an image not pinned by digest.
A container's filesystem is an allowlist: nothing from the host is visible unless granted.
The rules are B09's:

- **The policy is the grant.**
  An executor's write needs must fall in `write` (or the run directory, always granted), its read needs in `read`, `write` or what the host shares, its hosts in `network.allow`, and its only socket is the execution's toolbelt.
  Anything else is `sandbox_denied` and nothing is created.
- **Checked at load too.**
  An executor can say what every confined launch of a binding needs.
  Claude Code, Codex and Antigravity say they write `{workspace}` and reach their model's API host, the one the binding names when it names one.
  For a Claude Code binding on Bedrock, Vertex AI or Foundry, the host is checked only at launch.
  Config check refuses a grant that could never satisfy them as `container_grant`, at `network/allow`, `write` or `read`, for the binding's config alone and with each grant applied.
  Such a binding therefore fails `config validate` and `config apply` (and the setup assistant's proposal) rather than every run.
  Only what the config shows is checked: a `{workspace}` need beside an absolute `write` entry, which might hold the workspace, waits for the launch, and an executor that says nothing is checked only at launch.
- **The three-way merge.**
  The executor's needs, the acquired resource's and the host's protected set are merged as for a sandbox.
  The host refuses a grant that reaches into the protected set other than at the attempt's own run directory, workspace and shared paths.
- **Canonical paths.**
  A container mounts canonical paths, so the host rewrites a command-line element or environment value that names one of the launch's own paths or needs through a symbolic link (macOS's `/tmp` is `/private/tmp`).
- **The same path checks** as a sandbox: the run directory, exposure of a protected path, needs beneath the protected set and hard links.
- **Fail closed.**
  No provider, an executor without the `Container` capability, a config that doesn't parse, a listing that fails, a provider error or an incomplete plan or container each refuse the launch.

**Limits are what the binding asks for, which isn't always what runs.**
`limits` are passed to the provider as written, for it to read and refuse.
A platform may round a request up, or a provider apply its own default when the binding sets none.
A provider that knows what it provisioned reports the size, and the host refuses and removes a container whose reported size is incomplete (CPUs and memory must both be given).
The segment's [usage record](../observability-history/) carries that size, or the limits when the provider reported none, and says which.
For the record the host reads `limits.memory` as Docker does: a number, which may be fractional, with an optional `k`, `m`, `g`, `t` or `p`, each a power of 1024 (`8g`, `1.5g`, `8192m`, `8Gi`).
It leaves out a limit it can't read rather than refuse a config the provider runs.

### Credentials from a connection

A provider that talks to an API (a cloud account, a registry, a cluster) needs a credential for it.
The binding's container config names a `connection` for it, of a type the provider's package declares (manifest `connections`):

```json
"connections": [
  {"id": "cloud-team-a", "type": "acme-cloud", "config": {"account": "team-a"}, "secret_refs": {"token": "keyring:acme-team-a"}}
],
"container": {
  "provider": "acme-pod",
  "config": {"image": "ghcr.io/acme/agent@sha256:…", "write": ["{workspace}"], "connection": "cloud-team-a"}
}
```

- **Validation.**
  The scope's authorization must grant the connection (`connection_denied`), it must exist (`unknown_connection`), and its type must be one the container provider's package declares (`connection_type`).
  A provider whose package declares no connection type, such as `docker` or `ssh`, takes none.
- **Resolved at use, by the provider only.**
  The provider is given the connection's id at every call, and resolves its secrets with `secret.resolve`, naming the owner's scope and the connection, when it needs them.
  The scope check is the one every package gets ([the extension protocol](../extension-protocol/#authority-and-scoping)): a package resolves a connection of its own type that the scope grants and that one of its entries, or a binding in the scope, names.
  A binding's container config counts as naming it for the package that provides that container, so a package that provides only containers resolves it, and is refused in a scope none of whose containers names it.
  The binding's own `connection` is the executor's, and doesn't count for the provider.
  The reference forms are the usual ones ([config management](../config-management/#secrets-and-process-environment)), and its secrets are rotated and redacted with the rest.
  Two scopes, or two bindings in one, reach two accounts by naming two connections.
- **Never in the run.**
  What a provider returns to start a container runs beside the executor, so a provider never puts its credential there, nor in the plan, the labels or the reference.
  A helper that must reach the API from there reads a short-lived, narrow credential the provider writes to its own owner-only records.
- **The host enforces it.**
  For each launch and attach it resolves the current values of the connection itself, and refuses as `sandbox_denied` a placement, plan or created container whose fields carry one of 8 characters or more, plain or JSON-escaped, removing a container that was created.
  It resolves them rather than remembering what the package asked for, so the check holds after a restart and for a credential the provider keeps in its own directory.
  A connection it can't resolve refuses the launch as `sandbox_unavailable` rather than skipping the check.
  A value rotated away is no longer checked, so a provider that keeps an old one is trusted to have let it lapse.
  The refusal names where it was found, never the value.
  The host itself writes a resolved value nowhere: not to history, telemetry, labels or logs.

### What executors see

An executor can do three things with its container: launch in it, adopt it on [recovery](#recover), and [reattach](#reattach) to it when its wrapper is gone.
At a launch the host checks the needs, lists the execution's containers, has the provider plan and create the container without starting it, pins it, and returns the command the executor's wrapper runs to start it, attached, and wait for its exit.
An executor that supports this declares the `Container` capability.

An executor has no call to signal a container.
`Interrupt` sends TERM to the executor's group, and the start helper passes it to the container, so a container's signal is always `term`.
Stopping, reconciling and removing containers are the host's, and executors never see them.

The executor also gets the Work's own home, `<state>/homes/<work key>/`, host-owned and made empty on first use.

- **It is per Work, not per execution**, so a session resumes across segments.
- **It is mounted read-write at the same path, for that Work's containers only.**
  No other Work's container, and no process sandbox, reaches it.
- **The host removes it** once the Work is finished or gone.

A launch's credentials are kept out of the container's environment and out of the plan ([the entry stub](#the-docker-provider)).

#### The Work's home

The home is on one host's disk.
So that a session resumes on another, or after the disk is replaced, the host saves what the session needs to the artifact store:

- **What.**
  Only the paths the executor names (manifest `executors[].session_paths`): Claude Code's `projects/`, Codex's `.codex/sessions/` and Antigravity's `.gemini/antigravity-cli/conversations/`.
  Nothing else in the home leaves the host, since a home can hold credentials and caches.
  Only regular files are taken, and no link is followed.
  An executor that names no paths keeps its homes on their hosts.
- **Scrubbed.**
  Every secret the toolbelt served any of the Work's executions is scrubbed, since the session holds every turn.
  Those values are kept in memory only, until the Work ends, so a daemon restart forgets them.
  A home still on that host's disk can hold a secret an agent printed before the restart, and a save after it takes that secret to the artifact store unscrubbed.
  A session put back from a save has none, as it was scrubbed then.
  A session holds what the agent read and wrote, as the transcript artifact does, so give the artifact store the same care.
- **When.**
  As each container segment's process ends, before its result is recorded, so a daemon that stops once the Work is waiting has already saved it.
  A stopped turn is saved too, until its stop is confirmed.
  A superseded attempt's save is refused.
- **Where.**
  In the artifact store, unless that store says it is on this host (the default file store), where a copy would be lost with the home.
  The save is no execution's artifact: it is never listed, served or put in a bundle.
  Each save replaces the last, and orphan collection deletes the old one.
  The Work's end drops the last, in the same transition, and an attempt still stopping then saves nothing.
- **Back.**
  At a launch, or an operator's attach, a home that isn't in step with the save, because it is new here or another host has run the Work since, has the named paths replaced by the save's.
- **When it can't.**
  - A session over 256 MiB, or one the store refuses, isn't saved.
    The turn's result stands, the daemon logs a warning, and the earlier save is dropped, because resuming it would lose the turn without a word.
    On another host the next turn starts from its handoff note.
  - A save the store can't reach at a launch refuses the launch as `sandbox_unavailable`, which is retried.
  - One the store no longer has (after restoring a bundle, say) is logged, and the agent starts from its note.

### The provider

A provider plans, creates, signals, stops, inspects, lists and removes containers.

- **Inspecting** names the container daemon that answered, and says "gone" when that daemon holds no such container.
  An error means it couldn't be asked.
- **Listing** fails as an error, never as an empty list.
- **Every container carries five labels**: the host, the execution, the Work it is for, the segment and the plan's digest.

`CheckContainerProvider` and the other container checks in the [conformance suite](https://github.com/open-conduit/open-conduit/blob/main/conformance/container.go) check what the host relies on of any provider.

### The toolbelt forward

A provider whose containers can't reach the host's toolbelt socket (Docker on macOS, or a provider that runs attempts on other machines without carrying the socket itself, as [the SSH provider](#the-ssh-provider) does) declares a forward (manifest `containers[].forward`).
Before each launch and recovery the host asks it for an address, checks it is a literal loopback or private IP, and serves the execution's toolbelt on a port there.
The forward is always mutual TLS 1.3 ([`extension/forward.go`](https://github.com/open-conduit/open-conduit/blob/main/extension/forward.go)), whatever the address, so there is no cleartext forward to accept or refuse:

- **The host's CA.**
  The daemon makes one CA when it first serves a forward.
  Its key lives only in the daemon's memory, never on disk.
  A restarted daemon makes a new one, and since recovery serves every forward again, the run picks up the new one with the new port.
- **The run's files.**
  Beside the socket the host writes these, owner-only, the port file last, and rewrites them with each new port:

  | File | Holds |
  | --- | --- |
  | `toolbelt.host` | the address the forward is served at |
  | `toolbelt-ca.pem` | the CA's certificate |
  | `toolbelt-client.pem` | a client certificate and key the CA signed for the execution |
  | `toolbelt.port` | the port |

- **The host's side.**
  The port's certificate is signed by the CA for `toolbelt.open-conduit.invalid` and the address.
  It accepts only TLS 1.3 with a client certificate the CA signed for that execution.
  A client in cleartext, without a certificate, or with another execution's fails its handshake and reaches nothing.
  Calls are then authorised by the execution's token and grant, exactly as on the socket, so authority stays at the host.
- **The run's side.**
  A client (the [gateway](#the-gateway), or `extension.DialForward` for a provider's own) verifies the host's certificate for `toolbelt.open-conduit.invalid` against `toolbelt-ca.pem`, whatever name or address it dials, and presents `toolbelt-client.pem`.
  Given no host, `DialForward` dials the one in `toolbelt.host`, and the gateway does with `--forward-host-file`, read with the port for each connection, so a run follows the forward to wherever it is served now.
  It never falls back to cleartext: missing files, a host that doesn't speak TLS, or one the CA didn't sign are errors.

So the toolbelt traffic, the execution's token and git relay bodies included, is encrypted on any network between the run and the host.
A process that can reach the port and has read a token still can't call without the execution's key, and a machine that answers in the host's place can't read the token.

**Delivering the forward to another machine.**
A run that shares the host's filesystem reads the files where the host writes them.
A run that shares none can only have them carried to it, and all of them change: a restarted daemon serves the forward under a new CA and port, a daemon that takes over on another machine at a new address too, and the token changes with each lease epoch.
So a provider whose runs share no filesystem declares that it delivers (manifest `containers[].deliver_forward`, with `forward`), and the host hands it the forward's material whenever it changes for a running container:

- **What.**
  The address (`host`) and `port` the forward is served at, the CA's certificate (`ca`), the execution's client certificate and key (`client`) and its current toolbelt token (`token`).
  The first four are written as the files above, owner-only, beside the run's toolbelt path, and the token goes in the run's token file.
  The material is the run's credential: it goes nowhere else, not in a command line, the environment, the provider's record or the pin.
- **When.**
  Once the launch's container is created, before its wrapper starts it.
  Also on each recovery, once the host has served the forward again, both when the container's wrapper is still alive and before a new one takes over.
  A container that has exited isn't delivered to.
- **How it must land.**
  The delivery replaces what the run had and returns once the run's client reads the new material.
  An error fails the launch as `sandbox_unavailable`, or holds the Work when it is the engine's [outage](../execution-scheduling/#outages) (the container is removed either way), or leaves the recovered segment unadopted, so it is stopped and retried.
  Each delivery is a launch phase in the run's history (`forward delivery`).

The run's client must dial the host in the delivered `toolbelt.host` rather than a fixed one: the gateway does when started with `--forward-host-file` naming it.
A run reattached after a takeover then reaches the successor without restarting, under the successor's CA, at its address, with the token it issued.
Authority stays at the host, which checks that token as before.
Following the file is opt-in: a gateway without the flag keeps dialling `--forward-host` (by default `host.docker.internal`), which a provider whose containers can't dial the address the host listens at (Docker's) relies on.
The forward still listens on a port the operating system chooses, so a firewall between the machines has to allow the host's ports from the runs' network rather than one fixed port.

### The host label

The host label (`dev.open-conduit.host`) says which installation made a container, so two daemons sharing a container runtime (one remote Docker context, one SSH runner, one cloud account) never touch each other's containers.
Its value is the installation's ID, random, made on the daemon's first start and kept in the coordination store.
Being in the store, it is in every [backup bundle](../recovery/#backup-restore-and-credential-recovery), so a restored installation keeps it.
Nothing about the machine or the path enters it, so two daemons whose state directories have the same path still have different labels.

**Former labels.**
Older releases labelled containers with a hash of the state directory's path, which such daemons share.
A daemon upgraded from one keeps that hash as a former label and still treats a container carrying it as its own: recovery adopts it, a launch's no-second-container check sees it, and the providers list it.

- It labels nothing new with it.
  A new installation has none.
- Another installation at the same path may have made a container under the same hash, so reconcile removes one under a former label only when its execution is in the daemon's own store and over.
  One whose execution the daemon doesn't know is left alone.
- The daemon never stops recognising a former label.
  Nothing can prove no container carries it, and a pinned run under a dropped label would fail its recovery.

### Placement

A provider that chooses the machine a launch runs on places it (manifest `containers[].place`), so a workspace can be made where the run executes rather than on the host's disk and copied there ([workspaces at the launch's site](../workspaces/#workspaces-at-the-launchs-site)).

**Placing** chooses the machine before anything is acquired for the execution, so the policy has no paths yet.

- The host passes where the Work last ran as a preference.
  A provider places there when it still can, and elsewhere when it can't.
  The host keeps that preference beside the Work's home, never mounted, and removes it with the home.
- A placement's ID must not hold a `/`, since the host names the placement's site `<provider>/<ID>`.
- A provider that can't place refuses as `sandbox_unavailable`, or with an `OutageError` when what it places with didn't answer, which [holds the Work](../execution-scheduling/#outages).

**Running a command at a placement** serves the resource provider, during an acquisition with the execution's toolbelt, and later without it.

- During an acquisition the host gives every command the toolbelt's socket and token file, their `OS_ENDPOINT` and `OS_TOKEN_FILE`, and the run's environment layer under the command's own.
  The provider puts a copy of the token at the same path at the site, owner-only, and makes the socket reachable there, so `os` and git's toolbelt transport work there.
- A command that ran and failed is its exit code.
- A placement the provider can't name or reach is `ErrSiteUnavailable` (`site_unavailable`).
- One whose machine the provider knows was destroyed is `ErrSiteGone` (`site_gone`), from then on.
  A resource provider gives up on what it had there, so a provider that can't tell a destroyed machine from an unreachable one, or a placement it never gave, must not say it ([a site that goes for good](../workspaces/#a-site-that-goes-for-good)).

The host places once per segment, records it as a `container place` step in the launch's history, and plans at it.
It refuses a container created on a daemon other than the placement's, so recovery's proof of the pinned daemon also covers where the workspace was made.

With the workspace at the site, the launch's checks treat it as the site's:

- a provider that copies the host's paths leaves it out;
- its path, and every path in it the launch names, is taken as the resource provider wrote it, neither resolved on the host nor walked for hard links;
- a read-only need inside it is the site's to hold;
- the executor's wrapper runs in the run directory.

A pool with no room refuses to place, plan or create with `ErrNoCapacity`.
The Work then [waits for capacity](../execution-scheduling/#container-capacity) without spending a retry.

The [SSH provider](#the-ssh-provider) places.
Docker doesn't: it runs on the host's own engine.

[B13](../site-stores/) later let a provider that places keep storage its runs can't reach, as the SSH provider does with a second account.

### Pinned per segment

Before the command reaches the executor, the host pins the container with the open segment: the provider, the plan's digest and summary, the image digest, the container daemon's ID, the container's ID, the run directory and the time.
The digest covers the image and the effective policy.
A recovered segment carries its pin.
History shows each segment's container: its plan, image and daemon.

### No second container

Before any launch, the host lists the execution's containers.
One running refuses the launch as `container_running`, so a retry can never start beside a live one.
Stopped ones are removed first.
A listing error refuses the launch: it never counts as "none running".

### Host-side lifecycle

**Stop.**
After the executor's `Stop`, the host stops the pinned container and confirms only once an inspection shows it isn't running.
Until then the attempt isn't confirmed stopped (`container_stop_unverified`) and replacement stays blocked.
An executor that can't show its own process stopped doesn't keep the container running: the host stops it all the same, and still reports the stop as unverified.
It does the same for a [process sandbox](#recovery-proves-the-boundary), once the provider has proved the process is the one it launched.
A daemon whose attempt another has since adopted stops neither.

**Reconcile.**
At start, every resource interval and whenever a run ends or parks, the daemon removes its labelled containers, with the provider's gateways and networks, whose execution runs no segment: parked, terminal or gone.

- A parked execution's segment is over and its result recorded, and its wake launches a new container, so a waiting conversation holds nothing a provider made for its last segment, such as Docker's networks, of which an engine has about 31.
- A parked execution keeps its attach's container, gateway, volume and networks, since an operator may be launching one with nothing of it running yet.
  Their detach or the wake's launch removes them.
- A pending or running execution keeps its own, the stopped container of a segment that recovery may adopt among them.
- The host-wide listing also reports what the provider made for an execution that would outlive it (a network, a volume), so what a launch or removal cut short left goes too once its execution is over.
- A container whose workspace is at a site is stopped, and the workspace settled by its resource provider, before it is removed, since its machine may go with it. It stays for up to a minute more while the workspace can't be looked at ([a site that goes for good](../workspaces/#a-site-that-goes-for-good)).
- The daemon logs how many it removed, and a pass that fails is the `containers` diagnostic `reconcile_failed`, with its cause.

**Collect before removing.**
A provider whose containers write somewhere other than the host, such as the SSH provider, brings back what an exited container wrote when its wrapper didn't: the wrapper died with the daemon that ran it, or failed to copy back.

- The host collects an exited container before recovery returns its exit and before any removal.
  Reconcile stops a running container of an execution that is over first.
- A collect brings back only what the run was granted to write, with a normal end's exclusions (never `.git/config`, `.git/hooks` or `.git/info`).
  A container collected already changes nothing, so a change the host made since stays.
- One that fails keeps the container: it isn't adopted, removed or launched beside, and its workspace isn't released.
- Its attempt fails, and the retry is another execution of the same Work in the same workspace.
  So before a launch the host also collects every stopped container this host made for the Work's other executions, and refuses the launch (`sandbox_unavailable`) while any of them fails.
  The earlier run's work is back in the workspace before the retry runs there, never arriving over what it writes.
  A container from before the Work label isn't found this way.
- The next launch, removal or reconcile pass collects it again.
  Until one does, doctor's `resources` check warns `container_uncollected` and the `containers` diagnostic carries it.
- A provider that doesn't collect (Docker, whose containers write to the host through their mounts) is never asked.

**Remove before release.**
A finished execution's containers are removed before its workspace may be released, and a failure keeps the workspace.
A live execution's mounts are reported to the resource provider, and the spare sweep keeps a workspace a mount holds as `in_use`.
The git provider knows nothing of containers.

### Recover

Recovery first proves the container is the pinned one: on the pinned daemon, the pinned ID, the host's (its own or a former one), execution's and digest labels, the pinned image, and that it has started.
When it started isn't compared with the pin's time: one is by the container daemon's clock and the other by the host's.

| Wrapper | Container | Recovery | The host's stop |
| --- | --- | --- | --- |
| alive | the pinned one | adopted | |
| dead | exited | its exit code returned as the result, once its output is collected; `ErrAdoptionUnavailable` when the collect fails, so the attempt never ends with the run's exit and its work left behind, and the container stays to be collected | confirmed |
| dead | running | `ErrNotAdoptable` | stops it before a retry; its output is collected before the container is removed |
| either | gone, on the same reachable daemon | `ErrNotAdoptable` | confirmed not running, so replacement may go ahead |
| either | daemon unreachable | `ErrAdoptionUnavailable` | can't confirm, so replacement stays blocked |
| either | another daemon's ID | `ErrNotAdoptable` | can't confirm, so replacement stays blocked |

`ErrAdoptionUnavailable` leaves the attempt running, and the host recovers it again until the turn's time limit.
So does a [toolbelt forward](#the-toolbelt-forward) that couldn't be delivered to the run.

A container still running without its wrapper is stopped and its attempt retried unless its provider can [reattach](#reattach) to it.

### Reattach

A provider whose containers outlive the wrapper that started them, because they run off the host and the wrapper only watches them (the [SSH provider](#the-ssh-provider)'s runs), can reattach (manifest `containers[].reattach`).
Then a recovered segment whose wrapper is gone carries on under a new one rather than being stopped and retried.
The daemon that ran it may have restarted, or another host may have [taken its state over](../recovery/#taking-over-on-another-host).

**The pin makes this possible from any host.**
In the shared store with the segment, the host pins the host paths the container was launched with, its token file, and the provider's own record of it (at most 64 KiB, carrying no credential the host resolved).
The run keeps the paths it was launched with for its whole life.
The host tells the provider where each is on this host.

**What is refused.**
The host proves the container is the pinned one, and that it has started, as [recovery](#recover) does; it may be running or have exited, but not be gone.
It refuses a run whose workspace was on the host that launched it (neither at its [site](#placement) nor in its run directory), unless this is that host, since the workspace went with it.
Which host launched it is decided by an identity each daemon keeps in its own state directory (`private/instance.id`) rather than the shared store, since two machines started from one image share every path.

**What the new wrapper does.**

- It re-establishes the run's way back to this host's toolbelt.
- It gives the run the token issued to the adopting epoch, in place of the one it was launched with, which the host revoked when it fenced the old epoch, so no fenced token is revived.
- It relays the host's signals and waits for the run's exit.
- It writes on its own standard output and error what the run writes to each from the reattach on.
  A provider that keeps the run's output where the run is, never only on the first wrapper's connection, writes everything the run has written since its start first, and says so (`replays`).
  An executor whose result is the run's output (Claude Code's transcript on stdout) then has all of it, even on a host that never had the first wrapper's, and starts its own copy afresh.
  Without it, the executor adds what the new wrapper writes to the copy it has.
- It brings back what the run changed, and what this host lacks of what the run has, to this host's paths.
  A path this host has that the run didn't change is left as it is.
- It exits with the run's status, or at once for a run that exited while no one watched.

**Only one wrapper acts for a run.**
Once a new one attaches, an earlier wrapper still alive (its host cut off rather than gone) neither signals, stops nor collects it.

Whatever can't be proved, or a provider that refuses or can't reattach, is `ErrNotAdoptable`, and the segment is stopped and retried.
A provider that couldn't answer is `ErrAdoptionUnavailable`, as in [recovery](#recover); one that says so of the reattach itself must have changed nothing.
The phase is `container reattach` in the segment's launch.
The [shell](../shell-executor/), [Claude Code](../claude-code-executor/), [Codex](../codex-executor/) and [Antigravity](../antigravity-executor/) executors reattach.
A segment whose run directory isn't on this host is given one at the same key.

### A stop the host didn't cause

The host records every TERM and stop it sends a container, outside every grant, before sending it.
The container's entry stub leaves a marker in the segment's run directory when it gets a TERM.
A segment that exits after a TERM the host didn't send is reported as interrupted, whatever its code: its result becomes a failure, keeping the executor's data, and recovery reports it on an exited container.

### What core knows

As for sandboxes, core only calls the host, after the resource is bound.
It records the pin with the open segment, fenced by the lease, lets the host settle the segment's result, and tells the host before it asks an executor to interrupt.
A binding failure fails the attempt as `container unavailable`.

### Attach in a container

Work that ran in a container attaches in one, so nothing the agent wrote is read or run on the host.
Its executor's attach command is `open-conduit container attach <work>`, and the management server refuses any other command for such Work as `attach_sandboxed`.
`open-conduit work attach` runs it, and it can also be run by hand on held Work.

- **The container is made as a segment's is**, under the binding's current container policy: the same image, mounts (the Work's home and workspace), gateway and internal network.
  It has a terminal and no toolbelt token, since there is no attempt to issue one to.
  Its segment label is `dev.open-conduit.segment=attach`.
- **The executor says what runs in it**: for claude-code, `claude --resume <session>` in the workspace, with the binding's sign-in in the secrets file.
  The shell executor has no attach.
- **It is pinned and recorded with the latest attempt**, so history shows an attach as it shows a segment's container.
- **It goes back to the last segment's workspace.**
  When that was at its site ([workspaces at the launch's site](../workspaces/#workspaces-at-the-launchs-site)), the attach runs in the workspace there, and is refused if the provider now places it anywhere else.
- **An operator on another machine reaches only the container.**
  It starts on the operator's terminal, or under a pseudo-terminal of the daemon's for a streamed one.
- **Nothing pre-trusts a folder the agent wrote.**
  Claude asks whether to trust the workspace and then to confirm bypass-permissions mode, and the operator answers both.
- **On exit** the CLI asks the daemon to remove the container, its gateway and its networks.
  A running attach container is left alone by reconcile.
  One left running when its terminal went away is removed by the Work's next segment launch, which runs only once the hold is released.
- **Git during an attach:** the attach container sees the workspace but not the main clone's `.git` behind a worktree, since the workspace resource isn't acquired for it, so on a worktree workspace git commands that need the main clone (`git status`, `git commit`, `git fetch`) fail during an attach.
  Claude itself resumes, and the next segment can commit.

### Claude Code in a container

- **Its home.**
  A container binding needs no `CLAUDE_CONFIG_DIR` of its own.
  `HOME` and `CLAUDE_CONFIG_DIR` both point at the Work's home, so claude's `settings.json`, `projects/` (the session transcripts resume reads) and `.claude.json` live there.
  `PATH` is a Linux one unless the binding's `env` sets one, and `TMPDIR` is the container's `/tmp`.
- **Seeding the home.**
  On first use, while it is empty, the home is filled with a copy of the binding's `home_seed` directory (a `settings.json`, plugins), leaving out any `.credentials.json`.
  A minimal `.claude.json` that marks onboarding done is added unless the seed brought one.
  Use plain files: a symbolic link is copied as a link, and one to a host path dangles inside the container.
  It is a copy, never a mount, so the agent can't change the operator's own files, and a home with anything in it is the agent's and is never seeded again.
  One holding only sessions the host [put back](#the-works-home) is seeded around them.
- **Credentials.**
  The Claude sign-in (`CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN`), every secret the binding selects, and any variable named as a credential (ending `_TOKEN`, `_API_KEY`, `_SECRET` or `_PASSWORD`, such as a static `GH_TOKEN`) are given as the launch's secrets, never its environment, so they are not in `docker inspect`, the plan record or history.
- **git with a GitHub App connection** (`"auth": "app"`, or a `bot_app_id`): no GitHub credential crosses in.
  - The run reaches the repository through the toolbelt's [git transport](../toolbelt-management/#git-transport), and the host signs git's requests in itself.
    The binding must be granted an operation that serves git credentials, such as `github.git.credential`, or `github.git.read` for a run that only reads (add it to the binding's `operations`).
  - The host mints an installation token, from the bot App when there is one, limited to the Work's one repository with `contents: write` and the write permissions the binding's granted operations need (Issues for issue comments, Pull requests for the PR operations), no more ([`github.git.credential`](../engineering-tools/#tool-operations)).
    It answers only for `https` on the connection's web host (and, when git sends one, that repository's path), and hands out the same token again while it has more than five minutes left.
  - The token never enters the container, the plan, the toolbelt's replay records or history.
  - A repository no granted operation gives a credential for is reached directly by git, unsigned, so the host is not a proxy and the container's network is no wider.
  - When the segment ends the host revokes every token minted for it, and the reconcile loop revokes any it missed for executions that aren't running.
    The execution's toolbelt token is revoked too, so no session can be opened to mint another.
    Minted tokens are kept in memory: after a daemon restart, any it minted before the restart can't be revoked and expire on their own, within the hour.
  - An attach has no toolbelt, so git there has no GitHub credential.
- **git with a static token (a PAT)**, set as `GH_TOKEN` or `GITHUB_TOKEN` in the binding: the token itself crosses into the container in the secrets file, and git reaches the connection's web host through a credential helper that reads it.
  The helper is set on every run of a binding whose connection doesn't set `git` to `bot`.
  When the run has neither variable, git goes on to its next helper.
  That token is whatever the operator made it, often good for every repository the account can reach and for months.
- **What the credentials expose.**
  Anything in the container can read them, and the gateway doesn't inspect TLS, so a host in `network.allow` can receive them.
  With an App, the GitHub token it can read only pushes to the Work's repository, and only until the segment ends.
  With a static token it is the token itself: use a fine-grained one for the one repository.
  Use a `claude setup-token` token for claude.
  Injecting the GitHub credential at the gateway instead would need either TLS interception (a per-execution CA trusted in every image) or a plain-HTTP git rewrite, and something in the container could still push with it, so the gateway doesn't do this.
- **A planted `apiKeyHelper` overrides the sign-in token.**
  The agent can write its home's `settings.json`, and claude prefers a helper's key to `CLAUDE_CODE_OAUTH_TOKEN`.
  That only breaks or swaps the agent's own sign-in, inside the boundary; it never runs on the host.
- **Telemetry.**
  Segments set `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, since the gateway would refuse its telemetry and update checks.
- **After a daemon restart** an adopted segment has no stdin, so `Inject` is `ErrNotAccepting`, as for a process segment.
- **Signals.**
  `Interrupt` sends TERM.
  A segment's claude starts with INT ignored, so nothing relies on INT.

### The Docker provider

[`extensions/docker`](https://github.com/open-conduit/open-conduit/tree/main/extensions/docker) runs containers on Docker Engine 28 or later.
Its settings name the Docker CLI context every call uses, `"provider": {"context": "<name>"}`, so the daemon never changes with the CLI's current context.
A launch's container and its internal network are named `oc-<execution key>-<segment>`, its gateway adds `-gw` and its egress network `-egress`.
A container's ID is `<context>/<docker ID>`.

- **Hardening.**
  A container has no capabilities, no new privileges, a read-only root with a tmpfs `/tmp`, the operator's uid and gid, a process limit (4096 unless `limits.pids` says otherwise) and no `docker.sock`.
  It is created without starting, and is never restarted by Docker.
  One that Docker made before the create failed is removed.
  Its environment goes through a file readable only by the operator and removed once the container is created, and the plan records only its keys.
- **Mounts are at the same paths as on the host.**
  The write grant, the run directory and the Work's home are read-write.
  The read grant, what the host shares (the toolbelt token directory) and the records are read-only.
  - Every read-only need and every protected path inside a mount is covered: a read-only bind over it, or an empty file or directory bound over it to hide it.
    Each directory between the mount and what is covered is bound over itself, because a directory that holds a mount can be renamed and one that is a mount can't.
    So the clone's `.git/config`, `hooks` and `info` are read-only over the read-write workspace.
  - A path that can't be covered (one that doesn't exist, or a symlink, which the host refuses first) refuses the launch as `sandbox_unavailable` rather than leave it writable.
  - A write grant that doesn't exist is refused, and a read grant that doesn't exist is left out.
- **Networks.**
  Each launch has its own internal bridge network, with no IPv4 address on the bridge and without IPv6 on every platform: otherwise a Linux host's ports are reachable through the bridge's IP.
  A container on it has no route out and reaches no host port, and its only peer is its [gateway](#the-gateway).
  - Removing the container removes the network and the gateway's egress network.
    A run in progress holds two of the engine's networks, and a parked or finished one none.
  - Reconcile removes networks and toolbelt volumes left by an execution that is over, even when no container of it is left.
    It does so only once it has read the object's labels as this daemon's and an execution's, so nothing the daemon didn't make is touched.
    One still in use (an operator's attach running beside a finished execution) is left without an error, and a later pass removes it.
  - When Docker has no address space left for another network (`all predefined address pools have been fully subnetted`), the launch is `sandbox_unavailable` with Docker's own words.
    Its error and the preflight's say how many of the context's networks are Open Conduit's, that leftovers of ended or waiting runs are the likely cause, and the command that lists them.
- **The start helper** is what the executor's wrapper runs to start the container.
  It relays TERM, INT and HUP, retrying until the container runs, and exits with the container's code, or 125 if the container never ran.
  Every signal that reaches the container through the host is recorded, whichever path sent it.
  A TERM from a Docker restart never passes through the helper, so it counts as [unrequested](#a-stop-the-host-didnt-cause).
- **The entry stub** is the container's entry point and needs `/bin/sh`, so an image must have one.
  It passes TERM, INT and HUP on to the command and exits with its status.
  A launch's secrets are in a file in the run directory, readable only by the operator, which the stub reads and removes before anything else.
  The plan records only their names, and each name must be upper case, so none can stand for one of the stub's own variables.
- **Recovery.**
  A daemon that holds no such container says it is gone, and one that can't be reached is an error.
  Listing fails if any context the config uses fails.

**Doctor.**
The `docker` check runs, for each context and image the enabled bindings use:

- the daemon reachable on the named context, with its ID;
- a server version of 28 or later;
- a shared-path test, in which a container running as the operator writes a file into the provider's directory under the state directory the workspaces share, and the host checks its owner (a launch runs it on the run's records);
- the gateway image present by digest (`gateway_unset`, `gateway_unpinned` or `gateway_missing`).
  A missing one that the provider pulls itself, now or before the next run, is only a `warn`, and the preflight below doesn't run until it is there.
  It is a `fail` when the last pull failed, pulls are off or the image is a local ID, and the detail says what the operator does.
  The check itself only looks;
- the internal-network preflight, which makes a network as an execution's is made and probes from inside it.
  The probe must resolve `gateway`, must fail to resolve an outside name, and must not reach a port the host is listening on through `host.docker.internal`, the network's bridge address or the default bridge's.
  It fails (`ipv6_gateway`) if the daemon gives the network IPv6, which the gateway can't hold.
  It removes what it makes at the end.
  What a preflight cut short leaves isn't reconcile's to remove: the next preflight removes this host's that are over 30 minutes old.

The check also counts the containers (gateways among them, and how many have stopped) and execution networks this daemon has made on each reachable context, with the `docker ps` that lists them.
Reconcile removes those of ended and parked runs, so a count that grows run after run means that removal is failing, and the `containers` diagnostic says why.

Any failure blocks the provider, on Docker Desktop as on anything else: a launch runs the same checks (a pass stands for ten minutes, or until doctor finds a problem) and is refused as `sandbox_unavailable` when one fails.
A Docker that can't be reached, or gives no answer within 30 seconds, isn't a refusal: the Work is [held until it answers](../execution-scheduling/#outages).

When those pass, the check runs each binding's version probe in its image, when the executor gives one (`claude --version`, `codex --version`, `agy --version`), with no network, a read-only root, no capabilities, the operator's uid and gid and a scratch `/tmp` as its home.
It runs once for each context, image and probe, with the `PATH` the executor's launches get.
It reports the first line of the output with the image.
A probe that fails fails the check (`probe_failed`), naming the image and the bindings that run it.
The host needs no copy of the program the image runs.

### The gateway

Each launch's container gets a gateway container, created and started with it and removed with it.
The gateway is the container's only way out: to the hosts its grant allows, through the gateway's proxy, and to its own toolbelt, through the gateway's forward.
It runs hardened as the container does, with small process and memory limits.
It joins the launch's internal network and an egress network only it joins.
It is never counted as a second container, and reconcile removes the gateway of an execution that is over.
A launch removes the execution's gateways whose own container is gone, with their launches' networks, so an execution that a restart cut short doesn't keep one for each attempt.
A segment's launch removes every other segment's, and an attach's only those that have stopped.

**The allowlist.**
The proxy allows only the grant's `network.allow`: a host (any port), `host:port` (that port only) or `*.domain` (anything beneath it).

- **It resolves names itself, after checking the host and port against the list.**
  It refuses with `403` a name any of whose addresses is loopback, link-local (a cloud metadata service), private (RFC 1918 or ULA), shared (CGNAT), unspecified, multicast or in `0.0.0.0/8` (where OrbStack puts the host), or is `host.docker.internal`'s or the gateway's own default route's.
  It then dials the addresses it checked, never the name again.
  So neither a wildcard entry covering names someone else controls nor a rebinding DNS answer leads to the host, the LAN or a metadata service.
- **An IP address is allowed only if it is listed**, and a listed one is reached as it is, private or not.
- **Every refusal is logged** in the gateway's output (`docker logs`).
- **The container's proxy variables point at it** (`http://gateway:3128`, with `NO_PROXY` for loopback), replacing any proxy the launch had.
  A tool that ignores them has no route: the internal network has none, and no DNS for outside names.

**The toolbelt forward.**
A unix socket can't be bind-mounted across Docker's VM on macOS, but it works between containers.
So the gateway serves the toolbelt's socket in a volume the container mounts read-only, and copies each connection to the execution's toolbelt on the host:

- **Linux:** to the execution's `toolbelt.sock`, whose directory is mounted read-only into the gateway (a directory, so a restarted daemon's new socket is seen).
- **macOS:** to a loopback port the host serves for that execution only, over [the toolbelt forward's](#the-toolbelt-forward) mutual TLS.
  A local process or another container that can reach the port can't call it without the execution's client key, which is behind the same owner-only directories as the socket.

`OPEN_CONDUIT_CONTAINER_FORWARD=tcp` forces the macOS mode on Linux, where the port is on the default bridge's address.

**The `os` binary** comes from the gateway image.
Every container mounts it read-only, first on its `PATH`, so any image can use the toolbelt without bundling Open Conduit.

**The image** is `ghcr.io/open-conduit/open-conduit-gateway`, for `linux/amd64` and `linux/arm64`.
Each release pushes it at the release's version and pins its digest in the `open-conduit` binary.
A build without one, such as a source build, runs no container binding unless `OPEN_CONDUIT_GATEWAY_IMAGE` names a gateway image pinned by digest or an image ID.
`make gateway-image` builds one for the local Docker and prints its ID.

**Pulling it.**
The provider pulls a missing gateway image by digest itself, so a new host or an upgrade needs no manual step.

- Applying a config starts a pull, without waiting, on every context the config's docker bindings use and that lacks the image.
- A launch pulls it before it checks the context's health, so a failed pull is tried again by the next launch, which the runtime retries as it does any `sandbox_unavailable`.
- A pull already in flight on a context is joined rather than repeated, and runs to its own deadline (ten minutes) even if the launch that started it stops waiting.
- Each pull and its outcome go to the package's log.
- `OPEN_CONDUIT_GATEWAY_PULL=off` turns pulls off for a host with no registry access.
  A local image ID (`OPEN_CONDUIT_GATEWAY_IMAGE=sha256:…`) is never pulled, since it names no repository.

**What the gateway doesn't do.**
It doesn't inspect TLS, so an allowed host can receive anything the container can read, including its token and its binding's secrets.
Keep `network.allow` to the hosts the work needs.

**Platforms.**
Linux is checked in CI on Docker Engine.
macOS isolation is checked by a local `make container-test` run on OrbStack, posted on each PR that touches the provider or the gateway, not in CI.
Docker Desktop is unverified until someone runs `make container-test` on it, and doctor names it when it finds it.

### The gateway contract

The gateway isn't Docker's.
Any container provider can put it in front of a run, in either of two ways, without importing another extension:

- **As a Go library.**
  The public [`gateway`](https://github.com/open-conduit/open-conduit/tree/main/gateway) package: `gateway.Start` with `Options`, then `ProxyAddr` and `Close`.
- **As the released image**, `ghcr.io/open-conduit/open-conduit-gateway`, from any language.
  Pin it by digest.
  `serve` takes these flags, and no environment:

| Flag | Meaning | Default |
| --- | --- | --- |
| `--listen <addr>` | The proxy's address | `:3128` |
| `--allow <hosts>` | Hosts it reaches: `host`, `host:port` or `*.domain`, comma-separated, repeatable. With none, it refuses everything | none |
| `--socket <path>` | The unix socket the toolbelt forward serves | no forward |
| `--forward <target>` | Where each forwarded connection goes: `unix:<socket>`, or `tcp:<file>`, a file holding a port, read for each connection, reached over mutual TLS with `toolbelt-ca.pem` and `toolbelt-client.pem` beside it ([the toolbelt forward](#the-toolbelt-forward)), never in cleartext. Needed with `--socket` | none |
| `--forward-host <host>` | The host a `tcp:` forward dials, fixed for the gateway's life | `host.docker.internal` |
| `--forward-host-file <file>` | Instead of `--forward-host`, a file holding the host a `tcp:` forward dials, read for each connection: the `toolbelt.host` beside the port file, so the run follows the forward to a successor ([delivering the forward](#the-toolbelt-forward)) | none |

An unknown flag exits 2.
A host not on the list gets `403`, and so does a listed name that resolves to a [refused address](#the-gateway).
`CONNECT` and absolute-form `http://` requests are served, and anything else gets `400`.

**The gateway enforces an allowlist only for a run whose sole way out is the gateway.**
Providing that is the provider's job.
A provider says which it gives, in the same words in every plan summary and doctor line:

| Provider | Config | `network.allow` | Why |
| --- | --- | --- | --- |
| `docker` | always | **enforced** | The container is on an internal network whose only other member is its gateway |
| `ssh` | `"network": "gateway"` | **enforced** | The run's proxy is a gateway over its SSH connection, and the remote is firewalled; the provider refuses a remote it finds can connect out |
| `ssh` | `"network": "host"` | **advisory** | Checked against what the executor declares; the run reaches whatever the remote's network allows |
| `srt` | process sandbox | **enforced** | srt's own proxy, with `strictAllowlist` ([the srt provider](#the-srt-provider)) |

### The SSH provider

[`extensions/ssh`](https://github.com/open-conduit/open-conduit/tree/main/extensions/ssh) runs a launch on another machine over SSH.
It is a container provider, so core, the executors and the host's lifecycle are unchanged.
Nothing of Open Conduit is installed on the remote but the toolbelt's `os`.
The remote needs `sh`, `setsid`, `ps`, `tar`, `find`, `env`, `tail`, `head` and `wc` (a Linux machine has them).

```json
"container": {
  "provider": "ssh",
  "config": {
    "image": "runner.example.com@sha256:<hex SHA-256 of the host key>",
    "write": ["{workspace}"],
    "network": {"allow": ["api.anthropic.com", "github.com"]},
    "provider": {"host": "runner.example.com", "user": "agent", "port": 22,
                 "host_key": "ssh-ed25519 AAAA…", "identity": "~/.ssh/open-conduit", "network": "host"}
  }
}
```

**The image pins the machine.**
`image` is `<host>@sha256:<hex>`, the SHA-256 of `host_key`'s key blob, and the provider refuses a config where they don't agree, giving the value to set.

- Every connection checks that one key, never prompts, and forwards no agent, X11 or anything else but what a run needs.
  The operator's own `~/.ssh/config` still applies (a `ProxyJump`, say), but can't change the key checked.
- A remote presenting another key refuses every call, so its runs are never adopted or confirmed stopped.
- The provider's `known_hosts` is in `<state>/containers/ssh/`.
  The older `<state>/remote/` is left as a link to it, so a run created before the upgrade still verifies.
- The pin is also what recovery proves, so the proof of the pinned container covers the machine.

**What it can't hold, the config says.**
The provider can't limit the remote's resources, so it refuses a config with `limits`.
It can't firewall the remote either, so `provider.network` must say how the run gets out:

- `"gateway"`: `network.allow` is enforced.
  - [The gateway](#the-gateway-contract) runs on the host for each run, on a loopback port, carried to the remote's loopback over the run's SSH connection.
    It replaces any proxy in the launch's environment, and the run won't start without one.
  - The operator firewalls the remote's outbound traffic so this is its only way out.
  - Before a run, and in doctor, the provider tries to connect directly from the remote to well-known public addresses with `nc`, over IPv4 and IPv6 on ports 443 and 80, and refuses the launch if one answers (`remote_egress_open`).
  - It first proves its `nc` can answer: `nc` must reach the remote's own sshd, and on a remote with a global IPv6 address it must support `-6`.
    Otherwise, or with no `nc`, the launch is refused too (`remote_egress_unchecked`), because a refused connection would prove nothing.
  - The probe catches an open remote, not a firewall that blocks those addresses and ports and leaves others open, so the firewall remains the operator's to get right.
  - Traffic leaves from the host, and a name resolving to one of the host's own addresses is refused too.
- `"host"`: `network.allow` is advisory.
  It is still the grant the executor's declared hosts are checked against (`sandbox_denied`), but the run reaches whatever the remote's own network allows.

**Paths are mirrored, not mounted.**
A run sees the host's paths at the same paths on the remote, so nothing in its command line, environment or files is rewritten, and the remote's account must be able to write the host's state directory's path (doctor checks it).

- A launch copies to the remote the write grant, the run directory, the Work's home, the read grant, the executor's read needs and what the host shares, each replacing the remote's earlier copy.
- It never copies a path the host denies within them, the execution's container records (where the plan's environment and secrets files are) or the toolbelt socket, and follows no symbolic link.
- It refuses to replace `/` or a path holding the remote's home.
- The run's records are in `~/.open-conduit/runs/<id>/` on the remote, owner-only.
  The launch's secrets are in a file there that is read and removed before anything runs.
  The environment's and secrets' values never enter the plan or ssh's command line.

**Changes come back from the write grants only**, when the run ends.

- **What comes back.**
  Every path the host didn't copy, and every path changed since the upload.
  That includes one renamed or copied with its old time (`cp -p`), and one changed straight after the upload.
  A macOS remote adds no AppleDouble `._` files.
  A file whose size, time and mode match is compared by its SHA-256, since the time is only to the second, and one the remote holds unchanged is left alone.
  A path the host copied and the remote no longer has is removed, unless it changed on the host since.
- **What never does.**
  It writes only beneath a write grant, never a read-only need (`.git/config`, `.git/hooks`, `.git/info`) or a denied path.
  A name the host's disk takes for a protected path (another case or Unicode form of it), or that folds to one that isn't there yet, isn't brought back either.
- **Protected parents are pinned.**
  A directory holding one of those may only stay a directory, so a run that replaces `.git` with a link or a file can't get round them.
- **Links.**
  It never writes through a symbolic link (a link where a directory now is gets replaced by the directory), and writes only directories, regular files and links, and no set-ID bit.
- **Hard links.**
  A file the run gave a second name (`ln`, `cp -l`, pnpm, cargo) comes back under both: linked within one write grant, and copied across two or from a protected path, so no run gets a second name for a file outside its workspace.
  A second name for a symbolic link is another symbolic link.
  A link whose content can't be had fails the copy back by name, once the rest is back.
- A clone workspace's `.git` comes back with the run's commits, so the git provider saves them to the checkout as it does a container's.

**A run whose helper died is collected.**
When the helper died before copying back, or failed to, the host's collect runs the same copy back from the host's record of the run, so the same grants and exclusions hold.
The remote's record is never trusted for what comes back.
A collected run is left alone, so a second collect never undoes what the host did since.
A run never started, gone, or made before the provider kept these notes has nothing to collect, and one still running is an error.

**A run carries on under another helper.**
The run on the remote doesn't depend on its helper, so the provider can [reattach](#reattach) from the record the host pinned, and never from the remote's.

- It refuses a remote now pinned to another key, and a write grant this host has no path for (one the old host made outside the paths it names, unless this is the launching host).
- It refuses a run behind an egress gateway.
  That run's proxy is on the remote port its first helper forwarded, which the old helper's sshd session holds until the remote notices the connection is gone (hours, with TCP's defaults), so it is retried.
- From then on the new helper is the only one that acts for the run.
  An earlier helper that finds another attached neither signals, stops nor collects the run, and exits 125.
- The run gets this host's token, and its toolbelt path reaches this host's socket.
- A segment's output is kept on the remote, so the new helper relays all of it from the run's start.
  An operator's terminal attach is the connection itself.
- When the run ends, what it changed under the write grants comes back to this host's paths, with every path this host lacks.
  A path this host has that the run didn't change stays as this host has it.

**The toolbelt is reached back over SSH.**
The execution's toolbelt socket is forwarded to the same path on the remote, or the connection fails, and every call is still authorised by the execution's token at the host.
The remote holds that token, but not the scoped git token a GitHub App connection mints for the Work's repository: the host signs git's requests in itself.
The host's own credentials (its SSH key, its operator token, its secrets but those the launch selects) never leave it.

**Process identity.**
The run leads a session and process group of its own, with an empty environment but the launch's, and an unguessable ID in its arguments.
A run is alive only while its recorded PID leads its own group and its arguments carry that ID, so a reused PID is never taken for it.
A run that died without recording a status (`SIGKILL`, a reboot) reports 137.
The provider checks the run is alive before it reads its status, so one that ends while it is asked shows the status it recorded.

**The helper** relays TERM, INT and HUP to the run, each recorded first as one the host sent, retrying until the run has started.
A run a lost connection left running is stopped (TERM, then KILL to its group after ten seconds), its changes are copied back and the helper exits 125.
It exits 125 too when the run never started or its status or changes can't be read, so a segment never reports success with its work left on the remote.

**Host-side lifecycle.**
A stop sends the run TERM, then kills its group after the grace.
An unreachable remote, or one whose key isn't the pinned one, is an error, so replacement stays blocked as for an unreachable Docker daemon.
A run whose records are gone is gone.
Listing asks every remote the config's bindings use and fails if any can't be asked.
Removing kills a live run's group and removes its copies and records.
A live run's copied roots on the host count as mounts, so the spare sweep keeps its workspace.

**Doctor.**
The `ssh` check, for each remote: reachable with the pinned key, the tools above present, the run records and a path under the host's state directory writable, and the remote's system.
A remote without `os` on its `PATH` is reported: a binding with a toolbelt can't reach it there.
A launch runs the same check (a pass stands for ten minutes) and is refused as `sandbox_unavailable` when it fails.

**Placement.**
A binding's remote is its one placement, whatever was preferred, once the remote answers with its pinned key, and a plan refuses another.

- Commands at the site run over the same pinned connection as a run, with an environment empty but for `HOME`, a `PATH` and their own, and at most 16 MiB of each output.
  ssh's own failure (exit 255) is `ErrSiteUnavailable`.
- Bindings that pin one remote to different host keys leave it without one pin, so placing on it is refused and a command there is `ErrSiteUnavailable`, as a run reference to it is refused.
- That `PATH` is the system one the doctor check looks for `os` on (`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`), so a clone through the toolbelt's git transport there needs `os` in one of those directories, and the check reports a remote where it isn't.
- With the workspace at the remote, the launch neither copies it there nor back, nor checks it as a mirrored path, and removing the run leaves it, since it is the resource provider's.
  The run directory, the Work's home and the rest of the grant are copied as before.

**What it doesn't do.**
A launch copies its whole grant every time, apart from a workspace already at the remote, which suits a clone workspace, not a large `read` grant.
A cloud VM provider (making and destroying the machine) is not built; it would make the remote and then be this provider.
