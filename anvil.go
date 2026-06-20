package main

// AnvilPacker-style block codec. Every voxel is coded as the rank of its
// block value within a per-context self-organizing symbol list, with the rank
// coded by a FLIF-style exp/mantissa integer coder whose every bit has its own
// count-limited adaptive probability. Non-constant sections use DataType 11,
// constant (K==1) sections use DataType 10.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sort"
	"unsafe"
)

const (
	anvilCtxBits    = 22
	anvilCtxCount   = 1 << anvilCtxBits
	anvilCtxListCap = 96 // max symbols kept per context list (escape beyond)

	anvilExpectedCtxCount = 256
)

// Per-bit-role count-limited estimator parameters (A4). limit caps the counter
// (sets the slow steady-state learning rate); delta sets the initial fast rate.
const (
	zeroLimit, zeroDelta = 14, 5
	expLimit, expDelta   = 8, 3
	mantLimit, mantDelta = 8, 3
)

// bitChance is a count-limited adaptive binary probability (A4). p is P(bit==0)
// scaled to ANS_M and kept in [1, ANS_M-1]; count saturates at a per-role limit.
type bitChance struct {
	p     uint32
	count uint32
}

func newBitChance() bitChance { return bitChance{p: ANS_M / 2} }

func (bc *bitChance) update(bit, limit, delta uint32) {
	if bc.count < limit {
		bc.count++
	}
	n := bc.count + delta
	var target uint32
	if bit == 0 {
		target = ANS_M
	}
	if target >= bc.p {
		bc.p += (target - bc.p) / n
	} else {
		bc.p -= (bc.p - target) / n
	}
	if bc.p < 1 {
		bc.p = 1
	} else if bc.p > ANS_M-1 {
		bc.p = ANS_M - 1
	}
}

// nzCoder holds the adaptive bit probabilities for one FLIF integer context
// (A3): a zero flag, then per-position exponent (unary) and mantissa bits.
type nzCoder struct {
	zero bitChance
	exp  [16]bitChance
	mant [16]bitChance
}

func newNzCoder() *nzCoder {
	nz := &nzCoder{zero: newBitChance()}
	for i := range nz.exp {
		nz.exp[i] = newBitChance()
		nz.mant[i] = newBitChance()
	}
	return nz
}

// reset restores an nzCoder to its freshly-allocated state (every bitChance back
// to newBitChance), reusing the same struct so the region loop can reuse coders.
func (nz *nzCoder) reset() {
	nz.zero = newBitChance()
	for i := range nz.exp {
		nz.exp[i] = newBitChance()
		nz.mant[i] = newBitChance()
	}
}

// anvilModel is the region-persistent codec state (allocated once per region,
// mirroring M1). Both encoder and decoder evolve it in identical voxel order.
type anvilModel struct {
	// Per-context self-organizing lists (A2): symbols (raw block values) ordered
	// by frequency, with parallel freq counts. Lazily allocated.
	ctxSyms [anvilCtxCount][]uint16
	ctxFreq [anvilCtxCount][]uint32
	ctxHits [anvilCtxCount]uint32

	// Inlined rank-0 entry (sym + freq) so the dominant rank-0 hot path never
	// chases the heap-allocated ctxSyms/ctxFreq backing arrays. ctxSym0[ctx]
	// mirrors ctxSyms[ctx][0]; ctxFreq0[ctx] is the *authoritative* freq for
	// rank 0 (the backing ctxFreq[ctx][0] is left stale and must not be read —
	// bumpCtx/insertCtx read index-0 freq through ctxFreq0). These are separate
	// arrays (not packed) on purpose: at a fixed ctx they are independent loads
	// the OoO engine issues in parallel, so they cost one miss latency together,
	// while removing the *dependent* backing chase that was serial after the
	// slice-header load. Only meaningful when len(ctxSyms[ctx]) > 0.
	ctxSym0  [anvilCtxCount]uint16
	ctxFreq0 [anvilCtxCount]uint32

	// Region-global self-organizing list (escape target) over raw block values.
	gList []uint16
	gFreq []uint32
	gPos  []int32 // raw value -> index in gList, or -1
	gHits uint32

	// zeroCtx is the per-context probability that a voxel is its context's
	// top-ranked symbol (rank 0) — the dominant "match" decision, given the rich
	// per-context conditioning that the pred3d match coder also relies on.
	// oneCtx/twoCtx/threeCtx split low ranks from higher/escape ranks; the remaining
	// rank is coded by rankNz (conditioned only on agreement and list length).
	zeroCtx  []bitChance
	oneCtx   []bitChance
	twoCtx   []bitChance
	threeCtx []bitChance

	// rankNz: non-zero rank coder, conditioned on neighbor agreement (3) x a
	// coarse bucket of the context-list length (anvilLenBuckets). The rank
	// distribution's shape depends strongly on how many symbols the context holds.
	rankNz  [3 * anvilLenBuckets]*nzCoder
	gRankNz *nzCoder // global-list rank coder (first escape)
	litNz   *nzCoder // literal local-palette index (region-first sighting)

	// expectedCtx is an optional virtual rank-0 predictor. It is used by
	// experiments where side information predicts a concrete block value at this
	// voxel (ore templates). A hit returns that value directly; a miss falls
	// through to the normal rank coder.
	expectedCtx [anvilExpectedCtxCount]bitChance

	// skipExpected switches the expected-symbol path from match-bit coding to pure
	// skip-coding: when an overlay predicts a value (expected != 0) the voxel is
	// omitted from the stream entirely (no bit), because the catalog overlay
	// guarantees the true block equals the prediction. Decoder fills it from the
	// overlay. Only safe with the exact catalog overlay (-orecat), never with the
	// approximate parametric overlay.
	skipExpected bool

	// oreMatch/oreShape drive the in-band ore path (-oreinband): a per-size-class
	// adaptive "matched" bit at each ore-component trigger, and a per-size-class
	// FLIF integer coder for the matched body's catalog shape index. Both are part
	// of the anvil RANS stream and reset per region.
	oreMatch [oreCatMaxSize + 1]bitChance
	oreShape [oreCatMaxSize + 1]*nzCoder

	// touched lists every context that has had a symbol inserted in the current
	// region (recorded once, when its list goes from empty to non-empty). reset()
	// walks it to clear only the contexts a region actually used, instead of
	// re-zeroing all anvilCtxCount entries — see acquireAnvilModel.
	touched []uint32
}

