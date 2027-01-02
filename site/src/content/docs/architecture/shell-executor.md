---
title: "Shell executor and CLI toolbelt"
description: "What Open Conduit guarantees about shell commands it runs, and how a command reaches the toolbelt."
---

The shell executor runs a binding's command as a detached process, and the `os` command gives that process the toolbelt.
Scheduled jobs and any other shell binding use it.
It runs as a package bundled with the release, on the public contracts alone.

It can be interrupted, take injected input and use a workspace.
It doesn't resume an attempt: Work that waits carries on in a new attempt, with the Event that woke it.

## Binding config

The command is `command`, run by `/bin/sh -c`, or `argv`, run directly.
The [configuration reference](../../reference/config/) lists the other fields.

- **A bad config is refused when it is applied.**
  Unknown fields, invalid names and any attempt to set an `OS_*` variable are refused, without quoting a value.
- **A command needs no workspace.**
  Without `dir` or a workspace it runs in a private directory of its own, and giving both is refused.
- **What never started leaves nothing behind.**
  A command that can't start, or a workspace or sandbox that refuses it, ends the attempt as failed with a reason and no process.
  A misconfigured binding isn't retried.

A binding with a [sandbox or container](../sandboxes/) runs the same command inside it.

## Environment and toolbelt protocol

The environment is built in this order, each layer over the last:

1. A clean baseline of `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`, `LC_*`, `TZ`, `TMPDIR` and `TERM`, with the daemon's variables that the binding's `pass_env` names.
   The daemon's other variables, such as its credentials, never reach the command.
2. The workspace's variables.
3. What extensions add to the run.
4. The binding's `env`.
5. The secrets the binding selects, resolved just before launch.
   `secret_env` names each one's variable; otherwise it is the secret's name in upper case.
6. The variables below, which no earlier layer can set.

