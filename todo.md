# TODO

Ratio is at **0.5023** (geometric mean, `-percent 5`; was 0.5047 before M1
persisted the match counts across sections). See `CLAUDE.md` for how to
measure/verify any of these.

## Where the bits go (measured `-percent 2`, each category zstd-1'd separately)

The final output is `zstd-1(EncodeZVRegion buffer)`. Summed over the 2% sample,
compressing each component stream on its own (run `-debug breakdown`):

| category   | raw MB | zstd MB | zstd ratio | share of zstd |
|------------|-------:|--------:|-----------:|--------------:|
| blockSnap  | 29.94  | 19.64   | 0.656      | **94%**       |
| palette    |  2.05  |  0.90   | 0.437      | 4.3%          |
| biomeSnap  |  6.28  |  0.31   | 0.049      | 1.5%          |
| tileDelta  |  0.19  |  0.013  | —          | <0.1%         |
| states     |  0.17  |  0.009  | —          | <0.1%         |

Key facts:
- **blockSnap (94%) is mostly already at its entropy floor, but not entirely.**
  Splitting it: the ANS `PackedData` bytes (`snapPayload`) are 23.6MB raw → 19.19MB
  zstd (**0.813**), and the per-snapshot framing is the other ~6.3MB raw → ~0.45MB
  zstd. The payload only compresses to 0.813 (not ~1.0) because **231,874 of 328,509
  section payloads are byte-identical** (empty-air sky + other constant sections) and
  zstd dedupes them. The ~96.6k *unique* ANS bitstreams are the real floor.
- Per snapshot we emit timestamp(8) + datatype(1) + packedLength(8) + paletteIndex(4)
  + deltaCount(8) ≈ 21–29 bytes. timestamp is ~constant per region, packedLength is
  derivable, deltaCount is always 1 for v9 — all low-entropy, zstd already crushes
  the 6.3MB of it to ~0.45MB. Reclaimable but small post-zstd.
- **palette: only 910 distinct block-state IDs region-wide**, but stored as 941k raw
  uint16 atoms across 84,753 unique entries (~11 atoms each, peak size 8–9). Atoms
  are NOT sorted (425/84,753) and their order is index-significant for the block
  data. zstd-1 gets 0.437; our own dict + entropy coder should beat that.

## Ratio ideas (prioritized by measured, *zstd-resistant* headroom)

- [x] **Model the palette table — DONE (order-0 rANS, 0.5128 -> 0.5087).** `palcode.go`
      replaces the raw atom dump (v9+) with: a per-region atom dictionary ranked by
      descending frequency, an rANS stream of dict indices (order-0, global freq), and a
      separate rANS stream of per-entry lengths. A raw-fallback mode (byte-identical to
      the legacy layout) triggers when the atom or length alphabet exceeds ~4000 symbols,
      keeping arbitrarily-complex palettes lossless. Measured palette-only entropy at
      `-percent 2`: raw 2.05MB, zstd-1 ~0.437; order-0 rANS reached **0.361 of raw**.
      Still-open palette headroom (re-measured `-percent 2`, 10 regions — earlier
      "few KB tables / ~0.5-1%" estimate was WRONG, see below):
      - **Static top-K rank context is a near-dead end.** Freq tables are *per region*
        (~353-atom dict, ~8.5k entries, ~94k atoms each), so every added context table
        ships ~10× in the sample / ~500× in the full corpus. Measured atom-stream ideal
        entropy + sparse-table cost (cells × 2B): order-0 619KB+7KB=**626KB**; top-K=8
        586KB; top-K=32 550KB; top-K=64 471KB+77KB=**548KB**; full order-1
        444KB+113KB=**557KB**. Every static variant lands in a ~548-586KB band — only
        ~6-12% off the atom stream (~0.3% end-to-end) and fragile w.r.t. table coding.
        Worse, the order-1 structure lives in the *low-frequency* contexts (block-state
        grammar: each prev atom strongly predicts its successor), so top-K bucketing
        keeps the cheap-to-model frequent contexts and *discards* the gain — exactly the
        wrong shape. Don't build it.
      - **The real win is adaptive (table-free) order-1.** Full order-1 entropy is
        444KB vs order-0's 619KB — a 28% cut on the atom stream (~0.8% end-to-end) —
        but ONLY if no tables ship. Needs encoder+decoder to learn per-context counts as
        they go: an arbitrary-total rANS (or small adaptive range/binary coder) plus
        forward-simulate-then-reverse-encode. More code, but it's the only version that
        captures the 0.256 number. Deferred as complex but it's the right target.
      - Neighbor palettes overlap heavily; delta-coding each entry against a reference
        (prev entry / common base set) is another untried angle.
