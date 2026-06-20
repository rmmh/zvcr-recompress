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

// canonicalShape returns a canonical bitset representation of a voxel set,
// translation-normalized to have its bounding box minimum at the origin.
// Format: [w, h, d] followed by ceil(w*h*d/8) bitmap bytes, bit index =
// x + z*w + y*w*d (x-fastest, then z, then y).
func canonicalShape(voxels [][3]int) []byte {
	if len(voxels) == 0 {
		return nil
	}
	minX, minY, minZ := voxels[0][0], voxels[0][1], voxels[0][2]
	maxX, maxY, maxZ := minX, minY, minZ
	for _, v := range voxels[1:] {
		if v[0] < minX {
			minX = v[0]
		}
		if v[0] > maxX {
			maxX = v[0]
		}
		if v[1] < minY {
			minY = v[1]
		}
		if v[1] > maxY {
			maxY = v[1]
		}
		if v[2] < minZ {
			minZ = v[2]
		}
		if v[2] > maxZ {
			maxZ = v[2]
		}
	}
	w := maxX - minX + 1
	h := maxY - minY + 1
	d := maxZ - minZ + 1
	nbits := w * h * d
	nbytes := (nbits + 7) / 8
	out := make([]byte, 3+nbytes)
	out[0] = byte(w)
	out[1] = byte(h)
	out[2] = byte(d)
	for _, v := range voxels {
		x := v[0] - minX
		y := v[1] - minY
		z := v[2] - minZ
		idx := x + z*w + y*w*d
		out[3+idx/8] |= 1 << (idx % 8)
	}
	return out
}

// TestOreShapeDatabase enumerates all distinct shapes for ore sizes 1-10,
// sampling until every shape has been seen at least 10 times.
// Output per size: one file "shapes_SIZE.txt" with lines "hexbitset count".
func TestOreShapeDatabase(t *testing.T) {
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
