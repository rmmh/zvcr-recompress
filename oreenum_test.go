package main

import (
	"encoding/hex"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"testing"
)

// canonicalShape lives in orecat.go (shared with the catalog matcher).

// TestOreShapeDatabase enumerates all distinct shapes for ore sizes 1-10,
// sampling until every shape has been seen at least 10 times.
// Output per size: one file "shapes_SIZE.txt" with lines "hexbitset count".
//
// This is a slow (hundreds of millions of samples) catalog *regenerator*, not a
// correctness check, and it writes shapes_*.txt into the working dir. It is opt-in
// only: run with ORE_ENUM=1 go test -run TestOreShapeDatabase. Plain `go test`
// skips it so it never clobbers the committed catalogs or stalls the suite.
func TestOreShapeDatabase(t *testing.T) {
	if os.Getenv("ORE_ENUM") == "" {
		t.Skip("set ORE_ENUM=1 to regenerate the ore shape catalogs (slow)")
	}
	for size := 1; size <= 10; size++ {
		shapes := map[string]*int{} // hex -> count
		rng := rand.New(rand.NewPCG(uint64(size)*31, 17))

		batchSize := 1_000_000
		maxBatches := 500
		lastNewAt := 0
		staleLimit := 20 // stop after 20M with no new shapes

		for batch := 0; batch < maxBatches; batch++ {
			newThisBatch := 0
			for i := 0; i < batchSize; i++ {
				dir := rng.Float64() * math.Pi
				y0 := rng.IntN(3) - 2
				y1 := rng.IntN(3) - 2
				noise := make([]float64, size)
				for j := range noise {
					noise[j] = rng.Float64()
				}
				voxels := generateExactBlob(size, dir, y0, y1, noise)
				if len(voxels) == 0 {
					continue
				}
				key := hex.EncodeToString(canonicalShape(voxels))
				if c, ok := shapes[key]; ok {
					*c++
				} else {
					v := 1
					shapes[key] = &v
					newThisBatch++
				}
			}

			if newThisBatch > 0 {
				lastNewAt = batch
			}

			if batch-lastNewAt >= staleLimit {
				t.Logf("size=%2d: %d shapes, converged after %dM samples (last new at %dM)",
					size, len(shapes), batch+1, lastNewAt+1)
				break
			}

			if batch%100 == 99 {
				t.Logf("size=%2d: %d shapes @ %dM samples, last_new=%dM",
					size, len(shapes), batch+1, lastNewAt+1)
			}
		}

		// Collect and sort by count descending.
		type entry struct {
			hex   string
			count int
		}
		entries := make([]entry, 0, len(shapes))
		for k, c := range shapes {
			entries = append(entries, entry{k, *c})
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].count > entries[j].count
		})

		fname := fmt.Sprintf("shapes_%d.txt", size)
		f, err := os.Create(fname)
		if err != nil {
			t.Fatalf("create %s: %v", fname, err)
		}
		for _, e := range entries {
			fmt.Fprintf(f, "%s %d\n", e.hex, e.count)
		}
		f.Close()
		t.Logf("size=%2d: wrote %d shapes to %s", size, len(entries), fname)
	}
}
