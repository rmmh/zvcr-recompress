# TODO

Ratio is at **0.4511** (geometric mean, `-percent 5`; 0.4528 at `-percent 2`),
produced by the **AnvilPacker-style rank codec (`anvil.go`), the default**
(-legacy-pred selects the old path). It replaced the match-coder pipeline that
the M1/M3/M4/M6 wins below tuned to 0.4903. See `CLAUDE.md` for how to
measure/verify.

**AN7 logistic-mix/SSE stack REMOVED for speed (2026-06-20, commit
`c088c69`).** The PAQ-style logistic mixing + 3-chain SSE/APM stack described in
the AN7 entry below reached 0.4427 (-percent 5) but cost ~3x throughput
(encode 31 / decode 35 Mvox/s vs ~98/140 now) — per-voxel it ran N model
predictions + a mixer + N updates + three chained APMs on the hottest loop. A
bisect (see below) showed no single accidental regression: f670672 (rank-0
mixing) alone halved speed, then each added mixer input / APM chain shaved a few
more Mvox/s. Reverted the block codec to the pre-AN7 simple per-context
rank-0..3 `bitChance` path (state at `aada3c7`). Kept only **adaptive order-1
palette coding** (`palcode.go` mode 2, separate file, never part of the mixer).
Net trade: gave up ~2% ratio (0.4439 -> 0.4528 at -percent 2) to get ~3x encode
and ~3.7x decode speed back (31/35 -> 98/140 Mvox/s).

The **64-block Y-band** (AN9: folded into the context hash + rankNz escape) was
re-applied on top first, then **also dropped** (`b631f3d`): on the fast baseline
it cost ~5-6% throughput (98/140 -> 93/132 Mvox/s) for only 0.27% ratio
(0.4528 -> 0.4516) — the same context-fragmentation / context-store cache-miss
mechanism that sank biome-folding, just milder because it is only 6 bands. The
codec is memory-latency-bound on the random context lookup, so *any* fold that
multiplies distinct contexts pays speed; Y-band's 0.27% didn't justify it once
the mixer (which hid the cost) was gone. Both Y-band commits are in git history
(c18aae0, bbfb2b6) if revisited. The full AN7 design is preserved below and
in git history (f670672..e30f9a4) if the speed budget ever justifies bringing
(parts of) it back — the APM chains were the worst speed/ratio trade (~6 Mvox/s
for ~0.07%) and the rank-0 mixer the most expensive single piece.

**Speed bisect (-bench -percent 2, encode Mvox/s), what each AN7 commit cost:**
aada3c7 (pre-AN7) 98.5 -> f670672 (rank-0 mix) 52.5 -> 8567d9a (+Y strata) 48.3
-> 65a3744 (+rank-1) 44.4 -> d9e2f37 (+rank-2/3) 41.8 -> 068997a (+cluster) 37.9
-> 1084d4e (+SSE/APM) 33.5 -> e30f9a4 (+2nd/3rd APM) 31.4. Decode tracked it
141 -> ~35.

**2026-06-20 session (0.4551 -> 0.4427 at -percent 5, NOW REVERTED to 0.4500
for speed — see above):** tile32 section-band visitation order; the **AN7
logistic-mixing + SSE/APM stack** on the rank-0..3 "match" bits (fine ctx +
coarse agr×len + global + world-Y strata + neighbour match-cluster models, mixer
gated by agr×len-regime, three chained APMs); and **adaptive order-1 palette
atom coding** (`palcode.go` mode 2). Details in the AN7 entry under "Next steps
for anvil" and the palette-table idea below. The mix/SSE design saturated
(~0.02-0.1%/idea) and was the entire ~3x speed cost; the palette order-1 was the
last big separable win (~0.56%) and is kept.

The match-coder history (legacy `3dpred.go`, `-legacy-pred`) is kept below for
reference: M1 (persist counts across sections) 0.5047->0.5023, M4 (per-block
y-height context) 0.5023->0.4924, M6 (4-level cluster count) 0.4924->0.4915, M3
(slower adaptation, cap 128->256) 0.4915->0.4903.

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

## Feature-templatization ceiling (measured `-percent 5`, zstd-1, `-verify` clean)

Hypothesis: blind context modeling is near its floor on blockSnap (94% of bits),
so the next headroom is *recognizing* common worldgen features and coding them as
a template (seed + shape) instead of voxel-by-voxel. To bound the prize before
building anything, added destructive `-strip-trees` / `-strip-ores` flags
(`strip.go`, wired into `EncodeZVRegion` + the `-verify` path; no-op when off)
that rewrite features in the unpacked blocks, then measured the ratio drop:

| mode        | ratio  | vs baseline | voxels touched |
|-------------|-------:|------------:|---------------:|
| baseline    | 0.4551 |      —      | —              |
| strip trees | 0.4469 |   −1.8%     | 2.53M → air    |
| strip ores  | 0.3868 | **−15.0%**  | 9.84M → below  |
| strip both  | 0.3785 |  −16.8%     | —              |

- **Ores are the prize, trees are noise.** Removing ore bodies alone is a 15%
  relative win; trees ~1.8%. Ores are scattered high-entropy specks embedded in
  otherwise-predictable stone/deepslate — exactly the worst case for the rank
  coder's causal-neighbor context. Templatizing ore bodies (code a seed/shape +
  size rather than each voxel) is the most promising direction by far.
- Strip semantics: trees = `_log`/`_wood`/`_leaves`/`_stem`/`_hyphae` + nether
  wart blocks → air (leaves **are** included). Ores = `_ore` suffix +
  `ancient_debris` → the block directly below in the column (columns walked
  bottom-up so a vertical ore run collapses to the non-ore block beneath it).
- These numbers are a loose upper bound on the *whole-corpus* ratio: biomes,
  tile-entities, palette, and framing aren't touched, so the block-codec-only
  headroom is somewhat larger than 15% in block-data terms.
- The flags are a measurement tool only (lossy; default off, uncommitted scratch
  in `strip.go`). Real templatization must be reversible: detect the ore body,
  store enough to regenerate it exactly, and beat the ~current per-voxel cost.

## Ore side-stream progress (v10 experiment, committed `fd7dbc1`)

Built the reversible plumbing for ore side information:
- `anvil.go`: optional virtual rank-0 expected-symbol path. If a side stream
  predicts atom X at a voxel, code a small adaptive hit/miss bit before falling
  through to the normal rank list. On hits the model still observes X, keeping
  encoder/decoder state aligned.
- `zvcr.go`: version 10 writes an ore-hint stream after the palette table and
  renders expected atoms before decoding DataType-11 block sections.
