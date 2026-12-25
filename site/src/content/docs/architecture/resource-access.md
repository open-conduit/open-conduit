---
title: "Resource grants, snapshots and access"
description: "Decision B12: a run is granted a resource without it having to be made first, sees a version of it that moves only at set moments, and reaches it in the ways its grant lists."
---

This page records decision B12: how a run is granted a resource, which version of it the run sees, and how the run comes to reach it.
It builds on [B07](../workspaces/), which covers one case: a workspace made before each launch.

It was decided before any of it was built, in [issue 1298](https://github.com/open-conduit/open-conduit/issues/1298).
Until a part is built, B07 describes what Open Conduit does.

## Why

In B07 a binding's `resource` is both the permission to use something and the order to make it.
Every run waits for a working checkout, even one that was only asked for the latest commit.
Leaving `resource` out avoids the wait, but then the run can never have a checkout.

So the principle is that **a run is granted access to a resource without necessarily having to provision it**.
A repository is a resource, and a checkout is one way of using it.

## The model

- A **grant** says which resources a run may use, and in which ways.
- An **access** is one way of reaching a resource.
  Some need something made first, and some don't.
- An **instance** is one thing a provider made for an access, such as a checkout or a database branch.
- A **snapshot** is the version of a resource that is being looked at, for resources that have versions.

| Resource | Access | Instance it needs | Reached through |
| --- | --- | --- | --- |
| Repository | Read and search files | None | The toolbelt |
| Repository | Checkout | A checkout | The run's environment |
| Database branch | Connect to it | A branch | A handle from the toolbelt, or a host proxy |
| Browser session | Drive it | A session | The toolbelt |
| Remote machine | Run commands on it | A machine | The toolbelt |
| Remote machine | Run the agent on it | The same machine or another, as the provider says | The run's environment |

The provider defines its accesses, its kinds of instance and its versions, and says which accesses share an instance.
The host stores their names and never interprets them, and the core still knows nothing about repositories, databases or browsers.

An extension can already offer a database branch as an ordinary operation.
Making it a resource adds what B07 gives a workspace: an owner, cleanup when the owner ends, retention after a failure, and a report when it is lost.

## Grants

- **A binding can grant several resources,** each under its own name.
- **Each grant lists its accesses, and none implies another.**
  A run that may run commands on a remote machine may not move itself there unless the grant lists that too.
- **Nothing is granted by default.**
  A grant that lists no access, or one the provider doesn't declare, is refused at config check.
- **The host checks the access each time a run asks,** before it calls the provider.
  An extension that serves an access is told only of the grants its caller has.
- **An operation that uses a resource needs both grants:** the operation in the run's toolbelt, and the access on the resource.
- **The host never swaps one access for another.**
  If the access a run asked for can't be given, the answer is a refusal, even when another would work.
- **An access in the run's environment stays inside the binding's isolation** ([B09](../sandboxes/)).
  It never loosens a sandbox or container.
- **B07's `resource` keeps its meaning:** one grant, for a workspace made at launch, with the uses of the repository that go with it today.

## Instances

**Asking again gives the same instance.**

- An instance is identified by its resource, its kind, who it belongs to and its name, and never by the call that asked for it.
- An ask without a name always means the same, default instance of its kind.
- Asks for one instance at the same time join: the provider makes one, and every caller gets its answer.
  That includes a failure.
  The next ask after a failure tries again, but only once it is known that nothing was made ([recovery](#recovery)).
- An agent gets a second instance of a kind only by naming one, up to the limit in the grant.
  The limit is one unless the operator raises it.

**The provider says which accesses share an instance.**

- It declares its kinds of instance, and which kind each access needs.
  Accesses that need the same kind share the instance, and any others get one each.
  One provider can run commands and the agent on the same machine, and another can make a machine for each.
- The host never assumes that two accesses share because their resource is the same.
  An access that makes an instance and names no kind is refused when the provider is registered.
- An access that makes nothing can follow a kind.
  Reading a repository's files follows the checkout, so the two are kept at one version ([below](#snapshots)).
- Sharing an instance grants nothing.
  A run that has a machine to run commands on still needs the other access granted before the agent can run there.
- Asking for a second access to an instance makes nothing new, but the run may still have to park to reach it.

**The grant says who each kind of instance belongs to:**

| Belongs to | Shared by |
| --- | --- |
| An execution | That attempt (B07's `fresh`) |
| A Work | Each of its attempts (B07's `work`) |
| A Work and its children | The Work and the child Work asked for beneath it |
| A Scope | Every run in the Scope (B07's `shared`) |

- Subagents inside one run are the same execution, so they always share.
- Child Work is separate Work, so it gets its own instance unless the grant says it shares.
  Sharing a database branch is often right, but two agents editing one checkout is usually a mistake.
- Sharing passes no permission on.
  Each child's own binding must grant the access, on the same provider with the same config.
- An instance is released when the attempt or the last Work it belongs to has ended, and B07's rules on retention, cleanup and loss then apply.
  One that belongs to a Scope stays, as a shared checkout does.

## Snapshots

**A snapshot is optional.**
The provider says whether its resource has versions, and what names one: a commit for a repository, or a point in time for a database.
A browser session has none, and nothing about snapshots applies to it.

- **Only the resource's own provider names a snapshot.**
  The host stores it as opaque text, and other extensions read it from the grant.
  Two extensions therefore can't settle on different versions of one repository.
- **It is chosen at first use and kept across turns.**
  Until the Work has an instance, the Work holds the snapshot.
  File reads and the project's rules come from it, and so does an instance made because the Work asked.
  What an agent worked out from its reads therefore still holds in a checkout made for it.
- **Several versions can be in use at once.**
  Each instance has its own snapshot, and a read can name another version without moving anything.
  A read that names none uses the version of the default instance it follows.
- **Every read says which version it came from.**
- **Questions about now are never answered from a snapshot:** the latest commits, the branches, the open pull requests.
  The run is told when its snapshot is no longer the latest.
- **A snapshot that no longer exists is an error.**
  The provider never replaces it with a newer one.

**The version a run reads moves at three moments, and at no other:**

- **A refresh** ([below](#refresh)).
- **A launch,** when the instance the run starts with is at another version.
  The agent may have merged without refreshing.
  B07's `shared` mode can also fast-forward its checkout at launch, and `fresh` makes a new one at the latest version.
- **Joining an instance that already exists** at another version, which can happen when the grant shares it.
  The run takes the instance's version, and the instance stays as it is, because others are working in it.
  An agent that still needs the version it had names it on a read, or asks for another instance at that version.

The run that refreshes, launches or joins is told the old and new versions, so the agent can see what changed and which of its earlier reads to check.

## Refresh

A refresh is how an agent asks for the latest version.

**With nothing made yet,** the snapshot moves at once.

**With a checkout, the snapshot is the checkout's upstream baseline:** the newest version from upstream that it contains.
Reads that name no version come from that baseline, so refresh doesn't move them ahead of it:

1. Refresh fetches the latest version.
   It leaves the files, the branch and the snapshot as they are, since [reuse never resets](../workspaces/#modes-from-the-real-github-needs).
2. It answers that the files are still at the old version, that the new one is there to bring in, and how.
3. The agent brings it in, with a merge or rebase for git, and deals with any conflicts.
4. The agent refreshes again.
   The provider sees that the checkout now contains the new version, and moves the snapshot to it.

- **The provider reads the version from the checkout,** and doesn't take the agent's word for it.
  For git it is the newest upstream commit the checkout contains.
  It looks at each refresh and each launch.
- **An agent may merge without refreshing.**
  Reads then stay at the old version until the next refresh or launch.
  Each one names its version, so the difference shows.
- **A read never includes the agent's own edits.**
  When there is a checkout, the answer says so, because the files to work from are there.
- **A refresh is for everyone who shares the instance.**
  The others see the move in the version their next read names.
  An agent that wants a newer version for itself names it on a read, or asks for another instance.
- **Some instances can't be brought up to date in place.**
  Their provider refuses a refresh, and the agent asks for a new instance.

## Provisioning

The host chooses how an instance is made, from what each part declares:

- **the provider:** how the access reaches the run, and where the instance is made;
- **the executor:** whether it has a toolbelt and can resume;
- **the isolation:** what the running sandbox or container already allows.

| Strategy | Used when |
| --- | --- |
| While the run continues | The run can already reach it, through the toolbelt or at an address its isolation allows. |
| Park, provision, resume | It needs something new in the run's environment, and the executor can resume. |
| At launch | Neither of those is possible, or the operator hasn't turned on-demand on. This is the default, and what B07 does. |

- **The agent makes the same call whichever is used.**
  It is told how to reach the instance, or that its turn ends until the instance is ready.
- **Provisioning belongs to the instance, not to the call.**
  It can outlast a slow call, a turn or a daemon restart.
  It ends in an Event, ready or failed, which can reach a running agent or wake a parked one.
- **When an agent asked for the instance, a failure is an answer to it,** not a failed attempt.
  A run that didn't stop is told why, and a parked one resumes where it was and is told why.
  Either can carry on without the instance, or ask again.
- **At launch, a failure still fails the attempt,** as in [B07](../workspaces/#what-core-knows).
  The agent never starts without a workspace its binding said to make.
- **Provisioning never changes a running process's environment or policy.**
  Anything that needs to waits for a launch.

A checkout parks the run for that reason.
In tests, Claude Code didn't pick up project rules that appeared partway through a turn, but did after a resume.
In a Linux container, the run could write a `.git/config` held read-only once the host had changed it with `git config`.

Parking frees the run's compute only when the instance is made somewhere else.
A clone made on the machine the run will use needs that machine while it clones.

## Recovery

**A crash at any point leaves one instance or none, and never two.**
That includes a crash after an outside system has made something and before anything here has recorded it.

B07 [records a lease before anything is created](../workspaces/#the-contract), and a directory can then be found again by its path.
Something an outside API makes, such as a database branch, has no known address until the call answers.
So there is more to keep to:

1. The host gives the instance an ID and records it before it calls the provider.
   Every retry carries the same ID.
   A new ID is given only once the last instance is known to be gone, or never to have been made.
2. The provider passes the ID to the outside system, as an idempotency key or as a name or tag that it can look up.
3. After a crash, a timeout or a lost answer, the provider settles what happened to that ID before anything else is made.
   It repeats the call with the same key, or looks the ID up.

| The provider finds | What happens |
| --- | --- |
| The instance | It is recorded and used, or removed if its owner has ended. |
| Certainly nothing | It is made, with the same ID. |
| It can't tell | Nothing is made, and the provider looks again later. |

- **An unknown outcome is not a failure.**
  Calling it one would let the next ask make a second instance.
  Until it is settled, asks join it and it counts towards the grant's limit.
  If that takes too long, the agents that asked are told, and can carry on without it.
- **Finding nothing isn't always certain.**
  The first call may still be under way, or the outside system's list may lag behind it.
- **A key that expires is only good until then.**
  After that, the provider has to look the ID up.
- **A provider that can do neither doesn't meet the contract,** and can't offer an access that makes something.
- **Removal is settled the same way.**
  It is repeated until the provider confirms that nothing is left under the ID.

## Observability

**The host records every ask for an instance, and the life of each one.**
Every ask goes through the host, so an installed provider gets the same records as a bundled one.

| What | Recorded |
| --- | --- |
| Asks | The result of each: a new instance, one that already existed, one that was already being made, a refusal or a failure. |
| Time | From the ask until the run can use the instance, and how much of that the provider took. |
| Failures | A fixed code, and the provider's step that failed. |
| Instances | How many are being made, active, retained or of unknown outcome, and how long each lasts. |
| Cleanup | Removals that failed and will be retried, and orphans, which are instances whose owner is gone or that no record covers. |
| Cost | What the provider reports, as money or in units of its own, such as machine minutes. |

- **A run leads to its instances, and an instance to its runs.**
  Each record names both, so a shared instance shows which run had it made and which joined.
  An instance's history carries on after the run that asked for it has ended.
- **Metrics are split by provider, access, strategy and result.**
  They never name an instance, because [no metric carries an identifier](../observability-history/#export-pipeline).
- **The provider adds only what it alone knows:** its steps, its costs and the orphans it finds.
- **A cost belongs to the instance.**
  It isn't divided between the Works that share one.
  When a provider reports none, the cost is shown as unknown and never as zero.
  Like an executor's, it is the provider's own figure and may not be what anyone is billed.
- **Doctor names what needs a person:** a cleanup that keeps failing, an outcome that stays unknown, and an orphan that couldn't be removed or was kept because it holds unsaved work.

## Checking it

The shared conformance suite covers what a provider and a host must keep to, each with a negative control:

- a run without the access is refused, and the provider is never called;
- asks at the same time for one instance make one, and are recorded as one made and the rest joined;
- accesses share an instance when the provider says so, and otherwise don't;
- a host killed after an instance is made, and before it is recorded, recovers to exactly one, as counted by a stand-in for the outside system;
- when the provider can't tell whether an instance was made, no other is made;
- a missing snapshot is an error;
- a refresh leaves an instance's files alone;
- joining an instance at another version leaves the instance alone, and the answer gives both versions;
- a provider that isn't Git passes, with an instance made while the run continues.

## What this doesn't decide

- The names of the operations, config fields, records and metrics.
- Whether a cost a provider reports counts towards a Work's budget.
- Whether clones share a [cache of the repository](https://github.com/open-conduit/open-conduit/issues/1299), which would be the Git provider's own business.
  [B13](../site-stores/) later decided it.
