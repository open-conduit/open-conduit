---
title: Give agents their own GitHub account
description: Create a GitHub App for your agents, so their comments, labels, PRs and reviews show as the bot rather than as you.
---

A GitHub connection signed in with your token, such as `cmd:gh auth token`, writes as you. Every comment, label, PR and review an agent makes then appears under your name, and you can't approve a PR an agent opened, because GitHub sees it as yours.

A bot App fixes that. Add one to the connection and Open Conduit makes every write as the App, shown as `your-app[bot]`. Reads stay on your existing sign-in, so nothing else in the config changes, and agents work exactly as before.

## What the App does

The bot App does these things, shown on GitHub as the App:

- Opens issues and PRs, and comments on them.
- Sets the status labels.
- Submits reviews and replies in review threads.
- Uploads attachments.

Git is separate. By default:

- **An unsandboxed run or a process-sandboxed run** pushes with your own git credentials, and commits carry your `user.name` and `user.email`. Only the PR is opened by the bot.
- **A container run** has no credential of its own. When it pushes, Open Conduit mints a short-lived token from the bot App for that one repository and signs the push in itself, so the token never enters the container ([git credentials](../sandboxes/#git-credentials)). Its commits still carry the name and email the container's git has.

To have git work as the bot too, see [push and commit as the bot](#push-and-commit-as-the-bot).

If your organisation already has an App and keeps its private key in a broker, so no daemon holds it, skip the steps below and [sign in through the broker](#sign-in-through-a-broker) instead.

## 1. Create the App

On GitHub, open **Settings → Developer settings → GitHub Apps → New GitHub App**. Use your organization's settings for an organization's repositories, or your own for personal ones. Then fill in the form:

- **GitHub App name:** the name people will see, followed by `[bot]`, for example `acme-agents`.
- **Homepage URL:** anything, such as the repository's URL.
- **Webhook:** clear **Active**. Open Conduit gets events from the repository's own webhook, or by reconciling, not from the App. To have the App deliver events for every repository it's installed on instead, leave it **Active**: set the **Webhook URL** to `<public URL>/github/<connection>` and a **Webhook secret**, subscribe to the events the repository hook takes (issues, issue comments, pull requests, reviews, review comments, check runs and suites, statuses), and add that secret to the connection as `webhook_secret` in its `secret_refs`. A delivery for a repository no entry watches is answered 421 ([one webhook for a connection](../../architecture/github-extension/#one-webhook-for-a-connection)). Turn `manage_webhook` off on its entries.
- **Repository permissions:**
  - **Contents:** Read and write
  - **Issues:** Read and write
  - **Pull requests:** Read and write
  - **Actions:** Read and write, so agents can read a failed job's log (`github.checks.log`) and run the failed jobs of their own PRs again (`github.checks.rerun`)
  - **Metadata:** Read-only (GitHub sets this one itself)
- **Where can this GitHub App be installed?** Only on this account.

Create the App and note its **App ID**, which is a number near the top of its page. Then, under **Private keys**, choose **Generate a private key**. Your browser downloads a `.pem` file.

## 2. Install it

On the App's page, choose **Install App**, pick the account and select only the repositories Open Conduit works on. Open Conduit can't write to a repository the App isn't installed on, and doctor reports it.

## 3. Store the private key

Pipe the downloaded file into `secret set`, then delete the download:

```sh
open-conduit secret set github-bot-key < ~/Downloads/acme-agents.*.private-key.pem
rm ~/Downloads/acme-agents.*.private-key.pem
```

The command prints the reference to use, such as `keyring:github-bot-key`. The key is a file of several lines, so pipe it in rather than pasting it at the prompt; a pasted value keeps only its first line. A key kept somewhere else works too. For a password manager, use a `cmd:` reference such as `cmd:op read op://Private/acme-agents/private-key`.

## 4. Add the App to the connection

```sh
open-conduit config set /connections/github/config/bot_app_id '"123456"'
open-conduit config set /connections/github/secret_refs/bot_private_key '"keyring:github-bot-key"'
```

Use your App ID and the reference `secret set` printed. If the daemon has run before, apply the file as the next generation:

```sh
open-conduit config apply "$(open-conduit config path)"
```

## 5. Check it

```sh
open-conduit doctor --check-secrets
```

The `github-auth` check lists each repository's entry, and each should include `bot writer authenticated`. An entry that fails instead says why:

- `credential_unavailable`: the key reference doesn't resolve, or what it holds isn't a private key.
- `repo_unreachable`: the App isn't installed on that repository.

The entry also lists what the App's installation holds on the repository, such as `bot App 123456 holds Contents write, Issues write, Pull requests write, …`. When the configuration needs a permission it lacks, the check warns `permission_missing` and names it, for example `projection needs Issues write, but bot App 123456 has Issues read on acme/widgets`. Grant it in the App's settings; the installation may need you to accept the new permission.

## Push and commit as the bot

You can also have git work as the bot. Set `git` to `bot` on the GitHub connection that has the bot App (here `github`). Each binding with a git workspace also needs `github.git.credential` in its `operations` and in the scope's `authorization.operations`. `open-conduit init github` grants it to the bindings it writes with a workspace; add it yourself to a binding you wrote by hand:

```sh
open-conduit config set /connections/github/config/git '"bot"'
```

Every run of Work on that connection's repositories, unsandboxed, in a process sandbox or in a container, then works like this:

- **Pushes come from the bot.** Git in the run just works: the agent runs `git push` as usual. Open Conduit signs git's requests in itself, with a token it mints from the bot App, so the token never enters the run and the agent can't read it. The token works only for the Work's one repository, with `contents: write` ([others can be read](#let-agents-read-other-private-repositories) if you list them), and Open Conduit revokes it when the run ends. Your own credential helpers, such as the macOS keychain or `gh`, aren't asked.
- **Commits come from the bot.** The author and committer are `your-app[bot]` with the bot's `users.noreply.github.com` address, so GitHub shows the bot's name and avatar on them.
- **Commits are unsigned.** Signing is turned off for these runs, because your signing key isn't the bot's.

Agents don't need to know about any of this. They run `git commit` and `git push` as usual.

### Choose per binding

A binding whose `connection` is another GitHub connection, such as [a second App](#a-second-app-for-a-reviewing-agent), takes git from that connection instead of `github`. Its connection's `git` decides: with `bot`, the binding's runs push and commit as that connection's App, with tokens that App mints; without it, git stays yours, even when `github` sets `bot`. Other bindings in the scope keep following `github`. For example, to have a binding push as `github-builder` while the rest of the scope works as you:

```sh
open-conduit config set /connections/github-builder/config/git '"bot"'
```

and give that binding `"connection": "github-builder"`. The App needs **Contents** read and write to push, and the binding still needs `github.git.credential`. A binding connection on another GitHub than the repository's stops the binding's runs from starting (`run environment unavailable`), rather than letting them push as `github`.

### Let agents read other private repositories

An agent reaches one private repository: the one its Work is on. If that repository has a private submodule, or relies on code in another private repository, list the other one in `read_repos` on the repository's `github` entry:

```json
"config": {"namespace": "github/github.com/acme/web", "scope": "web", "repo": "acme/web", "read_repos": ["acme/shared"]}
```

Install the App on `acme/shared` too. These runs can then read it:

- Every run of Work on `acme/web` in the entry's scope, a reviewer's included.
- A run in any other scope whose binding has `acme/web` as its `git` resource and the entry's connection as its own, such as an agent started from Slack or email. That scope's config doesn't mention `acme/shared`: the list is only ever on the entry. A binding on another connection gets nothing from it.

They read it in two ways:

- **With git,** when the binding has `github.git.credential` or `github.git.read`: the run can clone and fetch it.
- **Without a checkout,** as a reviewer does: `github.file.view`, `.list` and `.search`, `github.commit.list`, `.view` and `.compare`, and `github.branch.list` take it as their `repo`. `@github.reviewer` has them all, so a reviewer needs no new grant. They sign in as the App of the entry's connection, even for a binding with [its own App](#a-second-app-for-a-reviewing-agent). Every other operation refuses it, so an agent can't comment there or read its issues and PRs.

With git, `git submodule update --init` works whether `.gitmodules` has its `https://` address or its `git@github.com:` one. Nothing can be pushed to it: either way its token has only `contents: read`, and Open Conduit refuses the push itself.

List only what everyone who can start an agent on `acme/web`, from any scope, may see, because an agent can show them the code it reads. A repository you take off the list is refused from the next git command or operation, in runs already going too.

A private repository that isn't listed fails to clone, and the operations refuse it. Either error names it and the entry to list it on. `open-conduit doctor` shows what each binding may read in its `github-access` check. `open-conduit doctor --check-secrets` warns `read_repo_unavailable` about a listed repository the App isn't installed on. It warns `read_repos_unused` when a connection's `git` isn't `bot`, where git doesn't use the list: what the agent's own token or login can reach decides. The operations use it on any connection with an App.

### Give one agent its own repositories

`read_repos` is for every agent on a repository. To say what one agent may use, list it in `access.github` on its binding, with the operations allowed in each repository:

```json
"connection": "github",
"operations": ["github.context", "github.git.read", "github.git.credential", "github.pr.create", "github.pr.comment"],
"access": {"github": {"repos": [
  {"repo": "acme/web", "operations": ["github.git.credential", "github.pr.create", "github.pr.comment"]},
  {"repo": "acme/orders", "operations": ["github.git.read"]}
]}}
```

This agent pushes to `acme/web`, and opens and comments on PRs there. It can clone `acme/orders` and do nothing else with it.

| Use | When |
| --- | --- |
| `read_repos` on the entry | Everyone who works on a repository needs the same other ones to read, such as a private submodule. |
| `access.github` on the binding | One agent needs something the others mustn't have, needs to do more than read in a second repository, or must be kept to fewer repositories than its scope registers. |

- **The list is all the binding has.** Nothing its scope registers, its `git` resource clones or any `read_repos` lists counts unless it is on the list. List the Work's own repository too, and its issue tracker if that is another repository. No other binding gets anything from it, in any scope.
- **Each operation must be in the binding's `operations` as well.** The list takes [toolsets](../../architecture/toolbelt-management/#toolsets) such as `@github.author` too, which allow what the binding has of them. `github.context` needs no listing, and tells the agent what it has.
- **git follows the same list.** With `github.git.read`, its token for that repository has `contents: read` alone. With `github.git.credential`, it can push there, and its token has the issue or PR write that the operations listed for that repository allow (and any [`git_permissions`](#give-the-token-more)). With neither, git gets no token for it.
- **Install the App on every private repository listed,** and on at least one of the list, or its runs fail before they start. The runs use the binding's `connection`, or the scope's entry's when it names none.
- **A repository's `workflows` are for this binding.** `{"repo": "acme/web", "operations": ["github.workflow.run"], "workflows": ["lint.yml"]}` lets it start `lint.yml` there and nothing else, whatever the entry's `workflows` lists for every agent. Without it, the entry's list counts.
- **A change applies at the run's next call or git command,** with no restart. The exception is a repository's SSH address, which is signed in only in runs that start after the repository is listed with `github.git.read`.
- **It needs `git` `bot` for a binding with a git operation.** Otherwise git would sign in with a login that nothing holds to the list, so the binding's runs fail before they start. `open-conduit doctor` warns `access_not_held`.

An agent started by an issue or a PR can open PRs and issues in the other repositories too, where they are listed with `github.pr.create` and `github.issue.create`. For it to hear the checks and reviews of a PR it opens there, its scope needs an entry for that repository. A few operations can't be used in a second repository, whatever the list says: see [what works in a second repository](../../architecture/engineering-tools/#what-works-in-a-second-repository). `open-conduit doctor` shows each binding's list in its `github-access` check, and `open-conduit doctor --check-secrets` warns `access_repo_unavailable` about a repository the App isn't installed on.

### Let an agent read its repository and not push

For an agent that reviews, answers questions from the code or writes reports, grant `github.git.read` instead of `github.git.credential`. It needs the same `git` `bot`:

```json
"operations": ["@github.reviewer", "github.git.read"]
```

Add it to the scope's `authorization.operations` too. The agent then clones and fetches as usual, and `read_repos` works the same. Its token has `contents: read` and nothing else, whatever its other operations and `git_permissions` allow, so GitHub itself refuses a push. Open Conduit refuses it first, and git prints why.

- **Grant one or the other.** A binding granted both can push.
- **It needs a GitHub App.** Open Conduit can't narrow a personal access token or your own git login. Where git would sign in with one, which is any connection whose `git` isn't `bot`, the binding's runs fail before they start (`run environment unavailable`). So does a run that is for no one repository, such as a Slack thread's in a scope that registers several. `open-conduit doctor` warns `not_read_only` in its `github-git-bot` check about a binding whose connection can't do it.
- **Its clone isn't kept.** What the agent changes or commits there has nowhere to go, so it goes with the clone when the Work completes and is never reported as lost work.
- **It limits what Open Conduit gives the agent, not what your machine holds.** An unsandboxed run can still find your SSH key or `gh`'s token. Run the binding in a [sandbox](../sandboxes/) to keep it to this.

### Give the token more

Each token starts narrow: `contents: write` for the one repository, plus the write permissions the binding's operations already allow (Issues write for `github.issue.comment`, Pull requests write for the PR operations). Anything more is yours to add, with `git_permissions` on the connection, in GitHub's permission names and levels. For example, to let agents push changes to `.github/workflows`, which GitHub refuses without **Workflows** write:

```sh
open-conduit config set /connections/github/config/git_permissions '{"workflows": "write"}'
```

Every token the connection mints then carries them as well. They only ever add to the token; a level below what it already has changes nothing. To widen one binding's token and not the rest, give that binding [its own connection](#choose-per-binding) with the same App and set `git_permissions` there. The App's installation must hold each one too: GitHub won't mint a token with more than the App has, so one it lacks is left out of the token, and `open-conduit doctor --check-secrets` warns `git_permission_missing` naming it.

A token with Workflows write lets a pushed change alter what CI runs, and so reach whatever CI's secrets reach. Open Conduit doesn't require any particular protection for it, but with Workflows write configured, `doctor --check-secrets` warns `workflows_unguarded` about each one GitHub reports missing on the repository: an owner for `.github/workflows` in CODEOWNERS, a code owner's review and approval of the most recent push required on the base branch, and Actions secrets kept in a protected environment rather than open to every workflow. A read GitHub refuses (branch protection without Administration read, secrets without Secrets read) says nothing.

`open-conduit config check` refuses `git` `bot` on a connection that signs in with a token and has no `bot_app_id`, because there is no App to mint from. Leave `git` out, or set it to `owner`, to keep git as yourself.

A few things to know:

- **Use an HTTPS remote.** Only `https://` remotes go through Open Conduit's git transport, apart from those of [repositories in `read_repos`](#let-agents-read-other-private-repositories). An `ssh://` or `git@github.com:` remote still pushes with your own SSH key. `open-conduit doctor` warns about this in its `github-git-bot` check. Change the remote with `git remote set-url origin https://github.com/acme/web.git` in the checkout.
- **Grant `github.git.credential`,** or [`github.git.read`](#let-an-agent-read-its-repository-and-not-push) to an agent that only reads. Without either, Open Conduit has no credential to sign in with. Git then reaches the repository directly, unsigned, and a push is refused. `open-conduit doctor` warns about a git workspace binding that isn't granted it, in its `github-git-bot` check.
- **A run that can't get the bot's identity doesn't start.** It fails as `run environment unavailable`, for example when GitHub can't be reached or the bot App's key is wrong.
- **Without a sandbox, your credentials are still there.** An unsandboxed run uses the bot's credentials by default, but it runs as you. An agent that goes looking can still find your SSH key, your keychain or `gh`'s token. To keep it to the bot's access, run the binding in a [sandbox](../sandboxes/).

## A second App for a reviewing agent

An agent that reviews another agent's PR writes as the same bot, so GitHub sees the PR's author reviewing it and accepts only comments. To let it approve or request changes, give the reviewing binding its own App.

1. Create and install a second App as in steps 1 to 3, for example `acme-reviewer`. It needs **Issues** and **Pull requests** read and write, and **Contents** read and write to resolve review threads (`github.pr.resolve`): GitHub refuses to resolve a thread for an App with Contents read only. Store its key, for example as `github-reviewer-key`.
2. Add it as its own connection, beside `github`, with the same `api_url` and sign-in, and the reviewer App as its bot:

   ```json
   {
     "id": "github-reviewer",
     "type": "github",
     "config": {"bot_app_id": "654321"},
     "secret_refs": {"token": "cmd:gh auth token", "bot_private_key": "keyring:github-reviewer-key"}
   }
   ```

3. Add `github-reviewer` to the scope's `authorization.connections`, and make it the reviewing binding's connection:

   ```json
   "connection": "github-reviewer"
   ```

Use `open-conduit config edit` for all three, then `config check`, and apply the file as in step 4. `config check` refuses a connection that isn't granted to the scope. Keep the same `api_url` as the `github` connection: a reviewer connection on another GitHub is refused when the binding first writes, and `doctor --check-secrets` reports it.

That binding's comments, replies and reviews now show as `acme-reviewer[bot]`, and its git follows `github-reviewer`'s `git` ([choose per binding](#choose-per-binding)). Everything else stays on the `github` connection: Open Conduit still reads and claims each issue and PR once, sets the labels as the first bot, and the builder's PRs are still opened by it. Other bindings are unchanged. `doctor --check-secrets` lists it under each repository's entry, as `binding connection github-reviewer: bot writer authenticated`. It also reads the App's permissions on the repository and warns `permission_missing` when the binding is granted an operation they don't cover, such as `github.pr.resolve` without Contents write.

Which binding reviews which PR is up to your routes and playbooks; the writer only changes whose name is on the review. To review every PR, see the next section.

## A review bot for every PR

The [review bot](../../workflows/review-bot/) is a ready-made reviewer you can include in your config. To build one into a scope you already have, read on.

Open Conduit can give each newly opened PR its own reviewer, alongside the agent working the issue the PR belongs to. Each review is its own Work: the reviewer reviews, waits for changes, reviews again, and stops when the PR merges or closes.

1. On the repository's `github` entry, track pull requests, so Open Conduit hears each PR's news under the PR's own key as well as for the issue's agent:

   ```json
   "config": {"namespace": "github/github.com/acme/web", "scope": "web", "repo": "acme/web", "track_pull_requests": true}
   ```

2. Add a route that claims PRs, beside the `issues` route, and bind it to the reviewer. Add `"drafts": true` to its config to review drafts too; otherwise a draft is reviewed once it is marked ready.

   ```json
   {"name": "reviews", "handler": "github", "binding": "reviewer", "active_policy": "queue", "config": {"claim": "pull_requests"}}
   ```

3. Add the `reviewer` binding. Give it [its own App](#a-second-app-for-a-reviewing-agent) so it can approve and request changes, a `review-pr` playbook, and only the operations a reviewer needs. It needs no checkout: `github.pr.view` shows the PR, its comments and the names of the files it changes, `github.pr.diff` reads the changes, and `github.file.view` reads the code around them. `@github.reviewer` grants all of a reviewer's operations, and those a later release adds.

   ```json
   {
     "name": "reviewer",
     "executor": "claude-code",
     "connection": "github-reviewer",
     "requires": {"toolbelt": "mcp"},
     "operations": ["@github.reviewer"],
     "secret_names": [],
     "config": {"playbook": "review-pr", "plugin_dir": "/path/to/review-bot/plugin"}
   }
   ```

   Add `@github.reviewer` to the scope's `authorization.operations`.

4. Write the playbook as `skills/review-pr/SKILL.md` in that plugin directory. Each turn is given the PR's number as its argument. The playbook needs to say only what a reviewer does:

   - Read the PR with `github.context` and `github.pr.view`, and its changes with `github.pr.diff`, calling it again with `next` while it gives one, and saying so in the review if `complete` never comes back true. Read the code around a change with `github.file.view`, and find where else a name is used with `github.file.search`; both read the PR at its head. Then review it against your guidelines with `github.pr.review`: approve, request changes or comment, with inline comments on lines of the diff. A line `github.pr.diff` marks `R12` is `line` 12 on `side` `RIGHT`; `L12` is on `LEFT`.
   - Then end the turn with `github.wait` and a `reason`. No condition is needed: a push, a comment or review, a check result or the PR merging or closing wakes the reviewer. Its own reviews and comments never do.
   - On a push, review what changed: `github.pr.diff` with `since` set to the `head` you last reviewed. On a reply, answer it with `github.pr.reply` or `github.pr.comment`.
   - When a push addresses one of your inline comments, say so in its thread with `github.pr.reply`, then resolve the thread with `github.pr.resolve` and the same `comment_id`.
   - When the PR merges or closes, end with `finished`.

   Each repository can add to it in `.open-conduit/playbooks/review-pr.md`.

Run `open-conduit config check` and apply as in step 4. PRs opened while the daemon was down are claimed at the next reconcile. To have a PR that was already open reviewed now, claim it by its number: `open-conduit claim 34`.

A PR on an issue's branch, or one that says `Closes #12`, belongs to that issue's Work and is also claimed as its own Work, which the reviewer works. The builder hears the reviewer's reviews as another agent's comments, and the reviewer hears the builder's replies and pushes, so the two can go back and forth until the PR is ready.

The reviewer route must live in the scope whose entry reads the repository. A scope from an [included folder](../../architecture/config-management/#included-folders) can't see a repository the main scope reads; give it its own entry for the repository instead, with its own `namespace`, `"track_issues": false` and `"track_pull_requests": true` ([which scope routes an entry's events](../../architecture/github-extension/#which-scope-routes-an-entrys-events)).

## Sign in through a broker

An App's private key can mint a token for every repository the App is installed on. When one App serves several teams, each with its own daemon, or your organisation keeps signing keys in an HSM or a KMS, the key shouldn't be on the daemon's machine. Instead, a broker your organisation runs holds the key, and the daemon holds a key of its own that the broker has registered, which GitHub won't accept on its own.

You get everything the App gives as if the key were local: writes as the App's bot, git pushing and committing as the bot with tokens for one repository at a time that are revoked when the run ends, and doctor's account of the App's permissions. The broker decides which repositories your daemon may use. One it won't serve shows in doctor as `repo_unreachable`, just as a repository the App isn't installed on does.

### What to get from whoever runs the broker

- **The broker's URL**, such as `https://github-broker.acme.internal`.
- **The ID it knows your daemon by**, such as `team-web`.
- **That your key is registered.** Make a key and send them its public half:

  ```sh
  openssl genrsa -out daemon.pem 2048
  openssl rsa -in daemon.pem -pubout -out daemon.pub
  open-conduit secret set github-broker-key < daemon.pem
  rm daemon.pem
  ```

  `secret set` prints the reference to use, such as `keyring:github-broker-key`. Send them `daemon.pub`, which isn't secret.

### Write the connection

For a new scope, `init github` writes the connection with the rest:

```sh
open-conduit init github --repo acme/web --broker https://github-broker.acme.internal --broker-id team-web --broker-key keyring:github-broker-key --require agent
```

With `--require agent`, agents take only the issues labelled `agent`. Without it, they take every open issue the repository's owner, members and collaborators have opened, so a backlog starts all at once ([what gets picked up](/open-conduit/workflows/github/#what-gets-picked-up)).

For an existing connection, set the same fields (`app_api_url` is the broker's URL):

```sh
open-conduit config set /connections/github/config '{"auth":"app","app_id":"team-web","app_api_url":"https://github-broker.acme.internal","git":"bot"}'
open-conduit config set /connections/github/secret_refs '{"app_private_key":"keyring:github-broker-key"}'
```

Then check it as in [step 5](#5-check-it). The entry names the App as `App team-web via broker https://github-broker.acme.internal`.

### What the broker answers

The daemon asks the broker only what it would ask GitHub as the App, at the same paths under the broker's URL and in GitHub's shape: `GET /repos/<owner>/<repo>/installation`, `POST /app/installations/<id>/access_tokens` and `GET /app`. Each comes with a JWT the daemon signs with its own key, whose `iss` is the ID above. The daemon names its repository in every token request (`{"repositories": ["web"]}`), never asking for a token for the whole installation. The broker checks the JWT against the key it registered and makes the call to GitHub with the App's key. It must refuse (404) a repository or installation the daemon may not use, and a token request that names no `repositories` or names any outside the daemon's set: the App's installation may cover other teams' repositories too, and a token for all of it would reach them. Everything else goes to GitHub directly with the installation tokens the broker hands back. [A brokered App](../../architecture/github-extension/#a-brokered-app) has the detail.

## What changes for you

- **You can approve agents' PRs.** The bot opened them, so a review from you counts towards branch protection.
- **The bot can't approve its own PRs.** GitHub never lets an author approve their own PR. An agent whose binding has no GitHub connection of its own, asked to review a PR another agent opened, can only comment on it. Give the reviewing binding [a second App](#a-second-app-for-a-reviewing-agent) and it can approve and request changes too.
- **A reviewer App's approval may not be enough.** It counts towards a required number of approvals when the App can write to the repository. An App can't be a code owner, though, so where branch protection requires a code owner's review, or a particular person's, you still have to approve.
- **Agents still recognise each other.** Open Conduit marks each agent comment, so a comment from another agent wakes the agent it was meant for, whichever of your connections posted it.
- **Comments from before stay yours.** Only writes made after the change come from the bot.
