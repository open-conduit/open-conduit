---
title: "Resource grants, snapshots and access"
description: "Decision B12: a run is granted a resource without it having to be made first, sees one version of it until it asks for a newer one, and reaches it in the ways its grant lists."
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

| Resource | Access | Makes an instance | Reached through |
| --- | --- | --- | --- |
| Repository | Read and search files | No | The toolbelt |
| Repository | Checkout | Yes | The run's environment |
| Database branch | Connect to it | Yes | A handle from the toolbelt, or a host proxy |
| Browser session | Drive it | Yes | The toolbelt |
| Remote machine | Run commands on it | Yes | The toolbelt |
| Remote machine | Run the agent on it | Yes | The run's environment |

The provider defines its accesses, its instances and its versions.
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

- An instance is identified by its resource, who it belongs to and its name, and never by the call that asked for it.
- An ask without a name always means the same, default instance.
- Asks for one instance at the same time join: the provider makes one, and every caller gets its answer.
  That includes a failure. The next ask after a failure tries again.
- An agent gets a second instance only by naming one, up to the limit in the grant.
  The limit is one unless the operator raises it.

**The grant says who an instance belongs to:**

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
  Until an instance is made, the Work holds the snapshot.
  File reads, the project's rules and then the checkout all come from it, so what an agent worked out from its reads still holds in the checkout.
- **Several versions can be in use at once.**
  Each instance has its own snapshot, and a read can name another version without moving anything.
- **Every read says which version it came from.**
- **Questions about now are never answered from a snapshot:** the latest commits, the branches, the open pull requests.
  The run is told when its snapshot is no longer the latest.
- **A snapshot that no longer exists is an error.**
  The provider never replaces it with a newer one.

## Refresh

Only an explicit refresh moves a snapshot.
It answers with the old and new versions, so the agent can see what changed between them.

**With nothing made yet,** the snapshot moves at once.

**With a checkout, the snapshot follows the files.**
Reads that name no version must match what is on disk, so refresh doesn't move them ahead of it:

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
- **A failure is an answer to the agent,** not a failed attempt.
- **Provisioning never changes a running process's environment or policy.**
  Anything that needs to waits for a launch.

A checkout parks the run for that reason.
In tests, Claude Code didn't pick up project rules that appeared partway through a turn, but did after a resume.
In a Linux container, the run could write a `.git/config` held read-only once the host had changed it with `git config`.

Parking frees the run's compute only when the instance is made somewhere else.
A clone made on the machine the run will use needs that machine while it clones.

## Checking it

The shared conformance suite covers what a provider and a host must keep to, each with a negative control:

- a run without the access is refused, and the provider is never called;
- asks at the same time for one instance make one;
- a missing snapshot is an error;
- a refresh leaves an instance's files alone;
- a provider that isn't Git passes, with an instance made while the run continues.

## What this doesn't decide

- The names of the operations and config fields.
- Whether clones share a [cache of the repository](https://github.com/open-conduit/open-conduit/issues/1299), which would be the Git provider's own business.
