# TODO

Ratio is at **0.5231** (geometric mean, `-percent 2`). See `CLAUDE.md` for how to
measure/verify any of these.

## Ratio ideas

- [ ] **Retune per-agreement residual tails/heads.** Tail ratios (0.82/0.77/0.66 in
      `residualTailRatios`) and the profile heads were eyeballed from one measurement;
      sweep them for a bit more.
- [ ] **Bump ANS precision (`ANS_M` 4096 → 16384).** At K~300 the min-freq-1 floor
      steals ~6% of mass from symbol 0. Higher precision cuts that quantization loss
      across the board. Touches the rANS core — verify carefully.
- [ ] **A 4th residual context split** (agreement×solidity, or `nCand`), now that
      per-agreement clearly pays.

## Speed ideas

- [ ] **Reduce per-residual O(K) cost.** The candidate map/unmap added an O(K) scan per
      residual (~7% of voxels). Profile and see if it's worth optimizing (e.g. small
      bitset for candidate membership, or skip the scan when nCand==0).

## Notes / dead ends (don't repeat)

- Adding match-coder contexts (mode→216, pred-air→48) **hurt** — counts reset per
  section so finer contexts never warm up. Wins came from residual modeling instead.
- Persisting context stats across a region conflicts with the empty-air fast path and
  the well-chosen `n1=16` prior already covers most warmup; not worth it.