const anvilLenBuckets = anvilCtxListCap + 1

// anvilLenBucket maps a context-list length to a bucket for rankNz. The rank
// distribution depends strongly on the list length, so each length gets its own
// coder (len ranges 1..anvilCtxListCap).
func anvilLenBucket(n int) int {
	if n > anvilCtxListCap {
		return anvilCtxListCap
	}
	return n
}

func newAnvilModel() *anvilModel {
	m := &anvilModel{
		gRankNz:      newNzCoder(),
		litNz:        newNzCoder(),
		skipExpected: oreCatEnabled || oreInbandEnabled,
	}
	for i := range m.oreMatch {
		m.oreMatch[i] = newBitChance()
	}
	for i := 3; i <= oreCatMaxSize; i++ {
		m.oreShape[i] = newNzCoder()
	}
	m.zeroCtx = make([]bitChance, anvilCtxCount)
	for i := range m.zeroCtx {
		m.zeroCtx[i] = newBitChance()
	}
	m.oneCtx = make([]bitChance, anvilCtxCount)
	for i := range m.oneCtx {
		m.oneCtx[i] = newBitChance()
	}
	m.twoCtx = make([]bitChance, anvilCtxCount)
	for i := range m.twoCtx {
		m.twoCtx[i] = newBitChance()
	}
	m.threeCtx = make([]bitChance, anvilCtxCount)
	for i := range m.threeCtx {
		m.threeCtx[i] = newBitChance()
	}
	for i := range m.rankNz {
		m.rankNz[i] = newNzCoder()
	}
	for i := range m.expectedCtx {
		m.expectedCtx[i] = newBitChance()
	}
	m.gPos = make([]int32, 65536)
	for i := range m.gPos {
		m.gPos[i] = -1
	}
	return m
}

// reset restores the model to its freshly-allocated state without re-zeroing all
// anvilCtxCount entries. Only contexts in m.touched were modified this region, so
// clearing those (plus the small global/coder state) is enough to make the model
// bit-identical to a fresh newAnvilModel for the next region. The per-context
// slices keep their backing arrays (truncated to length 0) so they are reused.
func (m *anvilModel) reset() {
	for _, ctx := range m.touched {
		m.ctxSyms[ctx] = m.ctxSyms[ctx][:0]
		m.ctxFreq[ctx] = m.ctxFreq[ctx][:0]
		m.ctxHits[ctx] = 0
		m.zeroCtx[ctx] = newBitChance()
		m.oneCtx[ctx] = newBitChance()
		m.twoCtx[ctx] = newBitChance()
		m.threeCtx[ctx] = newBitChance()
	}
	m.touched = m.touched[:0]

	for _, sym := range m.gList {
		m.gPos[sym] = -1
	}
	m.gList = m.gList[:0]
	m.gFreq = m.gFreq[:0]
	m.gHits = 0

	for i := range m.rankNz {
		m.rankNz[i].reset()
	}
	for i := range m.expectedCtx {
		m.expectedCtx[i] = newBitChance()
	}
	m.gRankNz.reset()
	m.litNz.reset()

	for i := range m.oreMatch {
		m.oreMatch[i] = newBitChance()
	}
	for i := 3; i <= oreCatMaxSize; i++ {
		if m.oreShape[i] != nil {
			m.oreShape[i].reset()
		}
	}
}

