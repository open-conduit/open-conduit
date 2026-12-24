---
title: "The core counts active time"
description: "Decision B11: the core measures how long an attempt's segments held a lease, so a budget can limit time whatever the executor."
---

This page records decision B11, which adds to the budgets in [B04](../runtime-semantics/#budgets).
B04 has the core count `turns` and `attempts`.
The core also counts `active_seconds`: the seconds an attempt's segments held a lease, without the time it was parked.
An executor can't report any of the three itself.
The rest of B04's budget rules haven't changed, and a budget still never ends a running turn.

## Why

Every other unit is what an executor reports on its result.
A budget on time that relied on those reports would miss an executor that reports no usage, and a turn that died before it returned a result.
The core already knows when each segment held its lease, so it can measure time the same way for every executor.
It still doesn't decide what counts as a cost.