- [x] **Constant sections as bare palette refs — DONE (0.5051 -> 0.5047).** A section
      whose palette has one entry is fully determined by that length-1 atom, so the
      encoder now emits a datatype-10 snapshot with *empty* PackedData + the palette
      index and skips the match/residual coder; the decoder fills from `palette[0]`.
      The value lives only in the order-0 rANS palette stream instead of being re-stored
      per section. (A datatype-0 SingleValue variant was tried first and *regressed*
      0.5082 -> 0.5096 at -percent 2: storing the value inline broke zstd's cross-section
      dedup of the identical constant-section payloads. Don't reintroduce SingleValue.)
- [x] **Slim the per-snapshot container framing — TRIED, ratio-neutral, reverted.** Built
      a compact v9 block-section framing dropping deltaCount(8, always 1), timestamp(8,
      unused for block reconstruction), datatype byte(1, always 10) and the 8-byte
      packedLength (shrunk to a u32 word count) — ~21 raw bytes/section, ~441 raw KB at
      -percent 2. Post-zstd: **0.5076 -> 0.5075 at -percent 2, 0.5047 -> 0.5047 (no change)
      at -percent 5.** Confirms the caveat below: every dropped field is low-entropy
      (constant timestamp/deltaCount/datatype, RLE-friendly), so zstd was already crushing
      it to ~nothing. Not worth the format complexity / loss of block timestamps. The bits
      are in the ANS payload floor (~96.6k unique bitstreams), not the framing.
- [~] **Model structured features in the block stream (94%, the dominant + hardest).**
      Measured the ideal-bit breakdown of the block stream (`resbits` instrumentation,
      `-percent 2`, ~17.2MB total): **mismatch flag 49%**, match flag 25%, tail residual
      (value not a causal candidate) 19%, candidate-hit residual 7%. So the **binary
      match coder is 74%** of the block stream and the residual coder — where past wins
      came from — is only 26%. The lever is the match/no-match decision, not residual
      symbols.
      - [x] **Mismatch-clustering match context — DONE (0.5087 -> 0.5051 at -percent 5).**
            Added a 2-level context bit to the match coder: whether any of the three
            causal in-section neighbors was itself a mismatch (`clusterCtx`,
            reconstructible on decode). Mismatches cluster (ore veins, foliage, surfaces)
            so f0 is much higher there. **Crucial:** a fresh cluster context must be
            seeded with a high-mismatch prior (`initMatchPriors`, cluster=1 → n0=3,n1=9
            ~25% vs bulk n0=1,n1=16 ~6%) or the per-section warmup penalty makes it
            *regress*. Without the prior the same split lost ~0.5%. A finer 4-level count
            also regressed (contexts too sparse to warm up in 4096 voxels).
      - Still open: the 19% tail (6.46M values not among the 6 causal neighbors, 4.11
        b/ea). Extending the causal candidate set (sub-block DC, 2-below, second ring)
        would convert tail→cand-hit (~0.4 b/ea) but dilutes the cand profile — untested.
      - Still open: raise the predictor's match rate (currently 92.11%) with new modes
        or feature-specific predictors; every avoided mismatch saves ~2.3b flag + residual.
- [ ] **Biome modeling (1.5% / 310KB).** Biomes pass through as raw snapshots; zstd-1
      already gets 0.049, so ROI is low, but a small 4×4×4 predictor could help.

## Match-coding experiment menu

The binary match coder is **74% of the block stream** (mismatch 49% + match 25%), so
this is where the bits are. Current design (`3dpred.go`): per-voxel match/mismatch bit,
adaptive counts `n0/n1` per context, `f0 = f0Table[n0][n1]`, counts halved when
`n0+n1>128`, seeded by `initMatchPriors`. Context = `classifyContextAdaptive` (agreement
{0,1,2} × solidCtx{8} = 24) × `clusterCtx`{2} = **48 contexts**.

**The governing constraint:** counts reset per section (4096 voxels), so any *added*
context dimension must warm up inside one section or it regresses. This has killed
mode→216, pred-air→48, and a 4-level cluster count (see dead ends). The two things that
beat the constraint: (a) good per-context **priors** so a context is useful before it
adapts, and (b) **persisting counts across sections** so warmup happens once per region.
Idea **(M1) is the keystone** — it changes the cost/benefit of every other context idea.

### A. Make contexts warm up (attack the sparsity constraint)
- [x] **(M1) Persist `n0/n1` across sections in a region — DONE (0.5047 -> 0.5023 at
      -percent 5; 0.5076 -> 0.5051 at -percent 2).** The `n0/n1` count arrays are now
      allocated + `initMatchPriors`-seeded once per region (in the encode/decode loops in
      `zvcr.go`) and threaded through `EncodeSection3DPredRegion` /
      `DecodeSection3DPredRegion` (nil = legacy per-section reset, used by the unit tests).
      The empty-air fast-path objection was indeed void: constant (K==1) sections return
      before touching the counts on both sides, and the empty-air decode fast path skips
      the section entirely, so the counts are perturbed only by non-constant sections in
      identical segment-major/section-minor order — bit-symmetric, verified lossless.
      **Now re-test every context idea below that previously regressed (M6, M7, mode->216,
      pred-air->48, finer cluster counts): warmup is no longer per-section.**
- [ ] **(M2) Per-context learned priors.** `initMatchPriors` only has 2 distinct seeds
      (cluster parity). Measure empirical mismatch rate for all 48 contexts across the
      corpus and bake per-context priors. Cheap; helps warmup directly. Pairs with, or
      partially substitutes for, M1.
- [ ] **(M3) Two-rate / dual-counter estimator.** Replace the single halving counter with
      a fast+slow adaptive pair (or a fixed-rate probability state à la LPAQ). Adapts
      quicker on a cold context without losing stability — another angle on warmup.

### B. Better context signals (only cheap to try *after* M1/M2)
- [ ] **(M4) y-height context.** Terrain is strongly layered (bedrock/stone/ore/surface/
      air bands); mismatch rate varies enormously by height. Coarse y-bucket is a strong,
      cheap signal. Likely the highest-value new dimension.
- [ ] **(M5) Feed `nCand` into the match context.** `nCand` (distinct causal candidates)
      is already computed; a chaotic neighborhood (high nCand) predicts higher mismatch.
      Free signal, no new computation.
- [ ] **(M6) Re-try finer cluster count (0/1/2/3 mismatched neighbors).** Regressed before
      due to warmup; re-test under M1.
- [ ] **(M7) Mode-conditioned context.** Condition f0 on the sub-block's chosen mode (DC
      vs planar vs directional have different reliability). Regressed as a raw ×9 split;
      re-test under M1, or fold in as a coarse 2–3 bucket (DC / directional / planar).

