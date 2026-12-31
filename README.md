# Open Conduit

**Turn intelligence into outcomes.** Open Conduit turns whatever happens (an issue, a message, an alert, a schedule) into durable Work, and sees it through with agents, scripts and people.

Give it a GitHub issue and an agent opens a pull request, then comes back when a check fails or a reviewer asks for a change, until it merges. Here is [issue #324](https://github.com/open-conduit/open-conduit/issues/324) of this repository, start to finish:

![The web view of the Work for issue #324: completed, with PR #326 merged. Its lifetime bar shows three turns: issue open (11 minutes), checks failed (1 minute 40 seconds) and checks passed (17 seconds), with the Work waiting 7 and 6 minutes between them.](site/public/screenshots/run-timeline-readme.webp)

***Open Conduit builds itself.*** Of the 846 pull requests merged here by 26 December 2026, [820 came from its own agents](https://github.com/open-conduit/open-conduit/pulls?q=is%3Apr+is%3Amerged+head%3Aagent%2F). Our bot merged 36 of the latest 40 and a person the other four. [See how, with figures you can check](https://openconduit.net/builds-itself/).

<!-- Counted on 26 December 2026. To update, search GitHub for each count:
       repo:open-conduit/open-conduit is:pr is:merged
       repo:open-conduit/open-conduit is:pr is:merged head:agent/
     and for who merged the latest 40, and who approved them:
       gh pr list -R open-conduit/open-conduit --state merged --limit 40 --json number,mergedBy,latestReviews
     site/src/content/docs/index.mdx gives the same figures: change both. -->

## Get going

**[Read the docs at open-conduit.github.io/open-conduit](https://open-conduit.github.io/open-conduit/)**: install, a quick start, each workflow and how to operate it day to day.

You need macOS or Linux, [Claude Code](https://docs.anthropic.com/en/docs/claude-code), the [Codex CLI](https://developers.openai.com/codex/cli) or Google's [Antigravity CLI](https://antigravity.google/docs/cli/headless/) signed in, the GitHub CLI (`gh`) signed in, and a local clone of a GitHub repository with an open issue you'd like done. You don't need a GitHub App, a webhook, a tunnel, an API key or Docker.

An agent runs on your machine as you, with no sandbox and without asking before each command, and what it does on GitHub goes out under your name. [Sandbox your agents](https://open-conduit.github.io/open-conduit/guides/sandboxes/) shows how to limit that.

```sh
brew install open-conduit/tap/open-conduit
open-conduit init github --repo acme/web --checkout ~/Code/web --require agent
open-conduit service install                         # run the daemon in the background
open-conduit doctor --check-secrets                  # check the GitHub login, the checkout and the agent's CLI
open-conduit claim 12                                # start an agent on issue 12 now
open-conduit tui                                     # watch it work
```

The agent works issue 12 on a branch of its own and opens a pull request. With `--require agent`, the only other issues it picks up are those you label `agent`; without it, the daemon starts an agent on every open issue the repository's owner, members or collaborators opened. Agents run on Claude Code; add `--executor codex` to `init github` for Codex, or `--executor antigravity` for Antigravity. The [quick start](https://open-conduit.github.io/open-conduit/start/quick-start/) follows the same steps, with what you should see at each and what to do when nothing happens.

The daemon sends anonymous usage reports by default; its first start says what they hold and how to turn them off, and [Usage telemetry](https://open-conduit.github.io/open-conduit/reference/telemetry/) has the full list.

Other ways in:

- **See it before you connect anything.** With Claude Code, Codex or Antigravity signed in and nothing else, `open-conduit try` gives an agent one small task on a daemon of its own, and shows it work, wait and carry on. It takes about a minute, and touches nothing you have set up ([more](https://open-conduit.github.io/open-conduit/start/quick-start/#see-it-before-you-connect-anything)).
- **Let an agent set it up with you.** `open-conduit init --with claude` (or `--with codex`, or `--with agy`) opens a session that looks at your checkouts and logins, asks what to watch, and writes and checks the config. It never asks for a token in the chat.
- **Set it up in the browser.** Start the daemon with no config (`open-conduit serve`) and open the Setup page of `open-conduit web`. The assistant there proposes each change for you to approve ([more](https://open-conduit.github.io/open-conduit/start/quick-start/#set-it-up-in-the-browser)).
- **Without Homebrew.** [Install](https://open-conduit.github.io/open-conduit/start/install/) covers release binaries, an install script and building from source.

Where to go next:

- [Quick start](https://open-conduit.github.io/open-conduit/start/quick-start/): from nothing to an agent working one issue you chose, then the other ways to set it up.
- Workflows: [GitHub engineering](https://open-conduit.github.io/open-conduit/workflows/github/), [Linear and Jira](https://open-conduit.github.io/open-conduit/workflows/linear-jira/), [pull request review](https://open-conduit.github.io/open-conduit/workflows/review-bot/), [Slack support](https://open-conduit.github.io/open-conduit/workflows/slack/), [scheduled jobs](https://open-conduit.github.io/open-conduit/workflows/scheduled-jobs/) and [introspection](https://open-conduit.github.io/open-conduit/workflows/introspection/).
- Running it for others: [a team on one server](https://open-conduit.github.io/open-conduit/guides/team/), [a cluster](https://open-conduit.github.io/open-conduit/guides/headless/) and [standbys on PostgreSQL](https://open-conduit.github.io/open-conduit/guides/postgres/).
- [Extensions](https://open-conduit.github.io/open-conduit/reference/extensions/): add integrations and executors of your own.
- [The core in one page](https://open-conduit.github.io/open-conduit/architecture/core/): the design in depth.

## What makes it different

An agent's run ends long before the work does: the pull request goes red an hour later, or a reviewer asks for a change the next day. Open Conduit keeps the work, not the run. Three things set it apart:

- **Durable, not fire-and-forget.** Every event is recorded before anything acts on it. Work parks for hours or days and wakes on the merge, the CI result or the reply it is waiting for, even after a restart. A failed attempt is retried; it doesn't fail the Work.
- **Any executor.** An Execution is one attempt to move Work forward, through whichever executor its binding names. Agents run on Claude Code, the Codex CLI or the Antigravity CLI (each a bundled package, like any you could write), with Anthropic's, OpenAI's, Google's or another provider's models, and Work that needs only the toolbelt runs on any OpenAI-compatible model; a shell command runs with the same history, retries and timeouts; a person can answer an agent's private question or take over its session. Extensions can add other executors.
- **Authority at the host.** Each run gets a toolbelt of only the operations its binding grants, such as "comment on this issue", "open a pull request" or "wait until that PR merges", and the daemon checks every call. A binding can run its agent in a sandbox or a container, away from your credentials and Open Conduit's own state.

And around those:

- **One daemon, every source.** GitHub, Linear, Jira, Slack, schedules and webhooks all feed the same core, with one history and one view of everything in flight, in a terminal UI or a browser.
- **It improves itself.** Agents report what trips them up and log the corrections they are given. A daily triage turns the reports into fixes, and a sweep folds the corrections into your project's rules.
- **Runs where you want it.** Run it yourself, or use [Open Conduit Cloud](https://openconduit.net/deployment/cloud/). On your own machine it is one daemon that uses your CLI and keyring logins. For a team it runs on a server, with a credential and a role for each person and the web view behind your own sign-in ([Share it with a team](https://open-conduit.github.io/open-conduit/guides/team/)). Its image runs on Kubernetes, ECS or Nomad ([Run it on a cluster](https://open-conduit.github.io/open-conduit/guides/headless/)), and on PostgreSQL a standby on another host takes over when the active daemon goes ([Standbys on PostgreSQL](https://open-conduit.github.io/open-conduit/guides/postgres/)). No credential ever sits in the config.

[How it compares](https://open-conduit.github.io/open-conduit/start/compare/) sets it beside Symphony, Paperclip, Multica, Orchestrator.inc and Vibe Kanban, hosted agents such as Copilot, Codex Cloud, Claude Ship and Devin, and Temporal and n8n.

## Why it exists

Alex was building a product with a co-founder, and the work kept arriving on WhatsApp. Every request meant copying a message into Claude Code, waiting, then copying the answer back. That got old fast.

So GitHub took the place of WhatsApp. Ideas became issues, and a few webhooks started Claude Code on each one and posted back when it was done. The webhooks grew into an orchestrator: it claimed issues, opened pull requests, waited on checks and answered review comments. Then the orchestrator started improving itself, with agents filing the problems they hit and other agents fixing them.

But the primitives were wrong. Everything was shaped around GitHub, and GitHub was never the point. What mattered was the **work**, and the **executions** that move it forward, wherever the work came from. Slack threads, scheduled jobs and other trackers kept being bolted onto a GitHub tool.

Open Conduit is the heart of that orchestrator, re-architected around the right core:

- **Work** is a durable objective, such as an issue to fix or a thread to answer.
- **Event** is an immutable record of something that happened.
- **Execution** is one attempt to advance Work, through whichever executor fits: Claude Code, Codex, Antigravity, a shell command, or one you plug in.
- **Timer** and **Wait** make time and suspension durable.
- **Scope** holds the configuration, routes and bindings for one area of work.

GitHub, Slack, schedules and introspection are integrations that plug in around that core, and Claude Code is one executor beside the shell executor and any an extension adds. None of them is the core itself. And it builds itself: this README was written by an Open Conduit agent working [issue #26](https://github.com/open-conduit/open-conduit/issues/26).

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) for setting up a checkout (its [Toolchain](CONTRIBUTING.md#toolchain) section lists what to install), the checks a change must pass and the rules the code follows. [The architecture section of the docs site](https://open-conduit.github.io/open-conduit/architecture/) describes how each part is built and what it guarantees, and [the docs index](docs/README.md) lists the build and check commands. AI coding agents should also follow [AGENTS.md](AGENTS.md).

Report bugs and ask questions in [GitHub issues](https://github.com/open-conduit/open-conduit/issues). Ask before starting a large change.

## Security

[The security model](https://open-conduit.github.io/open-conduit/start/security/) says what Open Conduit trusts, what limits an agent and where data goes, on a daemon you run and in Open Conduit Cloud.

Report vulnerabilities privately, as [SECURITY.md](SECURITY.md) describes. Please don't open a public issue for one.

## License

Open Conduit's core (the daemon, the orchestration engine, the first-party extensions and the web UI) is released under the [Functional Source License, Version 1.1, ALv2 Future License](LICENSE) (FSL-1.1-ALv2). Each release becomes available under the Apache License 2.0 two years after it is published.

What you build on Open Conduit is yours. The extension SDKs, the public contracts they build on and the example extensions are under the MIT License: each of these directories holds its own `LICENSE` file, and that file applies to it instead of the FSL.

You are welcome to use Open Conduit for your own work, including commercial work: run it inside your company, build and sell extensions and applications on it, or offer professional services around it. The one thing the FSL doesn't allow is offering Open Conduit, or something substantially like it, to others as a competing commercial product or hosted service. A commercial licence for that is available separately; ask in a [GitHub issue](https://github.com/open-conduit/open-conduit/issues).

[Licensing](https://open-conduit.github.io/open-conduit/reference/licensing/) on the docs site lists which directories are under which licence.

Made by [Intellicution](https://intellicution.com/).
