---
title: "What a site keeps between runs"
description: "Decision B13: a container provider can keep storage its runs can't reach, and the Git provider keeps a copy of each repository there that a run is given only once the remote has let it in."
---

This page records decision B13: where something fetched for one run is kept for the next, and what a run must show before it is given any.
It adds to [B07](../workspaces/), whose workspaces at a site are made there from nothing, and [B09](../sandboxes/), whose container providers say where that is.

## Why

Each new Work cloned its repository from the remote.
For `git/git` that took 40 seconds with one CPU, and most of it went on indexing the history, not on downloading it.

On one busy installation, 99% of new Works over 59 days were on a repository an earlier Work had already used, and 97% started within a day of that one.
So a copy would nearly always be used, if it was still there.
Where each run has a machine of its own, a copy on that machine never is.

Two things rule out a directory at the site:

- **A run could change it.**
  A command at a site runs within the launch's boundary, so what one run can fill, another can poison.
- **It can go with the machine.**

So the storage is the container provider's to keep, wherever it keeps it.

## The store

A container provider may keep a **store** for its placements.
A placement names the one it reaches, and two that name the same one share it.

- **A command in the store runs apart from every run.**
  No run, and no command at the site, reads or changes what a store holds or a command running there.
  Nothing a run wrote reaches such a command either: its home is an empty directory of its own.
- **Only its output leaves.**
  What it writes to its standard output is the input of an ordinary command at the site.
  Nothing goes the other way.
  The two may run at once, as the ends of a pipe, so that many hand-overs together need no room of their own.
- **It signs in as the run does.**
  It has the run's toolbelt and environment layer, so what it fetches is fetched as the run would.
  It is therefore only for an acquisition, and never for a site resolved later.
- **The host says whose it is.**
  Each key is made the installation's, the scope's and the resource provider's own.
  A copy is never shared between scopes.
- **The container provider owns the space.**
  It decides how long a key is kept and how much is.
  It may clear one that no command is using, whole, at any time.
- **It only saves time.**
  Without a store, or when anything goes wrong with one, a resource provider makes the resource as it would have.

A provider that can't hold these for a placement names no store there.
`conformance.CheckContainerStore` checks one.

Neither provider learns the other's business, as with a site: the container provider doesn't know it is keeping a repository, nor the resource provider where.

## The Git provider's copy

The provider keeps an indexed copy of a repository, one for each URL, base branch and `clone_filter`.
A new clone at the site starts from the copy's packs and fetches the rest from the remote, so it has the latest commits and can't be told from a clone made without one.
Its objects are its own, copied, as in [B07](../workspaces/#clone-workspaces).

**The copy holds the base branch alone.**
A run is given it only once the remote, asked with the run's own sign-in, has shown it that branch at a commit every kept commit leads to.
That one check settles three things:

| | |
| --- | --- |
| Access | A run the remote refuses is given nothing. Nor is it given another branch it might not be allowed to see. |
| What the remote dropped | When the branch's history is rewritten, the copy goes and is made again. |
| A remote that lied | A run's environment could point git at another repository under the same URL. A commit's name is made from what it holds, so what that filled can't pass for the real branch. |

The other branches are fetched each time.
For `git/git` the base branch alone is all but about 1% of the objects.

**Its sign-in must come from the run.**
Only `https` and `http` repositories are copied.
Git reaches the others with a key or a file permission of the account it runs as, which says nothing about the run.

**One run fills it.**
Others that want the same copy wait for that one, then ask for it with their own sign-in.
A copy that couldn't be filled is left alone for an hour.

**A partial clone gets a partial copy,** which leaves out the same objects but has the files of the newest commit.
Runs don't read missing objects from a store as they need them: that would be a way into it from a run.

**A damaged copy is noticed.**
Git exits with 0 when it can't read a file for a checkout from a damaged pack.
So each pack's checksum is compared with its index's before the copy is given, and a clone made from it must have every file.
Otherwise the copy goes, and the clone is made without it.

**A full disk comes first.**
The copy isn't filled on a disk past its [share](../workspaces/#disk-safety-and-the-spare-workspace-sweep), and one on the disk a clone has no room on is removed before the clone is refused.

## What it saves

With one CPU:

| | From the remote | From the copy |
| --- | --- | --- |
| `git/git`, over SSH | 40 s | 8 s |
| `grafana/grafana` with `blob:none`, 1,219 branches, the Git steps alone | 28 s | 13 s |

The first Work on a repository pays for the copy as well as its clone: 50 seconds for `git/git`.

## The SSH provider's store

Every run on a remote is one account there, so the store is a second account's, which the operator makes and the binding names (`store_user`).

- A command in the store reaches the toolbelt at paths of that account's own.
- What it writes reaches the run's account through a named pipe on the remote, which that account can read and not write, so none of it is on the disk but in the clone.
- A remote has no store when the two are one account, when runs there are root or could act as it (with `sudo` and no password, or through a group such as `docker`), or when its bindings name two store accounts.
  Nor has it one when any account but the store's and root can write the store account's home, a file in it, or a directory above it, or when the home holds a link: that is enough to put another store in this one's place.
  Doctor says why, and runs go ahead without one.
- A key nothing has used for 14 days is removed.

Runs that share an account can still read and change each other's clones there, as before.
The store keeps them only from changing what later runs are given.

## What this doesn't decide

- How a provider whose machines go with their runs keeps its store: on a volume, or in object storage it brings back before a command runs.
- Whether another resource provider, or setup's caches, use a store.
