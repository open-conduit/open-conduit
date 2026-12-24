# How this project reviews docs

The project's rule for docs:

> Most changes need no docs edit. Edit a doc only when a user or operator must do something differently, or your change makes a sentence false. Put reasons in a comment beside the code, and what changed in the PR. Don't document routes, config, pages or tests that the code already shows.
>
> An accepted decision record is history. Don't edit it for a later change. Write a new one, and link to it from the old.

Hold a PR to it in both directions:

- Don't ask for a docs edit unless a user or operator must do something differently, or the change makes a sentence in a doc false. When you do ask, name what they must do or quote the sentence.
- When a PR adds docs the rule says to leave out, or edits an accepted decision record for a later change, ask for that part to be taken out.