// sharedAnvilModel is reused across all regions. The 352 MB context store is
// allocated once (newAnvilModel) and reset() between regions instead of being
// reallocated and re-zeroed per region. Encode/decode run strictly sequentially
// (no goroutine codec parallelism), and every entry point resets at its start,
// so a single shared instance is safe even though EncodeZVRegion nests a decode.
var sharedAnvilModel *anvilModel

func acquireAnvilModel() *anvilModel {
	if sharedAnvilModel == nil {
		sharedAnvilModel = newAnvilModel()
	} else {
		sharedAnvilModel.reset()
	}
	return sharedAnvilModel
}

// paletteAtoms returns a section palette as block values, handling the
// Length>256 raw-bytes encoding the same way the pred decoder does.
func paletteAtoms(e PaletteEntry) []uint16 {
	if len(e.Atoms) == 0 && e.Length > 256 {
		atoms := make([]uint16, len(e.RawBytes)/2)
		for i := range atoms {
			atoms[i] = binary.LittleEndian.Uint16(e.RawBytes[i*2 : (i+1)*2])
		}
		return atoms
	}
	return e.Atoms
}

func anvilCtx(w, d, n, d2 uint16) uint32 {
	key := uint64(w) | uint64(d)<<16 | uint64(n)<<32 | uint64(d2)<<48
	return uint32((key * 0x9E3779B97F4A7C15) >> (64 - anvilCtxBits))
}

func anvilAgr(w, d, n uint16) int {
	if w == d && d == n {
		return 2
	}
	if w == d || w == n || d == n {
		return 1
	}
	return 0
}

func anvilExpectedCtx(w, d, n, d2, expected uint16) uint32 {
	ctx := uint32(anvilAgr(w, d, n))
	if w == expected {
		ctx |= 1 << 2
	}
	if d == expected {
		ctx |= 1 << 3
	}
	if n == expected {
		ctx |= 1 << 4
	}
	if d2 == expected {
		ctx |= 1 << 5
	}
	// Keep a tiny atom-dependent split so common ore families do not all train
	// the same expected-hit probability.
	ctx |= uint32(expected&3) << 6
	return ctx
}

// bumpCtx increments the freq of the symbol at rank r in context ctx and bubbles
// it toward the front using AnvilPacker's count-method hysteresis.
func (m *anvilModel) bumpCtx(ctx uint32, r int) {
	m.ctxHits[ctx]++
	if r == 0 {
		// Rank-0 hit: pure inline, no backing-array touch (the win).
		m.ctxFreq0[ctx]++
		return
	}
	f := m.ctxFreq[ctx]
	s := m.ctxSyms[ctx]
	f[r]++
	currFreq := f[r] + (1 + m.ctxHits[ctx]/32)
	// Bubble forward among positions >= 1, where freq lives in the backing array.
	for r > 1 && f[r-1] <= currFreq {
		f[r], f[r-1] = f[r-1], f[r]
		s[r], s[r-1] = s[r-1], s[r]
		r--
	}
	// Final swap across the 0/1 boundary, where position 0 lives in ctxSym0/
	// ctxFreq0. The bubbled symbol (freq f[1], sym s[1]) overtakes rank 0.
	if r == 1 && m.ctxFreq0[ctx] <= currFreq {
		f[1], m.ctxFreq0[ctx] = m.ctxFreq0[ctx], f[1]
		s[1], m.ctxSym0[ctx] = m.ctxSym0[ctx], s[1]
	}
}

// bumpGlobal increments the freq of the symbol at global index g and bubbles it
// forward with the same hysteresis as bumpCtx, maintaining gPos for every swap.
func (m *anvilModel) bumpGlobal(g int) {
	m.gFreq[g]++
	m.gHits++
	currFreq := m.gFreq[g] + (1 + m.gHits/32)
	for g > 0 && m.gFreq[g-1] <= currFreq {
		m.gFreq[g], m.gFreq[g-1] = m.gFreq[g-1], m.gFreq[g]
		m.gList[g], m.gList[g-1] = m.gList[g-1], m.gList[g]
		m.gPos[m.gList[g]] = int32(g)
		m.gPos[m.gList[g-1]] = int32(g - 1)
		g--
	}
}

func (m *anvilModel) observeExpectedSymbol(ctx uint32, sym uint16) {
	syms := m.ctxSyms[ctx]
	if len(syms) > 0 {
		if m.ctxSym0[ctx] == sym {
			m.bumpCtx(ctx, 0)
			goto global
		}
		for r := 1; r < len(syms); r++ {
			if syms[r] == sym {
				m.bumpCtx(ctx, r)
				goto global
			}
		}
	}
	m.insertCtx(ctx, sym)

global:
	if g := m.gPos[sym]; g >= 0 {
		m.bumpGlobal(int(g))
	} else {
		m.gPos[sym] = int32(len(m.gList))
		m.gList = append(m.gList, sym)
		m.gFreq = append(m.gFreq, 1)
	}
}

