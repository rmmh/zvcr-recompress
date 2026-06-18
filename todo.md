# TODO

Ratio is at **0.5128** (geometric mean, `-percent 5`; was 0.5196 before the
nCand split). See `CLAUDE.md` for how to measure/verify any of these.

## Ratio ideas

- [ ] **A 5th split for the nCand=0 bucket.** agr=2/nCand=0 is 12% of residuals
      and nearly flat (p0~0.49). nCand doesn't help there (no candidates); try
      splitting that bucket by solidity (how many of the 6 neighbors are
      in-palette/non-air) or by the prediction mode.
- [ ] **Retune the per-(agr,nCand) profile tails.** Heads are now measured; the
      geometric tail beyond the head is extrapolated from the last two entries.
      Could sweep, but tail mass is tiny so headroom is small.

## Speed ideas

- [ ] **Reduce per-residual O(K) cost.** The candidate map/unmap added an O(K) scan per
      residual (~7% of voxels). Profile and see if it's worth optimizing (e.g. small
      bitset for candidate membership, or skip the scan when nCand==0).

## Notes / dead ends (don't repeat)

- **Bumping ANS_M (4096 -> 8192/16384) hurts**, both before and after the nCand
  split (0.5128 -> 0.5130 at -percent 5). Finer precision helps the peaked head
  slightly but costs more on the many rare tail symbols pinned at freq=1
  (1/16384 < 1/4096), and the tail cost dominates. Don't retry.
- **Candidate reordering doesn't help.** Measured per-direction hit rates
  (D=0.775 best, W/N=0.756, diagonals ~0.70) and vote ordering (rank candidates
  by how many of the 6 neighbors share the value). For nCand>=2 the existing
  first-position candidate already wins 0.5276 of the time vs only 0.4955 for the
  most-voted one, so the fixed (w,n,d,nw,dw,dn) priority is already near-optimal.
- Adding match-coder contexts (mode->216, pred-air->48) **hurt** — counts reset per
  section so finer contexts never warm up. Wins came from residual modeling instead.
- Persisting context stats across a region conflicts with the empty-air fast path and
  the well-chosen `n1=16` prior already covers most warmup; not worth it.
