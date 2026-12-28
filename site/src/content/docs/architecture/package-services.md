---
title: "Services between packages"
description: "Decision B14: one package can use a named, versioned service of another only where config grants it, every call is recorded, and no authority is passed on."
---

This page records decision B14: how one extension package uses what another offers.
It adds to [B08](../extension-protocol/), under which packages share only Events, correlation keys and public state.
[B15](../requester-access/) decides who a call is for, and what they may be given.

It was decided before any of it was built, in [issue 1985](https://github.com/open-conduit/open-conduit/issues/1985).
Until a part is built, B08 describes what Open Conduit does.

## Why

An agent is more useful when it can search what an organisation knows.
That knowledge is in services other packages already connect to, such as GitHub, Linear and Slack.
A search package can't reach it without a connector and a credential of its own for each one, because no package may ask another for anything.

Search isn't the only case.
A package that already talks to a model provider could make embeddings for others.

The risk is a second, hidden way for packages to reach everything.
So the principle is that **a package uses another's service only where the operator has granted that use, and the grant gives it nothing else.**

## The model

- A **service** is a small, named set of methods, such as making embeddings or listing documents.
- A **provider** is a package that offers one, and a **consumer** is a package that uses one.
- A **grant** is the operator's config that lets one consumer use one provider's service in a scope.

The host carries the call and checks the grant.
It doesn't know what any service does, and the core still knows nothing about documents, search or models.

## Grants

- **A package's manifest lists the services it offers and those it uses,** and the operator sees both at install.
  That alone allows nothing.
- **Config names both sides.**
  A consumer's entry names the provider's entry or connection it uses, and the scope's `authorization` must allow the service.
- **Config check refuses** a use that isn't granted, a provider that isn't there and packages that use each other in a circle.
- **The host checks the grant again on every call,** so removing it takes effect at once.
- **A consumer can't list** the services or packages it wasn't granted.
- **Methods can be granted apart.**
  A contract may split its methods into named groups, such as reading documents to index them and checking who may read one.
  Granting one group doesn't grant another.

## Contracts

- **A service has only the methods its contract names.**
  There is no method that runs an operation by name or passes on an arbitrary request.
- **An agent can't call a service,** and a package can't call another's toolbelt operation through one.
- **A contract is named with its owner and version,** such as `knowledge.documents.v1`.
  The owner is the package that defined it, and any package may offer it.
- **Its requests and answers have a published schema,** and the host refuses a message that doesn't match.
- **A breaking change is a new version.**
  A provider may offer several, and config check refuses a pair with none in common.
- **Each has a shared conformance suite,** with a negative control for each rule that protects something.

## Authority

**Authority is never passed on.**

- A provider acts with its own connection, the one the grant names, and never with the consumer's.
- A consumer gets the answer and nothing else.
  No credential crosses in either direction.
- Being granted a service says nothing about what its provider may use.
  A provider that needs another service has a grant of its own for it, which the operator wrote.
- The number of calls that may follow from one is small and fixed.

**Every call says what it is for.**

- The host sets this, from what the calling package is serving.
  [B15](../requester-access/#what-a-call-is-for) lists the kinds.
- It is required in every call from the first version, even where the service has no use for it, as embeddings don't.
  A call without it is refused.
- Each method says which kinds it accepts, and the host refuses any other before it calls the provider.
- It goes unchanged through every further call.

## Records and limits

- **The host records every call:** the consumer, provider, service, version, method, scope, what it was for, result and time taken.
  A call made for a run also names its Work and Execution, so it is in that run's history.
- **The record never holds the request or the answer.**
- **Calls have limits** on time, size and how many run at once.
- **A provider reports what a call cost,** when it knows.

## What this doesn't protect

**This guards against mistakes, not against a hostile package.**
Packages aren't sandboxed ([trust model](../extension-protocol/#runtime-trust-model-and-schema-evolution)), so one that means harm doesn't need a service to do it.
The grant is enforced as though it were a security boundary, as [permissions](../extension-protocol/#permissions) are.

## Checking it

The shared suites cover these, each with a negative control:

- a use that isn't granted is refused, and the provider is never called;
- a grant that is removed stops the next call;
- a message that doesn't match the contract's schema is refused;
- a call that doesn't say what it is for, or says a kind its method doesn't accept, is refused;
- a provider that calls a further service without a grant of its own is refused;
- a package that changes what a call is for on the way is refused;
- every call is in the record, and none of its content is.

## What this doesn't decide

- The names of the manifest and config fields, methods and records.
- How a package stores something large, such as an index.
  That needs a decision of its own.
