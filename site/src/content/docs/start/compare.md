---
title: How it compares
description: Where Open Conduit sits next to Symphony, Paperclip, Multica, Orchestrator.inc and Vibe Kanban, hosted agents such as Copilot, Codex Cloud, Claude Ship and Devin, and Temporal and n8n, and when you'd pick each.
---

Open Conduit orchestrates work for agents, scripts and people. It isn't an agent itself. It decides which executor handles a piece of work, gives that run only the operations it's allowed, and keeps the work alive between runs. The tools below overlap with parts of that. Several are good choices for what they do, and some can sit underneath or beside Open Conduit rather than instead of it.

This page reflects each product's own documentation, linked from its name, as of 25 December 2026. Products move quickly: if something here is out of date, [open an issue](https://github.com/open-conduit/open-conduit/issues).

| | Where it runs | What starts work | Who does the work | Between runs |
| --- | --- | --- | --- | --- |
| **Open Conduit** | your laptop, a team's server or a cluster, with standbys on PostgreSQL, or [Open Conduit Cloud](https://openconduit.net/deployment/cloud/) | GitHub, Linear, Jira, Slack, schedules, webhooks | Claude Code, Codex, Antigravity, any OpenAI-compatible model, a shell command or an extension's executor; a person can step in | Work parks and wakes on the event it waits for |
| **[Copilot in the cloud](https://docs.github.com/en/copilot/concepts/copilot-surfaces/copilot-on-github)** | GitHub's cloud sandboxes, or GitHub Actions runners | an issue, prompt or comment on GitHub, an editor, an API, Slack, Teams, Linear, Jira, or automations on a schedule or event | Copilot, or Claude or Codex in public preview | a comment starts a session that remembers the earlier ones; Agent Merge watches the pull requests it's turned on for |
| **[Grok Build Cloud Agents](https://docs.grok.com/build/agents-window/cloud-agent)** (Cursor until November 2026) | its cloud, or its cloud with commands run on your machines | its apps, an API, Slack, Teams, Linear, Jira, GitHub, Bitbucket, or automations on a schedule or event | Grok Build's agent, on a choice of models | an agent that a person owns can subscribe to a pull request, Slack, Linear or a timer, and wakes on the next event |
| **[Codex Cloud](https://learn.chatgpt.com/docs/cloud)** | OpenAI's cloud | ChatGPT on the web, desktop or mobile, Linear, or Slack and Teams in Enterprise workspaces | Codex | you ask for the next change in the same task |
| **[Claude Code in the cloud](https://code.claude.com/docs/en/claude-code-on-the-web)** | Anthropic's cloud, or your own infrastructure in public beta | its web, mobile and desktop apps, the terminal, or scheduled tasks on a schedule, a GitHub event or an API call | Claude Code | with auto-fix on, the session receives the pull request's failed checks and review comments |
| **[Claude Code GitHub Actions](https://code.claude.com/docs/en/github-actions)** | GitHub Actions runners | a GitHub event, a schedule or an `@claude` mention | Claude Code | nothing runs; the next event starts a new job |
| **[Claude Ship](https://code.claude.com/docs/en/claude-ship)** | Anthropic's cloud | a pull request on GitHub | Claude | [PR Steward](https://code.claude.com/docs/en/pr-steward) watches the pull request for failing checks, conflicts and review comments |
| **[Devin](https://docs.devin.ai/)** | Cognition's cloud, or its cloud with commands run on your machines | its web app, CLI and API, Slack, Teams, Linear, Jira, GitHub, GitLab, or automations on a schedule or event | Devin, which can hand parts to other Devin sessions | comments on its pull requests reach the session working on them |
| **[OpenHands](https://docs.openhands.dev/)** | its cloud, or self-hosted | its UI, a GitHub label or mention, Slack, or automations on a schedule or event | the OpenHands agent, or Claude Code, Codex and others | an automation's runs start conversations, which you can open and continue |
| **[Symphony](https://github.com/openai/symphony)** | your machine or server; you build it from the [spec](https://github.com/openai/symphony/blob/main/SPEC.md) or run the [Elixir reference implementation](https://github.com/openai/symphony/blob/main/elixir/README.md) | a ticket in Linear, GitHub Issues, Jira Cloud, Asana or GitLab, found by polling | Codex, through its app-server | the ticket's status decides whether the agent runs |
| **[Paperclip](https://github.com/paperclipai/paperclip)** | your machine or server | tasks in its own task manager, follow-up messages, [routines](https://docs.paperclip.ing/guides/projects-workflow/routines/) on a schedule or webhook, or [mentions on GitHub](https://docs.paperclip.ing/connectors/github/) | agents you hire into an org chart, through adapters for Claude Code, Codex, Cursor and others | agents wake for assigned work, messages or a schedule |
| **[Multica](https://github.com/multica-ai/multica)** | its cloud or your server, with agents on computers you connect | an issue on its board, a mention, a chat, or an [autopilot](https://multica.ai/docs/autopilots) on a schedule or webhook | any of more than 30 agent CLIs, including Claude Code and Codex | a comment or a [wakeup rule](https://multica.ai/docs/issue-wakeups) on the issue brings an agent back |
| **[Orchestrator.inc](https://github.com/OrchestratorInc/agent-orchestrator)** | a desktop app, its cloud, or (experimental) your own Linux VM | you, [a schedule or a call to its webhook](https://docs.orchestrator.inc/configuration/lifecycle-automation/), or GitHub and GitLab issues when you [turn intake on](https://docs.orchestrator.inc/plugins/trackers/github/) | any of more than 40 agents, including Claude Code and Codex | failed checks, reviews and conflicts go back to the session that owns the branch |
| **[Vibe Kanban](https://github.com/BloopAI/vibe-kanban)** ([sunsetting](https://www.vibekanban.com/blog/shutdown)) | your machine | you, by creating a workspace; its board needs [a server you host](https://vibekanban.com/docs/self-hosting/overview) | 10+ coding agents, including Claude Code and Codex | you review the agent's changes and send it your comments |
| **[Temporal](https://docs.temporal.io/)** | your workers, against Temporal Cloud or a Temporal Service you host | your code, or a schedule | your code | workflows are durable by design |
| **[n8n](https://docs.n8n.io/)** | n8n Cloud or self-hosted | a trigger in a workflow; for an agent, a chat, a channel such as Slack, or a schedule | the nodes in the workflow, including AI agent nodes, or a standalone agent in preview | Wait nodes resume an execution later |

## Hosted coding agents

Copilot, Grok Build, Codex Cloud and Claude Code in the cloud each run an agent on their vendor's machines and can turn a task into a pull request, with very little setup. Claude Code GitHub Actions does it from a workflow in your repository.

- **Coming back to a pull request.** Most of them can now do this, each in its own way.
  - Copilot's [Agent Merge](https://docs.github.com/en/copilot/how-tos/copilot-on-github/use-copilot-agents/watch-and-fix-pull-requests) starts work on failed workflows, merge conflicts and review feedback, on the pull requests it's turned on for.
  - Grok Build's cloud agents try to fix failed GitHub Actions checks on the pull requests they create. An agent that a person owns, rather than a service account, can also [subscribe](https://docs.grok.com/build/agents-window/cloud-agent/capabilities#subscriptions) to reviews and comments.
  - Claude Code's [auto-fix](https://code.claude.com/docs/en/claude-code-on-the-web#auto-fix-pull-requests) responds to failed checks and review comments, but not to merge conflicts.
  - In Codex Cloud you ask for the next change yourself, or have a ChatGPT [scheduled task](https://learn.chatgpt.com/docs/automations) return to a chat to check.
  - With Claude Code GitHub Actions, each event your workflow names starts a new job.
  - In Open Conduit all Work runs like this, with or without a pull request. The check result, the review or the merge resumes the same agent session, and an agent can also park its Work on another pull request, another issue, a date or a person's answer.
- **One vendor's agent, or several.** Copilot offers [Claude and Codex](https://docs.github.com/en/copilot/concepts/agent-capabilities/about-agents/about-third-party-coding-agents) beside its own agent, and Grok Build a choice of models. Codex Cloud runs Codex, and Claude Code runs Claude Code. Open Conduit's bindings choose the executor per route, so a formatting fix can be a shell command while one repository's issues go to Claude Code and another's to Codex.
- **Where it runs.** By default these agents work in the vendor's cloud. Some can use your machines: Copilot through self-hosted Actions runners, Claude Code through [self-hosted environments](https://code.claude.com/docs/en/self-hosted-environments), and Grok Build through [self-hosted machines](https://docs.grok.com/build/agents-window/cloud-agent/self-hosted), where the agent itself still runs in its cloud. Open Conduit is a daemon you run where your checkouts and tools already are, unless you choose Open Conduit Cloud.
- **One history.** Several of these also start from Slack, Linear, Jira, schedules and events. Open Conduit puts all of those under one history, whichever agent, script or person did the work.
- **Claude Ship starts from a pull request.** [Claude Ship](https://code.claude.com/docs/en/claude-ship) is a set of Anthropic's agents that review pull requests, push fixes to them and check them against an approval policy you write. They work on pull requests that already exist, people's included, and need a Claude Team or Enterprise plan. Open Conduit can start earlier, from the issue, and can [review pull requests](/open-conduit/workflows/review-bot/) as well. Pick Claude Ship when you have that plan and want Anthropic to run review and fixes on every pull request your team opens.
- **Where to pick them instead.** You want an agent on your repositories today with very little setup, you're happy for it to run in its vendor's cloud, and that vendor's agents are all you need.

## Devin and OpenHands

Devin is a hosted agent from Cognition. OpenHands is a platform for running coding agents: an open-source workspace, a hosted version, and an Enterprise version you host yourself. Both now coordinate agents as well as run them.

- **What they coordinate.** A Devin session can start and follow [other Devin sessions](https://docs.devin.ai/work-with-devin/advanced-capabilities#managed-devins), and a [Devin Bot](https://docs.devin.ai/work-with-devin/bots) keeps starting them towards an outcome you give it. Devin's desktop app can also [run other agents](https://docs.devin.ai/desktop/acp). OpenHands runs its own agent or [Claude Code, Codex and others](https://docs.openhands.dev/openhands/usage/agent-canvas/acp-agents), and its [automations](https://docs.openhands.dev/openhands/usage/automations/overview) run an agent or a script on a schedule or an event. In Open Conduit the unit is the Work, not the session or the run: one issue stays one piece of Work through every run, wait and retry. Open Conduit could run either as an executor through an extension; it ships with Claude Code, Codex and a Chat Completions executor for any OpenAI-compatible model.
- **Authority.** Devin's [security profiles](https://docs.devin.ai/product-guides/security-profiles) limit a session's network, MCP and Git access, and OpenHands' [agent profiles](https://docs.openhands.dev/openhands/usage/agent-canvas/agent-profiles) limit its secrets and MCP servers. Open Conduit checks every operation a run asks for against what its binding grants, at the daemon, and can put the run in a sandbox or a container without your credentials.
- **Where to pick them instead.** Devin: you want one capable hosted agent with its own workspace and UI. OpenHands: you want an open-source workspace where you talk to several agents side by side.

## Symphony, Paperclip, Multica, Orchestrator.inc and Vibe Kanban

These run coding agents for you, as Open Conduit does, and mostly the same ones: Symphony runs Codex, and the others run Claude Code, Codex and more. What differs is where the work lives and what brings an agent back to it.

- **Where the work lives.** Paperclip and Multica have a task manager or board of their own. Orchestrator.inc can start from GitHub and GitLab issues, but it ["does not change them"](https://docs.orchestrator.inc/architecture/). Symphony's agent works the ticket in your tracker. So does Open Conduit's: it works the GitHub issue, the Linear or Jira ticket or the Slack thread itself, and answers there.
- **What wakes the agent.**
  - In Symphony's [sample workflow](https://github.com/openai/symphony/blob/main/elixir/WORKFLOW.md), the agent doesn't run while a ticket is in Human Review. It starts on the changes a reviewer asked for once the ticket is in Rework.
  - In Paperclip, a task assigned to an agent or a new comment on one of its tasks [wakes it](https://docs.paperclip.ing/guides/projects-workflow/routines/).
  - In Multica, a comment on the issue wakes its agent. A person or an agent can also add a [wakeup rule](https://multica.ai/docs/issue-wakeups), which can wait for a pull request's checks to finish, its merge or a conflict.
  - Orchestrator.inc [sends](https://docs.orchestrator.inc/configuration/lifecycle-automation/) failed checks, review comments and merge conflicts to the session that owns the pull request, unless you turn that off.
  - Open Conduit does the same for the agent that opened the pull request, with nothing to set, and wakes it on the merge too.
- **After a restart.** Symphony's [spec](https://github.com/openai/symphony/blob/main/SPEC.md) recovers from the tracker and the workspaces on disk, and says "exact in-memory scheduler state is not restored". Paperclip, Multica and [Orchestrator.inc](https://docs.orchestrator.inc/architecture/) keep their state in a database. So does Open Conduit: it records every event before anything acts on it, and each piece of Work resumes where it was.
- **Vibe Kanban is sunsetting**, in [its own word](https://github.com/BloopAI/vibe-kanban). The company behind it [announced in April 2026](https://www.vibekanban.com/blog/shutdown) that it was closing. Its [hosted boards are being shut down](https://vibekanban.com/docs/self-hosting/overview), and local workspaces carry on, maintained by the community.
- **Where to pick them instead.**
  - Symphony: you want to own the orchestrator's code, Codex is your only agent, or your tickets are in Asana or GitLab. If you already run it, [Coming from Symphony](/open-conduit/guides/from-symphony/) maps its `WORKFLOW.md` to Open Conduit.
  - Paperclip: you want agents organised as a company, with roles, goals and budgets.
  - Multica: you want a shared board where people and agents are assigned work side by side, or you'd host it yourself beside [your own GitLab, Gitea or Forgejo](https://multica.ai/docs/vcs-integration).
  - Orchestrator.inc: you want a desktop app with a board, and a terminal and a browser for every agent, or a phone app.
  - Vibe Kanban: you want one window on your own machine for running agents and reading their diffs.
  - Any of them but Symphony: you use an agent other than Claude Code, Codex and Antigravity.

## Temporal and n8n

Both are durable: a Temporal workflow survives crashes and can wait for days, and an n8n execution can pause on a Wait node until a time, a webhook or a form.

- **You build the process.** In Temporal you write the workflow and activities as code. Its [agent integrations](https://docs.temporal.io/ai) make agents built with frameworks such as the OpenAI Agents SDK durable, inside a workflow you write. n8n's AI agent nodes run inside a workflow you build, and its standalone [agents](https://docs.n8n.io/build/build-and-manage-agents), in preview, choose their own tools and answer in chat, in channels or on a schedule. Open Conduit's Work isn't a script: an agent works it in turns, decides what to do next, and asks for outcomes through its toolbelt, such as "open a pull request" or "wait until that PR merges", while the daemon keeps the state.
- **Domain built in.** Open Conduit's extensions already know GitHub claims, branches, checks and review threads, and Slack threads. n8n has nodes for [GitHub](https://docs.n8n.io/integrations/builtin/app-nodes/n8n-nodes-base.github) and Slack, but following an issue through its branch, checks and reviews to a merge is a workflow you'd build. With Temporal you'd write that layer in code.
- **Where to pick them instead.** Your process is a fixed sequence of steps you can write down, or you need a production workflow engine for services that aren't agents. Temporal is the stronger general-purpose engine, and n8n has far more [integrations](https://docs.n8n.io/integrations/builtin).

## Where Open Conduit runs

Run it yourself, or use [Open Conduit Cloud](https://openconduit.net/deployment/cloud/). It runs on your own machine, on a server for a [team](/open-conduit/guides/team/), or from its image [on a cluster](/open-conduit/guides/headless/), with [standbys on PostgreSQL](/open-conduit/guides/postgres/) to take over from a lost host.

## What Open Conduit doesn't do

- Agents that change code run on Claude Code or the Codex CLI, which can use [other providers' models](/open-conduit/guides/third-party-models/), or on Google's [Antigravity CLI](/open-conduit/guides/antigravity/). Work that needs only the toolbelt can run on [any OpenAI-compatible model](/open-conduit/guides/chat-completions/). Other agents can be added as executors through extensions.
- It's young. Expect rough edges, and read [Getting help](/open-conduit/reference/help/) before relying on it.
