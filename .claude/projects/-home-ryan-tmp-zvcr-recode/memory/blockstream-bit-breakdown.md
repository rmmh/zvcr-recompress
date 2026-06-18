---
name: blockstream-bit-breakdown
description: Where bits go inside the pred3d block stream (match coder vs residual), measured -percent 2
metadata:
  type: project
---

Measured ideal-bit breakdown of the pred3d block stream (the 94% category), via
temporary `resbits` instrumentation in the encode pass of `EncodeSection3DPredRegion`
(`3dpred.go`), `-percent 2`. Total ~17.2 MB ideal ANS bits:

- **mismatch flag: 8477 KB (49%)** — 2.27 b × 29.9M mismatches (signaling the 7.89% surprise voxels)
- match flag: 4332 KB (25%) — 0.01 b × 349M matches
- tail residual (value not a causal candidate): 3238 KB (19%) — 4.11 b × 6.46M
- candidate-hit residual: 1198 KB (7%) — 0.42 b × 23.4M

**Reframe:** the binary match coder (both flags) is **74%** of the block stream; the
residual coder — where every past ratio win came from — is only **26%**. The single
biggest lever is the match/no-match decision, not residual symbol modeling. Attack it
by sharpening the match coder's context for feature regions (mismatches cluster:
ore veins, foliage, structure surfaces) or by raising the predictor's match rate.

ACTED ON (commit 5e74732, 0.5087 -> 0.5051 at -percent 5): added a 2-level
mismatch-clustering context bit to the match coder + a high-mismatch warmup prior
(`initMatchPriors`). The prior is essential — without it the split regresses, since
fresh per-section cluster contexts start cold. Still open: the 19% tail residual
(extend causal candidate set) and raising the 92.11% match rate.

Match rate is 92.11%. Mode mix: Majority 46%, DC 13%, West 9%, North 7%, rest <8%.
See [[palette-order1-dead-end]] for the parallel palette finding.