// --- bit-level encode (forward record) / decode helpers ---

type anvilBitRec struct {
	f0  uint32
	bit uint8
}

type anvilEnc struct{ recs []anvilBitRec }

func (e *anvilEnc) bit(bc *bitChance, bit, limit, delta uint32) {
	e.recs = append(e.recs, anvilBitRec{f0: bc.p, bit: uint8(bit)})
	bc.update(bit, limit, delta)
}

func (e *anvilEnc) encodeInt(nz *nzCoder, v uint32) {
	if v == 0 {
		e.bit(&nz.zero, 0, zeroLimit, zeroDelta)
		return
	}
	e.bit(&nz.zero, 1, zeroLimit, zeroDelta)
	exp := bits.Len32(v) - 1 // floor(log2 v)
	for i := 0; i < exp; i++ {
		e.bit(&nz.exp[i], 1, expLimit, expDelta) // 1 = more
	}
	e.bit(&nz.exp[exp], 0, expLimit, expDelta) // 0 = stop
	for i := exp - 1; i >= 0; i-- {
		e.bit(&nz.mant[i], (v>>i)&1, mantLimit, mantDelta)
	}
}

type anvilDec struct{ dec *RANSDecoder }

func (d *anvilDec) bit(bc *bitChance, limit, delta uint32) uint32 {
	f0 := bc.p
	slot := d.dec.GetCurrentFreq()
	var b uint32
	if slot < f0 {
		b = 0
		d.dec.Advance(0, f0)
	} else {
		b = 1
		d.dec.Advance(f0, ANS_M-f0)
	}
	bc.update(b, limit, delta)
	return b
}

func (d *anvilDec) decodeInt(nz *nzCoder) uint32 {
	if d.bit(&nz.zero, zeroLimit, zeroDelta) == 0 {
		return 0
	}
	exp := 0
	for d.bit(&nz.exp[exp], expLimit, expDelta) == 1 {
		exp++
	}
	v := uint32(1) << exp
	for i := exp - 1; i >= 0; i-- {
		v |= d.bit(&nz.mant[i], mantLimit, mantDelta) << i
	}
	return v
}

// EncodeSection3DAnvil encodes a section with the AnvilPacker-style rank codec.
// model persists across the region. Constant (K==1) sections are emitted as a
// shared DataType-10 bare palette ref (handled here so they never touch model).
func EncodeSection3DAnvil(blocks []uint16, zr *ZVRegion, cx, cz, secIdx int, reconstructedRegion []uint16, height int, predSeen *[65536]bool, predCounts *[65536]int, predValToLocal *[65536]uint16, model *anvilModel) Snapshot {
	return EncodeSection3DAnvilExpected(blocks, nil, zr, cx, cz, secIdx, reconstructedRegion, height, predSeen, predCounts, predValToLocal, model, nil)
}

