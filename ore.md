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
