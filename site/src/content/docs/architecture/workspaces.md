---
title: "Optional workspaces and the Git provider"
description: "Decision B07: how executors acquire optional workspaces from a resource provider, and how the Git provider creates, reuses and cleans up checkouts and worktrees."
---

This page records decision B07: the workspace provider contract, and how workspaces are made fresh or shared, copied into, set up and cleaned up.
A Scope may bind a resource provider.
An executor acquires a workspace from it for each attempt, and the host reconciles and removes workspaces once their owners finish.
[B12](../resource-access/) later separated being granted a resource from having it made.
[B13](../site-stores/) later let a clone at a site start from a copy kept there.
The contract is [`extension/resource.go`](https://github.com/open-conduit/open-conduit/blob/main/extension/resource.go), whose comments define each type, and the Git provider is [`extensions/git`](https://github.com/open-conduit/open-conduit/tree/main/extensions/git).

A resource provider is an extension like any other.
Git runs as a package bundled with the release, and any installed package can declare a provider of its own (manifest `resources`, [extension protocol](../extension-protocol/)).
The host names each declared type's state directory, `<state>/resources/<type>`, and the config file's directory, against which a relative `checkout` resolves.

## What core knows

Core knows nothing about repositories, branches, worktrees or filesystem layout.

- **A Scope may have no resource**, and absence is valid.
- **The host binds the provider, outside coordination transactions**, immediately before each launch, recovery or resume.
  Core passes the executor an opaque broker, which is nil when the binding declares no resource.
- **A binding failure fails the attempt** with `ErrResourceUnavailable` before any executor call.
- **Core never calls a provider**, and no lease, reference or path enters coordination storage.
  The boundary checker forbids the runtime from importing `extensions/git`.

## The contract

- **Identity is the host's.**
  The owner (Scope, Work and Execution) comes from the attempt and never from the executor.
  Only the host binds the owner, the binding's config, the provider's environment grant and the launch's site, so an executor can't act for another owner.
  The host also sets whether the request is for a sandboxed binding.
- **The executor chooses** a mode (empty selects the binding's default), parameters that only the provider understands, and the files it wants read at acquisition.
- **A resource's environment layer is never persisted.**
- **An execution is done only when it is terminal and its physical resource exclusion is confirmed**, so nothing still runs in a workspace that is about to go.
- **Sweeping and reporting unsaved work are optional.**
  A provider may sweep spare resources that owner-driven release doesn't reach.
  It may also list resources holding work that exists only there, for the [portability report](../recovery/#moving-a-daemon-to-another-machine), which changes nothing.

A provider must meet these guarantees:

1. Acquire is idempotent per owner and mode.
   A resumed segment or a retried launch gets the same lease and never a duplicate resource.
2. A lease is durably recorded before anything is created, so a crash at any point leaves something `Reconcile` can find.
3. `Lookup` never creates, fetches or runs setup, and it refuses leases the caller does not own (`ErrResourceNotFound`).
4. A setup failure returns the usable resource together with `ErrResourceSetup`, so it can be inspected.
5. `Reconcile` is repeatable and restart-safe.
   It releases leases whose owners finished, applies retention and retries failed cleanup.

The Git binding's `checkout` must be the root of a git work tree, and a subdirectory is refused as `ErrInvalid`.
The path counts if it names the same directory as git's root, however it is spelled, so another case or Unicode form is accepted where the file system treats them as one.
Leases and per-repository locks use the on-disk spelling, so they agree however the path was written.
A checkout git [didn't answer](#when-git-doesnt-answer) about is not refused: that acquisition can be tried again.

## Modes, from the real GitHub needs

| Mode | Owner | Behaviour |
| --- | --- | --- |
| `shared` (default) | execution | The scope's main checkout. The only change it ever makes is a fast-forward of the base branch, and only when no other execution holds the checkout. It never resets, stashes, merges or rebases. Git refuses an update that would overwrite an uncommitted edit, and that is reported. The run is told how far behind it is and why. |
| `work` | Work | A worktree on a branch private to the Work, reused by each of its attempts until the Work is terminal. |
| `fresh` | execution | A detached worktree at the base branch's freshly fetched remote head, isolated per execution. The main checkout never moves. |
| `clone` | Work | Like `work`, with the same branch choice, reuse and take-over, but a separate clone that shares nothing writable with the checkout ([clone workspaces](#clone-workspaces)). This is the Git provider's own mode, not one of the contract's. |

For `work` and `clone`:

- **The branch.**
  An existing local branch is checked out, and a remote-only branch is tracked from the configured remote.
  Otherwise a new branch starts at `remote/base`, or the local base.
  An executor may request a branch through its parameters (`{"branch": …}`), and otherwise `branch_template` applies.
- **Reuse never resets.**
  Local commits and uncommitted edits stay, and the run is told how many uncommitted paths it inherited, leaving out copied files.
- **A branch another Work holds.**
  If that Work's workspace is retained (it failed or was cancelled, then the same issue was started again), the workspace is moved to the new lease with its commits and edits, and the old lease is dropped.
  If that Work is live, the acquisition fails naming it.
  A branch checked out anywhere else fails with git's reason.
- **No issue is needed.**
  The branch comes from the parameters or the template and never from reading an issue, so a Slack thread, a job, a webhook delivery or child Work can hold one and open PRs from it ([code work without an issue](../engineering-tools/#code-work-without-an-issue)).

Claude Code issue work uses `work`, or `clone` with `workspace_mode: "clone"`: a new segment acquires, and a resumed segment uses `Lookup` ([Claude Code executor](../claude-code-executor/#workspace-and-environment)).
Jobs use `fresh` and `shared` through ordinary bindings ([job runs](../schedule-extension/#job-runs)).

**The executor's request wins.**
A resource config's `mode` applies only when the executor requests none.
Claude Code always requests one, so a `mode` on its binding's git resource never applies.
`config check` warns about such a binding when the two modes differ, once, at the scope that declares it, with the fix: remove the resource's `mode`, or set the mode in the executor's config.
The warning never fails the check and changes nothing at run time.
An installed provider and executor get the same warning by declaring `resources[].mode_default` and `executors[].resource_mode` ([extension protocol](../extension-protocol/#manifest)).

## Clone workspaces

A worktree commits through the main checkout's `.git`.
A sandbox ([B09](../sandboxes/)) that can write there could plant a hook or fsmonitor that runs unsandboxed the next time the operator uses git, or move `main`.
A sandbox that can't write there can't commit.
A `clone` workspace is a repository of its own, so a sandbox can be given the whole of it.

- **Objects are copied, never hardlinked or borrowed.**
  A hardlinked object would be the checkout's own file, which a process that can write the clone could rewrite, and no path policy can see that.
  Nothing in the clone is the checkout's, so a `gc`, `prune` or repack in the checkout can never take an object away from an active clone.
- **It has the real remote.**
  The clone's remote has the checkout's URL and push URL and never the checkout's path, and its remote-tracking branches and tags are the checkout's.
  A URL with embedded credentials is used without them.
  Pushes and fetches use the operator's own (global or system) credential helpers.
  The checkout's local commit identity and signing settings are copied in.
- **The branch is chosen as for `work`.**
  A new branch's upstream is set when the clone is made, because in a sandbox the clone's config is read-only.
  The checkout's other local branches are not copied.
- **A clone must still be a repository of its own to be reused or saved.**
  It and its `.git` must be directories, not links, and `.git` must have no `commondir` file, no alternates, no link among its objects or refs, and no link for its `HEAD` or `packed-refs`.
  Letter case makes no difference: `objects/INFO/Alternates` counts as alternates.
  - The next acquire [sets aside](#when-git-doesnt-answer) one that isn't, and makes a new clone.
  - Once its Work is over, it is kept for `retain_failed_seconds` as `not_own_repository`, then removed without saving its commits.
    Doctor's `resources` check lists it, and the git extension's log says where it is and what is wrong.
    To have its commits saved, put its `.git` right before then.
- **Copy, setup, `.env`, signing, retention and the sweep** behave as for `work`.
- **Removal keeps the commits.**
  A clone's branches live only in the clone.
  Before a clone is removed, commits no remote-tracking branch has are fetched into the checkout, from every local branch and from a detached `HEAD`:
  - The Work's own branch goes to the checkout's branch of that name, or to `<branch>-<ref>` when that can't take it (it has moved on, or is checked out).
  - Any other branch goes to `<branch>-<ref>`, so a clone's `main` never moves the checkout's.
  - A detached `HEAD` goes to `detached-<ref>`.

  A branch or `HEAD` whose commits the checkout already has adds nothing.
  Commits that only a tag, a stash or the reflog has are not saved.
  What happens when some can't be saved depends on why:
  - **Git says they are missing or damaged in the clone.**
    Every branch it can read is saved.
    The clone is kept for `retain_failed_seconds` as `unreadable`, tried once more, then removed.
    Doctor's `resources` check lists it, and the git extension's log says which Work it was and what git couldn't read.
  - **Anything else is in the way**, such as a branch in the checkout, a full disk, a file git isn't allowed to open, or a clone in a format this git doesn't know.
    The removal fails and is retried as `cleanup_failed`, so the clone stays until someone puts that right.

  The sweep removes an orphaned clone (no lease) only when it has nothing unpushed on any branch.
- **Host-side git never runs the clone's config.**
  A sandboxed agent can write its clone's config, so every git command the provider runs in a clone turns off everything in it that starts a program: the fsmonitor, hooks, automatic gc and maintenance, filter drivers (included files' too), and every transport, so git never fetches objects the clone lacks.
  Only making a clone opens one, a local path, to fetch from the checkout.
  The git that serves a removed clone's commits to the checkout has none open either.
  The git directory is pinned to the clone's own `.git`, so a file the agent wrote can't point git at another repository's config.
  Its `status` ignores submodules.
  A filter driver that can't be turned off makes the command fail, which leaves the clone unreadable, and so kept.
  Saving the commits fetches *from* the clone into the checkout, so the clone's side is `upload-pack`, which ignores repository-level hook config.
- **Disk.**
  The [full-disk refusal](#disk-safety-and-the-spare-workspace-sweep) counts the checkout's whole object store as well as its files.

### Sandboxed bindings

A binding whose executor runs in a sandbox may only take a git workspace in `clone` mode, and without `setup`.
`work` and `fresh` are worktrees, and `shared` is the checkout itself.
Setup runs on the host, outside the sandbox, in files the agent wrote in an earlier attempt (its hooks, its package scripts).
A clone of a `repository` may have `setup`, since it runs at the site, inside the boundary ([the Git provider at a site](#the-git-provider-at-a-site)).

- **Config check refuses it** as `sandbox_workspace` at `…/resource/config`, naming the fix, for every binding that declares a sandbox.
  It judges the mode the executor requests, or the resource config's `mode` when the executor requests none.
  An installed provider gets the same check by declaring `resources[].sandbox` ([extension protocol](../extension-protocol/#manifest)).
- **The provider checks again at acquisition**, and refuses anything else (`ErrUnsupported`) before it makes or runs anything.
- **The clone is writable except for its `.git/config`, `.git/hooks` and `.git/info`**, so the agent can't give the host-side git a hook, fsmonitor or filter to run or an include to follow.
  The provider makes `hooks` and `info` before handing a clone out, because bubblewrap can't protect a path that doesn't exist.
- **A worktree declares no sandbox needs**, so a sandbox refuses it even if validation was bypassed.

## Workspaces at the launch's site

A container provider can place launches on a machine of its own choosing ([placement](../sandboxes/#placement)).
The host then places the execution before anything is acquired for it, and hands the placement to the resource provider as the acquisition's site.

- **Only the host supplies a site**, so an executor has no way to.
  No site means the host.
- **Commands at the site run within the launch's boundary and grant**, with the execution's toolbelt reachable and the run's environment layer from the extensions under the command's own.
  Git there reaches the repository as the run's git will: a GitHub App connection's transport signs it in through the toolbelt, and no credential crosses to the site.
- **A provider that can make the resource there does, and says so.**
  Its directory is then a path at the site and not on the host, and it returns the requested files read there.
  A provider that can't ignores the site and makes the resource on the host.
- **Neither provider learns the other's business.**
  The container provider learns nothing of what is run at its site, and the resource provider nothing of how the site is reached.
- **The workspace and the launch must be in one place.**
  The host refuses (`sandbox_unavailable`) a resource at a site other than the execution's placement.
  On `Lookup`, it places the execution where the lease's resource is.
  When the provider places it elsewhere, because that machine is gone, `Lookup` is refused as `sandbox_unavailable`, and Claude Code acquires again in the same segment at the new placement.
  Any other refusal of the lease fails the segment.

A provider has a site only during an acquisition.
To reach one again, such as to remove a workspace there, it asks the host to resolve the site's ID:

- **The host resolves an ID only when all of these hold:** it gave the provider's resource type that site in an acquisition, a binding of an enabled scope still pairs the type with the site's container provider, and that provider places launches.
  Anything else is `ErrSiteUnavailable`.
- **A provider reaches only the machines its own acquisitions were placed on**, across restarts too, and never another remote of the same container provider.
  The host records each site durably before the acquisition runs.
- **A resolved site's commands get no toolbelt and no run environment.**
- **A resource config may be possible only at a site.**
  Config check refuses (`site_required`) a binding with such a resource whose container provider doesn't place launches, or that has no container.
- **A site whose machine was destroyed answers `ErrSiteGone`**, which is also an `ErrSiteUnavailable`, and the provider then settles what it had there ([a site that goes for good](#a-site-that-goes-for-good)).

Out of process, this is the `site.run` method and `resources[].sites` ([extension protocol](../extension-protocol/)).

Executors change in two ways when the workspace is at a site.
Claude Code, Codex and Antigravity ask for their playbook's additions as files read at acquisition.
A resumed Claude Code segment uses what its acquisition read, and the other two acquire for every segment.
The executor's wrapper runs in the run directory, since the workspace has no host directory.

The segment's container pin records the workspace's path and its site.
An attach acquires nothing, so it uses the last segment's pin: it is placed at that site and launched in that workspace there, with nothing of it on the host.
A placement elsewhere, because the binding's container provider no longer places at that site or the remote is gone, refuses the attach as `container_unavailable` ([attach in a container](../sandboxes/#attach-in-a-container)).

### A site that goes for good

A machine made for one run is destroyed with the run's container, and a workspace on it goes too.
That leaves nothing to clean up for ever, and work lost with it is said to be lost:

1. **The workspace is settled before the machine goes.**
   Before the host removes containers, it runs a resource reconcile pass when any of them had its workspace at a site, and tells the provider that the site is leaving.
   That includes a run cut off while it launched, before its container was pinned: the launch leaves such a container, never started, for the same pass.
   The provider removes a workspace that can go, and looks at one that can't, or whose Work goes on.
   The resource reconcile itself never removes such a container: it only checks that it has stopped.
   A workspace the provider can't look at, because the site doesn't answer, is reported `unsettled` with the cause, which the daemon logs with the run and the site.
   The container then stays, stopped, and each later pass asks again, for up to a minute from the first failure.
   After that it is removed all the same, so a site that can't be reached doesn't hold its machine for ever.
   A machine can take several passes to go, and stops answering as it does, so a look that fails never undoes an earlier one.
2. **The provider hears that the site is gone.**
   The container provider answers `ErrSiteGone` for a placement whose machine it knows was destroyed.
   `ErrSiteUnavailable` alone still means "try again".
3. **What was lost is recorded** in the run's history (`losses`) and the log: the owner, the resource, the site, a line for a person and a reason.
   The reasons are `uncommitted`, `unpushed`, `unreadable` (a [set-aside](#when-git-doesnt-answer) one included), and `unchecked` when the machine went before anything could look, with why: the cause of the last failed look, or that the machine had already gone at the first one.
   The host takes a loss only from the provider it gave that run at that site, which it records with the attempt before the provider makes anything there.
   A loss from any other is refused and only logged.
   A provider says each loss once, so its report crosses the protocol even when the pass failed for other leases.
4. **The host forgets the site** once the provider says it keeps nothing there any more.

A workspace whose runs could only read ([`read_only`](../extensions/#served-capabilities)) holds no work to lose.
The Git provider doesn't hold up its machine for a look, retain it for what it holds, save its commits to the checkout or report it, unless a run that could push had it too.

Open Conduit doesn't keep a machine for unpushed work, or copy the work off it.
A run that has something to keep pushes it, or publishes it as an artifact, before it ends.
`conformance.CheckResourceSiteGone` checks this contract.

### The Git provider at a site

A git resource that names a `repository` (a URL) in place of a `checkout` has nothing on the host: its workspace is a clone made at the site.
Its mode is `clone`, its default, and `copy` and `dotenv`, which read the checkout, are refused.
With a `checkout`, the provider ignores the site and makes the workspace on the host, whatever the container provider.

- **Where.**
  The clone's path is `<state>/resources/git/workspaces/<ref>`, the same string at every site, so what the run records about it (a session's project key) holds wherever the Work runs next.
  The ledger stays on the host and records the lease's site and repository.
- **Making it.**
  The clone tracks the remote's branch of the Work's name when there is one.
  Otherwise the branch starts at `base_branch` (default: the remote's `HEAD`, else `main`), with its upstream set to its own name, since the sandbox keeps the clone's config read-only.
  The remote's default branch isn't kept as a local branch.
  `.git/hooks` and `.git/info` are made, so the sandbox can protect them.
  It is made beside its path and moved there once whole, since a site may go on with a command after the daemon has gone.
  A clone that fails is removed at the site and its lease dropped.
- **A large repository.**
  A clone has the whole history, which takes minutes for a repository of a few gigabytes.
  `clone_filter` leaves part of it out, and git in the run fetches that when a command needs it.
  - `blob:none` leaves out old file contents and suits most agents.
    It keeps every commit and directory listing, so `git log -- <path>` is as quick as in a whole clone.
    Commands that read old contents fetch them first: `git blame` on a file with a long history can take minutes.
  - `blob:limit=<size>` leaves out only files over a size, for a repository with big binaries.
  - `tree:0` leaves out old directory listings too, and starts soonest.
    Use it only for runs that never look at the history of a path, such as a build: `git log -- <path>` then fetches the listings of almost every commit, which can take many minutes.
    [GitHub advises against it for daily work](https://github.blog/open-source/git/get-up-to-speed-with-partial-clone-and-shallow-clone/).

  By default nothing is left out, because a later fetch needs the run's own git to reach the repository, where the clone needed only the site's.
  A remote that signs in from the site user's home isn't reachable from a run whose home is the Work's, a [gate](../../workflows/human-decisions/) on git's sign-in is asked again, and an operator's attach has no toolbelt to sign in through.
  A filter applies to clones made after it is set. A server that can't filter sends everything.
- **Reading it.**
  Every other command in the clone distrusts its config, as [host-side git does in a clone](#clone-workspaces).
  A clone that is no longer [a repository of its own](#clone-workspaces) is not the provider's, and a new one is made.
  What was there is moved beside it under a lease of its own, retained for `retain_failed_seconds` as `set_aside`.
  If the Work finishes or moves to another site first, it is retained where it is as `unreadable`.
  A script git gives no answer to never reads as an empty clone: the clone is `unreadable` and stays.
  Requested files are read only if they are regular files within the clone.
- **Reuse.**
  The Work's next attempt at the same site reuses the clone with its edits and commits.
  A Work placed at another site, because its machine is gone, gets a new clone there from the repository.
  The one it had is removed when it holds nothing a remote lacks.
  Otherwise it keeps a lease of its own at the old site: retained for `retain_failed_seconds` as `uncommitted` or `unpushed`, or `cleanup_failed` when the old site couldn't be reached.
  `Reconcile` reports it and removes it as it does any workspace at a site.
  If the Work is placed back there first, it takes that clone back, with its edits and commits.
  What wasn't pushed stays with that machine until then.
- **A renamed repository.**
  When the config's `repository` changes, a reused clone's remote is pointed at the new URL.
  Branches, commits and edits stay as they are, and the acquisition's log says so.
  A remote someone changed in the clone (its URL, a push URL, or removed) is left as it is, which the log says too.
  When git doesn't answer about the remote, it is left too and the next acquisition tries again.
- **Setup.**
  `setup` is allowed in a sandboxed binding with a repository, since it runs at the site, inside the boundary the agent runs in, not on the host.
  It runs with the provider layer, when the command or a `setup_when` file changed since it last succeeded there.
  Its output goes to the acquisition's log.
- **Disk.**
  The full-disk refusal measures the site's disk.
  With no checkout to measure, it refuses only a disk already past its share.
- **Cleanup.**
  When the Work completes, the clone is removed unless it has uncommitted paths or commits no remote has, on `HEAD` or any local branch.
  Then it is retained for `retain_failed_seconds`, coded `uncommitted` or `unpushed`, and removed when that is over, since no checkout is there to take the commits.
  A failed Work's clone is retained, then removed, as on the host.
  A site that can't be reached leaves the lease `cleanup_failed`, retried with the same check, or, once retention is over, without it.
  A retry waits a minute after the first failure, doubling to an hour, and each site command of a reconcile is bounded to a minute, so a site that is down or hangs doesn't hold up other leases.
  The sweep doesn't reach sites.
- **A site that is gone.**
  The provider keeps the clone's last known status on the lease, from when the host says the site is leaving and from when it starts to retain the clone, until a run goes on in the clone.
  After the site was said to be leaving, it asks once whether the site is still there, waiting as a failed cleanup does if it can't tell.
  A standing remote is, and the clone stays as it was.
  At a site that is gone, the lease is dropped, and what the last look saw that no remote has is reported lost, with its counts ("lost 1 uncommitted path and 2 unpushed commits").
  A clone seen to hold nothing more than the remote is dropped without a word.
  While the Work goes on, its lease stays, marked, so its next attempt is told its workspace [was made again](#a-workspace-that-was-lost).
  A lease already `cleanup_failed` settles the same way at its next try.

## Lease ownership, recovery and cleanup

The provider keeps a private ledger (`leases/<ref>.json`) and its workspaces (`workspaces/<ref>`) under `<state>/resources/git`.
A ref is deterministic: a hash of the mode and Scope with the execution, or with the Work for `work` and `clone`.
A lease goes `acquiring → preparing → active | setup_failed → retained → (removed) | cleanup_failed`.
Environment values are never stored in it.
Per-lease and per-repository locks serialise concurrent users and git's worktree registration.

- **A crash around a launch.**
  The shell executor persists its recovery intent, then acquires, then starts the process.
  A crash before the process starts leaves an attempt that can't be adopted, so core fails it, the host confirms the stop, and `Reconcile` sees a finished, failed owner.
- **Daemon restart.**
  A live process is adopted without relaunch and keeps running in its workspace.
  No workspace a run was given is removed while the owner is not done, and `Lookup` and re-`Acquire` return the existing lease.
- **Release.**
  Shared leases are dropped when their execution is done, and the checkout is never removed.
  A fresh workspace is removed when its execution succeeded (completed, waiting or handoff).
  Otherwise it is retained (failed or cancelled run, failed setup or an unknown owner).
  A `work` or `clone` workspace is removed when its Work completes and retained when the Work fails or is cancelled.
  Retention lasts `retain_failed_seconds` (default one day), and removal follows on a later pass.
  With 0, one that failed or was cancelled is removed as a completed one is.
  One that is kept for what it holds, as above, or for an unknown owner, still stays for a day.
- **Removal.**
  Removal first stops stray processes whose command line names the workspace or whose working directory is inside it, with their descendants.
  It spares the daemon and its ancestors, and is the backstop for anything that escaped the execution's process group.
  It deletes only inside the provider's root.
  A clone is deleted once its [commits are saved](#clone-workspaces), or its retention as `not_own_repository` or `unreadable` is over.
  A worktree's branches are the checkout's and stay, and commits only its detached `HEAD` has are first kept on the checkout's branch `detached-<ref>`.
- **Failed cleanup.**
  A failed removal becomes `cleanup_failed`, is reported by doctor's `resources` check (`warn`), and is retried on every pass, including after a restart.

The daemon reconciles every five seconds by default and whenever a run ends or parks, in the background.
Doctor shows `ok`, `info retained` with each retained lease and its expiry, or `warn cleanup_failed/reconcile_failed`.

### When git doesn't answer

A workspace may hold the only copy of an agent's work, so a git command that fails never costs it.

- **No answer is not a no.**
  Git that was killed, was cancelled or didn't start, or that stopped on an error of its own, says nothing about what was asked.
  Only its own answer (the exit code that means no, or its message that there is no repository there) counts as one.
  Without one, a check that decides whether to reuse, make, take over or remove a workspace fails.
  The acquisition returns an error to be tried again and leaves the workspace as it was, and a removal becomes `cleanup_failed` and is retried.
- **Making a workspace never deletes what a run may have worked in.**
  Only one the ledger says [was still being made](#disk-safety-and-the-spare-workspace-sweep) is cleared.
  When git does say a lease's directory isn't its workspace any more, and the directory holds anything, it is moved whole to `moved/<ref>-<time>` in the provider's state directory, with what the lease said about it (its Work, branch and checkout) in `moved/<ref>-<time>.json`.
  The acquisition's log says where.
  Doctor's `resources` check lists each as `set_aside`, and the portability report includes them.
  Nothing removes one: an operator recovers what they need and deletes the directory and its `.json` file.
- **Commits stay reachable.**
  When the checkout's record of a lost worktree is dropped, commits only its detached `HEAD` had are kept under `refs/open-conduit/kept/<ref>-<time>` in the checkout.

### A workspace that moved with its state directory

When the state directory has moved, the provider finds each workspace under its own `workspaces/` and uses it there.
A clone needs nothing more.
A worktree's links to its checkout are absolute, so the provider repairs them while the checkout still has the worktree's record.
A worktree that can't be reattached (the checkout is a new clone on another machine, say) is [set aside](#when-git-doesnt-answer) by the next acquire, which makes a new workspace.
Until then `Reconcile` leaves it alone and reports `moved_unattached`.

### A workspace that was lost

The ledger and the workspaces go with the host's disk.
On another host, or an empty disk, the provider makes the workspace again from the remote and can't know there was one.

- **The host knows.**
  It remembers in the coordination store which resource each Work last had, until the Work ends.
- **History says so.**
  The resource's summary adds "made again: the one earlier turns used was lost".
- **The agent is told.**
  Claude Code, Codex and Antigravity tell the agent, in its next turn, that its workspace was made again and what went: for git, files it hadn't committed and commits it hadn't pushed.
  The mark stays until a turn has ended normally, so an attempt that fails first doesn't use it up.
- **The unpushed work itself isn't saved.**

## Disk safety and the spare-workspace sweep

**Full-disk refusal.**
Before it makes a `work`, `fresh` or `clone` workspace, the provider measures the disk its workspaces are on and what the checkout needs, plus, for a clone, the objects it copies.
It refuses when that would leave less free than `100 − disk_full_percent` of the disk, counting at most `disk_reserve_bytes`.
The defaults are 90% and 10 GiB, and `disk_full_percent: 100` turns the check off.

- A disk it can't read doesn't stop it.
  Re-acquiring an existing workspace and `shared` mode need no room.
- Nothing is created and the lease is dropped, so trying again is refused the same way until space is freed.
  The executor's normal retry budget still applies.
- The refusal is `ErrResourceExhausted` (protocol code `resource_exhausted`), and shell and Claude Code report it as a structured failed result, `workspace_no_space`.
  Its message, which is the result's summary and is in the run log, says how much is free, what the checkout needs and what is kept.
  It then lists which of the scope's workspaces can go: those retained after their owner finished or with failed cleanup, and directories no lease holds.

**A half-made workspace is never reused as if it were whole.**
When creation fails partway, the provider stops anything running in the directory, clears it and drops the lease.
If that cleanup itself fails, the lease becomes `cleanup_failed` and `Reconcile` retries it.
Git can find a repository in half a clone, so the ledger says what is unfinished, and is written before the work it describes.
When the daemon ends partway, the next pass or acquisition acts on that:

- A workspace that was still being made is cleared, whatever is in it, and the next acquisition makes a new one.
  No run ever had it.
- One that was being removed is removed by the next pass.
  An acquisition that comes first [sets it aside](#when-git-doesnt-answer).
- One that was whole, with its setup cut off, is reused, and setup runs again from the start.

A directory the ledger can't vouch for, such as one left by a daemon from before it said this, is set aside before the next creation at that path.

**The sweep** covers spare workspaces that owner-driven release doesn't reach.
It runs every `--sweep-interval` (default 6h).
The first runs one interval after the first start, and the due time is durable, so restarts don't put it off.
It removes:

- workspaces of finished Work it still keeps: a failed or cancelled Work's, inside its retention, and a fresh run's once both its execution and its Work are done;
- workspaces whose owner no record holds, once idle for a day (by the directory's modification time);
- directories under its workspace root that no lease holds, once idle for a day in the same way.

The sweep never removes a workspace that has uncommitted changes (copied files aside), that has commits no remote-tracking branch has on `HEAD` or, in a clone, on any branch (with no remote, every commit counts), that git can't read, that is a clone but no longer [a repository of its own](#clone-workspaces), or that a running process uses (by command line or working directory).
It reports each of these as kept, with `uncommitted`, `unpushed`, `unreadable`, `not_own_repository` or `in_use`.
Leases that are acquiring or failed cleanup, and shared checkouts, are left to `Reconcile`.

Doctor's `resources` check gives the last sweep's time and counts, with an item for each workspace removed (`swept <mode> <ref> <reason>`) or kept (`kept <mode> <ref> <reason>: <why>`).
Kept workspaces show as `info spare_kept` when nothing else needs attention, and a failed sweep as `warn sweep_failed`.

## Copy, setup and environment

- **`copy`.**
  Checkout-relative clean paths (never absolute, `..` or `.git/…`) are copied into `work`, `fresh` and `clone` workspaces on every acquisition, so a reused workspace picks up keys added since.
  A destination that is a symlink, or whose directory resolves outside the workspace, is skipped and logged.
  Unchanged files are not rewritten, and file modes are preserved.
- **`setup` and `setup_when`.**
  Setup runs `/bin/sh -c` in the workspace when the command or any watched file changed since it last succeeded there.
  With watched files configured and none present, setup is skipped.
  A watched link that leaves the workspace counts by where it points, not by what is there.
  `copy` and `setup_when` pass over anything that isn't a regular file.
  Setup has `setup_timeout_seconds` (default 1800), and its whole process group is stopped on timeout.
  `shared` mode copies nothing and runs no setup.
- **What setup and the provider's git see.**
  Setup is trusted operator configuration.
  It runs with the provider's own environment, plus the daemon variables the binding's resource names in its own `pass_env` (`resource.pass_env`), minus `OS_*`, plus the provider layer.
  Out of process, the provider's own environment is the sanitised baseline: `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`, `LC_*`, `TZ`, `TMPDIR` and `TERM`.
  The provider's git commands for that acquisition run with the same environment.
  A daemon variable that git or setup needs, such as `SSH_AUTH_SOCK`, `GIT_SSH_COMMAND` or a proxy, must be named there.
  That grant is the provider's alone.
  The binding's own `pass_env` reaches the run, so an ssh agent git fetches with doesn't reach the agent.
  The host checks it with the same rules (`pass_env_reserved`, `pass_env_secret`), and a folder's config can't set it.
- **Environment precedence** follows [B05](../config-management/): sanitised process baseline → provider layer → binding `config.env` → binding secrets → trusted `OS_*`.
  The provider layer is the opted-in (`dotenv: true`) checkout `.env`, then the signing policy.
  It never contains `OS_*`, and the shell executor also drops any reserved or invalid name from it.
  With no resource there is no `.env` layer.
- **Signing.**
  With `sign: false` (the default) the layer turns commit and tag signing off, so commits never wait on a signer, and a `.env` can't undo this.
  `sign: true` leaves the checkout's own configuration.
- **Credentials.**
  The provider's git commands use the checkout's own git configuration and credential helpers, and never prompt.
  A run's git also has the toolbelt's transport, which signs in at the host.
  No token is embedded in remotes, written into a workspace or added to the environment.
  Connection credentials are not copied into resources, and the provider resolves no secrets.
  URL userinfo is redacted from any git output that is logged or returned.

## Git provider config

`bindings[].resource = {"provider": "git", "config": {…}}` is strictly validated at config load, and diagnostics never echo values.

| Field | Meaning |
| --- | --- |
| `checkout` | The main checkout (work-tree root). A relative path resolves against the config file's directory. A config names a `checkout` or a `repository`. |
| `repository` | A repository URL (https, ssh, git, file, or `user@host:path`, with no credentials in an http(s) URL) cloned [where the run executes](#the-git-provider-at-a-site), in place of a checkout. Its binding needs a container whose provider places launches. |
| `clone_filter` | What a `repository`'s clone leaves out until a git command needs it: `blob:none`, `blob:limit=<size>` or `tree:0`. Default: nothing ([a large repository](#the-git-provider-at-a-site)). |
| `mode` | Default mode when the executor requests none: `shared` (default), `work`, `fresh` or `clone`. An executor's own request overrides it, and `config check` warns when it does ([modes](#modes-from-the-real-github-needs)). |
| `remote` | Remote name (default `origin`). |
| `base_branch` | Base branch. When empty, it is taken from the checkout's record of the remote's `HEAD`, then from the remote, then `main`. |
| `branch_template` | `work` and `clone` branch name with `{work}`/`{scope}` (sanitised IDs). Default `agent/work-{work}`. |
| `sign` | Keep signing (default false). |
| `copy`, `setup`, `setup_when`, `setup_timeout_seconds` | See [above](#copy-setup-and-environment). |
| `dotenv` | Opt into the checkout `.env` layer (default false). |
| `retain_failed_seconds` | Failure retention (default 86400); 0 keeps no failed workspace. |
| `disk_full_percent`, `disk_reserve_bytes` | Full-disk refusal threshold (default 90; 100 turns it off) and the most it keeps free (default 10 GiB). See [disk safety](#disk-safety-and-the-spare-workspace-sweep). |

## Shell executor

A shell binding with a resource runs in the workspace with the provider layer.
The executor advertises the mechanical `workspace` capability.

- **`dir` and a bound workspace together are rejected** (`invalid_config`).
- **Acquisition happens after recovery intent and before the process deadline starts.**
- **The provider's explanation** (fast-forward, why it is behind, copied files, setup output) is written to the run's log artifact, and the structured result carries the workspace.
- **A setup failure or unavailable workspace is a structured failed result with no process**, so no uncertain hold remains.
  The reasons are `workspace_setup_failed`, `workspace_unavailable`, whose summary carries the first line of the provider's error, `workspace_no_space`, and `provider_unavailable` when the Git host didn't answer, which [holds the Work](../execution-scheduling/#outages) until it does.
  When the provider refused the request as invalid (a checkout that is not a work tree's root), the result is also permanent, so it is not retried ([outcomes and retry](../execution-scheduling/#outcomes-handoff-and-retry)).

## Run summaries

Run history and the TUI show the acquired resource, never its environment, with the provider's one-line summary.
The Git provider's read like these:

- `main checkout, fast-forwarded 2 commit(s) to origin/main`
- `main checkout, 1 commit(s) behind origin/main: another execution is using the checkout`
- `fresh worktree at origin/main 1a2b3c4`
- `worktree on branch agent/work-x, reused`
- `clone on branch agent/work-12 at ssh/oc@runner:22`

The other reasons a shared checkout is behind are `on feature, not main`, `uncommitted changes to files the update touches`, `main has commits origin/main doesn't` and `couldn't fetch: …`.

## Agents and workspaces

Workspaces are made by executor acquisition and removed by host reconcile, so agents need no worktree commands.
Turns run in the acquired workspace.
A binding can instead have it made [only when an agent asks](../../guides/configuration/#make-a-workspace-only-when-its-needed).

## Limitations

- Windows has no process-group setup cleanup or stray-process search.
- A clone costs a full copy of the checkout's objects on disk.
- A workspace at a site that no lease holds (its lease lost) isn't swept: the sweep lists only the host's disk.