// EncodeSection3DAnvilExpected is the same coder with an optional virtual
// rank-0 expected-symbol stream. expected[i] == 0 means no side prediction for
// that voxel; non-zero values are tried before the normal context list.
func EncodeSection3DAnvilExpected(blocks []uint16, expected []uint16, zr *ZVRegion, cx, cz, secIdx int, reconstructedRegion []uint16, height int, predSeen *[65536]bool, predCounts *[65536]int, predValToLocal *[65536]uint16, model *anvilModel, inband *inbandSection) Snapshot {
	var unique []uint16
	for _, v := range blocks {
		if !predSeen[v] {
			predSeen[v] = true
			unique = append(unique, v)
		}
		predCounts[v]++
	}
	sort.Slice(unique, func(i, j int) bool {
		if predCounts[unique[i]] != predCounts[unique[j]] {
			return predCounts[unique[i]] > predCounts[unique[j]]
		}
		return unique[i] < unique[j]
	})
	K := len(unique)

	baseX, baseY, baseZ := cx*16, secIdx*16, cz*16

	// Write the true blocks into reconstructedRegion so causal neighbour reads
	// (always earlier in raster order) see the same values the decoder will.
	for y := range 16 {
		ry := baseY + y
		for z := range 16 {
			rz := baseZ + z
			base := ry*262144 + rz*512 + baseX
			sectionBase := y*256 + z*16
			copy(reconstructedRegion[base:base+16], blocks[sectionBase:sectionBase+16])
		}
	}

	if K == 1 {
		palIdx := findOrCreatePalette(zr, unique)
		predSeen[unique[0]] = false
		predCounts[unique[0]] = 0
		return Snapshot{DataType: 10, PackedLength: 0, PackedData: nil, PaletteIndex: palIdx}
	}

	palIdx := findOrCreatePalette(zr, unique)
	for i, v := range unique {
		predValToLocal[v] = uint16(i)
	}

	// In-band ore extraction maintains its own incremental skip overlay, written
	// at each matched trigger (always raster-earlier than the body voxels it fills).
	if inband != nil {
		expected = make([]uint16, 4096)
	}

	e := &anvilEnc{recs: make([]anvilBitRec, 0, 8192)}
	for y := range 16 {
		ry := baseY + y
		for z := range 16 {
			rz := baseZ + z
			rowBase := ry*262144 + rz*512 + baseX
			sectionBase := y*256 + z*16
			if baseX > 0 && ry > 1 && rz > 0 && inband == nil {
				for x := 0; x < 16; x += 4 {
					idx := rowBase + x
					// Prefetch the ctxSyms slice header for a voxel anvilPfDist
					// ahead in the same row so its random context-store miss is
					// hidden by the time we reach it. All within-row neighbours are
					// already reconstructed; the prefetch address is only a hint.
					// (Crossing rows linearly instead measured worse — the colder
					// next-row neighbour loads it needs cost more than they save.)
					if px := x + anvilPfDist; px < 16 {
						pidx := rowBase + px
						model.prefetchCtx(
							reconstructedRegion[pidx-1],
							reconstructedRegion[pidx-262144],
							reconstructedRegion[pidx-512],
							reconstructedRegion[pidx-524288])
					}
					sym := blocks[sectionBase+x]
					model.codeVoxelEncExpected(e,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x),
						sym, predValToLocal[sym])

					idx++
					sym = blocks[sectionBase+x+1]
					model.codeVoxelEncExpected(e,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x+1),
						sym, predValToLocal[sym])

					idx++
					sym = blocks[sectionBase+x+2]
					model.codeVoxelEncExpected(e,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x+2),
						sym, predValToLocal[sym])

					idx++
					sym = blocks[sectionBase+x+3]
					model.codeVoxelEncExpected(e,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x+3),
						sym, predValToLocal[sym])
				}
				continue
			}
			for x := range 16 {
				idx := rowBase + x
				w := uint16(0)
				if baseX+x > 0 {
					w = reconstructedRegion[idx-1]
				}
				d := uint16(0)
				if ry > 0 {
					d = reconstructedRegion[idx-262144]
				}
				n := uint16(0)
				if rz > 0 {
					n = reconstructedRegion[idx-512]
				}
				d2 := uint16(0)
				if ry > 1 {
					d2 = reconstructedRegion[idx-524288]
				}
				sym := blocks[sectionBase+x]
				li := sectionBase + x
				model.codeVoxelEncExpected(e, w, d, n, d2, expectedAt(expected, li), sym, predValToLocal[sym])
				if inband != nil && expected[li] == 0 && int(sym) < len(inband.isOre) && inband.isOre[sym] &&
					w != sym && d != sym && n != sym {
					size := inband.oreSize[sym]
					shapeIdx, matched := inband.trigger[li]
					mbit := uint32(0)
					if matched {
						mbit = 1
					}
					e.bit(&model.oreMatch[size], mbit, zeroLimit, zeroDelta)
					if oreInbandDebug && size <= oreCatMaxSize {
						oreInbandTrig[size]++
					}
					if matched {
						e.encodeInt(model.oreShape[size], uint32(shapeIdx))
						cat := catalogForSize(size)
						fillInbandBody(expected, baseX, baseY, baseZ, cat, shapeIdx, baseX+x, ry, rz, sym)
						if oreInbandDebug && size <= oreCatMaxSize {
							oreInbandMatched[size]++
							// body voxels skip-coded = shape voxels minus the trigger
							oreInbandSkipVox[size] += int64(len(catalogShapeVoxels(cat.bitsets[shapeIdx])) - 1)
						}
					}
				}
			}
		}
	}

	enc := NewRANSEncoder()
	for i := len(e.recs) - 1; i >= 0; i-- {
		r := e.recs[i]
		if r.bit == 0 {
			enc.EncodeSymbol(0, r.f0)
		} else {
			enc.EncodeSymbol(r.f0, ANS_M-r.f0)
		}
	}
	ansBytes := enc.Flush()
	if oreInbandDebug {
		oreInbandAnsBytes += int64(len(ansBytes))
	}

	totalLen := 4 + len(ansBytes)
	serialized := make([]byte, totalLen)
	binary.LittleEndian.PutUint32(serialized[0:4], uint32(totalLen))
	copy(serialized[4:], ansBytes)
	packedData := packBytesToUint64(serialized)

	for _, v := range unique {
		predSeen[v] = false
		predCounts[v] = 0
		predValToLocal[v] = 0
	}

	return Snapshot{
		DataType:     11,
		PackedLength: uint64(len(packedData)),
		PackedData:   packedData,
		PaletteIndex: palIdx,
	}
}

func expectedAt(expected []uint16, idx int) uint16 {
	if len(expected) == 0 {
		return 0
	}
	return expected[idx]
}

// anvilPfDist is how many voxels ahead the encoder prefetches a future voxel's
// context arrays. The per-voxel coding work is far shorter than a context-store
// cache miss, so the prefetch must be issued several voxels early to be hidden.
const anvilPfDist = 8

