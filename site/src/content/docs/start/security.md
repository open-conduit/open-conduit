---
title: Security model
description: What Open Conduit trusts, what limits an agent, who can reach it and where data goes, when you run it yourself and in Open Conduit Cloud.
---

This page is for anyone deciding whether Open Conduit is safe enough to use. It covers the daemon you run yourself first, then [Open Conduit Cloud](#open-conduit-cloud), which runs the same daemon for you. Each section links to the page with the detail.

**The most important thing to know:** on a daemon you run, an agent has no sandbox unless you configure one. Without one it runs as the daemon's user, and can do whatever that account can. [Sandbox your agents](../../guides/sandboxes/) before they work on anything an outsider can write to, or on a machine that holds credentials they shouldn't have.

## Who looks after what

| | You run it | Open Conduit Cloud |
| --- | --- | --- |
| Where it runs | your machine, server or cluster | Amazon Web Services, in London |
| Where coding agents run | where each binding says: a container, a process sandbox, another machine, or the daemon's own account | each on a separate machine, thrown away afterwards |
| What agents can reach on the network | the hosts you allow, in a container or process sandbox; anything, without one | any public address, except on port 25 |
| Who can reach your Work | whoever you give a credential and a role | your members, by role; our staff only with a recorded reason and for a limited time |
| Signing in | a credential for each person, or your identity provider (OpenID Connect) | GitHub, Google, a passkey, or email and password; SAML or OIDC for companies |
| Secrets | your keyring, files or secrets manager | encrypted in AWS Secrets Manager, apart from other customers' |
| Encryption at rest | yours to provide: Open Conduit doesn't encrypt its state or backups | provided |
| Backups and upgrades | yours; the daemon takes a backup every day by default | ours |
| The model | your account with the provider | your account with the provider |

## What is trusted

A daemon you run trusts:

- **The account it runs as.** Its state, socket and tokens are readable only by that account, so anyone or anything running as it has full control.
- **Its configuration.** A config can run commands, for example through a `cmd:` secret reference. Treat a change to it as you would a change to code.
- **Extensions you install.** An extension is a program that runs with the daemon's privileges. A process of its own contains its crashes, not its access.
- **The tools that enforce isolation**, such as Docker and srt.

It doesn't trust what arrives from outside. Issues, comments, messages and web pages can all carry text written to steer an agent, and no prompt reliably prevents that. So the limits below are enforced by the daemon, the sandbox or the service being called, not by instructions to the agent.

One daemon can serve several teams, with roles that keep each to its own scopes. It isn't built to separate tenants who don't trust each other, because every scope shares one daemon, one account and one database. Run a daemon for each.

## What limits an agent

**The toolbelt.** Agents act on GitHub, Slack and other services through operations the daemon serves. A binding lists the operations its runs may call. The daemon checks each call against that list and the current config, using a token that belongs to one attempt and stops working when it ends. Merging a pull request isn't in any of the bundled sets of GitHub operations, so an agent can call it only if you grant it by name. See [toolbelt authority](../../architecture/toolbelt-management/#toolbelt-authority).

**The sandbox.** The toolbelt limits what Open Conduit does for a run, not what the run's own process can do. An agent without a sandbox could use your `gh` login directly, or read the daemon's operator token and change its config or approve its own request. A container or process sandbox closes that:

- In a container, a run sees only the files you grant and reaches only the hosts you allow. This is the one to use for untrusted work.
- A process sandbox is lighter. It limits writes and hosts, but a run can read most of what the account can, apart from common credential locations and what you deny.
- If the isolation can't be enforced, nothing runs.
- `"isolation": "required"` in a scope's `authorization` refuses any binding there that would run an agent process without one.

**Approval by a person.** A [gate](../../workflows/human-decisions/#approval-gates) makes an operation, or the start of Work, wait for someone you name.

**The other service's own rules.** Open Conduit doesn't replace branch protection. An agent that can push can push to any branch GitHub leaves unprotected, `main` included, so protect the ones it shouldn't change. With a [GitHub App](../../guides/github-bot/#push-and-commit-as-the-bot), agents can push with a token for one repository that is revoked when the run ends, rather than with your own login.

## Who can start an agent

By default, only your own people, as each service identifies them:

| Service | Who is heard |
| --- | --- |
| GitHub | the repository's owner, members of its organisation, its collaborators and your own agents; never a pull request from a fork |
| Slack | people in your workspace, guests included; not people from another workspace in a shared channel |
| Linear and Jira | your members; not Linear guests, external requesters or integrations, nor Jira service desk customers or apps |
| Bitbucket | members of the repository's workspace and your own agents; never a pull request from a fork |
| Email | only the senders you list, and only when DKIM or SPF ties the message to their domain |

You can widen each of these. An agent can still read what other people wrote on an issue or thread it is working on. It is marked as coming from someone who isn't admitted, but it is still untrusted text. Jira Data Center doesn't say what kind of account an author has, so restrict who can create issues there.

## Who can reach the daemon

By default the management API is served only on a Unix socket that belongs to the daemon's account, and the web view only on the machine's loopback address. Every API call needs a credential.

- **Roles** go from `view`, which only reads, through `operate` to `admin`. Any role below `admin` can be limited to some scopes, and credentials can expire. See [the roles](../../guides/operating/#more-than-one-operator).
- **Your identity provider** can decide who gets in and with which role, through OpenID Connect.
- **Over the network**, the API is off until you turn it on. It then needs TLS, from the daemon or from a proxy on the same machine, and can also require client certificates.
- **The web view acts as the owner by default**, for everyone who can open it. For a team, have it [act as each person](../../guides/team/#or-let-each-person-act-as-themselves) behind your sign-in proxy.
- **`operate` is powerful without a sandbox.** Someone with that role can attach to an unsandboxed agent's session and run commands as the daemon's user.

A [daemon policy](../../guides/team/#6-limits-the-config-cant-exceed) sets limits that even an `admin` can't change through Open Conduit, such as which executors and secret stores may be used and whether isolation is required. Keep the file where the daemon's account can't write to it.

## Secrets

The config holds references to secrets, never their values. Open Conduit reads each from your keyring, a file, an environment variable, a command or AWS Secrets Manager when it is needed, and gives a run only the ones its binding selects.

A run can read the secrets it is given, and can send them to any host it can reach. Give each binding as few as it needs, and prefer credentials that expire: GitHub App tokens, or [AWS role credentials](../../architecture/aws-extension/) that last 15 minutes by default.

## Network traffic

Nothing has to be able to reach the daemon from the internet. It can check GitHub, Slack, Linear and Jira on a timer. If you turn on webhooks, they get a listener of their own that never serves the management API, and deliveries that fail verification are refused.

The daemon connects out to:

- the services you connect, and the model provider for agents that run inside it;
- GitHub, when the web view checks for a newer release, and Sigstore as well when you install one;
- the project's analytics, with [anonymous usage counts](../../reference/telemetry/) that never include code, prompts, names or secrets. One setting turns them off.

Agents connect to their model provider and send it the text and files they work on. What the provider keeps is set by your agreement with it. To keep that traffic in your own cloud, use [Amazon Bedrock](../../guides/bedrock/) or [Vertex AI](../../guides/headless/#claude-code-on-bedrock-or-vertex-ai), or [a model you host](../../guides/third-party-models/).

## What is stored, and for how long

The state directory, or your PostgreSQL database and object store, holds the messages and issues that came in, what each run did, its logs and transcripts, and copies of repositories being worked on.

- **Logs and transcripts** go 14 days after Work finishes, or sooner once the Work has had 20 newer attempts. Both numbers are settings.
- **The history of Events and runs** stays until you [erase the Work](../../architecture/observability-history/#erasing-one-piece-of-work). Erasing doesn't reach backups you already have, or what an agent wrote on another service.
- **Backups** hold all of it except secret values, packages and sign-ins. They aren't encrypted, so encrypt where you keep them. You can [sign them](../../guides/backups/#sign-your-bundles), so a restore refuses one you didn't make.

## The audit trail

The [audit ledger](../../architecture/observability-history/#audit-ledger) records each administrative change and each refused request, with who made it. An admin can export it over the API. Each record carries the hash of the one before, so a copy you keep elsewhere shows whether the daemon's own was altered later.

It doesn't record successful reads or agents' toolbelt calls. Those calls are in the daemon's telemetry, which can lose records.

## Releases and extensions

Each release's checksums are signed by this repository's release workflow and recorded in Sigstore's public log. `open-conduit upgrade` refuses a release whose signature doesn't verify. To check a download yourself, see [SECURITY.md](https://github.com/open-conduit/open-conduit/blob/main/SECURITY.md#trust-model). For the container image, pin a digest.

Any extension you install can run by default. Set [`extension_trust`](../../reference/config/#settingsextension_trust) to allow only the publishers and package digests you name.

## Before you run it for a company

1. Give the daemon a server or cluster and an account of its own, with an encrypted disk.
2. Run every agent in a container, and make isolation required in the daemon policy. On a cluster, run agents on [another machine](../../guides/remote-runners/), and follow its steps to enforce the network limits, which are only advisory otherwise.
3. Allow only the hosts each agent needs. An allowed host can receive anything the agent can read.
4. Connect GitHub through an App, and protect your main branches.
5. Leave merging and deploying ungranted, or put them behind a gate.
6. Use your identity provider for people, and give roles by scope.
7. Set `extension_trust`.
8. Copy the audit ledger and signed backups somewhere the daemon's account can't change them.
9. Run `open-conduit doctor --check-secrets`, which warns about several of these.

[Share it with a team](../../guides/team/) and [Run it on a cluster](../../guides/headless/) have the steps.

## Open Conduit Cloud

In [Open Conduit Cloud](https://openconduit.net/deployment/cloud/), we run the daemon, its backups and its upgrades. It is in early access. This is a summary: [Security and your data](https://app.openconduit.net/docs/security/) in the Cloud docs and the [data processing addendum](https://openconduit.net/legal/dpa/) say exactly what we do.

- **Separation between customers.** Each workspace runs as its own isolated task, with its own database role, storage, secrets and credentials.
- **Agents that work on code.** Each piece of Work gets a separate machine. What is on it is deleted after each turn, and the machine is thrown away afterwards. It can't reach your workspace's other data or another customer's.
- **What an agent can still do there.** It can reach any public address, and its machine holds its GitHub token for the repository and its sign-in to your model provider. A malicious package it installs could take them.
- **Who can start an agent.** The defaults for GitHub, Slack, Linear, Jira and email are those above. People don't need to be members of your Open Conduit organisation: anyone in a Slack channel the app is in can ask it for work.
- **Our staff.** Access needs a named person and a recorded reason, and lasts an hour at most. We email your owners and admins, who can end it at any time. The audit trail shows who and why and what they changed, but not every page they opened, nor what they did inside the database if they had to repair it.
- **Your data.** It is hosted in London and encrypted in transit and at rest. We don't use it to train AI. The [sub-processor list](https://openconduit.net/legal/sub-processors/) names the companies that process it for us, and where.
- **Leaving.** You can export a workspace, without its secrets, and delete it yourself. After you close your account, we delete your data within 30 days, and from backups within 35.
- **If something goes wrong.** We tell you about a personal data breach that affects you within 48 hours of becoming aware of it.

You still decide which repositories and channels agents can use, which secrets they get and who your members are. You also still protect your main branch.

## Report a vulnerability

For the code in this repository, report it privately [on GitHub](https://github.com/open-conduit/open-conduit/security/advisories/new). [SECURITY.md](https://github.com/open-conduit/open-conduit/blob/main/SECURITY.md) says what is in scope and what to expect, and has the full trust model behind this page. For Open Conduit Cloud, email [security@openconduit.net](mailto:security@openconduit.net).