- `orehints.go`: current side stream stores quantized OreFeature-style param
  records and rANS-codes the parameter byte payload. Decoder renders the same
  fitted blob and uses the ordinary block stream as the authoritative residual.
- `strip.go`: classification now includes large ore-feature replacement blocks
  (`granite`/`diorite`/`andesite`/`tuff`, `dirt`/`gravel`/`clay`) as well as
  `_ore` blocks, because the size-33/64 blobs are the likely prize.

Test method for ore work:
- Use a writable Go cache under sandbox: `env GOCACHE=/tmp/zvcr-gocache ...`.
- First correctness: `env GOCACHE=/tmp/zvcr-gocache go test ./...`.
- Fast sanity sample: `env GOCACHE=/tmp/zvcr-gocache go run . -transcode -pred3d -verify -percent 100 r.759.41.zvcr3`.
- For real ratio claims, follow the anvil rule below: measure at `-percent 2`,
  then confirm at `-percent 5`, always with `-verify`. Single-region results are
  only direction-finding.

Measured on `r.759.41.zvcr3`:
| mode                                | ratio  | status |
|-------------------------------------|-------:|--------|
| v9/no ore side stream               | 0.4275 | baseline for this sample |
| oracle exact/free expected ore hint | 0.8667× ANS payload | proves virtual rank-0 is useful if side info is cheap |
| exact sparse/bbox+mask side stream  | 0.450–0.476 | rejected; side info too expensive |
| loose parametric fits               | 0.5599 | rejected; false expected symbols dominate |
| parametric fits, Jaccard ≥0.80      | 0.4352 | still worse |
| parametric fits, Jaccard ≥0.95      | 0.4276 | essentially neutral; most records rejected |

Conclusion: the format and coder plumbing are now real, but the matcher is not
profitable yet. Bbox+bitmask was the wrong representation. The next ore work
should improve adaptive body matching and parameter coding, not add more exact
masks. Highest-value likely directions:
- Fit only plausible size-33/64 components first and score expected net savings
  before emitting a record.
- Improve param search around the PCA fit: local origin/dir/noise refinement
  against actual Jaccard or ANS-cost proxy after quantization.
- Code parameters as structured rANS fields (type/atom, coordinate deltas, dir,
  y offsets, noise profile) instead of a generic byte-rANS payload.
- Consider storing lower-dimensional noise/profile bases for large blobs; exact
  per-sphere noise is too expensive and coarse per-sphere quantization currently
  creates too many surface misses.

### Ore packing + opt-in gate (2026-06-19)

Measurement-first pass on the parameter packing and on *why* recovery is slow.

- **Inline cost of an ore body** (`TestOreBodyInlineBitCost`, `oremeasure_test.go`):
  encode an all-rock region (constant sections → 0 ANS bytes), then drop one body
  into the rock and re-encode; the delta is the body's real in-codec cost. ~940
  bits for size-64 down to ~240 for size-4. Bits/voxel is *low* for big bodies
  (1.4) and *high* for small ones (83) — small bodies pay a fixed surface cost.
  This is the bar any side-channel must beat.

- **Packing was structurally wasteful** (`TestOrePackingBreakdown`, `orepack_test.go`).
  Per-field raw breakdown: noise 60%, coords 20%, atom 7%, size 3% (derivable!),
  dir/yoff 10%. Rewrote `marshalOreParamRecords` to structure-of-arrays + zigzag
  delta-coded coords + **size dropped** (decoder derives it from the atom via
  `bc.oreFeatureSize`, threaded through `decodeOreHints`): 13.6% smaller post-RANS.

- **Noise canonicalization** (`canonicalizeOreNoise`): ~60% of noise nibbles don't
  change the rendered voxel set (endpoint/culled spheres dominated by the `+1`
  radius floor), so zero them — lossless, just more compressible. Combined with the
  SoA layout: **42.3% smaller** post-RANS (183 → 106 bits/body) with verified
  bit-identical render. General principle: canonicalize any decoder-reconstructible
  or render-insensitive field.

- **Recovery is now opt-in (`-oresize`).** It was always-on and ruinously slow.
  `buildOreHints` early-returns unless `-oresize` is passed; `oreSizeMin/Max` gate
  which body sizes are fit (`60-`, `-80`, `30-80`, `64`). Default runs do zero
  ore-body work.

- **Why it's slow — `-debug orefit`** (per-size timing table). One region with
  `-oresize 60-`: 9875 size-64 candidates considered, only **21 kept**; fit+refine
  70s, canonicalization 47s (40% of total!). Three problems: (1) size-64 stone
  blobs blanket every region (~9875/region ≥96 voxels), (2) almost none clear the
  0.95-jaccard gate (size-64 fits top out ~0.83 per the table above) so ~470:1 of
  the work is thrown away, (3) canonicalization re-renders once per noise nibble
  (64 renders/body at size 64). Net ratio on `r.759.41.zvcr3`: default 0.4480 vs
  `-oresize 60-` 0.4485 — fitting made it *slightly worse*; the feature still isn't
  profitable.

  Next, if revisited: bail before the expensive refine when a cheap jaccard proxy
  says size-64 can't reach 0.95; batch/short-circuit the canonicalization render;
  explore `-oresize 33-33` (dirt/gravel/clay only — better keep-rate than size-64).

### Catalog matching + extraction (`-orecat`, 2026-06-19) — DEAD END, kept opt-in

Replaced the slow parametric fit with fast hash-bitset matching against the baked
shape catalogs (`shapes/shapes_3..10.txt`, embedded in `orecat.go`): each
6-connected ore component's canonical bitset is looked up in its size's catalog;
hits become (atom, delta-coded bbox offset, ANS-coded shape index, grouped per ore
kind). Lossless (`-verify` clean), fast (no PCA/Jaccard), but **regresses the
ratio**: `-percent 2` baseline **0.4565 → 0.4636 (+1.5%)**.

- Side-channel measured ~5.0 B/body, ~1.18 B/voxel over 473K bodies / 2.0M voxels;
  avg body is only **4.22 voxels**. The shape-index ANS is cheap; the per-body
  **position** is the cost.
- **Skip-coding** (omit matched voxels from the anvil stream entirely —
  `anvilModel.skipExpected`, vs the match-bit `expected` overlay) gave **0.4636,
  identical** → the per-voxel match-bits were already near-free; the entire
  regression is the position side-channel.
- Min-size gate sweep is **monotonic** (0→0.4636, 8→0.4622, 9→0.4592,
  10→0.4565=baseline): no size class is profitable; best is to extract nothing.