// prefetchCtx computes the context slot for a future voxel's neighbors and
// issues PREFETCHT0 hints for the rank-0 hot-path arrays indexed by it (the
// ctxSyms slice header is the dominant miss; ctxSym0/ctxFreq0/zeroCtx are the
// other loads on the dominant rank-0 path). Encode-only: on encode every
// neighbor is already in reconstructedRegion, so a future voxel's context is
// known ahead of coding it. This does not work on decode (the W neighbor is the
// value being decoded). The prefetched address is only a hint, so a context
// derived from an out-of-section neighbor read is harmless.
func (m *anvilModel) prefetchCtx(w, d, n, d2 uint16) {
	ctx := anvilCtx(w, d, n, d2)
	prefetchT0(unsafe.Pointer(&m.ctxSyms[ctx]))
}

// codeVoxelEnc codes one voxel's symbol and evolves the model. localSym is the
// symbol's index in the current section palette (for the region-first literal).
func (m *anvilModel) codeVoxelEnc(e *anvilEnc, w, d, n, d2, sym, localSym uint16) {
	ctx := anvilCtx(w, d, n, d2)
	syms := m.ctxSyms[ctx]
	nSyms := len(syms)

	// Per-context low-rank bits, then rankNz for the remaining ranks. The rankNz
	// sentinel is the final remaining rank and means escape.
	if nSyms > 0 {
		if m.ctxSym0[ctx] == sym {
			e.bit(&m.zeroCtx[ctx], 0, zeroLimit, zeroDelta)
			m.bumpCtx(ctx, 0)
			return
		}
		e.bit(&m.zeroCtx[ctx], 1, zeroLimit, zeroDelta)
		if nSyms > 1 {
			if syms[1] == sym {
				e.bit(&m.oneCtx[ctx], 0, zeroLimit, zeroDelta)
				m.bumpCtx(ctx, 1)
				return
			}
			e.bit(&m.oneCtx[ctx], 1, zeroLimit, zeroDelta)
		}
		if nSyms > 2 {
			if syms[2] == sym {
				e.bit(&m.twoCtx[ctx], 0, zeroLimit, zeroDelta)
				m.bumpCtx(ctx, 2)
				return
			}
			e.bit(&m.twoCtx[ctx], 1, zeroLimit, zeroDelta)
		}
		if nSyms > 3 {
			if syms[3] == sym {
				e.bit(&m.threeCtx[ctx], 0, zeroLimit, zeroDelta)
				m.bumpCtx(ctx, 3)
				return
			}
			e.bit(&m.threeCtx[ctx], 1, zeroLimit, zeroDelta)
		}
		r := -1
		for j := 4; j < nSyms; j++ {
			if syms[j] == sym {
				r = j
				break
			}
		}
		agr := anvilAgr(w, d, n)
		rnz := m.rankNz[agr*anvilLenBuckets+anvilLenBucket(nSyms)]
		if r < 0 {
			if nSyms <= 3 {
				e.encodeInt(rnz, 0)
			} else {
				e.encodeInt(rnz, uint32(nSyms-4))
			}
		} else {
			e.encodeInt(rnz, uint32(r-4))
			m.bumpCtx(ctx, r)
			return
		}
	}

	g := m.gPos[sym]
	if g >= 0 {
		e.encodeInt(m.gRankNz, uint32(g))
		m.bumpGlobal(int(g))
	} else {
		// Region-first sighting: escape from the global list and code a literal.
		e.encodeInt(m.gRankNz, uint32(len(m.gList)))
		e.encodeInt(m.litNz, uint32(localSym))
		m.gPos[sym] = int32(len(m.gList))
		m.gList = append(m.gList, sym)
		m.gFreq = append(m.gFreq, 1)
	}
	m.insertCtx(ctx, sym)
}

func (m *anvilModel) codeVoxelEncExpected(e *anvilEnc, w, d, n, d2, expected, sym, localSym uint16) {
	ctx := anvilCtx(w, d, n, d2)
	if expected != 0 {
		if m.skipExpected {
			// Catalog overlay guarantees sym == expected; code nothing.
			m.observeExpectedSymbol(ctx, sym)
			return
		}
		ectx := anvilExpectedCtx(w, d, n, d2, expected)
		if sym == expected {
			e.bit(&m.expectedCtx[ectx], 0, zeroLimit, zeroDelta)
			m.observeExpectedSymbol(ctx, sym)
			return
		}
		e.bit(&m.expectedCtx[ectx], 1, zeroLimit, zeroDelta)
	}
	m.codeVoxelEnc(e, w, d, n, d2, sym, localSym)
}