### C. Context mixing (sparsity-resistant by construction)
- [ ] **(M8) Logistic mixing of several coarse models (PAQ-style).** Instead of one fat
      context, keep several *coarse* independent predictors (agreement, cluster, y-band,
      mode) and mix their probabilities with a learned logistic gate into a single f0.
      Each model stays dense/warm; the mix captures interactions that a crossed context
      can't afford. More code, but it's the principled fix for "contexts too sparse" and
      the natural ceiling for A+B. Needs a binary arithmetic/range coder path alongside
      (or replacing) the current static-freq ANS match bit.

### D. Reduce mismatches at the source (cheaper than coding them)
Predictor match rate is **92.11%**; every avoided mismatch saves ~2.3b flag + residual.
- [ ] **(M9) Pick sub-block mode by estimated coded bits, not raw match count.** Current
      selection maximizes matches; the cheaper choice accounts for residual cost of the
      misses and the mode-header cost.
- [ ] **(M10) Sweep sub-block size.** 8×8×8 (8/section) is arbitrary. 4×4×4 gives finer
      mode adaptation (more header, fewer mismatches); whole-section is the opposite trade.
- [ ] **(M11) New predictors** (diagonal/gradient, 2-below, second-ring, small weighted
      blend) to raise the base match rate. Overlaps with the residual-tail candidate idea.

### E. Coding structure
- [ ] **(M12) Run-length the match stream.** Matches are ~94%, so runs are long. ANS
      already codes a 0.94 bit at ~0.09b, so the upside over a *well-modeled* binary coder
      is small — low priority, but note it if M1–M3 stall.

## Speed ideas

- [ ] **Reduce per-residual O(K) cost.** The candidate map/unmap added an O(K) scan per
      residual (~7% of voxels). Profile and see if it's worth optimizing (e.g. small
      bitset for candidate membership, or skip the scan when nCand==0).

## Notes / dead ends (don't repeat)

- **Retuning the profile tails has no headroom.** The geometric tail beyond the
  head (index >= 24) is irrelevant: every symbol gets a `+1` freq floor in
  `computeResidualFreqs`, so once the profile drops below ~1/ANS_M (the heads
  already reach ~0.0001 by index 23) the symbol is pinned at the floor regardless
  of the extrapolation. The only residual effect is the tail's contribution to the
  normalization `sum` (which shortchanges mid-head symbols), and that's ~0.02% of
  `sum`. Killing the tail entirely (`return 0` past the head) moved -87 bytes at
  -percent 2 and -24 bytes at -percent 5: ratio 0.5128 unchanged, pure noise.

- **Splitting the nCand=0 residual context by solidity is not worth it.** Measured
  the nCand=0 head split into all-solid (solidCtx==7) vs not. The buckets do differ
  (agr=2: p0 0.49 vs 0.55, heavier tail when not all solid), but the dominant
  agr=2/all-solid bucket (8.45M residuals) already matches the old merged profile,
  so only the small not-all-solid (~570K) and agr=1 (~63K) buckets gain. Net
  0.5128 -> 0.5127 at -percent 5 — real but ~0.02%, not worth the extra context
  dimension and the hand-measured split profiles. The per-(agr,solidCtx) head
  measurements are in git history if revisited.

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
- Persisting context stats across a region was previously shelved (conflicts with the
  empty-air fast path; the `n1=16` prior covers most warmup). **Re-opened as M1** in the
  match-coding menu: constant sections are now bare palette refs that never touch the
  match counts, so the fast-path conflict should be gone — worth a real measurement.
