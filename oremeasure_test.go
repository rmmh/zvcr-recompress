package main

import (
	"math/rand/v2"
	"testing"
)

// TestOreBodyInlineBitCost measures the ground-truth cost, in bits, that one ore
// body adds to the real anvil codec stream. The method is exactly the framing in
// CLAUDE.md/ore.md: encode an all-rock region (every section constant -> 0 ANS
// payload bytes), then place a single ore body into the rock and re-encode. The
// delta is the marginal in-codec cost of that body. This is the number any
// parametric side-channel must beat to be worth shipping.
//
// It also reports the current parametric packing size (marshalOreParamRecords)
// for the same bodies so the gap between "inline" and "packed" is visible.
//
// Run: go test -run TestOreBodyInlineBitCost -v .
func TestOreBodyInlineBitCost(t *testing.T) {
	const (
		rockAtom = uint16(1)
		oreAtom  = uint16(2)
		// Work area: a window of chunks around the body so neighbour context is
		// realistic but the region stays cheap to allocate.
		sectionCount = 3 // height 48
		originX      = 224
		originY      = 24
		originZ      = 224
	)

	sizes := []struct {
		size, samples int
	}{
		{64, 8}, {33, 16}, {20, 12}, {17, 12}, {12, 12}, {9, 12}, {4, 12},
	}

	// Confirm the all-rock baseline really is zero payload (constant sections).
	if base := encodeAllRockOnly(sectionCount); base != 0 {
		t.Fatalf("all-rock baseline payload = %d bytes, expected 0", base)
	}

	t.Logf("%-6s %-8s %-12s %-12s %-12s %-10s", "size", "voxels", "inline_bits", "bits/voxel", "param_bits", "param/inl")
	for _, sc := range sizes {
		rng := rand.New(rand.NewPCG(uint64(sc.size), 7))
		var sumInlineBits, sumParamBits, sumVoxels float64
		n := 0
		for i := 0; i < sc.samples; i++ {
			blob := GenerateOreBlob(OreType{Size: sc.size}, originX, originY, originZ, rng)
			if len(blob.Voxels) == 0 {
				continue
			}
			voxels := make([][3]int, len(blob.Voxels))
			for j, v := range blob.Voxels {
				voxels[j] = [3]int{v[0] + originX, v[1] + originY, v[2] + originZ}
			}

			inlineBytes := encodeOreBodyInline(voxels, oreAtom, sectionCount)

			// Current parametric packing cost for this single body.
			fit := FitOreBlob(voxels, sc.size)
			rec := quantizeOreFit(oreAtom, sc.size, fit)
			paramBytes := len(marshalOreParamRecords([]oreParamRecord{rec}))

			sumInlineBits += float64(inlineBytes) * 8
			sumParamBits += float64(paramBytes) * 8
			sumVoxels += float64(len(voxels))
			n++
		}
		if n == 0 {
			continue
		}
		inlineBits := sumInlineBits / float64(n)
		paramBits := sumParamBits / float64(n)
		t.Logf("%-6d %-8.1f %-12.1f %-12.3f %-12.1f %-10.2f",
			sc.size, sumVoxels/float64(n), inlineBits, inlineBits/(sumVoxels/float64(n)),
			paramBits, paramBits/inlineBits)
	}
}

// encodeAllRockOnly encodes a small all-rock region and returns total ANS
// payload bytes (should be 0 because every section is constant).
func encodeAllRockOnly(sectionCount int) int {
	zr, blocks := newRockRegion(sectionCount)
	return len(encodeLayerPayload(zr, blocks, sectionCount))
}

// encodeOreBodyInline places one ore body into an all-rock region and returns
// the total ANS payload bytes, which (baseline being 0) is the body's marginal
// in-codec cost.
func encodeOreBodyInline(voxels [][3]int, oreAtom uint16, sectionCount int) int {
	zr, blocks := newRockRegion(sectionCount)
	for _, v := range voxels {
		setRegionVoxel(blocks, sectionCount, v[0], v[1], v[2], oreAtom)
	}
	return len(encodeLayerPayload(zr, blocks, sectionCount))
}

// newRockRegion builds a region whose chunks in a central window are marked
// present and filled with a single rock atom. Only the window is allocated; the
// rest of the 1024 segments stay absent (HasSegment == 0) and are skipped by the
// encoder.
func newRockRegion(sectionCount int) (*ZVRegion, *[1024][][]uint16) {
	const rockAtom = uint16(1)
	zr := &ZVRegion{}
	blocks := &[1024][][]uint16{}
	// Central 6x6 chunk window: chunks 11..16 in both axes (X/Z 176..271).
	for cx := 11; cx <= 16; cx++ {
		for cz := 11; cz <= 16; cz++ {
			seg := cx*32 + cz
			zr.Segments[seg].HasSegment = 1
			secs := make([][]uint16, sectionCount)
			for s := range secs {
				sec := make([]uint16, 4096)
				for i := range sec {
					sec[i] = rockAtom
				}
				secs[s] = sec
			}
			blocks[seg] = secs
		}
	}
	return zr, blocks
}

// setRegionVoxel writes an atom at absolute (x,y,z) using the same seg/sec/idx
// mapping the encoder and setOreHint use. No-op if outside an allocated chunk.
func setRegionVoxel(blocks *[1024][][]uint16, sectionCount, x, y, z int, atom uint16) {
	if x < 0 || x >= 512 || z < 0 || z >= 512 || y < 0 || y >= sectionCount*16 {
		return
	}
	seg := (x/16)*32 + z/16
	if blocks[seg] == nil {
		return
	}
	secIdx := y / 16
	if secIdx >= len(blocks[seg]) || blocks[seg][secIdx] == nil {
		return
	}
	idx := (y&15)*256 + (z&15)*16 + (x & 15)
	blocks[seg][secIdx][idx] = atom
}
