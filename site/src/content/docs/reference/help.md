---
title: Getting help
description: Diagnose a setup, find out why something happened, and report bugs.
---

- `open-conduit --help` lists every command, and `open-conduit COMMAND --help` explains one. For a setup's flags, run `open-conduit init TYPE --help`, such as `open-conduit init github --help`.
- `open-conduit doctor --check-secrets` checks connections, credentials, webhooks, bindings and the executors' CLIs, and says what to fix.
- `open-conduit route KEY` explains how an issue's or thread's Events were routed.
- `open-conduit route --trace SAMPLE --scope S` shows how an Event would be routed now, before it happens ([below](#see-what-a-route-would-do)).
- `open-conduit runs log ID` shows a run's output (`--follow` follows a running turn).

## See what a route would do

A **route** is the rule that sends a kind of event to an agent, and a **binding** says which agent that is and what it may do. When an issue or message starts nothing, or starts the wrong thing, ask the daemon what it would do with a sample of it. Nothing is recorded and no agent starts:

```sh
open-conduit route --samples --scope web             # the sample events this scope's routes offer
open-conduit route --trace issue-opened --scope web  # what a newly opened issue would do
```

The trace shows each route's verdict with its reason, and the effect:

```json
{
  "scope_id": "web",
  "generation": "1",
  "routes": [
    { "route": "issues", "handler": "github", "binding": "agent", "verdict": "match", "reason": "an open issue the labels and its author admit" }
  ],
  "effect": { "kind": "start", "binding": "agent", "detail": "starts new github.issue Work owning issue/1 on agent" }
}
```

Try `--trace comment` too: a comment on an issue that nobody is working on starts nothing, because only an opened issue starts Work.

To try routes that aren't live yet, trace them on a second daemon with a config and state of its own. This one is for a repository that doesn't need to exist, and `--dry-run` makes no external writes, so nothing reaches GitHub:

```sh
mkdir -p /tmp/oc-demo/repo && git -C /tmp/oc-demo/repo init -q
open-conduit init github --repo acme/web --checkout /tmp/oc-demo/repo --config /tmp/oc-demo/config.json
open-conduit --data-dir /tmp/oc-demo/state serve --config /tmp/oc-demo/config.json --dry-run
```

Leave that running, and in a second terminal add its `--data-dir` to the commands above:

```sh
open-conduit --data-dir /tmp/oc-demo/state route --trace issue-opened --scope web
```

When you're done, stop the daemon and delete `/tmp/oc-demo`.

## Report a bug

Report bugs and ask questions in [GitHub issues](https://github.com/open-conduit/open-conduit/issues). Report vulnerabilities privately, as [SECURITY.md](https://github.com/open-conduit/open-conduit/blob/main/SECURITY.md) describes.

To work on Open Conduit itself, read [CONTRIBUTING.md](https://github.com/open-conduit/open-conduit/blob/main/CONTRIBUTING.md) and the [Architecture](../../architecture/) pages.
