# zvcr-recompress

Experimental recompressor for 2b2t `.zvcr3` Minecraft region archives. It decodes
the embedded chunk/section block data and re-encodes it with a custom entropy
coder, aiming for a smaller archive than the original zstd-only packing.

> ⚠️ **This is AI slop.** Almost all of the code, the tuning history in
> `todo.md`, and this README were written by an LLM (Claude) iterating against a
> single objective: shrink the geometric-mean compression ratio on a real region
> corpus. It is a research toy, not production software. There are no stability
> guarantees, the CLI surface is minimal, and large parts of the design notes are
> a stream-of-consciousness experiment log. Read accordingly.

## What it does

- Parses `.zvcr3` containers (see the official format at
  <https://github.com/2b2tplace/zvcr>) and decodes per-section block palettes and
  voxel data.
- Re-encodes block data with an **AnvilPacker-style rank coder** (`anvil.go`):
  for each voxel it hashes the three causal neighbours into a context, codes the
  block's rank in a per-context self-organizing symbol list, and uses a FLIF-style
  exp/mantissa integer coder over count-limited adaptive bits. The whole region
  buffer is then zstd-wrapped.
- Can verify losslessness with a full encode→decode roundtrip.

The current geometric-mean ratio (new size / original) is roughly **0.45** on the
test corpus. The blow-by-blow of how it got there — match coders, logistic
mixing/SSE stacks that were tried and reverted for speed, ore-noise
canonicalization, palette order-1 coding — lives in `todo.md`.

## Build

```sh
go build -o zvcr-recode .
```

## Usage

```sh
# recompress (transcode) a directory of regions and print the ratio
./zvcr-recode -zstd-level 1 -transcode -pred3d region/

# verify the encode→decode roundtrip is lossless
./zvcr-recode -zstd-level 1 -transcode -pred3d -verify region/

# dump decoded file info and block statistics
./zvcr-recode -dump region/

# work on a deterministic sample of the corpus (faster iteration)
./zvcr-recode -zstd-level 1 -transcode -pred3d -percent 5 region/
```

The last line of `-transcode` output is the geometric-mean ratio (lower is
better). Key flags: `-pred3d` selects the 3D context codec, `-percent` samples a
seeded subset of files, `-verify` gates losslessness, `-zstd-level` sets the
outer zstd level.

## Layout

- `anvil.go` — the rank/context block codec (the interesting part)
- `palcode.go` — adaptive order-1 palette coding
- `ans.go` — ANS entropy coder
- `zvcr.go` — `.zvcr3` container loader
- `main.go` — CLI driver and corpus sampling
- `todo.md` — the (long, messy) tuning log
- `CLAUDE.md` — how to measure ratio/speed and verify correctness

## License

No license — provided as-is for reference and tinkering.
