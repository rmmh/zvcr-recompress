package main

import "fmt"

// In-band ore extraction (-oreinband). EXPERIMENT.
//
// The catalog side-channel (-orecat) regressed the ratio purely because it
// re-stored each body's POSITION (delta-coded bbox coords), which the AnvilPacker
// rank coder already pays for implicitly at the stone->ore transition. This path
// removes the position entirely: the shape decision is coded *in-band*, in the
// anvil RANS stream, at the moment the rank coder first decodes the body.
//
// Mechanism (decoder-reconstructible, so encoder and decoder stay bit-symmetric):
//   - A "trigger" is the raster-first voxel of a 6-connected ore component, which
//     the decoder recognizes as: a voxel decoded to a cataloged-size ore atom with
//     no causal same-atom face neighbor (x-1, y-1, z-1). For a component fully
//     inside one 16^3 section this is guaranteed at its raster-first voxel (any
//     same-atom face neighbor would be in the same component, hence either
//     raster-earlier -> contradiction, or in another section -> not in-section).
//   - At every trigger we code one adaptive "matched" bit. matched=1 -> code the
//     catalog shape index (FLIF integer coder), then fill the rest of the body
//     into the skip overlay so those voxels are skip-coded (omitted from the
//     stream); matched=0 -> the body is coded normally by the rank coder.
//   - The body is anchored at the trigger voxel (= the shape's raster-first voxel),
//     so no coordinates are ever stored.
//
// Only components that fall entirely within one section and whose canonical bitset
// is in the size-class catalog are extracted; everything else is left to the rank
// coder unchanged. Gated by the global flag below (set identically for both halves
// of a -transcode/-verify run), so no on-disk format change is needed to measure.
//
// RESULT (2026-06-19): lossless (-verify clean) but still REGRESSES, kept opt-in.
// -percent 2: baseline 0.4565 -> 0.4583 (+0.39%); -percent 5: 0.4551 -> 0.4569
// (+0.40%). This confirms the diagnosis behind -orecat's +1.5%: eliminating the
// per-body position recovers ~3/4 of that regression (orecat +1.5% -> inband +0.4%),
// but cannot beat baseline. The residual loss is the in-band matched-bits (coded at
// every cataloged-size ore-component entry, matched or not) plus the shape symbols,
// which together exceed the savings from skip-coding the body — and that saving is
// ~0, because for ~4-voxel bodies the rank coder already codes the scattered specks
// near-free from warm causal context. Net: catalog sizes 3-10 are simply not
// profitable to extract by any means. The remaining ore prize is the large
// uncatalogued size-33/64 blobs, where skipping N-1 voxels is real savings.

// oreInbandEnabled opts in to in-band catalog ore extraction (-oreinband). Off by
// default; mutually exclusive with -orecat and -oresize.
var oreInbandEnabled bool

// Instrumentation (-debug oreinband). Accumulated on the ENCODE side only (decode
// would double-count under -transcode). Reverted after the measurement.
var (
	oreInbandDebug   bool
	oreInbandTrig    [oreCatMaxSize + 1]int64 // matched-bit decisions coded (component entries)
	oreInbandMatched [oreCatMaxSize + 1]int64 // entries that matched (=1)
	oreInbandSkipVox [oreCatMaxSize + 1]int64 // body voxels skip-coded (filled)

	// component-level coverage, accumulated in buildInbandTriggers
	oreInbandComps   int64 // cataloged-size 6-connected components seen
	oreInbandCompVox int64 // their total voxels
	oreInbandSpanned int64 // rejected: spans >1 section
	oreInbandNoCat   int64 // rejected: canonical bitset not in catalog head
	oreInbandKept    int64 // extracted (in map)

	oreInbandAnsBytes int64 // total pre-zstd anvil ANS payload bytes (encode)
)

func printOreInbandSummary() {
	var tT, tM, tS int64
	fmt.Println("ore in-band summary (per size class):")
	fmt.Println(" size  triggers   matched  matchRate  skipVox  skip/matched")
	for s := 3; s <= oreCatMaxSize; s++ {
		if oreInbandTrig[s] == 0 {
			continue
		}
		rate := float64(oreInbandMatched[s]) / float64(oreInbandTrig[s])
		var spm float64
		if oreInbandMatched[s] > 0 {
			spm = float64(oreInbandSkipVox[s]) / float64(oreInbandMatched[s])
		}
		fmt.Printf(" %4d  %8d  %8d   %6.3f  %7d   %6.3f\n",
			s, oreInbandTrig[s], oreInbandMatched[s], rate, oreInbandSkipVox[s], spm)
		tT += oreInbandTrig[s]
		tM += oreInbandMatched[s]
		tS += oreInbandSkipVox[s]
	}
	var rate float64
	if tT > 0 {
		rate = float64(tM) / float64(tT)
	}
	fmt.Printf(" ALL   %8d  %8d   %6.3f  %7d\n", tT, tM, rate, tS)
	fmt.Printf("total pre-zstd anvil ANS payload: %d bytes\n", oreInbandAnsBytes)
	fmt.Printf("components: cataloged-size %d (%d vox); rejected spanning %d, no-catalog %d; kept %d\n",
		oreInbandComps, oreInbandCompVox, oreInbandSpanned, oreInbandNoCat, oreInbandKept)
	if oreInbandComps > 0 {
		fmt.Printf("  keep rate %.3f, skipped %d vox of %d cataloged-size ore vox (%.3f)\n",
			float64(oreInbandKept)/float64(oreInbandComps), tS, oreInbandCompVox,
			float64(tS)/float64(oreInbandCompVox))
	}
}

