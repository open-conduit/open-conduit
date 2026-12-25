# How this project reviews PRs

## Before you approve

- **Check the issue's "Done when".** Each line is shown by a test in the diff, by what the PR says was run and seen, or by a follow-up issue held until the PR merges. A line that is none of these is a P2: name the line.
- **A push that answers your finding is new code.** Review everything it adds as you would on a first turn, not only whether it answers you, and say in the review what else it added. A new field or method in a public contract, a new setting, a cache, or a change to what an existing config does gets the principles again.

## Docs

The project's rule for docs:

> Most changes need no docs edit. Edit a doc only when a user or operator must do something differently, or your change makes a sentence false. Put reasons in a comment beside the code, and what changed in the PR. Don't document routes, config, pages or tests that the code already shows.
>
> An accepted decision record is history. Don't edit it for a later change. Write a new one, and link to it from the old.

Hold a PR to it in both directions:

- Don't ask for a docs edit unless a user or operator must do something differently, or the change makes a sentence in a doc false. When you do ask, name what they must do or quote the sentence.
- When a PR adds docs the rule says to leave out, or edits an accepted decision record for a later change, ask for that part to be taken out.
