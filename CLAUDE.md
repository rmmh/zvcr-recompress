# zvcr_tools — working notes

Minecraft region (`.zvcr3`) recompression, ANS format version 9 (enabled with
`-pred3d`). The **default block codec is the AnvilPacker-style rank coder**
(`anvil.go`): per voxel it hashes the 3 causal neighbors into a context and codes
the block's rank in a per-context self-organizing symbol list, with a FLIF
exp/mantissa integer coder over count-limited adaptive bits — no prediction modes,
no match flag, no residual. Non-constant sections are DataType 11; constant (K==1)
sections are shared DataType-10 bare palette refs. It beats the legacy codec on
ratio (0.4898 vs 0.4903 at -percent 5) and is ~40% faster to encode / ~15% faster
to decode. See the "Ideas from AnvilPacker" section of `todo.md` for the design
and tuning history.

The **legacy codec** (`-legacy-pred`, code in `3dpred.go`) is the old path: 3D
context-adaptive prediction over 16×16×16 sections + a binary match coder + a
residual coder, all rANS-coded. Still present for comparison; the decoder picks
the codec per section from the DataType (11 = rank, 10 = legacy/constant), so the
format is self-describing and `-legacy-pred` only affects the encoder. The region
encode/decode loops in `zvcr.go` dispatch between the two.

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
- `go test .` runs the unit roundtrip (`TestRegion3DPredRoundtrip`). Note its palette
  is tiny, so it can pass while real data fails — `-verify` is the real gate.
- Encoder and decoder must stay bit-symmetric. Any value used to pick a context or
  build a residual mapping **must be reconstructible from causal data on the decode
  side** (e.g. the decoder doesn't know a non-DC sub-block's `dcVal`).

### 4. Speed (when that's the goal)

```sh
/usr/bin/time -v ./zvcr-recode -zstd-level 1 -transcode -pred3d -percent 5 region/ 2>&1 \
  | grep -E "Geometric|wall clock|Maximum resident"
```

Profile with `-cpuprofile cpu.prof` then `go tool pprof`. `transcode` does both
encode and decode, so wall time covers both; isolate with the profile if needed.

### 5. Instrumenting distributions

To understand where bits go, temporarily add global counters in `3dpred.go` and print
them from the `isDebug("pred3d")` block in `main.go`, run with
`-debug pred3d`, then **revert the instrumentation** (`git checkout`) before the real
change. This is how the residual/candidate/agreement distributions were measured.

## Constraints / conventions

- **Never regress the ratio** to gain speed (and vice-versa) without explicit say-so.
  Even ~0.2% counts. Re-check at `-percent 2` and confirm at higher percent.
- Commit after each verified improvement, with the before→after ratio in the message.
- Tuning knobs worth re-sweeping after any change to the residual mapping:
  `ResidualPowerExponent`/profile shape, the match-coder count cap (currently 128),
  and the context layout.
- Adding match-coder contexts has repeatedly *hurt* (sparsity: counts reset per
  section and finer contexts don't warm up). The wins have come from better
  *residual* modeling, not more match contexts.