// inbandSection carries the per-section state the anvil coder needs to drive the
// in-band path. isOre/oreSize are region-constant (shared slices); trigger is the
// per-section localIdx -> shapeIdx map (encode side only; nil on decode, where the
// matched bits are read from the stream instead).
type inbandSection struct {
	isOre   []bool      // atom -> participates (cataloged size class 3..10)
	oreSize []int       // atom -> OreFeature size class
	trigger map[int]int // section-local idx (y*256+z*16+x) -> catalog shape index
}

// buildInbandLookup derives the region-constant atom tables: which atoms are
// cataloged-size ores eligible for in-band extraction, and their size class.
func buildInbandLookup(bc *blockClass) (isOre []bool, oreSize []int) {
	oreSize = bc.oreFeatureSize
	isOre = make([]bool, len(oreSize))
	for atom, sz := range oreSize {
		if sz >= 3 && sz <= oreCatMaxSize && catalogForSize(sz) != nil {
			isOre[atom] = true
		}
	}
	return isOre, oreSize
}

// rasterLessVoxel reports whether voxel a precedes b in the anvil raster order
// (y outermost, then z, then x), matching the section coding loop.
func rasterLessVoxel(a, b oreHintVoxel) bool {
	if a.y != b.y {
		return a.y < b.y
	}
	if a.z != b.z {
		return a.z < b.z
	}
	return a.x < b.x
}

// buildInbandTriggers maps each section to the trigger voxels of the catalog-matched
// ore components that lie entirely within it: section-local trigger idx -> shape idx.
// Key is [segmentIndex, sectionIdx].
func buildInbandTriggers(seed *[1024][][]uint16, bc *blockClass, sectionCount int) map[[2]int]map[int]int {
	components := oreHintComponents(seed, bc, sectionCount)
	out := map[[2]int]map[int]int{}
	for _, c := range components {
		cat := catalogForSize(c.size)
		if cat == nil {
			continue
		}
		if oreInbandDebug {
			oreInbandComps++
			oreInbandCompVox += int64(len(c.voxels))
		}
		seg0 := (c.voxels[0].x/16)*32 + (c.voxels[0].z / 16)
		sec0 := c.voxels[0].y / 16
		voxels := make([][3]int, len(c.voxels))
		rf := 0
		inSection := true
		for i, v := range c.voxels {
			voxels[i] = [3]int{v.x, v.y, v.z}
			if (v.x/16)*32+(v.z/16) != seg0 || v.y/16 != sec0 {
				inSection = false
			}
			if rasterLessVoxel(v, c.voxels[rf]) {
				rf = i
			}
		}
		if !inSection {
			if oreInbandDebug {
				oreInbandSpanned++
			}
			continue
		}
		idx, ok := cat.lookup[string(canonicalShape(voxels))]
		if !ok {
			if oreInbandDebug {
				oreInbandNoCat++
			}
			continue
		}
		if oreInbandDebug {
			oreInbandKept++
		}
		tv := c.voxels[rf]
		localIdx := (tv.y%16)*256 + (tv.z%16)*16 + (tv.x % 16)
		key := [2]int{seg0, sec0}
		m := out[key]
		if m == nil {
			m = map[int]int{}
			out[key] = m
		}
		m[localIdx] = idx
	}
	return out
}

// fillInbandBody writes a matched body's non-trigger voxels into the skip overlay
// (length 4096, section-local), anchoring the catalog shape at the trigger voxel
// (twx, twy, twz are world coords). Used identically by encoder and decoder.
func fillInbandBody(overlay []uint16, baseX, baseY, baseZ int, cat *sizeCatalog, shapeIdx, twx, twy, twz int, atom uint16) {
	if cat == nil || shapeIdx < 0 || shapeIdx >= len(cat.bitsets) {
		return
	}
	voxels := catalogShapeVoxels(cat.bitsets[shapeIdx])
	if len(voxels) == 0 {
		return
	}
	// Shape's raster-first local voxel maps onto the trigger.
	rf := voxels[0]
	for _, v := range voxels[1:] {
		if v[1] < rf[1] || (v[1] == rf[1] && (v[2] < rf[2] || (v[2] == rf[2] && v[0] < rf[0]))) {
			rf = v
		}
	}
	ox, oy, oz := twx-rf[0], twy-rf[1], twz-rf[2]
	for _, v := range voxels {
		wx, wy, wz := ox+v[0], oy+v[1], oz+v[2]
		if wx == twx && wy == twy && wz == twz {
			continue // trigger voxel is coded normally
		}
		overlay[(wy-baseY)*256+(wz-baseZ)*16+(wx-baseX)] = atom
	}
}
