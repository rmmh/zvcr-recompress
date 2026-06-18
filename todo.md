# TODO

Ratio is at **0.5087** (geometric mean, `-percent 5`; was 0.5128 before the
palette order-0 rANS coder). See `CLAUDE.md` for how to measure/verify any of these.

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
      Still-open palette headroom (measured, not yet done):
      - **Context-model the atom stream.** Full order-1 (atom | prev atom in entry) is
        0.256 of raw but its 910 per-context freq tables are untransmittable. Cheap
        transmittable proxies measured at `-percent 2`: by-position (cap 12) ~589KB,
        prev-rank-top32 ~543KB, prev-rank-top64 ~523KB atom bytes vs order-0's 695KB —
        decoder derives the context (position, or prev-atom's global rank) so only the
        ~(K+1) extra freq tables ship (~few KB). Likely another ~0.5–1% end-to-end.
        Adaptive order-1 (no tables) would reach the full 0.256 but needs an
        arbitrary-total rANS variant + reverse-order model replay; deferred as complex.
      - Neighbor palettes overlap heavily; delta-coding each entry against a reference
        (prev entry / common base set) is another untried angle.
- [ ] **Slim the per-snapshot container framing for the v9/datatype-10 path.** We own
      both encoder and decoder here (roundtrip is block-level, not byte-level), so the
      framing is ours to redesign: drop derivable fields (packedLength, deltaCount),
      hoist the constant timestamp, and encode all-air / single-value sections as
      datatype-0 SingleValue (3 bytes) instead of full datatype-10 snapshots. Note zstd
      already dedupes most of this (~0.45MB post-zstd), so confirm the win survives the
      zstd pass before investing.
- [ ] **Model structured features in the block stream (94%, the dominant + hardest).**
      The ~96.6k unique ANS payloads are the entropy floor. Ore bodies, tree
      logs/leaves, and other features create predictable residual structure the current
      w/n/d + mode predictor misses. Explore context that distinguishes homogeneous
      bulk (stone/deepslate) from feature regions, or feature-specific predictors.
      Incremental — this is where past wins came from.
- [ ] **Biome modeling (1.5% / 310KB).** Biomes pass through as raw snapshots; zstd-1
      already gets 0.049, so ROI is low, but a small 4×4×4 predictor could help.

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
- Persisting context stats across a region conflicts with the empty-air fast path and
  the well-chosen `n1=16` prior already covers most warmup; not worth it.
