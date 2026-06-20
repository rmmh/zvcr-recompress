# Ore Body Shape Analysis

Analysis of Minecraft 1.26.1.2 ore generation for compression via parametric
subtraction before ANS encoding.

## OreFeature Algorithm (most ores)

A blob is a **chain of `size` overlapping spheres along a line segment**:

1. `dir = nextFloat() * pi` — random angle in XZ plane
2. Line endpoints at `origin +/- (sin(dir), 0, cos(dir)) * size/8`
3. `yOff0, yOff1 = nextInt(3) - 2` each — Y jitter at endpoints, values in {-2,-1,0}
4. For each sphere i=0..size-1:
   - Center at lerp(i/size) along the line
   - `noise[i] = nextDouble()` in [0,1)
   - `radius = ((sin(pi*t) + 1) * noise * size/16 + 1) / 2`
5. Cull spheres fully contained in others
6. Rasterize: voxel included if distance from any sphere center < radius

The `+1` in the radius formula guarantees minimum radius 0.5 — every surviving
sphere contributes at least ~1 voxel.

**ScatteredOreFeature** (ancient debris only): random scatter, much simpler, not
worth parametric modeling.

## Shape Statistics

| Size | Example ores          | Mean voxels | Bbox (X×Y×Z) | Zero% |
|------|-----------------------|-------------|---------------|-------|
| 64   | granite/diorite/tuff  | 682         | 14.6×8.4×14.5 | 0     |
| 33   | dirt/gravel/clay      | 112         | 7.7×4.8×7.6   | 0     |
| 20   | copper_large          | 33          | 4.9×3.3×4.9   | 0     |
| 17   | coal                  | 22          | 4.1×2.9×4.1   | 0     |
| 12   | diamond_large         | 12          | 3.0×2.7×3.0   | 0     |
| 9    | iron/gold             | 6.8         | 2.2×2.3×2.2   | 0     |
| 4    | diamond_small         | 2.0         | 1.7×1.7×1.7   | 24    |
| 3    | emerald               | 0.5         | 1.2×1.1×1.2   | 65    |

## Quantization Sensitivity

How many bits per parameter (same depth for dir and each noise[i]) before the
voxel set matches exactly? "Both%" = fraction of blobs with identical voxels
when dir and all noise values are quantized to that many bits. yOff is always
exact (3 values = 1.58 bits each).

| Size | 4-bit Both% (total bits) | 6-bit Both% (total bits) | 8-bit Both% (total bits) |
|------|--------------------------|--------------------------|--------------------------|
| 64   | 0%   (263)               | 1%   (393)               | 13%  (523)               |
| 33   | 2%   (139)               | 24%  (207)               | 72%  (275)               |
| 17   | 37%  (75)                | 75%  (111)               | 94%  (147)               |
| 9    | 83%  (43)                | 94%  (63)                | 98%  (83)                |
| 4    | 84%  (23)                | 95%  (33)                | 98%  (43)                |

Compare to raw voxel encoding (combinatorial): size 64 ~ 2750 bits, size 33 ~
744 bits, size 17 ~ 198 bits, size 9 ~ 72 bits, size 4 ~ 25 bits.

**Key finding**: large blobs (size 33, 64) are extremely sensitive to noise
quantization because small radius changes flip many surface voxels. Exact
parametric match needs 8-10+ bits per sphere, eating much of the savings.
Small blobs (size <=12) quantize cheaply but have fewer raw bits to save.

## Geometric Fitting (from observed voxels)

PCA on XZ coordinates recovers `dir` to <1 degree for large blobs (size 33+).
Cross-section area profile along the principal axis recovers per-sphere radii.
Y tip analysis recovers yOff0/yOff1. Jaccard similarity of fitted vs real:

| Size | Fitted Jaccard | Dir error |
|------|---------------|-----------|
| 64   | 0.83          | 0.2°      |
| 33   | 0.76          | 0.9°      |
| 17   | 0.72          | 3.1°      |
| 9    | 0.71          | 20°       |