// insertCtx appends sym (freq 1) to a context list. If the list is full, replace
// its coldest entry so escaped symbols still get a chance to become local.
func (m *anvilModel) insertCtx(ctx uint32, sym uint16) {
	syms := m.ctxSyms[ctx]
	freq := m.ctxFreq[ctx]
	if len(syms) == 0 {
		// First symbol for this context this region: record it so reset() can
		// clear exactly the contexts that were used. A context's bitChances are
		// only ever touched when its list is non-empty (the nSyms>0 block in
		// codeVoxelEnc/Dec), so insertCtx-on-empty captures the full touched set.
		m.touched = append(m.touched, ctx)
		m.ctxSym0[ctx] = sym
		m.ctxFreq0[ctx] = 1
	}
	if len(syms) < anvilCtxListCap {
		m.ctxSyms[ctx] = append(syms, sym)
		m.ctxFreq[ctx] = append(freq, 1)
		return
	}

	// Find the coldest entry to evict. Index 0's freq is authoritative in
	// ctxFreq0 (backing freq[0] is stale), so seed the scan from there.
	cold := 0
	coldFreq := m.ctxFreq0[ctx]
	for i := 1; i < len(freq); i++ {
		if freq[i] < coldFreq {
			cold = i
			coldFreq = freq[i]
		}
	}
	if cold == 0 {
		m.ctxSym0[ctx] = sym
		m.ctxFreq0[ctx] = 1
		syms[0] = sym // keep backing sym0 in sync (read by rank>0 bubble swaps)
	} else {
		syms[cold] = sym
		freq[cold] = 1
	}
}

// DecodeSection3DAnvil decodes a DataType-11 anvil section. palette is the
// section palette; the model persists across the region (mirrors the encoder).
func DecodeSection3DAnvil(snap Snapshot, palette []uint16, cx, cz, secIdx int, reconstructedRegion []uint16, height int, model *anvilModel) ([]uint16, error) {
	return DecodeSection3DAnvilExpected(snap, nil, palette, cx, cz, secIdx, reconstructedRegion, height, model, nil)
}

func DecodeSection3DAnvilExpected(snap Snapshot, expected []uint16, palette []uint16, cx, cz, secIdx int, reconstructedRegion []uint16, height int, model *anvilModel, inband *inbandSection) ([]uint16, error) {
	if len(snap.PackedData) == 0 {
		return nil, errors.New("empty PackedData for anvil section")
	}
	totalByteLen := int(uint32(snap.PackedData[0] & 0xffffffff))
	if totalByteLen <= 4 || totalByteLen > len(snap.PackedData)*8 {
		return nil, fmt.Errorf("invalid total byte length: %d", totalByteLen)
	}
	serialized := unpackBytesFromUint64(snap.PackedData, totalByteLen)
	ansBytes := serialized[4:]

	dec, err := NewRANSDecoder(ansBytes)
	if err != nil {
		return nil, err
	}
	d := &anvilDec{dec: dec}

	res := make([]uint16, 4096)
	if inband != nil {
		expected = make([]uint16, 4096)
	}
	baseX, baseY, baseZ := cx*16, secIdx*16, cz*16
	for y := range 16 {
		ry := baseY + y
		for z := range 16 {
			rz := baseZ + z
			rowBase := ry*262144 + rz*512 + baseX
			sectionBase := y*256 + z*16
			if baseX > 0 && ry > 1 && rz > 0 && inband == nil {
				for x := 0; x < 16; x += 4 {
					idx := rowBase + x
					sym, derr := model.codeVoxelDecExpected(d,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x),
						palette)
					if derr != nil {
						return nil, derr
					}
					res[sectionBase+x] = sym
					reconstructedRegion[idx] = sym

					idx++
					sym, derr = model.codeVoxelDecExpected(d,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x+1),
						palette)
					if derr != nil {
						return nil, derr
					}
					res[sectionBase+x+1] = sym
					reconstructedRegion[idx] = sym

					idx++
					sym, derr = model.codeVoxelDecExpected(d,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x+2),
						palette)
					if derr != nil {
						return nil, derr
					}
					res[sectionBase+x+2] = sym
					reconstructedRegion[idx] = sym

					idx++
					sym, derr = model.codeVoxelDecExpected(d,
						reconstructedRegion[idx-1],
						reconstructedRegion[idx-262144],
						reconstructedRegion[idx-512],
						reconstructedRegion[idx-524288],
						expectedAt(expected, sectionBase+x+3),
						palette)
					if derr != nil {
						return nil, derr
					}
					res[sectionBase+x+3] = sym
					reconstructedRegion[idx] = sym
				}
				continue
			}
			for x := range 16 {
				idx := rowBase + x
				w := uint16(0)
				if baseX+x > 0 {
					w = reconstructedRegion[idx-1]
				}
				dn := uint16(0)
				if ry > 0 {
					dn = reconstructedRegion[idx-262144]
				}
				nn := uint16(0)
				if rz > 0 {
					nn = reconstructedRegion[idx-512]
				}
				d2 := uint16(0)
				if ry > 1 {
					d2 = reconstructedRegion[idx-524288]
				}
				li := sectionBase + x
				sym, derr := model.codeVoxelDecExpected(d, w, dn, nn, d2, expectedAt(expected, li), palette)
				if derr != nil {
					return nil, derr
				}
				res[li] = sym
				reconstructedRegion[idx] = sym
				if inband != nil && expected[li] == 0 && int(sym) < len(inband.isOre) && inband.isOre[sym] &&
					w != sym && dn != sym && nn != sym {
					size := inband.oreSize[sym]
					if d.bit(&model.oreMatch[size], zeroLimit, zeroDelta) == 1 {
						shapeIdx := int(d.decodeInt(model.oreShape[size]))
						fillInbandBody(expected, baseX, baseY, baseZ, catalogForSize(size), shapeIdx, baseX+x, ry, rz, sym)
					}
				}
			}
		}
	}
	return res, nil
}