- Reconciles with `TestOreBodyInlineBitCost` (83 bits/voxel for small bodies *in
  pure rock*): that synthetic isolated measurement over-estimates real inline cost
  — in real data ore clusters keep the rank coder's context warm, so scattered
  specks are already cheap. Classic CLAUDE.md synthetic-benchmark trap.
- **Takeaway:** a per-body-position side-channel can't beat the rank coder for small
  scattered ores. Future work must avoid storing positions (predict ore presence
  in-place, code only shape) or target the uncatalogued large blobs (33/64).

### In-band catalog extraction (`-oreinband`, 2026-06-19) — DEAD END, kept opt-in

Acted on the takeaway above: drop the position side-channel entirely and code the
shape decision *in-band* in the anvil RANS stream (`oreinband.go`). At each body
trigger — a voxel decoded to a cataloged-size ore atom with no causal same-atom
face neighbor, which is guaranteed at the raster-first voxel of any component fully
inside one section — code one adaptive matched-bit; on a hit, code the catalog shape
index (FLIF int coder) and skip-fill the rest of the body, anchored at the trigger
so **no coordinates are stored**. Lossless (`-verify` clean).

- **Recovers ~3/4 of orecat's regression but still loses.** `-percent 2` baseline
  **0.4565 → 0.4583 (+0.39%)**; `-percent 5` **0.4551 → 0.4569 (+0.40%)**. vs orecat's
  +1.5% — confirming position *was* the dominant cost and in-band kills it.
- **Why it still regresses:** the residual is the matched-bits (paid at every
  cataloged-size ore-component entry, matched or not) + shape symbols, which exceed
  the skip-coding saving. That saving is ~0 because the rank coder already codes
  ~4-voxel bodies near-free from warm causal context (same finding as orecat's
  "skip == overlay" result). Sizes 3–10 are not profitable to extract by *any*
  representation, position or not.
- **Takeaway:** the small-scattered-ore avenue is now closed from both directions
  (side-channel *and* in-band). The only remaining ore prize is the uncatalogued
  large size-33/64 blobs, where skipping N−1 body voxels is real savings — the
  in-band trigger mechanism would carry over, but needs a parametric (radius/noise)
  shape coder, not catalog bitset matching.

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
      - [x] **The real win is adaptive (table-free) order-1 — DONE (0.4478 -> 0.4453
        at -percent 2, ~0.56% end-to-end).** `palcode.go` palette mode 2
        (`palModeRANS1`): each atom's dictionary rank is coded by an adaptive FLIF
        integer `nzCoder` (the anvil A3 machinery, record-forward + reverse-rANS)
        selected by the *previous* atom's rank, capped at `palO1Ctx=128` (+1 entry-
        start context), reset per entry. No frequency table ships; decoder learns
        identical stats in lockstep. Mode-1 decode kept for robustness; raw fallback
        unchanged. Sweep: ctx cap 64:0.4457, **128:0.4453**, 256:0.4455, 512:0.4456.
        Dead end: splitting the entry-start context by entry-length bucket (block
        complexity) regressed 145 bytes — start atoms aren't length-dependent enough.
        Open: order-2 (prev-prev) likely too sparse to warm at this corpus size.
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
`n0+n1>matchCountCap` (256, M3), seeded by `initMatchPriors`. Context =
`classifyContextAdaptive` (agreement{0,1,2} × solidCtx{8} = 24) × `yBucket` (per-block
world-Y, 384, M4) × `clusterCtx` (0..3 mismatched causal neighbors, M6) = **36864
contexts**, persisted across the region (M1).

**The (former) governing constraint:** counts used to reset per section (4096 voxels),
so any added context dimension had to warm up inside one section or it regressed —
killing mode→216, pred-air→48, and a 4-level cluster count. **M1 removed this
constraint** by persisting counts across the whole region (~thousands of voxels/context
per region), which is what unlocked M4/M6. The remaining open ideas (B–E) should now be
re-evaluated in that light.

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
- [x] **(M2) Per-context learned priors — TRIED, DROPPED (ceiling ~0.1%).** Measured the
      empirical mismatch rate for all 36864 contexts (`-debug mprior` instrumentation,
      since reverted) and seeded `initMatchPriors` from it, smoothed toward the cluster
      mean, swept total/smoothing. **Even with the priors trained on the test data (an
      optimistic, contaminated ceiling) the gain was only 0.4915 -> 0.4910**, flat across
      all T/alpha. Reason: with M1, adaptation washes the prior out within a few dozen
      observations and the dense contexts (where most voxels are) dominate. The structure
      IS there (rate varies 0.0017 bedrock → 0.48 deep caves by y; 0.007 air → 0.60 by
      base) but the adaptive counter already captures it per region. Not worth baking a
      36864-entry table. Priors stay cluster-level only (`clusterPriors`).
