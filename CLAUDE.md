@AGENTS.md

# Principles

Work is the fundamental abstraction. Everything else (an LLM, GitHub, Slack, a human, a shell command, even an execution) is a participant in the lifecycle of Work. [Core principles](site/src/content/docs/architecture/principles.md) is the full statement; read it before designing anything that touches the core. In five sentences:

1. Work is durable; executions are attempts.
2. Events describe reality; the runtime manages consequences.
3. The core owns orchestration semantics; extensions own domain semantics.
4. Any suitably capable participant can execute, observe, initiate or influence Work, subject to explicit authority.
5. Complex behaviour emerges through composition, not through special cases in the core.

The litmus test: if a new capability needs the core to understand a particular domain, integration or executor, first ask whether the abstraction is wrong. Either a reusable primitive is missing, or an extension should translate the behaviour into the existing primitives (Work, Event, Execution, Timer/Wait, Scope). A feature doesn't enter the core merely because it is widely useful.

**Open Conduit is never an arbiter of standards.** It is a platform to build on, agnostic to how any agent, team, company or business wants to work. It owns orchestration (whether Work is running, waiting, has unread input or has handed back, and what each participant is authorised to do), and every other system owns its own share. GitHub owns whether a PR may merge, through its branch protection and rulesets. CI owns what green means. A team owns its review bar, and expresses it in the config and playbooks it writes. An operation or extension asks the system that owns a rule and passes its answer on. It never re-implements the rule, second-guesses it, overrides it or imposes a best practice of its own, however sensible that practice seems. Before adding a rule, ask: is this orchestration, or someone else's policy? (Principle 11 in the full statement.)

# Working on Open Conduit

- **Know which side of the boundary you're on.** `domain`, `extension`, `storage`, `observability` and `protocol` are the public contracts; `internal/runtime` uses only those; `extensions/<name>` (an executor is an extension that declares one) uses the contracts, `client` and the protocol SDK, never the runtime, SQLite or another extension; `internal/bootstrap` and `cmd/open-conduit` wire it all together. `make boundaries` enforces this, and CONTRIBUTING.md's "Package boundaries" has the detail.
- **No privileged extensions.** Anything a bundled extension does must be possible for an independently installed one (`protocol/sdk`, `sdk/typescript`) without changing the core. If a first-party extension needs a new hook, add it to the public contracts, not a side door.
- **Don't assume the executor is an LLM.** Executors declare capabilities (run, resume, inject, interrupt) and the runtime binds them. A shell script or a human must fit the same model.
- **Put authority at the host.** Operations are checked where the host serves them; never rely on instructions in a prompt or playbook to keep an executor in bounds, and fail closed.
- **Let the platform wait.** Waiting, timers, retries and recovery belong to the runtime. Don't keep a process alive or poll to wait for something; express it as a Wait or Timer.
- **Leave a trail.** New behaviour should show up in run history and telemetry, linked from the triggering Event through Work and Execution to its outcome, so it can be inspected and corrected.
- **Prove contracts with the shared suites.** A new implementation runs the `conformance` suites; a new suite case comes with a negative control that it catches.
- **Most changes need no docs edit.** Edit a doc only when a user or operator must do something differently, or your change makes a sentence false. Put reasons in a comment beside the code, and what changed in the PR. Don't document routes, config, pages or tests that the code already shows.
- **An accepted decision record is history.** Don't edit it for a later change. Write a new one, and link to it from the old.

# Process

[CONTRIBUTING.md](CONTRIBUTING.md) is the full guide. In short:

1. Branch from `main`. `main` only takes changes through pull requests.
2. Make one change per commit. Most need no docs edit (see above).
3. `make check` is what CI runs (`fmt-check`, `vet`, `test -race`, `boundaries`, `config-check`, `docs-check`, `build`, `smoke`). Run `make fmt` to fix formatting. A docs-only change needs only `make docs-check`.
4. Push and open a pull request. CI runs `make check` (as parallel jobs behind the required `check`), `make certify`, `make cross-build` and commitlint.

Tests never call real services, never wait on real time and never touch the operator's config or state; see "Tests" in CONTRIBUTING.md.

Start a release (`release.yml`) only when the owner asks for one. A dry run (its `dry_run` input) is fine at any time.

# Other projects

This repository is public. Some projects you can read through the toolbelt (`marketing` and `cloud`, for example) are private. Never put anything from their issues here that isn't already public: not in an issue, a comment, a commit or a pull request. File the detail in the private project and link to it.

# UI

- No eyebrows or sidebrows: never give an item a coloured border on one side only (a left or top accent stripe on a card, panel, row or message). Use even, neutral borders and let layout and type carry the structure.
- No other stock AI-UI tells either: gradient text or backgrounds, glassy blur, emoji as icons, numbers in coloured circles, small uppercase tracked labels above headings, a pill on everything.
- Look at your own screenshot before sharing it. Things that relate (a route and its binding, a row's cells) must line up; when the layout depends on the data, compute the rows and put them in one grid rather than independent stacks.

# Commit messages and PR titles (commitlint)

The commitlint workflow lints **the PR title and every commit on the branch** with `@commitlint/config-conventional` (`.commitlintrc.json`). semantic-release reads them to pick the next version, so a bad message fails CI and a wrong type ships the wrong release.

The header is `type(scope): summary`:

- `type` is lower case and one of `feat`, `fix`, `perf`, `refactor`, `docs`, `test`, `build`, `ci`, `chore`, `style` or `revert`. Nothing else passes: not `feature`, `bugfix`, `update`, `doc` or `tests`.
  - `feat` cuts a minor release and `fix` or `perf` a patch. Use them only for changes users see; tests, docs, CI and tooling take their own type.
- `scope` is optional, lower case, and names the package or area: `runtime`, `github`, `daemon`, `ci`, `readme`.
- `summary` starts lower case (not `Add …` or `Fix …`), uses the imperative, and has no full stop at the end.
- The whole header is at most 100 characters, including the scope and the ` (#123)` GitHub appends on a squash merge. Aim for under 90.
- A breaking change takes `!` before the colon (`feat(protocol)!: …`) or a `BREAKING CHANGE:` footer.
- Leave a blank line between the header and the body, and between the body and footers such as `Co-Authored-By:`. Body and footer lines have no length limit.

Good: `fix(github): drop the claimed label once completed work's issue is closed`

Bad, each fails: `Fix github label bug`, `fix(GitHub): Drop the label.`, `feature(github): drop the label`.

Don't write the `(#123)` PR number into a message yourself; GitHub adds it on merge.

On a squash merge, a PR with one commit lands as that commit's message and a PR with more lands as its title, so both must pass. Before pushing, lint the branch and the title you mean to use the way CI does (it needs Node):

```sh
npx -y -p @commitlint/cli@21 -p @commitlint/config-conventional@21 -- commitlint --from origin/main --to HEAD
printf '%s\n' 'fix(github): the PR title' | npx -y -p @commitlint/cli@21 -p @commitlint/config-conventional@21 -- commitlint
```

To fix a bad message, `git commit --amend` (last commit) or rebase and reword, then force-push the branch. Edit a bad PR title on the PR; commitlint reruns on edit.
