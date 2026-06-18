package main

// AnvilPacker-style block codec (experimental, -anvil). Instead of a
// predict + match-flag + residual pipeline, every voxel is coded as the rank
// of its block value within a per-context self-organizing symbol list, with
// the rank coded by a FLIF-style exp/mantissa integer coder whose every bit has
// its own count-limited adaptive probability. See todo.md "Ideas from
// AnvilPacker" (A1-A4). This is a parallel codec gated behind -anvil so it can
// be measured against the pred3d path; non-constant sections it produces use
// DataType 11, constant (K==1) sections still use the shared DataType-10 path.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sort"
)

// anvilEnabled switches the region block codec to the experimental
// AnvilPacker-style rank coder (set from the -anvil flag).
var anvilEnabled bool

const (
	anvilCtxBits    = 18
	anvilCtxCount   = 1 << anvilCtxBits
	anvilCtxListCap = 32 // max symbols kept per context list (escape beyond)
)

// Per-bit-role count-limited estimator parameters (A4). limit caps the counter
// (sets the slow steady-state learning rate); delta sets the initial fast rate.
const (
	zeroLimit, zeroDelta = 48, 21
	expLimit, expDelta   = 32, 4
	mantLimit, mantDelta = 16, 4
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

// anvilModel is the region-persistent codec state (allocated once per region,
// mirroring M1). Both encoder and decoder evolve it in identical voxel order.
type anvilModel struct {
	// Per-context self-organizing lists (A2): symbols (raw block values) ordered
	// by frequency, with parallel freq counts. Lazily allocated.
	ctxSyms [anvilCtxCount][]uint16
	ctxFreq [anvilCtxCount][]uint32

	// Region-global self-organizing list (escape target) over raw block values.
	gList []uint16
	gFreq []uint32
	gPos  []int32 // raw value -> index in gList, or -1

	// zeroCtx is the per-context probability that a voxel is its context's
	// top-ranked symbol (rank 0) — the dominant "match" decision, given the rich
	// per-context conditioning that the pred3d match coder also relies on. The
	// remaining non-zero rank is coded by rankNz (conditioned only on agreement,
	// to stay warm). Persisted region-wide so all 8192 contexts warm up.
	zeroCtx []bitChance

	// rankNz: non-zero rank coder, conditioned on neighbor agreement (3) x a
	// coarse bucket of the context-list length (anvilLenBuckets). The rank
	// distribution's shape depends strongly on how many symbols the context holds.
	rankNz  [3 * anvilLenBuckets]*nzCoder
	gRankNz *nzCoder // global-list rank coder (first escape)
	litNz   *nzCoder // literal local-palette index (region-first sighting)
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
		gRankNz: newNzCoder(),
		litNz:   newNzCoder(),
	}
	m.zeroCtx = make([]bitChance, anvilCtxCount)
	for i := range m.zeroCtx {
		m.zeroCtx[i] = newBitChance()
	}
	for i := range m.rankNz {
		m.rankNz[i] = newNzCoder()
	}
	m.gPos = make([]int32, 65536)
	for i := range m.gPos {
		m.gPos[i] = -1
	}
	return m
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

func anvilCtx(w, d, n uint16) uint32 {
	key := uint64(w) | uint64(d)<<16 | uint64(n)<<32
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

// bumpCtx increments the freq of the symbol at rank r in context ctx and bubbles
// it toward the front while it is strictly more frequent than its predecessor.
func (m *anvilModel) bumpCtx(ctx uint32, r int) {
	f := m.ctxFreq[ctx]
	s := m.ctxSyms[ctx]
	f[r]++
	for r > 0 && f[r] > f[r-1] {
		f[r], f[r-1] = f[r-1], f[r]
		s[r], s[r-1] = s[r-1], s[r]
		r--
	}
}

// bumpGlobal increments the freq of the symbol at global index g and bubbles it
// forward, maintaining gPos for every swapped entry.
func (m *anvilModel) bumpGlobal(g int) {
	m.gFreq[g]++
	for g > 0 && m.gFreq[g] > m.gFreq[g-1] {
		m.gFreq[g], m.gFreq[g-1] = m.gFreq[g-1], m.gFreq[g]
		m.gList[g], m.gList[g-1] = m.gList[g-1], m.gList[g]
		m.gPos[m.gList[g]] = int32(g)
		m.gPos[m.gList[g-1]] = int32(g - 1)
		g--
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
			for x := range 16 {
				reconstructedRegion[base+x] = blocks[y*256+z*16+x]
			}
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

	e := &anvilEnc{}
	for y := range 16 {
		ry := baseY + y
		for z := range 16 {
			rz := baseZ + z
			for x := range 16 {
				rx := baseX + x
				w := getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion)
				d := getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion)
				n := getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion)
				sym := blocks[y*256+z*16+x]
				model.codeVoxelEnc(e, w, d, n, sym, predValToLocal[sym])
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

// codeVoxelEnc codes one voxel's symbol and evolves the model. localSym is the
// symbol's index in the current section palette (for the region-first literal).
func (m *anvilModel) codeVoxelEnc(e *anvilEnc, w, d, n, sym, localSym uint16) {
	ctx := anvilCtx(w, d, n)
	agr := anvilAgr(w, d, n)
	syms := m.ctxSyms[ctx]

	r := -1
	for j, s := range syms {
		if s == sym {
			r = j
			break
		}
	}

	// Per-context match bit (rank 0) + agreement-bucketed non-zero rank, with the
	// sentinel value len-1 meaning escape. An empty context list skips the bit.
	escape := r < 0
	if len(syms) > 0 {
		if r == 0 {
			e.bit(&m.zeroCtx[ctx], 0, zeroLimit, zeroDelta)
			m.bumpCtx(ctx, 0)
			return
		}
		e.bit(&m.zeroCtx[ctx], 1, zeroLimit, zeroDelta)
		rnz := m.rankNz[agr*anvilLenBuckets+anvilLenBucket(len(syms))]
		if escape {
			e.encodeInt(rnz, uint32(len(syms)-1))
		} else {
			e.encodeInt(rnz, uint32(r-1))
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

// insertCtx appends sym (freq 1) to a context list if it has room.
func (m *anvilModel) insertCtx(ctx uint32, sym uint16) {
	if len(m.ctxSyms[ctx]) >= anvilCtxListCap {
		return
	}
	m.ctxSyms[ctx] = append(m.ctxSyms[ctx], sym)
	m.ctxFreq[ctx] = append(m.ctxFreq[ctx], 1)
}

// DecodeSection3DAnvil decodes a DataType-11 anvil section. palette is the
// section palette; the model persists across the region (mirrors the encoder).
func DecodeSection3DAnvil(snap Snapshot, palette []uint16, cx, cz, secIdx int, reconstructedRegion []uint16, height int, model *anvilModel) ([]uint16, error) {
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
			for x := range 16 {
				rx := baseX + x
				w := getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion)
				dn := getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion)
				nn := getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion)
				sym, derr := model.codeVoxelDec(d, w, dn, nn, palette)
				if derr != nil {
					return nil, derr
				}
				res[y*256+z*16+x] = sym
				reconstructedRegion[ry*262144+rz*512+rx] = sym
			}
		}
	}
	return res, nil
}

func (m *anvilModel) codeVoxelDec(d *anvilDec, w, dd, n uint16, palette []uint16) (uint16, error) {
	ctx := anvilCtx(w, dd, n)
	agr := anvilAgr(w, dd, n)
	syms := m.ctxSyms[ctx]

	if len(syms) > 0 {
		if d.bit(&m.zeroCtx[ctx], zeroLimit, zeroDelta) == 0 {
			sym := syms[0]
			m.bumpCtx(ctx, 0)
			return sym, nil
		}
		q := d.decodeInt(m.rankNz[agr*anvilLenBuckets+anvilLenBucket(len(syms))])
		if int(q) != len(syms)-1 {
			r := int(q) + 1
			sym := syms[r]
			m.bumpCtx(ctx, r)
			return sym, nil
		}
		// q == len-1: escape to the global list.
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
