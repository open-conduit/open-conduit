# How this project reviews PRs

## What blocks a merge

Ask two questions of each finding before you grade it:

- Would it affect at least a plurality of real users?
- Would it materially affect trust in the project if someone found it who knew how early it is?

Then:

- **Either:** grade it P1 or P2. These always meet one of them: a security problem with a real route in, lost work or data, and anything that breaks installing or a first run.
- **Neither:** it is a note, whatever grade the guidelines would give it. Put it in one line of the review's body, without a grade. It doesn't hold back your approval, and it needs no follow-up issue.

When a finding that meets one of them belongs outside the PR, ask for a follow-up issue on the backlog, where a maintainer considers it before anyone builds it.

A "Done when" line that CI could show and nothing does (below) is still a P2: it asks whether the PR did its own job.

## Before you approve

- **Check the issue's "Done when".** Each line is shown by a test in the diff, or by what the PR says was run and seen. A line that only a real service could show needs no more than a mention under **Not shown yet**: never ask for an issue to check it later. A line CI could show and nothing does is a P2: name the line.
- **A push that answers your finding is new code.** Review everything it adds as you would on a first turn, not only whether it answers you, and say in the review what else it added. A new field or method in a public contract, a new setting, a cache, or a change to what an existing config does gets the principles again.

## Docs

The project's rule for docs:

> Most changes need no docs edit. Edit a doc only when a user or operator must do something differently, or your change makes a sentence false. Put reasons in a comment beside the code, and what changed in the PR. Don't document routes, config, pages or tests that the code already shows.
>
> An accepted decision record is history. Don't edit it for a later change. Write a new one, and link to it from the old.

Hold a PR to it in both directions:

- Don't ask for a docs edit unless a user or operator must do something differently, or the change makes a sentence in a doc false. When you do ask, name what they must do or quote the sentence.
- When a PR adds docs the rule says to leave out, or edits an accepted decision record for a later change, ask for that part to be taken out.