## Subtraction Layer Order

Ores are placed in a fixed order during worldgen; later ores overwrite earlier
ones. For encoding, subtract in **reverse** placement order (highest layer
first) so each subtraction is clean:

| Layer | Ores (subtract first → last)                    |
|-------|-------------------------------------------------|
| 10    | emerald                                         |
| 9     | infested                                        |
| 8     | lapis                                           |
| 7     | diamond (small/medium/large/buried)              |
| 6     | redstone                                        |
| 5     | copper (small/large)                             |
| 4     | gold                                            |
| 3     | iron (upper/middle/small)                        |
| 2     | coal (upper/lower)                               |
| 1     | dirt, gravel, clay                               |
| 0     | granite, diorite, andesite, tuff (size 64 blobs) |

## Small Ore Shape Enumeration

For small ore sizes (≤10), the continuous parameter space (dir, yOff, noise)
maps to a **finite** set of distinct voxel shapes after rasterization. Dense
random sampling (500M+ samples per size) gives these counts:

| Size | Distinct shapes | Entropy (bits) | Max bbox | Bitset fits in |
|------|-----------------|---------------|----------|----------------|
| 3    | 34              | 1.5           | 2×2×2    | uint32         |
| 4    | 87              | 4.8           | 2×3×2    | uint64         |
| 5    | 154             | —             | 2×3×2    | uint64         |
| 6    | 188             | —             | 2×3×2    | uint64         |
| 7    | 520             | 5.8           | 2×4×2    | uint64         |
| 8    | 556             | 5.5           | 2×4×2    | uint64         |
| 9    | 5303            | 6.6           | 4×4×4    | [12]byte       |
| 10   | 9428            | 8.4           | 4×4×4    | [12]byte       |

Sizes 1-2 always produce empty blobs. Sizes 3-8 are fully saturated (no new
shapes after 20M samples). Sizes 9-10 have a long tail of rare shapes at
rasterization boundaries but >99% of occurrences are covered by the first
~4000/~8000 shapes.

Shape catalogs with occurrence counts are in `shapes/shapes_N.txt`, format:
`hexbitset count` where hexbitset = `[w, h, d, bitmap...]` with bit index
`x + z*w + y*w*d` (x-fastest). Sorted by descending count.

**Key insight for encoding**: a codebook approach stores each ore body as
(shape_index, origin_x, origin_y, origin_z, atom_type) instead of per-voxel.
At the entropy rates above, a size-9 body costs ~6.6 bits for shape selection
vs ~240+ bits inline in the block codec. With ~168 size-9 bodies per chunk
(iron_upper alone is 90/chunk), this is a large win if matching works.

**Matching**: to identify a voxel cluster, compute its bounding box, normalize
to origin, pack the bitset, and do a single map lookup. Sizes 3-8 use a
`map[uint64]uint16` with zero allocation per lookup.

## Practical Encoding Strategy

Exact parametric match is expensive for large blobs (too many noise bits) and
unnecessary for small blobs (too few raw bits to save). The sweet spot is
**approximate parametric + residual delta**:

1. Fit parameters from observed voxels (PCA + cross-section profiling)
2. Quantize coarsely (4-6 bits) — get ~75-95% of voxels right
3. Encode the parameters
4. Let the existing rANS context model handle the residual flipped voxels,
   which are scattered surface errors with high local predictability

The actual bit savings depend on how cheaply the rANS coder handles the
residual, which can't be measured without integrating into the codec pipeline.

The biggest theoretical wins are in the size-33 blobs (dirt/gravel/clay: 67 per
chunk, 112 voxels each) where parametric encoding at 6 bits saves ~500 bits per
blob vs raw, even before accounting for partial-match residual savings.

## In-band catalog extraction (`-oreinband`, 2026-06-20) — DEAD END, kept opt-in