| Variable | Holds |
| --- | --- |
| `OS_ENDPOINT` | The execution's own toolbelt endpoint. |
| `OS_TOKEN_FILE`, `OS_TOKEN` | The toolbelt token. The file is replaced when a restarted daemon adopts the process, so read it first. |
| `OS_SCOPE_ID`, `OS_WORK_ID`, `OS_EXECUTION_ID`, `OS_ATTEMPT` | What is running. |
| `OS_TRIGGER_ID`, `OS_TRIGGER_TYPE` | The Event the turn is for. On a retry, the failed attempt's. |
| `OS_INPUT_FILE` | JSON: the trigger, and the turn's input in the order it was accepted. |
| `OS_OUTPUT_DIR` | Where to leave files to keep with the run. |
| `OS_INBOX` | Where [injected input](#inject-inbox) arrives. |

The first two rows are absent when the binding has no toolbelt.
The directory that holds `os` comes first on `PATH`.

`os` speaks for the running execution:

| Command | Does |
| --- | --- |
| `os context` | Reads the Work's context. |
| `os emit` | Publishes an Event. |
| `os work create`, `os work cancel` | Asks for child Work, or cancels it. |
| `os wait` | Waits for an Event or a time. |
| `os outcome completed\|failed\|handoff` | Declares how the turn ended. |
| `os call OPERATION` | Calls an extension's operation. |
| `os inbox` | Reads injected input. |

- **Results are JSON, and errors carry a safe code.**
  It exits 0 on success, 1 for a refused or failed call, and 2 for wrong usage or a missing environment.
- **`--request-id` makes a call safe to repeat.**
- **`os call OPERATION --output data` prints only the answer's data**, for a program that reads it, such as an AWS `credential_process`.
  If a gate holds the call, the gate's answer goes to stderr and the exit status is 3.
- **A wait or an outcome takes effect when the command ends.**
  It is the last toolbelt call a run can make ([toolbelt authority](../toolbelt-management/#toolbelt-authority)).

## Process model, identity and adoption

**A command outlives the daemon.**
It runs in a session of its own and writes its output to a file, so a daemon that restarts adopts it and carries on.

- **A launch is never lost.**
  What recovery needs is stored before the process starts.
- **Recovery never starts the command again.**
  It adopts the process that is still running, or returns the result of one that finished.
  If the process died without recording how it ended, the attempt isn't adopted, and its retry policy decides what happens next.
- **A container can outlive its host.**
  When its provider can [reattach](../sandboxes/#reattach), another host carries the run on.
  The command's own timeout then starts again if the first host's files are gone, though the attempt's deadline still holds.
  Input injected after that can't reach the command.
- **Only the right process is signalled.**
  A process ID can be reused, so a process is recognised by an unguessable value in its arguments, checked again just before each signal.
- **Only the current owner controls it.**
  A daemon whose lease has passed to another can't interrupt or stop the process.

**A process that calls `setsid` escapes.**
It leaves the command's process group, so Open Conduit neither tracks nor stops it.
Use a container for commands that may do this.

## Results, interruption and stop evidence

The exit status decides the outcome: 0 completes the turn, and any other fails it.
An outcome or wait the command declared through `os` takes its place.
Anything else that ends the command fails the turn, and the result's `reason` says which:

| Reason | What happened |
| --- | --- |
| `exit` | The command exited; `exit_code` has the status. |
| `timeout` | It passed `timeout_seconds`. |
| `interrupted` | An operator or a route interrupted it, or the host stopped it. |
| `signal` | A signal killed it. |
| `invalid_config`, `start_failed` | No process ran. |
| `workspace_setup_failed`, `workspace_unavailable`, `workspace_no_space` | The [workspace](../workspaces/) couldn't be used, and no process ran. |
| `provider_unavailable` | The workspace's Git host or the container's engine didn't answer, and no process ran. The Work is [held until it does](../execution-scheduling/#outages). |
| `sandbox_denied`, `sandbox_unavailable`, `container_running` | The [sandbox or container](../sandboxes/) refused the launch, and no process ran. |

- **Stopping covers the whole process group.**
  It gets SIGTERM, then SIGKILL after 10 seconds.
  Processes the command leaves in its group when it exits are stopped too.
- **A timeout survives a restart.**
- **Asking isn't stopping.**
  An interrupt only delivers the request.
  The host counts a command as stopped once its process group is seen to be gone, never because the command declared an outcome.
- **The log and output files are kept with the run.**
  Standard output and error form one log, and up to 64 ordinary files of at most 1 GiB each from the top of `OS_OUTPUT_DIR` become artifacts.
  The log can be read once the run ends, but not while it runs.

### Retries

A command that fails is run again as a new process, which remembers nothing.
So its retry is given everything the failed attempt was, whether or not the command read it.
The same goes for a command an operator cancels and then retries.

- **`OS_INPUT_FILE` has the same trigger and input**, then anything that arrived since, then a `core.retry.due` Event.
  `OS_TRIGGER_ID` and `OS_TRIGGER_TYPE` are the failed attempt's too.
- **To tell a retry, look in the file's `inputs`** for a `core.retry.due` Event, or `core.manual.retry` when an operator asked for it.
  `OS_ATTEMPT` counts all the Work's attempts, so it is above 1 on the first try of a later Event too.
- **What a failed command read from its inbox** is in its retry's `OS_INPUT_FILE`.

A command that isn't safe to repeat should check what it has already done.

### Output the store won't take

The Claude Code, Codex and Antigravity executors publish their output in the same way.

- **A failing store is tried again**, up to seven times over about sixteen seconds for the whole run.
  A refusal, such as a host with no artifact store, isn't.
- **A store that stays down doesn't cost the run its outcome.**
  The result is recorded, and `artifact_error` names what is missing.
  The files stay on the host until [retention](../observability-history/#retention) releases it, and a later recovery of the run tries them again.
- **A daemon that stops first records nothing.**
  The next one publishes the output and records the result.

Retention never releases the files of a command that is still running.

## Inject inbox

An Event a route [injects](../runtime-semantics/#generic-inject-acknowledgement) into a running command arrives as a file in `OS_INBOX`.

- **`os inbox` reads it.**
  It prints each new Event as a line of JSON, in order, and acknowledges it, without calling the daemon.
  A script can do the same itself: read the `<order>-<digest>.json` files and create `consumed/<digest>` for each one it has taken in.
- **Only acknowledged input counts as read**, and only by a command that succeeds.
  Anything else stays pending and reaches the next attempt, so a script can ignore the inbox.
- **It survives a restart**, because the inbox is on disk.
