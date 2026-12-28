---
title: "Who an answer is for, and what they may see"
description: "Decision B15: every call says whether it is for named people, a shared conversation, someone unidentified, unattended Work or a package's own upkeep, and an agent is given only what those people may see."
---

This page records decision B15: how Open Conduit knows who an agent is answering, and how that limits what the agent is given and what it keeps.
It uses the services of [B14](../package-services/), which carry what a call is for from their first version.

It was decided before any of it was built, in [issue 1985](https://github.com/open-conduit/open-conduit/issues/1985).
Until all of it is built, no agent is given a restricted document.

## Why

Much of what an organisation knows is private to some of its people.
An agent in Slack answers whoever writes to it.
If it searches with one authority for everybody, anyone who can write to it can read whatever it can find.

So the principle is that **an agent is given only what the people it is answering may see, as the service that owns it says now.**

Whether something may be seen is never ours to decide.
The service that owns a document decides that, and the operator decides how widely an agent may speak.

## What a call is for

Every call is one of these kinds.
The host sets it, and there is no default.

| Kind | When | What it may be given |
| --- | --- | --- |
| **People** | The source has checked who is asking, and who will read the answer | What every one of them may see |
| **Shared** | People are asking where others can read the answer | What is open to everyone the grant covers |
| **Unidentified** | A person is asking, and the source can't say who. It says which: they are anonymous, or their identity couldn't be verified | What is open to everyone the grant covers |
| **Unattended** | No person asked, such as a scheduled job or an alert | What is open to everyone the grant covers |
| **Upkeep** | A package is working for itself, such as building an index. No agent is involved | Restricted documents too, to index and never to answer with |

**Three kinds are given the same today and are still kept apart.**
They mean different things in the record, and a provider or an operator may choose to give one of them less.

**Upkeep is separate by construction, not by care:**

- The methods that hand over restricted documents accept only upkeep, and are granted apart from the rest.
- The methods that answer a search never accept upkeep.
- A call made while a package is serving an agent takes that agent's kind.
  So an anonymous person's search can't become an upkeep call on the way.

**The agent never says who it is for.**
An operation's input can't name anyone.
A message that says "I'm asking for Ana" is only text.

### Who is asking

- **The source names the author of each message,** by an ID the service has checked.
  It can name only its own people, as for [who asked for the Work](../extension-protocol/#work-display-and-wait-descriptions).
- **A source that can't be sure says so.**
  An email whose sender wasn't verified is from someone unidentified, and never from the address it claims.
- **`requested_by` isn't enough.**
  It names whoever began the Work, for budgets, and stays the same when somebody else writes in the same thread.
- **A turn that takes in messages from several people is for all of them,** and each must be allowed.
  Adding someone can only reduce what is given.
- **Child Work is for the same people** as the Work that asked for it.

### One person in several services

Slack knows Ana as `slack:U0123ABCD` and GitHub knows her as `github:ana`.
Nothing links the two today.

- **A link is a fact that the operator or an identity provider supplies.**
  It is a service like any other, so a company's own directory can offer it.
- **It is never guessed from a name,** or taken from what a person or an agent says.
- **Without a link, a person has no access** to anything restricted in the other service.

## Who will read the answer

The person who asks isn't the only one who reads the answer.
In a channel, everyone there does.

**A conversation is shared unless its source names everyone who can read it.**

- Being called a direct message proves nothing.
  A group direct message has several readers, and some may be from another company.
- When the source names every reader, a call is for all of them, not only for whoever wrote.
  In a conversation between one person and the agent, that is one person.
- The source names them again for each turn, because people can be added.
- A source that can't name them all, or doesn't say, has a shared conversation.

**An operator can choose to answer a shared conversation by what the asker may see.**
How widely an agent may speak is their policy.
It is a setting for each entry, off unless they turn it on, and it discloses private information to whoever else can read the conversation.
So config check and doctor both warn while it is on, naming the entry and saying who may read what it finds.

## What a search returns

**Nothing stored in an index can allow a document.**
A document that was open when it was indexed may be private now.
So a search has these steps, whatever the index says:

1. It finds candidates.
2. It asks the provider about **every** one, open or restricted: may this document be given for this call, now?
3. It returns only those the provider says yes to.
   Any other answer is no, including an error, a timeout and a person with no link.

Reading a whole document asks again.

- **An index may keep a copy of permissions** to leave out what will be refused.
  That is the only use of it.
- **One thing takes the place of the question:** an operator's own statement in config that everyone the grant covers may read a source, such as a public website.
  It is their decision about the whole source, never something a provider or an index worked out.
- **A provider that can't tell who may read a document answers no.**
- **The agent isn't told that something was held back.**
  Knowing that a document exists can be a leak in itself.
  The run's history has how many were, for the operator.
- **A report of questions that found nothing** never says that a restricted document would have answered one.

## What an agent keeps

An agent remembers what it was given.
Checking each search isn't enough, because the passages stay in its session:

- Ana's access is removed, and tomorrow she carries on the same conversation.
- Ben joins Ana's thread and asks what the agent found.
- A document the agent read when it was open is made private.

One rule covers all three.
**Before each turn, everything a provider allowed that the run still holds is checked again, for the people that turn is for.**

- **Each answer comes with receipts.**
  A receipt names a document that was given and the provider that allowed it.
  The host keeps them with the Work, can't read them, and knows only whom to ask.
- **If every receipt is allowed, the session carries on.**
  Ben may be allowed everything Ana was.
- **If any isn't, the turn starts without the session.**
  Its handoff note, the answers kept for retries and anything else the run could have kept go too.
  The agent reads the conversation again and searches again.
  A provider that doesn't answer counts as a no, so the agent loses its memory rather than keeping what it shouldn't.
- **A message that arrives during a turn is checked for in the same way** before it is put in.
  If the check fails, it waits for the next turn.
- **What an operator has stated is open to everyone needs no receipt.**

## What removing access guarantees

| What | When it stops |
| --- | --- |
| New searches and reads | At once, or once a provider's remembered answer runs out. A provider may remember one for a few minutes at most, and says for how long |
| What the agent's session holds | When the next turn starts, or the next message is put into a running one, within the same few minutes |
| A turn already running | When it ends. It keeps what it has been given, for no longer than [the time limit of a turn](../../reference/config/#settings) |
| What the agent has already said | Never. It is in the conversation, and the agent may read it there again |
| Transcripts and run history | When they are deleted under the operator's retention settings |

## What this doesn't protect

- **What an agent does with what it was given.**
  An agent that may search private documents and also post in public could post one there.
  Don't grant a binding both.
- **Run history.**
  A transcript holds what the agent was given, so anyone who may read a scope's runs can read it.
- **Text that has been taken out of a document.**
  An index holds a document as it was, until it is indexed again.
  The check is on the document, so somebody who may read it may be given a passage that is no longer in it.
  Every result says when it was indexed.
- **The embedding provider.**
  It is sent the text of everything that is indexed, restricted or not.
- **The search package itself.**
  It holds the whole index and does the checking.
  The host can't check for it without knowing what a document is, so the shared suite does.

## Order of building

The contract has all of this from its first version, and a part that isn't built refuses.

1. **Every call says what it is for,** with the first services.
   Until sources name authors, a person's question is from someone unidentified.
2. **Sources an operator has stated are open.**
   No source becomes open by leaving something out.
3. **Authors and readers,** from Slack first.
4. **Links, the check at each search, and receipts.**
   These come together, and no restricted document reaches an agent before all three.

## Checking it

The shared suites cover these, each with a negative control:

- an agent that names a person in an operation's input changes nothing;
- each kind of call is told apart in what the provider receives, and one with no kind is refused;
- a search for someone anonymous or unverified can't reach a method that is for upkeep;
- with two people on a call, a document only one may read isn't returned;
- a group direct message whose readers the source doesn't name is shared;
- **a document that was open when it was indexed, and is restricted now, isn't returned,** though the index still says it is open;
- a provider that errors or doesn't answer gives no document;
- a document isn't returned once access to it is removed and the stated time has passed;
- after a person's access is removed, their next turn in the same conversation has nothing that access gave the session;
- after someone new joins, their turn has nothing they may not see, and keeps the session when they may see it all;
- a shared conversation answered by what the asker may see is warned about.

## What this doesn't decide

- The names of the config fields, methods and records.
- How an agent's files are cleared when it has a workspace.
  Until that is settled, a binding with one can't be given restricted documents.
- Whether an operator may name a person for a scheduled job to run for.