The "Key insight for encoding" above assumed inline ore voxels cost ~240+ bits/body,
making a (shape_index, position) codebook record a large win. That estimate is wrong
for real data: in pure synthetic rock a size-9 body costs ~240 bits, but in real
regions an ore cluster keeps the AnvilPacker rank coder's causal context *warm*, so
scattered specks are coded at a tiny fraction of a bit per voxel. Two experiments
nail this down.

`-orecat` (side-channel codebook) stored each body as (atom, delta-coded position,
shape index). Lossless but **+1.5%** at `-percent 2` (0.4565 → 0.4636). Measured
~5 B/body, dominated entirely by the **position** — the rank coder already pays the
stone→ore transition once, so the explicit coordinates were a second, redundant
payment. Skip-coding the matched voxels (omitting them from the block stream) gave
the *identical* 0.4636, proving the per-voxel match-bits were already near-free and
the whole regression was position. See `orecat.go`.

`-oreinband` removes the position entirely by coding the shape decision **in the
anvil RANS stream** at the body's first voxel, anchored there so no coordinates are
stored (`oreinband.go`). At each "trigger" — a voxel decoded to a cataloged-size ore
atom with no causal same-atom face neighbor, which is guaranteed at the raster-first
voxel of any component fully inside one 16³ section — it codes one per-size-class
adaptive matched-bit; on a hit it codes the catalog shape index (FLIF integer coder)
and skip-fills the rest of the body. Fully decoder-reconstructible, lossless
(`-verify` clean).

**Result: still regresses, just less.** `-percent 2` 0.4565 → 0.4583 (**+0.39%**);
`-percent 5` 0.4551 → 0.4569 (**+0.40%**). Eliminating position recovered ~3/4 of
orecat's regression (+1.5% → +0.4%), confirming position *was* the dominant cost —
but it cannot beat baseline.

**Why (`-debug oreinband`, `-percent 2`):** coverage is not the problem. Of 589,831
cataloged-size bodies (2.24M voxels) we extract 418,351 (71%) and skip-code 1.26M
voxels = **56% of all cataloged-size ore voxels**. Yet the pre-zstd anvil ANS payload
*grows* 15.98M → 16.05M (+70 KB) — so it isn't a zstd artifact; the entropy-coded
stream itself gets bigger. The skipped voxels were nearly free inline, while every
extracted body costs a matched-bit + a shape index, and for ~3.8-voxel bodies that
fixed per-body overhead exceeds the per-voxel saving.

| size | triggers | matched | matchRate | unmatched (paid, not extracted) |
|------|----------|---------|-----------|---------------------------------|
| 3    | 3,523    | 3,514   | 0.997     | 9       |
| 7    | 66,051   | 56,790  | 0.860     | 9,261   |
| 8    | 199,861  | 170,764 | 0.854     | 29,097  |
| 9    | 358,983  | 187,283 | 0.522     | 171,700 |

210K of the 628K matched-bits (33%) are spent on bodies we *don't* extract
(spanning-section or shape-not-in-catalog-head), and **size 9 — a near coin-flip at
0.52 — is 82% of that waste**, ~1 bit each. Sizes with no catalog (33/64) are never
touched (`isOre` is gated on `catalogForSize`), so no cost is paid there.

**Per-size gating doesn't rescue it.** A sweep over which size classes participate is
monotone toward baseline but never reaches it: all sizes 0.4583, drop 9 → `{3,7,8}`
0.4579, best single class `{8}` (85% match) 0.4577 (+44 KB pre-zstd). Every size
class is individually net-negative.

**Takeaway:** small cataloged ores (sizes 3–10) are unprofitable to extract by *any*
representation — side-channel, in-band, or selective — because the rank coder codes
them cheaper than the cheapest possible per-body shape record. The remaining ore
prize is the uncatalogued large size-33/64 blobs, where skipping N−1 body voxels is
real savings; the in-band trigger mechanism would carry over there, but needs a
parametric (radius/noise) shape coder, not catalog bitset matching. Both flags are
kept opt-in (off by default, default path byte-unchanged) as documented dead-ends.