- [x] **(M3) Slower adaptation — DONE via cap 128 -> 256 (0.4915 -> 0.4903).** Not the
      dual-counter design originally sketched; the simple win was just enlarging the
      `matchCountCap` halving threshold (the counter's memory window). Swept at -percent 5:
      128:0.4915, 192:0.4907, **256:0.4903**, 384:0.4904, 512:0.4905. This was the better
      lever than M2 (longer history beats a static prior). A fast+slow dual-counter /
      LPAQ-style state machine is still untried and could add more.

### B. Better context signals
- [x] **(M4) y-height context — DONE (0.5023 -> 0.4924).** Added per-block world-Y
      (`secIdx*16 + y`, 384 buckets) as a match-context dimension. The granularity sweep
      helped monotonically (section 0.4989 → half 0.4969 → quarter → per-block 0.4924 at
      -percent 5), so it uses full resolution. Only viable because M1 persists counts.
      Highest-value new dimension as predicted.
- [ ] **(M5) Feed `nCand` into the match context.** `nCand` (distinct causal candidates)
      is currently computed only on mismatch; feeding it to the match context needs it for
      every voxel (extra cost). A chaotic neighborhood (high nCand) predicts higher
      mismatch. Re-evaluate now that M1 makes the added dimension affordable.
- [x] **(M6) Finer cluster count (0/1/2/3 mismatched neighbors) — DONE (0.4924 -> 0.4915).**
      Regressed pre-M1 (too sparse per section); under persistent counts it helps. Seeded
      with per-level priors (~6/25/40/50% mismatch, measured-confirmed by M2's dump).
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

### Status after the M1-keystone batch
Landed M1, M4, M6, M3 (cap) for 0.5047 -> 0.4903 at -percent 5. M2 dropped (priors
don't matter once adaptation is decent). Still open and now cheap to try: **M5** (nCand
dimension), **M7** (mode-conditioned), **M3 dual-counter** (fast+slow), and the
mismatch-reduction ideas **M9-M11**. M8 (logistic mixing) remains the principled ceiling
if stacking more crossed dimensions starts to saturate.

## Ideas from AnvilPacker (external, github.com/Rafiuth/AnvilPacker)

AnvilPacker is a C# Minecraft region recompressor. Its active block codec (`v1`:
`BlockCodecV1.cs` + `Context.cs` + `NzCoder.cs`) takes a **fundamentally different
architecture** from ours — it has no match/mismatch flag at all — so it's worth mining
even though our match coder is 74% of the block stream and resists every added context.
Its README claims it beats LZMA2:7; `docs/dev-notes.md` is the design log. Distilled:

### IMPLEMENTED + DEFAULT (`anvil.go`) — beats legacy pred3d on ratio AND speed

Built A1+A2+A3+A4 in `anvil.go` and made it the **default** version-9 block codec
(commit "anvil: AnvilPacker-style rank codec, now the default"). `-pred3d` now
emits it; `-legacy-pred` selects the old predict+match+residual path. Non-constant
sections are DataType 11; constant K==1 sections still share the DataType-10
bare-ref path; the decoder dispatches per section on DataType, so the format is
self-describing and `-legacy-pred` only affects the encoder. Model persists
region-wide like M1. **Result at -percent 5 (lossless, verified):**

| codec        | ratio  | encode      | decode       |
|--------------|-------:|------------:|-------------:|
| legacy pred3d| 0.4903 | 58.2 Mvox/s | 97.4 Mvox/s  |
| anvil        | **0.4898** | **81.3 Mvox/s (+40%)** | **112.4 Mvox/s (+15%)** |

So the whole predict→match-flag→residual pipeline (modes, residual profiles,
candidate remap) is replaced by one ranked integer per voxel and comes out
ahead. Two design choices mattered most, in order:
1. **Per-context match bit.** The dominant decision ("is this voxel its
   context's top-ranked symbol?", i.e. rank 0) gets its own per-context adaptive
   `bitChance` (`zeroCtx[ctx]`), mirroring why the legacy match coder has 36864
   contexts. Conditioning the whole rank on agreement-only (3 buckets) was the
   first cut and gave 0.5261; splitting out the per-context rank-0 bit →0.5135.
2. **Context bits.** Lemire-hash of (W,D,N) → `anvilCtxBits` slot. Initial sweep of the
   slot count (the original 13 bits = 8192 collides heavily): 13:0.5135 →
   14:0.5019 → 15:0.4963 → 16:0.4932 → 17:0.4914 → **18:0.4906** → 19:0.4903 →
   20:0.4902 → 21:0.4900 (percent-2). After AN1/AN2/AN5, AN6 re-sweep moved the
   setting to **22**; higher context counts pay now that context lists are sharper.

### Next steps for anvil (prioritized; all untried, each likely ~0.1–0.5%)

Measure each at `-percent 2` then confirm at `-percent 5`; `-verify` before
committing. The +40%/+15% speed surplus means we can afford to *spend* cycles on
richer context. Roughly in expected-value order:

- [x] **(AN1) Richer conditioning on the non-zero rank coder — DONE (0.4898 ->
      0.4843 at -percent 5; 0.4906 -> 0.4852 at -percent 2).** `rankNz` was
      agreement-only (3 buckets); now indexed by `agr(3) x anvilLenBucket(len(syms))`
      — i.e. the rank coder is conditioned on the current context-list length. The
      rank distribution's shape depends strongly on how many symbols the context
      holds (escape sentinel is `len-1`, ranks spread with list size), so giving
      each length its own `nzCoder` was the big lever. Sweep at -percent 2: 4 coarse
      buckets 0.4895, 8 buckets 0.4862, per-length (anvilCtxListCap+1 = 33 buckets)
      **0.4852** — finer kept helping, so it uses one coder per exact length. 3x33
      small nzCoders stay warm region-wide. The other AN1 idea, a per-context
      rank-1-vs-higher bit after the rank-0 miss, also stacked after AN6: 0.4589 ->
      **0.4566** at -percent 5 and 0.4610 -> **0.4586** at -percent 2. It adds
      `oneCtx[ctx]` and leaves `rankNz` to code rank>=2 plus escape. Extending the
      same idea to rank 2 and rank 3 also still helped, with diminishing returns:
      rank2 0.4564 -> **0.4554** at -percent 5 / 0.4578 -> **0.4569** at -percent 2;
      rank3 0.4554 -> **0.4553** at -percent 5 / 0.4569 -> **0.4567** at -percent 2.
      Stopped there for now; each extra rank split costs another full `anvilCtxCount`
      `bitChance` array.
- [x] **(AN2) A2 bubble hysteresis — DONE (0.4678 -> 0.4602 at -percent 5;
      0.4696 -> 0.4622 at -percent 2).** `bumpCtx`/`bumpGlobal` now keep hit
      counters and bubble while `freq[prev] <= freq[curr] + (1 + hits/32)`, matching
      AnvilPacker's modified count-method update. This is a bigger win than expected:
      near-tie ordering mattered a lot for both context-list rank 0 and global escapes.
- [~] **(AN3) More / different neighbors in the context hash — 2-below HELPS
      SLIGHTLY (0.4566 -> 0.4564 at -percent 5; 0.4586 -> 0.4578 at -percent 2).**
      Adding the vertical 2-below neighbor `(rx,ry-2,rz)` as the 4th hash component
      paid for itself after AN1/AN2/AN6, presumably by separating vertical column /
      strata contexts. It is a small win but verified. Dead ends: adding the `nw`
      in-plane diagonal (rx-1,ry,rz-1) regressed at bits=18 (0.4852 -> 0.4894) and
      only crawled back to 0.4853 at bits=22, never beating the old 3-neighbor model;
      adding `dw` (rx-1,ry-1,rz) after the 2-below win regressed hard at -percent 2
      (0.4578 -> 0.4610). Redundant neighbors dilute context warmup fast.
- [x] **(AN4) Per-role `(limit, delta)` sweep — DONE (0.4843 -> 0.4689 at -percent 5;
      0.4852 -> 0.4706 at -percent 2). Biggest single anvil win.** The AnvilPacker
      defaults (`zero{48,21}`, `exp{32,4}`, `mant{16,4}`) were tuned for their
      probability scale, not ours (ANS_M=4096) — far too slow to adapt. The lever is
      the `zero` role (governs both the per-context match bit `zeroCtx` and every
      integer's zero flag): swept limit/delta monotonically better as it got faster
      — 48,21:0.4852 -> 32,12:0.4784 -> 24,8:0.4752 -> 16,6:0.4731 with a knee at
      **14,5:0.4706** (8,3 overshoots to 0.4764). `exp` knee **8,3** (0.4710),
      `mant` **8,3** (flat ~0.4714). Final `zero{14,5} exp{8,3} mant{8,3}`. Still
      open: decouple `zeroCtx`'s params from the integer zero-flag role (currently
      share `zero{}`) — they may want different rates.
- [x] **(AN5) Context-list cap raised 32 -> 48 — DONE (0.4689 -> 0.4678 at -percent 5;
      0.4706 -> 0.4696 at -percent 2).** Symbols beyond the cap escape forever (pay
      escape + global rank), so a few extra slots keep moderately-frequent symbols
      local. Sweep at -percent 2: 24:0.4721, 32:0.4706, 40-56 flat at ~0.4695-0.4696,
      64:0.4698. Set to 48 (knee; also lifts anvilLenBuckets to 49). Seeding a new
      entry's freq above 1 (2/3/4) was **tried — flat (0.4696), no effect**, since
      insertCtx appends at the back without bubbling. **Cold-entry eviction also helped**
      after AN2: replacing the least-frequent entry when a full context escapes moved
      0.4602 -> **0.4597** at -percent 5 and 0.4622 -> **0.4618** at -percent 2.
      After rank splits + 2-below, the cap knee moved upward: 64:0.4566, 80:0.4566,
      **96:0.4565**, 128:0.4565 (percent-2; 128 only 8 bytes better than 96).
      Set cap to **96**, confirmed 0.4553 -> **0.4551** at -percent 5.
- [x] **(AN6) Re-confirm `anvilCtxBits` after AN1/AN2/AN5 — DONE (0.4597 ->
      0.4589 at -percent 5; 0.4618 -> 0.4610 at -percent 2).** Re-swept nearby
      values after the sharper list ordering and cold-entry eviction: 19:0.4614,
      20:0.4613, 21:0.4612, **22:0.4610**, 23:0.4610 (slightly worse by bytes).
      Set `anvilCtxBits=22`; it is a memory-heavy choice versus the old 18-bit knee,
      but the ratio gain now survives the -percent 5 confirmation. After the rank-1
      split, a quick bracket still favored 22 in practice: 21:0.4587, **22:0.4586**,
      23:0.4586 (only 42 bytes better than 22 at -percent 2, not worth doubling memory).
- [~] **(AN7) Logistic mixing of the rank-0 match bit — REVERTED FOR SPEED (was
      0.4552 -> 0.4478 at -percent 2; removed in `c088c69`, see the session note at
      the top of this file). The entire mix/SSE stack below cost ~3x throughput and
      is no longer in the codec — kept here as a design record / git reference.**
      Implemented PAQ/lpaq-style integer logistic mixing
      (`anvil.go`: `squash`/`stretchTab`, `zeroMixer`, `predictZero`/`updateZero`,
      `bitP`). The dominant rank-0 bit is now coded with a mix of several component
      probabilities in the stretch domain, combined by a per-list-length-regime
      learned weight vector (`zeroMix[16]`, `mixLR=6`). Each component stays
      warm/dense; the mixer captures interactions a crossed context can't afford.
      Components that landed (each its own `bitChance` array, all reset per region):
      - **fine ctx** `zeroCtx[ctx]` (the original 22-bit per-context estimator),
      - **coarse** `zeroCtxB` indexed by `agr(3) x lenBucket` (warm),
      - **global** `zeroGlobal` order-0 rate,
      - **world-Y strata** `zeroCtxY[ry]` (0.4523 -> 0.4519; independent of neighbor
        values — bedrock always matches, deep caves rarely — mirrors legacy M4).
      Initial 3-model mix (fine+coarse+global) was 0.4552 -> 0.4523.
      **Dead ends tried as a 4th model (both ~wash, reverted):**
      - *match-run history* (last 6 rank-0 outcomes as a context): 0.4523 -> 0.4524.
        Redundant with the fine ctx's W neighbour, which already captures horizontal
        match runs in coding order.
      - *secondary spatial context* (hash of NW/W2/N2 diagonal+2-away neighbours,
        18-bit): 0.4523 -> 0.4522, noise-level. Spatially adjacent to W/D/N so it
        carries the same info on locally-smooth terrain; also cost the 4-wide unroll
        and a 256K-entry array. Not worth it.
      **Follow-ups landed after the initial 4-model mix:**
      - *mixer selection by agr x list-length* (was list-length only): 0.4519 ->
        0.4507. The optimal fine/coarse/Y/global weighting differs sharply by
        agreement level. Finer length regime (32 buckets): 0.4507 -> 0.4505.
      - *generalized the mixer into a reusable `mixField`* and applied it to the
        rank-1 bit (0.4505 -> 0.4495), then rank-2/3 (0.4495 -> **0.4492**).
      **More dead ends (reverted):**
      - *coarse same-neighbour hash* as a 5th model (16-bit hash of the same
        W/D/N/D2): 0.4492 -> 0.4493. Redundant with the fine 22-bit hash; the
        mixer extracts no independent info from a coarser view of identical inputs.
      - *anvilCtxBits 22 -> 23*: 43 bytes, neutral, doubles memory. Keep 22.
      - *mixLR sweep* (4/6/8/10): 6 stays best.
      **clusterCtx 5th model landed (0.4492 -> 0.4489).** Added a per-region
      match-status grid (`matchGrid`, fresh-zeroed alongside reconstructedRegion so
      air/constant sections deterministically read 0 on both sides) feeding a 3-bit
      context (were W/N/D neighbours each their own rank-0 match) as a 5th mix input.
      `codeVoxelEnc/Dec` now return the rank-0 match and the caller records it. This
      de-unrolled the per-voxel loops and dropped the encoder ctx prefetch + 4-wide
      unroll (speed opt, restorable).
      **SSE/APM secondary-estimation stage landed (0.4489 -> 0.4478).** After the
      mixer, refine the probability through lpaq-style adaptive probability maps
      (interpolated 33-knot tables) blended with the raw mixer output. Three APM
      contexts stacked: agr-x-len regime (0.4489 -> 0.4485), neighbour match-cluster
      (-> 0.4479), coarse Y-band (-> 0.4478, marginal). Cheap, lossless, applies to
      all four rank bits.
      Net AN7 stack so far: **0.4552 -> 0.4478 at -percent 2**. Gains now ~0.02-0.1%
      each; the mix+SSE design is saturating. Still open: more independent models
      (section palette-size K, biome); sequential (vs parallel) APM chaining; restore
      the dropped encoder prefetch/unroll for speed.
      - Dead end: *section palette-size K* as a 6th mix model — wash (redundant with
        list-length already in the mix). *mix-component adaptation rate* tuning — neutral.
- [~] **(AN9) Fold a coarse Y-band into the fine context hash — DONE then REVERTED
      FOR SPEED (was 0.4453 -> 0.4440 at -percent 2; removed in `b631f3d`, see the
      session note at the top — cost ~5-6% throughput for 0.27% ratio once the AN7
      mixer that hid the cost was gone).** `anvilCtx` XORed `ry>>6` (~64-block bands aligning
      with the deepslate/stone/surface/sky strata) into the context key, so each
      context's self-organizing symbol list specializes by depth. Distinct from the
      mixer's per-Y *match-bit* model — this specializes the whole symbol list/rank
      distribution. **Sharp optimum at shift 6** (bands of 64): 5:0.4455, **6:0.4440**,
      7:0.4454, 8:0.4453 — finer over-fragments lists, coarser loses the strata signal.
      The 64-block bands line up with world-Y strata (bedrock/deepslate y<0, stone,
      surface, sky). General principle (cf. palette order-1, clusterCtx): fold a coarse
      *identity-determining* variable into the context; spatial/redundant ones don't help.
      Next candidate of this kind: **biome** folded into the context (desert sand vs
      forest grass at the same depth) — needs biome snapshots unpacked into a causal
      per-4x4x4 grid on both encode+decode; payoff likely modest (most voxels are
      biome-independent stone/air) but untried.
      - **Biome folding TRIED — DEAD END, big regression (0.4439 -> 0.4677 at
        -percent 2, ~3x slower).** Folded a per-section biome signal into `anvilCtx`
        (XOR'd a biome value into the key like the Y-band). Used the biome snapshot's
        `PaletteIndex` as the signal — the only biome identifier that's *safely
        symmetric*: biome snapshots pass through transcode unchanged, but their atoms
        can NOT be resolved (the palette table is rebuilt from block sections during
        encode, so a biome `PaletteIndex` resolves to different/garbage atoms on the
        two sides). `PaletteIndex` is high-cardinality and arbitrary, so folding it
        shattered the warm contexts into cold ones — net +5.4% and ~3x slower (cold
        contexts = cache misses + longer symbol-list scans). Confirms the AN9 lesson
        from the other side: a *high-cardinality, non-identity* variable fragments
        rather than specializes, and biome-independence of stone/air means most voxels
        pay the fragmentation with no signal. A proper test would need a *low-
        cardinality dense biome id*, which isn't safely reconstructible on decode
        without re-coding biomes through the rebuilt palette table (separate, larger
        change). Not worth it; biome is closed for now.
- [ ] **(AN8) Retire `3dpred.go` once anvil is comfortably ahead.** Legacy is kept
      only for comparison (`-legacy-pred`); when the gap is decisive, drop it (and
      the residual-profile / mode machinery) to shrink the codebase.

- [x] **(A1) Value-context + symbol-ranking instead of a match coder (the big one).**
      Per voxel, AnvilPacker builds a context by **hashing the actual neighbor block IDs**
      (default 3 causal neighbors W/D/N → a 64-bit key → Lemire hash → 13-bit slot, so
      8192 contexts) and codes the block's **rank in a per-context frequency-sorted list**,
      not a match flag + residual. A "match" just falls out as rank 0/1; a miss is a higher
      rank — one unified integer per voxel, no 49%-of-bits mismatch flag to pay. This is the
      direct attack on the thing our menu says is the lever (the match/no-match decision).
      Our 6-candidate predictor already computes most of the needed neighborhood; the
      experiment is: replace match+residual coding with a single per-context ranked-symbol
      coder and compare bits. Contexts are **persisted across the whole region** (allocated
      once, never reset per section) — consistent with M1 and arguably the reason a fat
      value context is affordable for them.
- [x] **(A2) Per-context self-organizing list / "count method" MTF.** Each context keeps
      its palette reordered so frequent symbols sit at low ranks, updated incrementally
      (no re-sort): on each hit, bump the symbol's freq and bubble it forward while
      `freq[prev] <= freq[curr] + (1 + hits/32)`. The `+(1+hits/32)` is a hysteresis term
      that stops thrashing as a context matures. Cheap way to turn "neighbor value" into a
      small integer without an explicit candidate list — relevant to A1 and to our
      residual-tail candidate ordering (where we found fixed priority already near-optimal,
      but a self-organizing order is the adaptive alternative).
- [x] **(A3) FLIF "NzCoder" exp/mantissa integer coder for ranks/residuals.** Codes a
      non-negative int as: a zero flag, then a unary-coded exponent `e=floor(log2(v))`,
      then `e` mantissa bits — **each bit has its own adaptive binary probability** (separate
      chance arrays for zero / exp[i] / mant[i]). This is a clean, table-free way to code an
      unbounded integer with learned per-position stats; directly applicable to our residual
      symbols (an alternative to the static-freq profile) and required by A1's rank coding.
- [x] **(A4) Count-limited adaptive binary estimator (= M3, with a concrete recipe).**
      Their `BitChance` updates `p += (target - p) / (count + delta)` with `count` capped at
      `limit`, so the learning rate starts fast (cold context) and settles to a fixed slow
      rate — a two-phase adapt with one counter, no dual estimator needed. They also tune
      `(limit, delta)` *per bit role* (zero=48/21, exp=32/4, mant=16/4), i.e. the zero flag
      adapts slowest/most-stable. This is a cheap, principled replacement for our
      `f0Table[n0][n1]` + halving and directly serves M3 and any binary-coder path (M8).
- [x] **(A5) Strip recomputable data — verify we already do.** AnvilPacker's biggest single
      win is dropping **lighting + heightmaps** entirely and recomputing them from block
      data + block attributes on decode (`RepDataEncMode.Strip` when all blocks are known;
      estimates attributes via per-block light/opacity histograms when not). Our breakdown
      has no lighting/heightmap categories, so the `.zvcr3` format likely already excludes
      them — but confirm none of that derivable data is riding along in the NBT/`states`
      stream. (Lossy hidden-block removal — replacing fully-occluded blocks with their most
      frequent neighbor — is also their big lever but is **out of scope for lossless
      transcode**; noted only for completeness.)
- [x] **(AN-order) Visitation order: 2x2 super-tile Z-order, height-band interleaved —
      DONE (0.4565 -> 0.4552 at -percent 2, -verify clean).** The block context is read
      from the fully-reconstructed region, so *which* (context, symbol) pairs get coded and
      their spatial neighbours are identical for any causal order — the only free variable
      is the order the shared adaptive model is updated in. Measured a battery of causal
      orders (entropy proxy: sum of -log2(coded-bit prob), tracks rANS size closely):
      - In-chunk micro-order is already near-optimal: x innermost (horizontal coherence) is
        essential. Making y innermost ("colmajor") is catastrophic (+7.6%) — Minecraft
        terrain is horizontally coherent, so the west (x-1) neighbour is the strongest
        predictor and consecutive coded voxels should be x-neighbours.
      - Full 3D Morton within a section *hurts* (+0.49%): it shreds the contiguous x-runs.
        "Maximal space-filling locality" is the wrong objective; axis-aligned x-coherence
        beats it.
      - The win is purely coarse-scale. Tiling the XZ plane into TxT blocks, visiting blocks
        in 2D Morton (Z-order), sweeping each block's full height (x innermost): a clean
        valley with the floor at **T=32** (2x2 chunks): T=8 +0.69%, T=16 (chunk Z-order)
        -0.10%, **T=32 -0.39%**, T=64 +0.03%, T=128 +0.59%, T=512 (= global raster) +1.21%.
        T=32 is the largest tile that still fits the model's working set: enough warm-context
        reuse, but Z-order keeps successive super-tiles adjacent so cross-tile jumps stay cheap.
      - The ideal T=32 interleaves voxels from the 4 chunks within each layer, which would
        break per-section bitstreams + the air/constant shortcuts (would regress real ratio).
        The storage-compatible approximation **tile32 section-band** — 2x2 super-tiles in
        Z-order, section band s of all 4 chunks before band s+1, each 16^3 section coded as a
        contiguous unit — captures -0.363% of the -0.386% ideal. The win is the *band
        interleave*, not chunk reordering (chunk Z-order alone is only -0.10%).
      - Implemented as `forEachAnvilSection` (anvil.go), called identically by encoder and
        decoder. NOT a usable order: Hilbert (better locality) reverses direction, so it
        violates causality.

## Speed ideas

- [x] **(anvil) Inline the rank-0 entry (sym0+freq0) to break the dependent backing
      chase — DONE (encode 91.6 -> 94.6 Mvox/s +3.3%, decode 112.6 -> 114.6 +1.8%,
      interleaved A/B; ratio unchanged 0.4551, -verify lossless).** The per-voxel
      serial recurrence's true critical path (confirmed by `-disasm`: `ctxSyms[ctx]`
      slice-header load 1.87s then the *dependent* `syms[0]` load 2.03s in
      codeVoxelEnc) was two serial cache misses. Added `ctxSym0[anvilCtxCount]uint16`
      + `ctxFreq0[anvilCtxCount]uint32` holding the rank-0 entry inline; the dominant
      rank-0 hot path now reads `ctxSym0[ctx]`/`ctxFreq0[ctx]` (independent loads,
      issued in parallel with the other ctx-indexed loads = one miss latency) and the
      rank-0 `bumpCtx` touches *no* backing array (`ctxFreq0[ctx]++` only). `ctxFreq0`
      is authoritative for index 0 (backing `ctxFreq[ctx][0]` is left stale, never
      read); `bumpCtx`'s bubble does a special 0/1-boundary swap through
      `ctxSym0`/`ctxFreq0`, and `insertCtx` seeds its cold-evict scan from `ctxFreq0`.
      Key lesson (cf. the failed packing experiment below): the win is removing a
      *dependent* (serial) load, not consolidating *independent* (already-parallel)
      ones. Next: the same chase still exists for rank 1-3 (`syms[1..3]`) and in
      bumpCtx's freq backing for rank>=1, but those are the minority path; the encoder
      prefetch lever below now targets the remaining `ctxSyms[ctx]`-header miss.

- [x] **(anvil) Packing zeroCtx/oneCtx/twoCtx/threeCtx + ctxHits into one ctxEntry
      struct — TRIED, REGRESSED, reverted (enc -1.7%, dec -6.6%).** Those five arrays
      are all indexed by the same `ctx`, so they were already *independent* loads the
      OoO engine issues in parallel (one miss latency together) — consolidating them
      can't shorten the critical path, and it hurt: (1) the 36-byte struct straddles
      64B cache lines (stride doesn't divide 64), turning clean 8-byte loads into
      two-line accesses; (2) the dominant rank-0 path only needs `zero`+`hits` but now
      drags the cold `one/two/three` (24B) into cache every voxel, cutting effective
      cache density — which is why *decode* (almost all rank-0/1 hits) took the bigger
      hit. Don't pack independent same-index loads; only collapse *dependent* chains.

- [x] **(anvil) Reuse the model across regions instead of reallocating — DONE
      (commit "anvil: reuse model across regions", encode 82 -> ~89 Mvox/s,
      decode 110 -> ~113 Mvox/s; ratio unchanged).** `newAnvilModel` allocated and
      zeroed a ~352 MB pointer-bearing context store once per region (twice
      counting the decode nested inside `EncodeZVRegion`), showing as ~12% of
      runtime in `memclrNoHeapPointers`. Now allocated once into `sharedAnvilModel`
      and `reset()` between regions, clearing only the contexts a region touched
      (tracked in `m.touched`, recorded when a context list first becomes
      non-empty — a context's bitChances are only touched while its list is
      non-empty, so this captures the full dirty set). Safe because the codec runs
      strictly sequentially. This was the one clean speed win from the speedup pass.

  Profiling notes for the next person (measured `-percent 2 -bench`, encode+decode):
  after the model-reuse win the remaining time is ~50% serial coding core (see the
  memory-latency dead-end above), ~7% `memclrNoHeapPointers` from *per-section*
  scratch allocations, and the rest unpack/zstd/rANS. The two obvious profile leads
  (GC scan, per-bit divide) are mirages — see dead ends. Realistic remaining levers,
  all ratio-neutral, none expected above ~single-digit %:

- [ ] **Pool the per-section scratch buffers (attacks the residual ~7% memclr).**
      Decode allocates `res := make([]uint16, 4096)` per section; encode allocates
      `e.recs` (cap 8192) per section plus the `serialized`/`packBytesToUint64`
      buffers. All are sized by the section, not the data, and could be reused from
      a per-model scratch arena (the model is already region-persistent, so hang the
      buffers off it). Cheap, low-risk, directly targets `mallocgcSmallNoscan` ->
      `memclrNoHeapPointers`. Measure: it may also be partly hidden by concurrent GC.

- [x] **Encoder-side software prefetch of the next context — DONE (encode ~94.0 ->
      ~96.4 Mvox/s, +2.5%, at -percent 5; ratio 0.4551 unchanged, -verify lossless;
      decode unaffected).** Added a `PREFETCHT0` asm stub (`prefetchT0`, `simd_amd64.s`)
      and `anvilModel.prefetchCtx`, which hashes a future voxel's already-reconstructed
      neighbors and prefetches *only* the `ctxSyms[ctx]` slice header (the dominant
      miss). The encode hot row issues **one** prefetch per 4-voxel group for the voxel
      `anvilPfDist=8` ahead **in the same row**. So the miss IS partly exposed — but
      the win is narrow and easy to lose:
      - **Distance matters and short is bad.** Within-row sweep at -percent 5:
        2:regress, 4:~base, 6:~base, **8:+3%** (wins all rounds). The per-voxel coding
        core is much shorter than the miss, so the prefetch must lead by ~8 voxels.
      - **Prefetch ONE array, not four.** Prefetching `zeroCtx`/`ctxSym0`/`ctxFreq0`
        too (4 `PREFETCHT0`/voxel) **regressed ~12%** — those are already independent
        loads the OoO engine issues in parallel (cf. the inlined-rank-0 / packing notes),
        so extra prefetches only add issue-port pressure. Only the `ctxSyms` header,
        which was the serial chase, benefits.
      - **Within-row beats linear cross-row.** Switching `pidx` to a linear `idx+k`
        (crossing rows) regressed at every distance and got worse with distance (at
        -percent 1: base 87.5 -> L8 84.6 -> L16 83.3 -> L24 78.5 -> L32 77.7). The
        cross-row prefetch has to load *colder* next-row neighbours to compute the
        future ctx, and that load cost exceeds the latency it hides. Keep it within
        the 16-voxel row (`px = x + anvilPfDist; px < 16`).
      Encode core is mildly prefetch-limited, not bound — consistent with the
      "mostly overlapped" dead-end note; this recovers the small exposed slice only.

- [ ] **Reduce per-residual O(K) cost.** The candidate map/unmap added an O(K) scan per
      residual (~7% of voxels). Profile and see if it's worth optimizing (e.g. small
      bitset for candidate membership, or skip the scan when nCand==0).

## Notes / dead ends (don't repeat)

- **(anvil/speed) The codec is memory-latency-bound on the random context lookup;
  the profile's "GC" and "divide" costs are mostly mirages.** Hot path is
  `codeVoxelEnc/Dec` + `bit` + `update` + `bumpCtx` (~50% of samples), and what
  stalls it is the cache-miss-class load into the 4M-entry context store at the
  Lemire-hashed `anvilCtx` slot — one effectively-random access per voxel. That
  sparsity is exactly what buys the ratio (AN6 chose 22 bits *because* finer
  contexts compress better), so it can't be shrunk without regressing ratio.
  - **Tiny cache-resident context stores barely help speed — measured, dead end.**
    Swept `anvilCtxBits` 22 -> 8 to force the per-context arrays into L2/L1 (working
    set ~340MB -> ~21KB), expecting the "memory-latency bound" framing to predict a
    big speedup once cache-resident. It does NOT: core-loop `-bench` peaks at bits=12
    (L2, ~344KB) at only **+6% encode / +7% decode** (86.0/115.2 -> 91.2/122.9
    Mvox/s), and *reverses* below that (bits=10/8 are slower than 12) because the
    wrecked ratio balloons the per-context symbol lists toward the 96-entry cap, so
    the serial rank-scan/bubble/rANS work grows faster than the cache win. Meanwhile
    ratio collapses: 0.4551(22) -> 0.4670(16) -> 0.5461(12) -> 0.7935(8). A ~6% speed
    gain costs 20-75% ratio — nowhere near an acceptable trade. The deeper lesson: the
    random context *load* is NOT the exposed bottleneck. If it were, a 16000x smaller
    store would have given a large speedup, not ~6%. The real limiter is the serial
    coding core (bitChance updates, list bubbling, sequential rANS); the memory access
    is mostly overlapped with it. Don't re-run the context-size sweep for speed.
  Two more consequences measured the hard way (both reverted):
  - **Reciprocal-multiply for the `bitChance.update` divide is noise/negative.**
    `n=count+delta` is bounded (≤19), so `diff/n` was replaced by a verified
    `(diff*recip[n])>>32` table. `update` was 7% flat in the profile, but the
    divide overlaps the context-load latency — the CPU is stalled on memory anyway
    — so removing it freed nothing (decode ~115 -> ~111 Mvox/s, slightly worse).
    Don't retry per-bit divide elimination.
  - **Array-of-structs + pointerless context store buys ~3%, not worth it.** Packed
    `zeroCtx/oneCtx/twoCtx/threeCtx/ctxHits` into one `ctxEntry[ctx]` (one cache
    line/voxel) and moved the per-context symbol/freq lists into flat `symPool`/
    `freqPool` arenas (referenced by off+len), eliminating the 8.4M slice-header
    pointers the GC scanned. It worked as designed — profiled `scanobject` dropped
    16% -> 1.2% — but wall-clock only moved ~+3% (enc ~88 -> ~90, dec ~111 -> ~114
    over 4 runs each) because Go's **concurrent** GC was already hiding most of
    that scan on spare cores, and the freed cycles were re-spent on pool-index
    bounds checks. Verified lossless, ratio identical, but the pool-allocator
    complexity isn't worth a noise-level gain. Reverted; design is in git history
    if a future change makes the context store hot enough to revisit.

- **(anvil/speed) SIMD is the wrong tool for the coding core — exhausted.** The
  inner loop is a strict serial recurrence: each voxel's context depends on the
  previous decoded voxel (the W neighbor), the per-bit `bitChance` model updates
  in place, and the rANS state is sequential. Nothing vectorizes across voxels.
  Interleaved/multi-stream rANS (the classic SIMD/ILP rANS win) needs independent
  or static probabilities; splitting the adaptive model into N sub-streams
  fragments it and regresses ratio (already tried — "split rANS streams regressed
  too much, no speed win"). The only SIMD-amenable work is the bulk memory scans
  (`causalNeighborsAirSIMD`, `allZeroU16SIMD`), which are already vectorized.

- **(anvil) Explicit escape bit is noise.** The context-list escape is coded as the
  sentinel value `len-1` through `rankNz`. Splitting it into a dedicated per-(agr,len)
  adaptive escape bit (coded after the rank-0 match bit, removing the sentinel) moved
  0.4696 -> 0.4695 at -percent 2 — pure noise. Escapes are rare enough that the
  sentinel was already cheap; not worth the extra `escCtx` array. Don't rebuild.
- **(anvil) Decoupling `zeroCtx`'s (limit,delta) from the integer zero-flag role is
  noise.** After AN4, gave the per-context match bit its own `ctxLimit/ctxDelta` and
  swept independently — best was the same 14,5 as the shared `zero{}` (0.4706), no
  gain. They want the same rate; keep them shared.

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
