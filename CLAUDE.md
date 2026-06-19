# zvcr_tools — working notes

Minecraft region (`.zvcr3`) recompression, ANS format version 9 (enabled with
`-pred3d`). The **block codec is the AnvilPacker-style rank coder** (`anvil.go`):
per voxel it hashes the 3 causal neighbors into a context and codes the block's
rank in a per-context self-organizing symbol list, with a FLIF exp/mantissa
integer coder over count-limited adaptive bits. Non-constant sections are
DataType 11; constant (K==1) sections are DataType-10 bare palette refs. See
the "Ideas from AnvilPacker" section of `todo.md` for the design and tuning
history.

## Measuring an optimization (ratio and/or speed)

All measurements use the compiled binary against the real `region/` corpus. **Do
not trust the synthetic Go benchmarks for anything ratio- or palette-sensitive** —
their tiny palette hides the costs that dominate real data.

### 1. Build

```sh
go build -o zvcr-recode .
```

### 2. Ratio (the primary metric)

```sh
./zvcr-recode -zstd-level 1 -transcode -pred3d -percent 2 region/ | tail -1
```

- The last line is the **geometric-mean ratio** (new size / orig size). Lower is better.
- `-percent 2` selects a deterministic ~2% sample of the corpus (seeded) — fast
  iteration loop. Use `-percent 5` (or higher) to confirm a win generalizes before
  committing anything marginal.
- **Baseline to beat is whatever `git stash`/`HEAD` currently produces** — re-measure
  HEAD in the same run when in doubt; absolute numbers drift as the format changes.

### 3. Correctness — always before committing a format change

```sh
./zvcr-recode -zstd-level 1 -transcode -pred3d -verify -percent 2 region/
go test .
```

- `-verify` does a full encode→decode roundtrip and prints `VERIFICATION FAILED: N
  mismatches` to **stderr** on any mismatch. No such line = lossless. Capture stderr
  (`2>&1`) and grep for `fail`.
- `go test .` runs the unit roundtrip (`TestRegionAnvilRoundtrip`). Note its palette
  is tiny, so it can pass while real data fails — `-verify` is the real gate.
- Encoder and decoder must stay bit-symmetric. Any value used to pick a context or
  build a residual mapping **must be reconstructible from causal data on the decode
  side**.

### 4. Speed (when that's the goal)

```sh
/usr/bin/time -v ./zvcr-recode -zstd-level 1 -transcode -pred3d -percent 5 region/ 2>&1 \
  | grep -E "Geometric|wall clock|Maximum resident"
```

Profile with `-cpuprofile cpu.prof` then `go tool pprof`. `transcode` does both
encode and decode, so wall time covers both; isolate with the profile if needed.

### 5. Instrumenting distributions

To understand where bits go, temporarily add global counters in `anvil.go` and
print them with `-debug pred3d`, then **revert the instrumentation**
(`git checkout`) before the real change.

## Constraints / conventions

- **Never regress the ratio** to gain speed (and vice-versa) without explicit say-so.
  Even ~0.2% counts. Re-check at `-percent 2` and confirm at higher percent.
- Commit after each verified improvement, with the before→after ratio in the message.
