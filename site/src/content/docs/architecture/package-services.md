---
title: "Services between packages, and who a call is for"
description: "Decision B14: one package can use a named service of another only where config grants it, and every call says which people it is for, so an agent can be given only what the person asking may see."
---

This page records decision B14: how one extension package uses what another offers, and how a call carries the people it is made for.
It adds to [B08](../extension-protocol/), under which packages share only Events, correlation keys and public state.

It was decided before any of it was built, in [issue 1985](https://github.com/open-conduit/open-conduit/issues/1985).
Until a part is built, B08 describes what Open Conduit does.

## Why

An agent is more useful when it can search what an organisation knows.
That knowledge is in services other packages already connect to, such as GitHub, Linear and Slack.
A search package can't reach it without a connector and a credential of its own for each one, because no package may ask another for anything.

Much of that knowledge is also private to some people.
An agent in Slack answers whoever writes to it.
If it searches with one authority for everybody, anyone who can write to it can read whatever it can find.

So there are two principles:

- **A package uses another's service only where the operator has granted that use.**
- **A call says who it is for, and what isn't theirs to see isn't given.**

Both are in the contract from the first version.
A service that began without the second would have to be replaced to add it, along with every package that offered it.

## The model

- A **service** is a small, named set of methods, such as listing documents or making embeddings.
- A **provider** is a package that offers one, and a **consumer** is a package that uses one.
- A **grant** is the operator's config that lets one consumer use one provider's service in a scope.
- The **people a call is for** are those who will be given the answer.

The host carries the call and checks the grant.
It doesn't know what any service does, and the core still knows nothing about documents, search or models.

## Services

**A service is granted, never found.**

- A package's manifest lists the services it offers and those it uses, and the operator sees both at install.
- That alone allows nothing.
  A consumer's entry names the provider's entry or connection it uses, and the scope's `authorization` must allow the service.
- Config check refuses a use that isn't granted, a provider that isn't there and packages that use each other in a circle.
- The host checks the grant again on every call, so removing it takes effect at once.
- A consumer can't list the services or packages it wasn't granted.

**A service is not a way to reach the rest of a package.**

- It has only the methods its contract names.
  There is no method that runs an operation by name or passes on an arbitrary request.
- An agent can't call a service, and a package can't call another's toolbelt operation through one.

**Contracts are versioned.**

- A service is named with its owner and version, such as `knowledge.documents.v1`.
  The owner is the package that defined it, and any package may offer it.
- Its requests and answers have a published schema, and the host refuses a message that doesn't match.
- A breaking change is a new version.
  A provider may offer several, and config check refuses a pair with none in common.
- Each service has a shared conformance suite with a negative control for each rule that protects something.

**Authority is never passed on.**

- A provider acts with its own connection, the one the grant names, and never with the consumer's.
- A consumer gets the answer and nothing else.
  No credential crosses in either direction.
- Being granted a service says nothing about what its provider may use.
  A provider that needs another service has a grant of its own for it, which the operator wrote.
- The people a call is for go with it through every further call.
  A package on the way can't remove or replace any of them.
- The number of calls that may follow from one is small and fixed.

**Every call can be seen.**

- The host records the consumer, provider, service, version, method, scope, result and time taken, and the people it was for.
  A call made for a run also names its Work and Execution, so it is in that run's history.
- The record never holds the request or the answer.
- Calls have limits on time, size and how many run at once.
  A provider reports what a call cost, when it knows.

**This guards against mistakes, not against a hostile package.**
Packages aren't sandboxed ([trust model](../extension-protocol/#runtime-trust-model-and-schema-evolution)), so one that means harm doesn't need a service to do it.
The grant is enforced as though it were a security boundary, as [permissions](../extension-protocol/#permissions) are.

## Who a call is for

**The host says who a call is for, and the agent never does.**
An operation's input can't name them.
A message that says "I'm asking for Ana" is only text.

- **The source names its author.**
  The package that observed a message says which of its own people wrote it, by an ID the service has checked.
  The rule is the one for [who asked for the Work](../extension-protocol/#work-display-and-wait-descriptions): it can name nobody else's people.
- **A source that can't be sure names nobody.**
  An email whose sender wasn't verified is an example.
- **`requested_by` isn't enough.**
  It names whoever began the Work, for budgets, and stays the same when somebody else writes in the same thread.

**A call can be for several people, and each of them must be allowed.**
Someone being added can only reduce what is given.

**A call can be for nobody.**
A scheduled job has no person, and neither does a package that is indexing.
Nothing restricted is given to an agent whose call is for nobody.

### Shared conversations

The person who asks isn't the only one who reads the answer.
In a channel, everyone there does.

- **In a private conversation,** such as a direct message, a call is for the person in it.
- **In a shared one,** an agent is given only what is open to everyone the grant covers.
  It can say that it may find more if asked privately.
- **An operator can choose otherwise,** and have a shared conversation answered by what the asker may see.
  Whether that is acceptable is their policy, not ours.

The source says whether a conversation is private, because only it knows who can read it.
One that doesn't say is shared.

### When somebody else joins

An agent remembers what it was given.
If it searched for Ana and then answers Ben, Ben can ask about what it found.

**What a run was given for some people is never carried into a turn that is also for someone else.**

- A message from a new person isn't put into a turn that has been given anything restricted.
  It waits for the next one.
- That turn starts without the earlier session, or anything else the run could have kept, such as its notes and files.
  It can read the conversation again, since the new person can too.

Child Work is for the same people as the Work that asked for it.

### One person in several services

Slack knows Ana as `slack:U0123ABCD` and GitHub knows her as `github:ana`.
Nothing links the two today.

- **A link is a fact that the operator or an identity provider supplies.**
  It is a service like any other, so a company's own directory can offer it.
- **It is never guessed from a name,** or taken from what a person or an agent says.
- **Without a link, a person has no access** to anything restricted in the other service.

## Searching what only some people may see

This is how the documents service and a search package use the rules above.

1. **Indexing is for nobody.**
   The provider lists its documents with its own connection.
   With each one it says whether it is open to everyone the grant covers, restricted, or that it can't tell.
2. **A document it can't tell about is left out,** unless the operator has said in config that everyone the grant covers may read that source.
3. **A search finds candidates, then asks the provider about the restricted ones:** may these people read these documents now?
   Only those it says yes to are returned.
   Reading a whole document asks again.
4. **Any other answer is no.**
   That includes an error, a timeout and a person with no link.

- **The service that owns a document decides who may read it.**
  The index may keep a copy of its permissions to narrow a search, but never to allow one.
  A copy goes out of date when someone leaves a team.
- **A provider may remember an answer for a few minutes at most,** and says for how long.
  That is the longest that access can outlast its removal.
- **The agent isn't told that something was held back.**
  Knowing that a document exists can be a leak in itself.
  The run's history has how many were, for the operator.
- **A report of questions that found nothing** never says that a restricted document would have answered one.

## What this doesn't protect

- **What an agent does with what it was given.**
  An agent that may search private documents and also post in public could post one there.
  Don't grant a binding both.
- **Run history.**
  A transcript holds what the agent was given, so anyone who may read a scope's runs can read it.
- **The embedding provider.**
  It is sent the text of everything that is indexed, restricted or not.
- **The search package itself.**
  It holds the whole index and does the checking.
  The host can't check for it without knowing what a document is, so the shared suite does.

## Order of building

The contract has all of this from its first version, and a part that isn't built refuses.

1. **Services and grants,** with the people a call is for in every message.
   Until sources name authors, every call is for nobody, so only open documents are found.
2. **The first documents provider,** which answers what is open, what is restricted and what it can't tell.
   An operator must say outright that a source is open to everyone the grant covers.
   No source becomes open by leaving something out.
3. **Authors and private conversations,** from Slack first.
4. **Links between services,** and the provider's check of who may read a document.

No restricted document reaches an agent before step 4.

## Checking it

The shared suites cover these, each with a negative control:

- a use that isn't granted is refused, and the provider is never called;
- a message that doesn't match the contract's schema is refused;
- a provider that calls a further service without a grant of its own is refused;
- a package on the way that drops a person from a call is refused;
- an agent that names a person in an operation's input changes nothing;
- with two people on a call, a document only one may read isn't returned;
- a provider that errors or doesn't answer gives no restricted document;
- a document is no longer returned once access to it is removed and the stated time has passed;
- after a new person joins, their turn has nothing the earlier session was given;
- every call is in the record, and none of its content is.

## What this doesn't decide

- The names of the manifest and config fields, methods and records.
- How a package stores an index.
  That needs a decision of its own.
- How much of a run besides its session has to be cleared when a new person joins, for an agent with a workspace.
  Until that is settled, such a binding can't be given restricted documents.
