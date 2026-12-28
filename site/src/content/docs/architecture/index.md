---
title: "Architecture"
description: "How Open Conduit is built: its guarantees, its limits and the decisions behind them."
---

These pages are for people working on Open Conduit itself, or anyone who wants to know exactly what it guarantees. To install and run it, start at [What Open Conduit does](../start/overview/).

## How to read these pages

- **Guarantees.** Every page describes the code as it is now: what you can rely on, how to operate it and its current limits. How the code does it is in the code and its comments, and how it came to be is in Git.
- **Design decisions.** Fifteen pages record a decision, numbered B01 to B15, with its rules and the reasons for them. Code and other pages cite these numbers. The decisions still hold unless the page says otherwise. A decision can be recorded before it is built, and its page then says so.

[Performance](performance/) gathers the evidence on throughput, latency, contention and resource use, and names what has not been measured yet.

## Core

- [Core principles](principles/): what belongs in the core and what belongs in an extension
- [The core in one page](core/)
- [Package boundaries and dependency rules](packages/) (decision B01)
- [Package ownership lives in the boundary checker](package-ownership/) (decision B10)
- [Primitive and transactional storage contracts](domain-storage/) (decision B02)
- [Ingress, executor, toolbelt and observability contracts](extensions/) (decision B03)
- [Routing, waits and recovery semantics](runtime-semantics/) (decision B04)
- [The core counts active time](active-time-budget/) (decision B11)
- [Configuration, secrets and local management](config-management/) (decision B05), with [the configuration schema](https://github.com/open-conduit/open-conduit/blob/main/docs/architecture/config.schema.json) and [its fixtures](https://github.com/open-conduit/open-conduit/tree/main/docs/architecture/examples/config)
- [Contracts, supported build targets and development checks](contracts-gate/) (decision B06)

## Runtime

- [SQLite and local artifact guarantees](sqlite-artifacts/)
- [Artifact provider protocol](artifact-providers/)
- [Verified backup bundles](backup-bundles/)
- [Durable event acceptance and reconciliation](event-ingress/)
- [Durable routing, Work lifecycle and causal limits](routing-lifecycle/)
- [Execution scheduling, recovery and control](execution-scheduling/)
- [Durable timers, waits and dependency aliases](timers-waits/)
- [Toolbelt authority, configuration and local management](toolbelt-management/)
- [Shell executor and CLI toolbelt](shell-executor/)
- [Lifecycle telemetry, unified run history and doctor](observability-history/)
- [Daemon composition and the kill and restart drills](daemon-core-gate/)
- [Performance](performance/)

## Workloads and integrations

- [GitHub ingress, routing policy and projections](github-extension/)
- [Optional workspaces and the Git provider](workspaces/) (decision B07)
- [Resource grants, snapshots and access](resource-access/) (decision B12)
- [What a site keeps between runs](site-stores/) (decision B13)
- [Process sandboxes and the srt provider](sandboxes/) (decision B09)
- [Claude Code executor and private continuity](claude-code-executor/)
- [Codex executor](codex-executor/)
- [Antigravity executor](antigravity-executor/)
- [Chat Completions executor: toolbelt-only turns on any OpenAI-compatible endpoint](chat-completions-executor/)
- [MCP bridge: operator-named MCP servers as toolbelt operations](mcp-bridge/)
- [Engineering tools, waits and playbooks](engineering-tools/)
- [Slack ingress, conversations and marked replies](slack-extension/)
- [Scheduled jobs](schedule-extension/)
- [Observed sources](observe-extension/)
- [Webhooks: one Work for each delivery](webhook-extension/)
- [Introspection: reporting, sweep, triage and fixes](issue-reporting/)
- [Operator setup, doctor and engineering controls](operator-setup/)
- [Setup sessions and config change sets](setup-sessions/)
- [Installed integrations: Linear, Jira, Bitbucket, PostHog and operator tools](installed-integrations/)
- [Backup, restore and state recovery](recovery/)

## Extensions (provisional)

- [Extension subprocess protocol](extension-protocol/) (decision B08)
- [Extension packaging, SDK and certification](extension-packaging/)
- [Services between packages](package-services/) (decision B14)
- [Who an answer is for, and what they may see](requester-access/) (decision B15)

## Keeping these pages current

Most changes need no docs edit. Edit a doc only when a user or operator must do something differently, or your change makes a sentence false. Put reasons in a comment beside the code, and what changed in the PR. Don't document routes, config, pages or tests that the code already shows.

An accepted decision record is history. Don't edit it for a later change. Write a new one, and link to it from the old.

The pages live in `site/src/content/docs/architecture/`, and `make docs-check` checks their example configs and commands like the rest of the site.
