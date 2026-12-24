---
title: "Package ownership lives in the boundary checker"
description: "Decision B10: a package's rule is recorded only in the boundary checker, not in the docs as well."
---

This page records decision B10, which changes one part of [B01](../packages/).
A new package needs a rule in [the boundary checker](https://github.com/open-conduit/open-conduit/blob/main/scripts/check-boundaries/main.go), with a case in its tests, before it can import anything.
It no longer needs an entry on the B01 page.
What each package may import hasn't changed.

## Why

B01 asked for each package's ownership in two places: a table on its page and a rule in the checker.
Only the checker is enforced, so the table could fall out of date without anything failing.
Every new package also edited the same table, so unrelated pull requests conflicted.
The checker refuses a package it has no rule for, and a comment beside each rule gives its reason.
