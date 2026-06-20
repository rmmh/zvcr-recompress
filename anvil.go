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

	// Logistic-mix fields (AN7), one per low-rank bit position. Each bundles a
	// coarse (agr x len) estimator, a world-Y estimator, a global rate, and
	// per-(agr x len) learned mixer weights; the fine per-context estimator
	// (zeroCtx/oneCtx) is supplied at predict time. Small; reset fully each region.
	zeroField  mixField // rank-0 "match" bit
	oneField   mixField // rank-1 bit (coded only when rank-0 missed)
	twoField   mixField // rank-2 bit
	threeField mixField // rank-3 bit

	// rankNz: non-zero rank coder, conditioned on neighbor agreement (3) x a
	// coarse bucket of the context-list length (anvilLenBuckets). The rank
	// distribution's shape depends strongly on how many symbols the context holds.
	rankNz  [6 * 3 * anvilLenBuckets]*nzCoder
	gRankNz *nzCoder // global-list rank coder (first escape)
	litNz   *nzCoder // literal local-palette index (region-first sighting)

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

// rankNzIdx selects the escape/rank coder by agreement x list-length x Y-band.
func rankNzIdx(agr, nSyms, ry int) int {
	yb := int(anvilYBand(ry))
	if yb > 5 {
		yb = 5
	}
	return (yb*3+agr)*anvilLenBuckets + anvilLenBucket(nSyms)
}

