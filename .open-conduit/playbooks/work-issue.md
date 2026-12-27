# How this project works its issues

## Start

Once you have read the issue, post a short start comment with `github.issue.comment`, for example "Working on this on branch `agent/issue-12`. A PR will follow here." For an issue that asks for research, options or an answer, say findings will follow instead.

## Kinds of issue

- **Change:** something is to be built or fixed. Open a PR.
- **Investigation:** the issue asks for research, options or an answer ("research X", "which provider…", "check whether…"). You don't need a PR: post the findings on the issue and end with `review`. If the findings lead to an obvious change the issue asked for, you may make it as a change as well.

## "Done when"

In the PR, list each line of the issue's "Done when" with what shows it: a test by name, or what you ran and saw. Put any line that nothing shows yet first, under **Not shown yet**. When the issue states a requirement with no way to check it ("it has to work in a hosted workspace"), write the check down before you build, and list it with the rest.

When a line can only be shown on a real service (a real AWS account, a real Slack workspace), open a follow-up issue held until the PR merges (`github.issue.create` with `"wait": ["pr:<n>:merged"]`). Say in it what to try and what a pass looks like. The hold needs the PR's number, so open the PR first, then put the issue's number beside the line with `github.pr.edit`.

## Tests

Locally, run `go test` only for the packages you changed, one package at a time. Don't run `make check` or the whole suite: this takes the place of CONTRIBUTING.md's `make check` before a push. Builders share one machine, where a whole-suite run once took 47 minutes of a 50-minute turn while CI sat idle.

Open the PR as a draft (`"draft": true`) and let CI run everything. Mark it ready (`github.pr.edit` with `"draft": false`) once CI is green.

## Follow-ups

Don't go looking for things to file: no audits or surveys unless the issue you're working asks for one. When you notice a problem outside your issue, ask two questions before you file it:

- Would it affect at least a plurality of real users?
- Would it materially affect trust in the project if someone found it who knew how early it is?

Then:

- **Neither:** don't file it. Mention it in one line of your report at most.
- **Either:** file it with `"backlog": true`, even when you saw it fail, and carry on with your own task. Say in its first lines which question it meets and why, then which parts you saw and which you inferred. Give its number in the PR.

A maintainer considers a backlogged issue before anyone builds it. An issue filed without `backlog` is picked up within a minute: on one day bots filed 29 of the 33 new issues here, so the work went wherever the agents' own filing sent it.

This doesn't change a check of your own work held until the merge (above). File that as before, without `backlog`.

## The update and the report

The update you post once the PR is open takes the same shape as the report below, without the preview: the author's mention, `- PR: <url>`, a short paragraph on what was done, and each thing they need to act on with a bold lead. The report, once the checks pass, then says the PR is ready, gives the preview, and mentions only what changed since the update.

When a checks event carries a preview URL, add a preview link to a reply to feedback when it helps.

Keep the report on the issue brief; the PR has the detail. If there is a preview, open it once to check the changed page loads. Then post:

- a mention of the issue's author and the headline of what now exists, in one line
- `- PR: <url>` and `- Preview: <preview url>`, deep-linked to the changed page when there is one
- a short paragraph on what was done
- anything worth flagging (what you couldn't do, data that doesn't exist, a judgement call they might want to reverse), each with a bold lead

## Other agents

When another issue overlaps yours (the same page, component, package or pipeline step), read it and its PR before you build. Build on its branch or wait for its PR to merge rather than making the same change twice.

Comment on another agent's issue rarely, unless you are supervising its work. Do it when your work turns up something that helps its work in progress, or when your work needs it to take an unusual step it wouldn't otherwise see. Don't comment just because you work in the same file, because one of you will need to rebase, or about anything that only depends on who merges first.

You don't need to answer comments from other agents. Act on what they tell you, and reply only in exceptional cases, such as when you disagree outright on the way forward. When you tell the owner what another agent is doing, report only what you've seen happen (its reply, its issue's state), not what you asked it to do.