func (m *anvilModel) codeVoxelDec(d *anvilDec, w, dd, n, d2 uint16, palette []uint16) (uint16, error) {
	ctx := anvilCtx(w, dd, n, d2)
	syms := m.ctxSyms[ctx]
	nSyms := len(syms)

	if nSyms > 0 {
		if d.bit(&m.zeroCtx[ctx], zeroLimit, zeroDelta) == 0 {
			sym := m.ctxSym0[ctx]
			m.bumpCtx(ctx, 0)
			return sym, nil
		}
		if nSyms > 1 && d.bit(&m.oneCtx[ctx], zeroLimit, zeroDelta) == 0 {
			sym := syms[1]
			m.bumpCtx(ctx, 1)
			return sym, nil
		}
		if nSyms > 2 && d.bit(&m.twoCtx[ctx], zeroLimit, zeroDelta) == 0 {
			sym := syms[2]
			m.bumpCtx(ctx, 2)
			return sym, nil
		}
		if nSyms > 3 && d.bit(&m.threeCtx[ctx], zeroLimit, zeroDelta) == 0 {
			sym := syms[3]
			m.bumpCtx(ctx, 3)
			return sym, nil
		}
		agr := anvilAgr(w, dd, n)
		q := d.decodeInt(m.rankNz[agr*anvilLenBuckets+anvilLenBucket(nSyms)])
		escapeRank := 0
		if nSyms > 3 {
			escapeRank = nSyms - 4
		}
		if int(q) != escapeRank {
			r := int(q) + 4
			sym := syms[r]
			m.bumpCtx(ctx, r)
			return sym, nil
		}
		// q == len-4: escape to the global list.
	}

	// Context escape; decode global rank.
	g := d.decodeInt(m.gRankNz)
	var sym uint16
	if int(g) < len(m.gList) {
		sym = m.gList[g]
		m.bumpGlobal(int(g))
	} else {
		// Region-first literal: a local palette index.
		lit := d.decodeInt(m.litNz)
		if int(lit) >= len(palette) {
			return 0, fmt.Errorf("anvil literal index %d out of palette range %d", lit, len(palette))
		}
		sym = palette[lit]
		m.gPos[sym] = int32(len(m.gList))
		m.gList = append(m.gList, sym)
		m.gFreq = append(m.gFreq, 1)
	}
	m.insertCtx(ctx, sym)
	return sym, nil
}

func (m *anvilModel) codeVoxelDecExpected(d *anvilDec, w, dd, n, d2, expected uint16, palette []uint16) (uint16, error) {
	ctx := anvilCtx(w, dd, n, d2)
	if expected != 0 {
		if m.skipExpected {
			m.observeExpectedSymbol(ctx, expected)
			return expected, nil
		}
		ectx := anvilExpectedCtx(w, dd, n, d2, expected)
		if d.bit(&m.expectedCtx[ectx], zeroLimit, zeroDelta) == 0 {
			m.observeExpectedSymbol(ctx, expected)
			return expected, nil
		}
	}
	return m.codeVoxelDec(d, w, dd, n, d2, palette)
}

func packBytesToUint64(b []byte) []uint64 {
	n := (len(b) + 7) / 8
	res := make([]uint64, n)
	for i := range b {
		res[i/8] |= uint64(b[i]) << (8 * (i % 8))
	}
	return res
}

func unpackBytesFromUint64(pd []uint64, byteLen int) []byte {
	res := make([]byte, byteLen)
	for i := range byteLen {
		res[i] = byte((pd[i/8] >> (8 * (i % 8))) & 0xff)
	}
	return res
}

func isAirSection(blocks []uint16) bool {
	return allZeroU16SIMD(blocks)
}

func causalNeighborsAir(reconstructedRegion []uint16, height, cx, cz, secIdx int) bool {
	baseX := cx * 16
	baseY := secIdx * 16
	baseZ := cz * 16
	_ = height
	return causalNeighborsAirSIMD(reconstructedRegion, baseX, baseY, baseZ)
}