func newAnvilModel() *anvilModel {
	m := &anvilModel{
		gRankNz: newNzCoder(),
		litNz:   newNzCoder(),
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
	m.zeroField = newMixField()
	m.oneField = newMixField()
	m.twoField = newMixField()
	m.threeField = newMixField()
	for i := range m.rankNz {
		m.rankNz[i] = newNzCoder()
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
	m.gRankNz.reset()
	m.litNz.reset()

	m.zeroField.reset()
	m.oneField.reset()
	m.twoField.reset()
	m.threeField.reset()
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

func anvilCtx(w, d, n, d2 uint16, yb uint32) uint32 {
	key := uint64(w) | uint64(d)<<16 | uint64(n)<<32 | uint64(d2)<<48
	key ^= uint64(yb) * 0x2545F4914F6CDD1D
	return uint32((key * 0x9E3779B97F4A7C15) >> (64 - anvilCtxBits))
}

// anvilYBand maps a world-Y to a coarse depth band folded into the context hash,
// so per-context symbol lists specialize by depth (strata).
func anvilYBand(ry int) uint32 {
	return uint32(ry >> 6)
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

// --- logistic mixing (AN7/M8) for the dominant rank-0 "match" bit ---
//
// The rank-0 bit (is a voxel its context's top-ranked symbol?) is the single
// biggest decision. Instead of one count-limited estimator per fine context we
// mix several component probabilities in the logistic (stretch) domain with a
// learned per-mixer-context weight vector (PAQ/lpaq style). Each component stays
// warm/dense; the mixer captures interactions a crossed context can't afford.
// Encoder and decoder compute the identical mix and update identically.

var sqT = [33]int32{1, 2, 3, 6, 10, 16, 27, 45, 73, 120, 194, 310, 488, 747,
	1101, 1546, 2047, 2549, 2994, 3348, 3607, 3785, 3901, 3975, 4022, 4050,
	4068, 4079, 4085, 4089, 4092, 4093, 4094}

// squash maps a stretched value d (logit, ~[-2047,2047]) back to a probability
// in [0,4095] (the ANS_M=4096 scale). Inverse of stretch.
func squash(d int32) int32 {
	if d > 2047 {
		return 4095
	}
	if d < -2047 {
		return 0
	}
	w := d & 127
	i := (d >> 7) + 16
	return (sqT[i]*(128-w) + sqT[i+1]*w + 64) >> 7
}

// stretchTab[p] = ln(p/(1-p)) quantized, for p in [0,4095]. Built by inverting
// squash once at init.
var stretchTab [4096]int32

func init() {
	pi := 0
	for x := int32(-2047); x <= 2047; x++ {
		v := squash(x)
		for pi <= int(v) {
			stretchTab[pi] = x
			pi++
		}
	}
	for pi < 4096 {
		stretchTab[pi] = 2047
		pi++
	}
}

const zeroMixModels = 5  // fine ctx, coarse (agr x len), global, world-Y, neighbour match-cluster
const zeroMixSets = 96   // agr(3) x list-length regime(32)
const mixLR = 6          // mixer learning rate
const zeroYBuckets = 512 // world-Y strata estimator size (ry clamped)

type zeroMixer struct{ w [zeroMixModels]int32 }

func newZeroMixer() zeroMixer {
	// Init so the initial mix ≈ average of the component logits.
	var z zeroMixer
	for i := range z.w {
		z.w[i] = 65536 / zeroMixModels
	}
	return z
}

// apm is an adaptive probability map (SSE): it refines a probability through a
// per-context interpolated table indexed by the stretched input probability,
// correcting systematic miscalibration of the mixer output (PAQ/lpaq style).
type apm struct {
	t []uint16 // n contexts x 33 interpolation knots, P(bit1) scaled to 65535
}

const apmRate = 7

func newAPM(n int) apm {
	a := apm{t: make([]uint16, n*33)}
	for i := 0; i < n; i++ {
		for j := 0; j < 33; j++ {
			a.t[i*33+j] = uint16(squash(int32((j-16)*128)) * 16)
		}
	}
	return a
}

// refine maps mixed P(bit1) pr1 (0..4095) through context cxt, returning the
// refined P(bit1) (0..4095) and the lower table index for the matching update.
func (a *apm) refine(pr1 int32, cxt int) (int32, int) {
	s := stretchTab[pr1] + 2048 // 1..4095
	w := s & 127
	idx := int(s>>7) + cxt*33
	ref := (int32(a.t[idx])*(128-w) + int32(a.t[idx+1])*w) >> 11
	if ref < 1 {
		ref = 1
	} else if ref > ANS_M-1 {
		ref = ANS_M - 1
	}
	return ref, idx
}

func (a *apm) update(idx int, bit uint32) {
	var target int32
	if bit == 1 {
		target = 65535
	}
	v0 := int32(a.t[idx])
	a.t[idx] = uint16(v0 + ((target - v0) >> apmRate))
	v1 := int32(a.t[idx+1])
	a.t[idx+1] = uint16(v1 + ((target - v1) >> apmRate))
}

const apmCtxCount = zeroMixSets // APM context = same agr x len-regime selector

// mixField bundles the per-bit-position mix components (coarse agr x len, world-Y,
// global) and the learned per-(agr x len) mixer weights. The fine per-context
// estimator is supplied at predict time so the big anvilCtxCount arrays
// (zeroCtx/oneCtx) stay separate and touched-reset.
type mixField struct {
	sse     apm          // secondary estimation, context = agr x len regime
	sse2    apm          // secondary estimation, context = neighbour match-cluster
	sse3    apm          // secondary estimation, context = coarse world-Y band
	coarse  []bitChance  // agr x len
	yctx    []bitChance  // world-Y
	cluster [8]bitChance // 3-bit pattern of W/N/D-neighbour rank-0 match status
	global  bitChance
	mix     [zeroMixSets]zeroMixer
}

func newMixField() mixField {
	var f mixField
	f.sse = newAPM(apmCtxCount)
	f.sse2 = newAPM(8)
	f.sse3 = newAPM(40)
	f.coarse = make([]bitChance, 3*anvilLenBuckets)
	for i := range f.coarse {
		f.coarse[i] = newBitChance()
	}
	f.yctx = make([]bitChance, zeroYBuckets)
	for i := range f.yctx {
		f.yctx[i] = newBitChance()
	}
	for i := range f.cluster {
		f.cluster[i] = newBitChance()
	}
	f.global = newBitChance()
	for i := range f.mix {
		f.mix[i] = newZeroMixer()
	}
	return f
}

func (f *mixField) reset() {
	f.sse = newAPM(apmCtxCount)
	f.sse2 = newAPM(8)
	f.sse3 = newAPM(40)
	for i := range f.coarse {
		f.coarse[i] = newBitChance()
	}
	for i := range f.yctx {
		f.yctx[i] = newBitChance()
	}
	for i := range f.cluster {
		f.cluster[i] = newBitChance()
	}
	f.global = newBitChance()
	for i := range f.mix {
		f.mix[i] = newZeroMixer()
	}
}

// mixPred carries one mixed prediction so the caller can code the bit then update
// every component + the mixer with the observed bit.
type mixPred struct {
	f0     uint32
	pr1    int32
	st     [zeroMixModels]int32
	fine   *bitChance
	field  *mixField
	mixSel int
	bIdx   int
	yIdx   int
	clIdx   int
	apmIdx  int
	apmIdx2 int
	apmIdx3 int
}

// mixIndices computes the shared coarse/Y/mixer-selection indices for a voxel.
func mixIndices(agr, nSyms, ry int) (bIdx, yIdx, mixSel int) {
	bIdx = agr*anvilLenBuckets + anvilLenBucket(nSyms)
	yIdx = ry
	if yIdx < 0 {
		yIdx = 0
	} else if yIdx >= zeroYBuckets {
		yIdx = zeroYBuckets - 1
	}
	lenReg := nSyms
	if lenReg >= 32 {
		lenReg = 31
	}
	mixSel = agr*32 + lenReg
	return
}

func (f *mixField) predict(fine *bitChance, clIdx, bIdx, yIdx, mixSel int) mixPred {
	st := [zeroMixModels]int32{
		stretchTab[ANS_M-fine.p],
		stretchTab[ANS_M-f.coarse[bIdx].p],
		stretchTab[ANS_M-f.global.p],
		stretchTab[ANS_M-f.yctx[yIdx].p],
		stretchTab[ANS_M-f.cluster[clIdx].p],
	}
	w := &f.mix[mixSel].w
	var dot int32
	for i := 0; i < zeroMixModels; i++ {
		dot += w[i] * st[i]
	}
	pr1 := squash(dot >> 16)
	// Secondary estimation (SSE/APM): refine the mixed probability through a
	// learned per-(agr x len) calibration map. Mix the refined estimate with the
	// raw mixer output (3:1) for stability, as in lpaq.
	ref, apmIdx := f.sse.refine(pr1, mixSel)
	ref2, apmIdx2 := f.sse2.refine(pr1, clIdx)
	ref3, apmIdx3 := f.sse3.refine(pr1, yIdx>>4)
	pf := (pr1 + ref + ref2 + ref3) >> 2
	f0 := uint32(ANS_M - pf)
	if f0 < 1 {
		f0 = 1
	} else if f0 > ANS_M-1 {
		f0 = ANS_M - 1
	}
	return mixPred{f0: f0, pr1: pr1, st: st, fine: fine, field: f, mixSel: mixSel, bIdx: bIdx, yIdx: yIdx, clIdx: clIdx, apmIdx: apmIdx, apmIdx2: apmIdx2, apmIdx3: apmIdx3}
}

func (mp *mixPred) update(bit uint32) {
	mp.fine.update(bit, zeroLimit, zeroDelta)
	mp.field.coarse[mp.bIdx].update(bit, zeroLimit, zeroDelta)
	mp.field.global.update(bit, zeroLimit, zeroDelta)
	mp.field.yctx[mp.yIdx].update(bit, zeroLimit, zeroDelta)
	mp.field.cluster[mp.clIdx].update(bit, zeroLimit, zeroDelta)
	mp.field.sse.update(mp.apmIdx, bit)
	mp.field.sse2.update(mp.apmIdx2, bit)
	mp.field.sse3.update(mp.apmIdx3, bit)
	err := ((int32(bit) << 12) - mp.pr1) * mixLR
	w := &mp.field.mix[mp.mixSel].w
	for i := 0; i < zeroMixModels; i++ {
		w[i] += (mp.st[i]*err + 0x8000) >> 16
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

// bitP records a bit with an externally-computed probability f0 (e.g. a mix),
// leaving the component estimators to be updated by the caller.
func (e *anvilEnc) bitP(f0 uint32, bit uint32) {
	e.recs = append(e.recs, anvilBitRec{f0: f0, bit: uint8(bit)})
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

// bitP decodes a bit coded with an externally-computed probability f0.
func (d *anvilDec) bitP(f0 uint32) uint32 {
	slot := d.dec.GetCurrentFreq()
	if slot < f0 {
		d.dec.Advance(0, f0)
		return 0
	}
	d.dec.Advance(f0, ANS_M-f0)
	return 1
}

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

// forEachAnvilSection visits every (segmentIndex, sectionIdx) for the version-9
// block codec in the order the encoder and decoder both code in. The 32x32-chunk
// grid is grouped into 16x16 super-tiles of 2x2 chunks visited in Morton (Z)
// order, and within each super-tile section band s of all four chunks is visited
// before band s+1. This "tile32 section-band" order is causal — every section's
// west / north / below causal neighbours are visited earlier — and its
// locality keeps the shared adaptive model warmer than the old chunk-by-chunk
// raster, which measured ~0.36% fewer coded bits on the corpus. Encoder and
// decoder must call this identically so their model state stays bit-symmetric.
func forEachAnvilSection(sectionCount int, visit func(segmentIndex, sectionIdx int)) {
	for mc := 0; mc < 256; mc++ { // 16x16 super-tile grid, 4 Morton bits per axis
		sti, stj := 0, 0
		for i := 0; i < 4; i++ {
			sti |= ((mc >> (2 * i)) & 1) << i
			stj |= ((mc >> (2*i + 1)) & 1) << i
		}
		for s := 0; s < sectionCount; s++ {
			for sub := 0; sub < 4; sub++ { // 2x2 chunks in Z-order
				cx := sti*2 + (sub & 1)
				cz := stj*2 + ((sub >> 1) & 1)
				visit(cx*32+cz, s)
			}
		}
	}
}

// EncodeSection3DAnvil encodes a section with the AnvilPacker-style rank codec.
// model persists across the region. Constant (K==1) sections are emitted as a
// shared DataType-10 bare palette ref (handled here so they never touch model).
func EncodeSection3DAnvil(blocks []uint16, zr *ZVRegion, cx, cz, secIdx int, reconstructedRegion []uint16, matchGrid []uint8, predSeen *[65536]bool, predCounts *[65536]int, predValToLocal *[65536]uint16, model *anvilModel) Snapshot {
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

	e := &anvilEnc{recs: make([]anvilBitRec, 0, 8192)}
	for y := range 16 {
		ry := baseY + y
		for z := range 16 {
			rz := baseZ + z
			rowBase := ry*262144 + rz*512 + baseX
			sectionBase := y*256 + z*16
			interior := baseX > 0 && ry > 1 && rz > 0
			for x := range 16 {
				idx := rowBase + x
				var w, d, n, d2 uint16
				var clIdx int
				if interior {
					w = reconstructedRegion[idx-1]
					d = reconstructedRegion[idx-262144]
					n = reconstructedRegion[idx-512]
					d2 = reconstructedRegion[idx-524288]
					clIdx = int(matchGrid[idx-1]) | int(matchGrid[idx-512])<<1 | int(matchGrid[idx-262144])<<2
				} else {
					if baseX+x > 0 {
						w = reconstructedRegion[idx-1]
						clIdx |= int(matchGrid[idx-1])
					}
					if ry > 0 {
						d = reconstructedRegion[idx-262144]
						clIdx |= int(matchGrid[idx-262144]) << 2
					}
					if rz > 0 {
						n = reconstructedRegion[idx-512]
						clIdx |= int(matchGrid[idx-512]) << 1
					}
					if ry > 1 {
						d2 = reconstructedRegion[idx-524288]
					}
				}
				sym := blocks[sectionBase+x]
				if model.codeVoxelEnc(e, w, d, n, d2, ry, clIdx, sym, predValToLocal[sym]) {
					matchGrid[idx] = 1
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
func (m *anvilModel) prefetchCtx(w, d, n, d2 uint16, yb uint32) {
	ctx := anvilCtx(w, d, n, d2, yb)
	prefetchT0(unsafe.Pointer(&m.ctxSyms[ctx]))
}

// codeVoxelEnc codes one voxel's symbol and evolves the model. localSym is the
// symbol's index in the current section palette (for the region-first literal).
// codeVoxelEnc returns whether the voxel matched its context's rank-0 symbol
// (used by the caller to update the neighbour match-status grid).
func (m *anvilModel) codeVoxelEnc(e *anvilEnc, w, d, n, d2 uint16, ry, clIdx int, sym, localSym uint16) bool {
	ctx := anvilCtx(w, d, n, d2, anvilYBand(ry))
	syms := m.ctxSyms[ctx]
	nSyms := len(syms)

	// Per-context low-rank bits, then rankNz for the remaining ranks. The rankNz
	// sentinel is the final remaining rank and means escape.
	if nSyms > 0 {
		agr := anvilAgr(w, d, n)
		bIdx, yIdx, mixSel := mixIndices(agr, nSyms, ry)
		zp := m.zeroField.predict(&m.zeroCtx[ctx], clIdx, bIdx, yIdx, mixSel)
		if m.ctxSym0[ctx] == sym {
			e.bitP(zp.f0, 0)
			zp.update(0)
			m.bumpCtx(ctx, 0)
			return true
		}
		e.bitP(zp.f0, 1)
		zp.update(1)
		if nSyms > 1 {
			op := m.oneField.predict(&m.oneCtx[ctx], clIdx, bIdx, yIdx, mixSel)
			if syms[1] == sym {
				e.bitP(op.f0, 0)
				op.update(0)
				m.bumpCtx(ctx, 1)
				return false
			}
			e.bitP(op.f0, 1)
			op.update(1)
		}
		if nSyms > 2 {
			tp := m.twoField.predict(&m.twoCtx[ctx], clIdx, bIdx, yIdx, mixSel)
			if syms[2] == sym {
				e.bitP(tp.f0, 0)
				tp.update(0)
				m.bumpCtx(ctx, 2)
				return false
			}
			e.bitP(tp.f0, 1)
			tp.update(1)
		}
		if nSyms > 3 {
			hp := m.threeField.predict(&m.threeCtx[ctx], clIdx, bIdx, yIdx, mixSel)
			if syms[3] == sym {
				e.bitP(hp.f0, 0)
				hp.update(0)
				m.bumpCtx(ctx, 3)
				return false
			}
			e.bitP(hp.f0, 1)
			hp.update(1)
		}
		r := -1
		for j := 4; j < nSyms; j++ {
			if syms[j] == sym {
				r = j
				break
			}
		}
		rnz := m.rankNz[rankNzIdx(agr, nSyms, ry)]
		if r < 0 {
			if nSyms <= 3 {
				e.encodeInt(rnz, 0)
			} else {
				e.encodeInt(rnz, uint32(nSyms-4))
			}
		} else {
			e.encodeInt(rnz, uint32(r-4))
			m.bumpCtx(ctx, r)
			return false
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
	return false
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
func DecodeSection3DAnvil(snap Snapshot, palette []uint16, cx, cz, secIdx int, reconstructedRegion []uint16, matchGrid []uint8, model *anvilModel) ([]uint16, error) {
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
	baseX, baseY, baseZ := cx*16, secIdx*16, cz*16
	for y := range 16 {
		ry := baseY + y
		for z := range 16 {
			rz := baseZ + z
			rowBase := ry*262144 + rz*512 + baseX
			sectionBase := y*256 + z*16
			interior := baseX > 0 && ry > 1 && rz > 0
			for x := range 16 {
				idx := rowBase + x
				var w, dn, nn, d2 uint16
				var clIdx int
				if interior {
					w = reconstructedRegion[idx-1]
					dn = reconstructedRegion[idx-262144]
					nn = reconstructedRegion[idx-512]
					d2 = reconstructedRegion[idx-524288]
					clIdx = int(matchGrid[idx-1]) | int(matchGrid[idx-512])<<1 | int(matchGrid[idx-262144])<<2
				} else {
					if baseX+x > 0 {
						w = reconstructedRegion[idx-1]
						clIdx |= int(matchGrid[idx-1])
					}
					if ry > 0 {
						dn = reconstructedRegion[idx-262144]
						clIdx |= int(matchGrid[idx-262144]) << 2
					}
					if rz > 0 {
						nn = reconstructedRegion[idx-512]
						clIdx |= int(matchGrid[idx-512]) << 1
					}
					if ry > 1 {
						d2 = reconstructedRegion[idx-524288]
					}
				}
				sym, matched, derr := model.codeVoxelDec(d, w, dn, nn, d2, ry, clIdx, palette)
				if derr != nil {
					return nil, derr
				}
				res[sectionBase+x] = sym
				reconstructedRegion[idx] = sym
				if matched {
					matchGrid[idx] = 1
				}
			}
		}
	}
	return res, nil
}

func (m *anvilModel) codeVoxelDec(d *anvilDec, w, dd, n, d2 uint16, ry, clIdx int, palette []uint16) (uint16, bool, error) {
	ctx := anvilCtx(w, dd, n, d2, anvilYBand(ry))
	syms := m.ctxSyms[ctx]
	nSyms := len(syms)

	if nSyms > 0 {
		agr := anvilAgr(w, dd, n)
		bIdx, yIdx, mixSel := mixIndices(agr, nSyms, ry)
		zp := m.zeroField.predict(&m.zeroCtx[ctx], clIdx, bIdx, yIdx, mixSel)
		if d.bitP(zp.f0) == 0 {
			zp.update(0)
			sym := m.ctxSym0[ctx]
			m.bumpCtx(ctx, 0)
			return sym, true, nil
		}
		zp.update(1)
		if nSyms > 1 {
			op := m.oneField.predict(&m.oneCtx[ctx], clIdx, bIdx, yIdx, mixSel)
			if d.bitP(op.f0) == 0 {
				op.update(0)
				sym := syms[1]
				m.bumpCtx(ctx, 1)
				return sym, false, nil
			}
			op.update(1)
		}
		if nSyms > 2 {
			tp := m.twoField.predict(&m.twoCtx[ctx], clIdx, bIdx, yIdx, mixSel)
			if d.bitP(tp.f0) == 0 {
				tp.update(0)
				sym := syms[2]
				m.bumpCtx(ctx, 2)
				return sym, false, nil
			}
			tp.update(1)
		}
		if nSyms > 3 {
			hp := m.threeField.predict(&m.threeCtx[ctx], clIdx, bIdx, yIdx, mixSel)
			if d.bitP(hp.f0) == 0 {
				hp.update(0)
				sym := syms[3]
				m.bumpCtx(ctx, 3)
				return sym, false, nil
			}
			hp.update(1)
		}
		q := d.decodeInt(m.rankNz[rankNzIdx(agr, nSyms, ry)])
		escapeRank := 0
		if nSyms > 3 {
			escapeRank = nSyms - 4
		}
		if int(q) != escapeRank {
			r := int(q) + 4
			sym := syms[r]
			m.bumpCtx(ctx, r)
			return sym, false, nil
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
			return 0, false, fmt.Errorf("anvil literal index %d out of palette range %d", lit, len(palette))
		}
		sym = palette[lit]
		m.gPos[sym] = int32(len(m.gList))
		m.gList = append(m.gList, sym)
		m.gFreq = append(m.gFreq, 1)
	}
	m.insertCtx(ctx, sym)
	return sym, false, nil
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

func causalNeighborsAir(reconstructedRegion []uint16, cx, cz, secIdx int) bool {
	baseX := cx * 16
	baseY := secIdx * 16
	baseZ := cz * 16
	return causalNeighborsAirSIMD(reconstructedRegion, baseX, baseY, baseZ)
}
