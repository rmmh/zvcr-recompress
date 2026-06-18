---
name: palette-order1-dead-end
description: Static top-K rank-context palette coding is a near dead end; adaptive order-1 is the real target
metadata:
  type: project
---

Re-measured the palette atom-stream order-1 idea (todo.md "context-model the atom
stream"), -percent 2, 10 regions. The earlier "few KB tables / ~0.5-1%" estimate was
WRONG: freq tables are **per region** (~353-atom dict, ~8.5k entries, ~94k atoms
each), so every context table ships ~10× in the sample.

Measured atom-stream ideal entropy + sparse-table cost (cells×2B): order-0
619+7=626KB; top-K=8 586KB; top-K=32 550KB; top-K=64 471+77=548KB; full order-1
444+113=557KB. All static variants land ~548-586KB — only ~6-12% off the atom stream
(~0.3% end-to-end) and fragile. Worse, order-1 structure lives in the *low-frequency*
contexts (block-state grammar), so top-K bucketing keeps the cheap-to-model frequent
contexts and discards the gain — wrong shape. **Don't build static rank context.**

Real win is **adaptive (table-free) order-1**: full order-1 entropy 444KB vs order-0
619KB = 28% off the atom stream (~0.8% end-to-end), but needs encoder+decoder to learn
per-context counts as they go (arbitrary-total rANS + forward-simulate-then-reverse-
encode). Deferred as complex but it's the right target. Block-stream work has a higher
ceiling — see [[blockstream-bit-breakdown]].
