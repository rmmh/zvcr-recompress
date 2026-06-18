package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
)

var ResidualPowerExponent = 2.4

const (
	MODE_DC = iota
	MODE_WEST
	MODE_NORTH
	MODE_DOWN
	MODE_MAJORITY
	MODE_HORIZ_PLANAR
	MODE_HORIZ_MAJORITY
	MODE_VERT_X_PLANAR
	MODE_VERT_Z_PLANAR

	NUM_MODES
)

// The binary-match-coder context is composed of three reconstructible signals:
//   - baseMatchCtx (24): agreement{0,1,2} × solidCtx{8} from classifyContextAdaptive
//   - yBucketCount (24): the section index (world-Y band). Terrain is strongly
//     layered (bedrock/stone/ore/surface bands), so the mismatch rate varies a lot
//     by height. This warms up only because M1 persists the counts across the whole
//     region; per-section it would be far too sparse.
//   - clusterCtx (2): whether any of the three causal in-section neighbors was a
//     mismatch (the lowest bit, so initMatchPriors can seed by parity). Mismatches
//     cluster spatially (ore veins, foliage, structure surfaces).
const baseMatchCtx = 24
const yBucketCount = 384
const clusterLevels = 4
const matchCtxCount = baseMatchCtx * yBucketCount * clusterLevels

// yBucket maps a section index + within-section y to a per-block world-Y context
// bucket. secIdx is < sectionCount (<= 24 for the overworld); nether/end (16
// sections) use the low buckets only.
func yBucket(secIdx, y int) int {
	b := secIdx*16 + y
	if b >= yBucketCount {
		return yBucketCount - 1
	}
	return b
}

// clusterCtx counts how many of the three causal in-section neighbors (west,
// north, down) of voxel idx were mismatches (0..3). Boundary neighbors that fall
// outside the 16³ section contribute 0 (their mismatch state is unavailable to
// the decoder). The result is fully reconstructible on decode.
func clusterCtx(idx int, mismatchAt *[4096]bool) int {
	x := idx & 15
	z := (idx >> 4) & 15
	y := idx >> 8
	c := 0
	if x > 0 && mismatchAt[idx-1] {
		c++
	}
	if z > 0 && mismatchAt[idx-16] {
		c++
	}
	if y > 0 && mismatchAt[idx-256] {
		c++
	}
	return c
}

// clusterPriors holds the seed (n0, n1) per cluster level: the more causal
// neighbors mismatched, the higher the prior mismatch rate, so a cold context is
// useful before it adapts. Levels: 0 ~6%, 1 ~25%, 2 ~40%, 3 ~50%.
var clusterPriors = [clusterLevels][2]uint32{
	{1, 16},
	{3, 9},
	{2, 3},
	{1, 1},
}

// matchCountCap is the n0+n1 ceiling that triggers halving. It sets the
// adaptive counter's memory window: larger = slower adaptation, longer history.
// Swept at -percent 5 (cap: ratio): 128:0.4915, 192:0.4907, 256:0.4903,
// 384:0.4904, 512:0.4905 — 256 is the optimum. (Per-context learned priors were
// tried alongside this — M2 — but the ceiling was only ~0.1% even with the priors
// trained on the test data, because adaptation washes the prior out fast; slower
// adaptation is the better lever, so priors stay cluster-level only.)
const matchCountCap = 256

// initMatchPriors seeds the binary-match-coder counts. The cluster level is the
// lowest factor of the context index (ctx % clusterLevels), so seed by that.
func initMatchPriors(n0, n1 []uint32) {
	for i := range n0 {
		p := clusterPriors[i%clusterLevels]
		n0[i] = p[0]
		n1[i] = p[1]
	}
}

var (
	pred3dModeCounts    [NUM_MODES]int
	pred3dVoxelMatch    int
	pred3dVoxelMismatch int

	subBlockIndices [8][512]int
)

func init() {
	for sb := range 8 {
		sbY := (sb >> 2) & 1
		sbZ := (sb >> 1) & 1
		sbX := sb & 1

		x0 := sbX * 8
		z0 := sbZ * 8
		y0 := sbY * 8

		i := 0
		for dy := range 8 {
			y := y0 + dy
			for dz := range 8 {
				z := z0 + dz
				for dx := range 8 {
					x := x0 + dx
					subBlockIndices[sb][i] = y*256 + z*16 + x
					i++
				}
			}
		}
	}
}

// f0Table[n0][n1] holds the clamped match probability n0*ANS_M/(n0+n1) used by
// the binary match coder. The adaptive counts are capped so n0+n1 <= matchCountCap
// (256), so a small table replaces a per-voxel integer division.
var f0Table [matchCountCap + 1][matchCountCap + 1]uint32

func init() {
	for a := 0; a <= matchCountCap; a++ {
		for b := 0; b <= matchCountCap; b++ {
			if a+b == 0 {
				continue
			}
			f0 := (uint32(a) * ANS_M) / uint32(a+b)
			if f0 < 1 {
				f0 = 1
			} else if f0 > ANS_M-1 {
				f0 = ANS_M - 1
			}
			f0Table[a][b] = f0
		}
	}
}

// computeF0 returns the clamped match probability for the given adaptive counts,
// using f0Table on the common path and falling back to division if the counts
// ever exceed the table range.
func computeF0(n0, n1 uint32) uint32 {
	if n0 <= matchCountCap && n1 <= matchCountCap {
		return f0Table[n0][n1]
	}
	f0 := (n0 * ANS_M) / (n0 + n1)
	if f0 < 1 {
		f0 = 1
	} else if f0 > ANS_M-1 {
		f0 = ANS_M - 1
	}
	return f0
}

// GetParametricResidualFreqs returns a normalized power-law frequency table.
// The residual symbol distribution (after the causal-candidate remap) depends
// strongly on the neighbor-agreement level: when two of the three causal neighbors
// agree (agr=1) the first candidate is right ~86% of the time, but when all three
// disagree (agr=0) symbols 0 and 1 are nearly equally likely. We therefore keep a
// separate empirically measured profile per agreement value. Each profile has a
// steep head (measured) and a roughly geometric tail (extrapolated) which a single
// power law cannot fit. Indices beyond the head use the per-profile tail ratio.
// residualProfileHeads is indexed by [agreement][nCand]. The residual symbol
// distribution depends not only on neighbor agreement but very strongly on how
// many distinct causal candidate values exist (nCand): symbols [0,nCand) are
// candidate hits and the distribution falls off sharply at symbol nCand. For
// example at agr=1 the first candidate is right ~91% of the time when nCand==1
// but only ~62% when nCand==2 and ~38% when nCand==3 — a single per-agreement
// profile cannot fit all three. Each head was measured empirically over the
// corpus; under-sampled (agr,nCand) cells are left nil and resolved by
// residualHead to the nearest well-sampled profile. Indices beyond a head use a
// geometric tail extrapolated from the head's last two entries.
var residualProfileHeads = [3][7][]float64{
	0: {
		1: {0.8705, 0.0452, 0.0231, 0.0145, 0.0102, 0.0076, 0.0057, 0.0051, 0.0043, 0.0028, 0.0020, 0.0020, 0.0016, 0.0012, 0.0009, 0.0006, 0.0005, 0.0005, 0.0004, 0.0003, 0.0002, 0.0002, 0.0001, 0.0001},
		2: {0.5068, 0.4124, 0.0200, 0.0102, 0.0081, 0.0071, 0.0064, 0.0055, 0.0046, 0.0039, 0.0033, 0.0026, 0.0020, 0.0016, 0.0012, 0.0010, 0.0007, 0.0006, 0.0004, 0.0003, 0.0003, 0.0002, 0.0002, 0.0001},
		3: {0.3623, 0.3001, 0.2073, 0.0230, 0.0129, 0.0120, 0.0123, 0.0108, 0.0098, 0.0086, 0.0076, 0.0064, 0.0054, 0.0044, 0.0035, 0.0028, 0.0023, 0.0018, 0.0014, 0.0011, 0.0009, 0.0007, 0.0005, 0.0005},
		4: {0.2402, 0.2257, 0.2214, 0.1393, 0.0274, 0.0172, 0.0150, 0.0145, 0.0132, 0.0119, 0.0111, 0.0103, 0.0093, 0.0080, 0.0067, 0.0054, 0.0046, 0.0035, 0.0027, 0.0023, 0.0020, 0.0014, 0.0013, 0.0011},
		5: {0.1601, 0.1693, 0.2487, 0.1226, 0.1048, 0.0288, 0.0183, 0.0166, 0.0169, 0.0141, 0.0142, 0.0122, 0.0110, 0.0093, 0.0080, 0.0076, 0.0067, 0.0051, 0.0046, 0.0036, 0.0033, 0.0032, 0.0025, 0.0014},
	},
	1: {
		0: {0.4875, 0.1737, 0.0938, 0.0637, 0.0431, 0.0346, 0.0297, 0.0177, 0.0136, 0.0094, 0.0079, 0.0064, 0.0046, 0.0033, 0.0026, 0.0018, 0.0016, 0.0009, 0.0009, 0.0006, 0.0005, 0.0003, 0.0004, 0.0002},
		1: {0.9108, 0.0323, 0.0138, 0.0098, 0.0077, 0.0060, 0.0047, 0.0036, 0.0028, 0.0021, 0.0016, 0.0012, 0.0009, 0.0007, 0.0005, 0.0004, 0.0003, 0.0002, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001, 0.0001},
		2: {0.6210, 0.2325, 0.0375, 0.0181, 0.0144, 0.0159, 0.0122, 0.0097, 0.0079, 0.0066, 0.0055, 0.0043, 0.0034, 0.0026, 0.0020, 0.0015, 0.0012, 0.0009, 0.0007, 0.0005, 0.0004, 0.0003, 0.0002, 0.0002},
		3: {0.3815, 0.2438, 0.2010, 0.0335, 0.0181, 0.0177, 0.0182, 0.0142, 0.0119, 0.0105, 0.0092, 0.0077, 0.0067, 0.0054, 0.0044, 0.0035, 0.0027, 0.0022, 0.0017, 0.0013, 0.0010, 0.0008, 0.0007, 0.0005},
		4: {0.2220, 0.2086, 0.2112, 0.1569, 0.0282, 0.0187, 0.0211, 0.0217, 0.0182, 0.0159, 0.0142, 0.0125, 0.0092, 0.0079, 0.0071, 0.0056, 0.0047, 0.0033, 0.0024, 0.0023, 0.0014, 0.0014, 0.0012, 0.0008},
	},
	2: {
		0: {0.4943, 0.1602, 0.0994, 0.0691, 0.0530, 0.0406, 0.0294, 0.0194, 0.0121, 0.0076, 0.0047, 0.0030, 0.0020, 0.0014, 0.0010, 0.0007, 0.0005, 0.0004, 0.0003, 0.0002, 0.0002, 0.0001, 0.0001, 0.0001},
		1: {0.7931, 0.0882, 0.0359, 0.0222, 0.0161, 0.0128, 0.0095, 0.0066, 0.0045, 0.0031, 0.0022, 0.0015, 0.0011, 0.0008, 0.0006, 0.0005, 0.0003, 0.0003, 0.0002, 0.0002, 0.0001, 0.0001, 0.0001, 0.0001},
		2: {0.4216, 0.3164, 0.0966, 0.0370, 0.0257, 0.0269, 0.0225, 0.0147, 0.0097, 0.0070, 0.0049, 0.0036, 0.0030, 0.0024, 0.0017, 0.0013, 0.0012, 0.0008, 0.0006, 0.0004, 0.0005, 0.0003, 0.0002, 0.0002},
		3: {0.2585, 0.1968, 0.1889, 0.1127, 0.0321, 0.0287, 0.0532, 0.0299, 0.0224, 0.0114, 0.0117, 0.0100, 0.0078, 0.0067, 0.0041, 0.0041, 0.0030, 0.0028, 0.0023, 0.0025, 0.0013, 0.0011, 0.0013, 0.0014},
	},
}

// residualHead returns the measured profile head for (agr, nCand), falling back
// to the nearest well-sampled cell (same nCand, else progressively lower nCand)
// for under-sampled combinations that were left nil above.
func residualHead(agr, nCand int) []float64 {
	for nc := nCand; nc >= 0; nc-- {
		for _, a := range [3]int{agr, 1, 0} {
			if h := residualProfileHeads[a][nc]; h != nil {
				return h
			}
		}
	}
	return residualProfileHeads[1][1]
}

func residualProfile(agr, nCand, i int) float64 {
	head := residualHead(agr, nCand)
	last := len(head) - 1
	if i <= last {
		return head[i]
	}
	r := 0.66
	if head[last] > 0 && head[last-1] > 0 {
		r = head[last] / head[last-1]
		if r > 0.9 {
			r = 0.9
		} else if r < 0.3 {
			r = 0.3
		}
	}
	return head[last] * math.Pow(r, float64(i-last))
}

// Residual frequency / cumulative / slot tables are cached per (agreement, nCand, K).
var (
	residualFreqsCacheMu sync.Mutex
	residualFreqsCache   [3][7]map[int][]uint32
	dcFreqsCacheMu       sync.Mutex
	dcFreqsCache         = map[int][]uint32{}
	residualSlotCacheMu  sync.Mutex
	residualSlotCache    [3][7]map[int][]uint16
)

func init() {
	for a := range 3 {
		for nc := range 7 {
			residualFreqsCache[a][nc] = map[int][]uint32{}
			residualSlotCache[a][nc] = map[int][]uint16{}
		}
	}
}

// getResidualSlotTable returns a slot->symbol lookup table of length ANS_M for the
// residual distribution of agreement agr, candidate count nCand and palette size
// K, enabling O(1) decode.
func getResidualSlotTable(agr, nCand, K int, residualCum []uint32) []uint16 {
	residualSlotCacheMu.Lock()
	if t, ok := residualSlotCache[agr][nCand][K]; ok {
		residualSlotCacheMu.Unlock()
		return t
	}
	residualSlotCacheMu.Unlock()

	table := make([]uint16, ANS_M)
	for sym := range K {
		for s := residualCum[sym]; s < residualCum[sym+1]; s++ {
			table[s] = uint16(sym)
		}
	}

	residualSlotCacheMu.Lock()
	residualSlotCache[agr][nCand][K] = table
	residualSlotCacheMu.Unlock()
	return table
}

func GetResidualFreqs(agr, nCand, K int) []uint32 {
	residualFreqsCacheMu.Lock()
	if c, ok := residualFreqsCache[agr][nCand][K]; ok {
		residualFreqsCacheMu.Unlock()
		return c
	}
	residualFreqsCacheMu.Unlock()

	freqs := computeResidualFreqs(agr, nCand, K)

	residualFreqsCacheMu.Lock()
	residualFreqsCache[agr][nCand][K] = freqs
	residualFreqsCacheMu.Unlock()
	return freqs
}

func computeResidualFreqs(agr, nCand, K int) []uint32 {
	freqs := make([]uint32, K)
	if K == 0 {
		return freqs
	}
	if K == 1 {
		freqs[0] = ANS_M
		return freqs
	}

	sum := 0.0
	for i := range K {
		sum += residualProfile(agr, nCand, i)
	}

	actualSum := uint32(0)
	for i := range K {
		w := residualProfile(agr, nCand, i)
		val := uint32((w / sum) * float64(ANS_M-uint32(K)))
		freqs[i] = val + 1
		actualSum += freqs[i]
	}

	diff := int32(ANS_M) - int32(actualSum)
	if diff > 0 {
		freqs[0] += uint32(diff)
	}
	return freqs
}

// GetDCFreqs returns a highly skewed probability distribution for mapped DC values.
func GetDCFreqs(K int) []uint32 {
	dcFreqsCacheMu.Lock()
	if c, ok := dcFreqsCache[K]; ok {
		dcFreqsCacheMu.Unlock()
		return c
	}
	dcFreqsCacheMu.Unlock()

	freqs := computeDCFreqs(K)

	dcFreqsCacheMu.Lock()
	dcFreqsCache[K] = freqs
	dcFreqsCacheMu.Unlock()
	return freqs
}

func computeDCFreqs(K int) []uint32 {
	freqs := make([]uint32, K)
	if K == 0 {
		return freqs
	}
	if K == 1 {
		freqs[0] = ANS_M
		return freqs
	}
	// Give symbol 0 a high probability: 87.5% of ANS_M
	freqs[0] = ANS_M * 7 / 8
	remaining := ANS_M - freqs[0]

	numOthers := K - 1
	if remaining < uint32(numOthers) {
		for i := 1; i < K; i++ {
			freqs[i] = 1
		}
		freqs[0] = ANS_M - uint32(numOthers)
	} else {
		base := remaining / uint32(numOthers)
		rem := remaining % uint32(numOthers)
		for i := 1; i < K; i++ {
			freqs[i] = base
		}
		freqs[0] += rem
	}
	return freqs
}

type BitWriter struct {
	buf    []byte
	bitVal uint64
	bitLen int
}

func (w *BitWriter) WriteBits(val uint64, bits int) {
	w.bitVal |= (val & ((1 << bits) - 1)) << w.bitLen
	w.bitLen += bits
	for w.bitLen >= 8 {
		w.buf = append(w.buf, byte(w.bitVal&0xff))
		w.bitVal >>= 8
		w.bitLen -= 8
	}
}

func (w *BitWriter) Flush() []byte {
	if w.bitLen > 0 {
		w.buf = append(w.buf, byte(w.bitVal&0xff))
		w.bitVal = 0
		w.bitLen = 0
	}
	return w.buf
}

type BitReader struct {
	buf    []byte
	off    int
	bitVal uint64
	bitLen int
}

func (r *BitReader) ReadBits(bits int) uint32 {
	for r.bitLen < bits && r.off < len(r.buf) {
		r.bitVal |= uint64(r.buf[r.off]) << r.bitLen
		r.off++
		r.bitLen += 8
	}
	val := r.bitVal & ((1 << bits) - 1)
	r.bitVal >>= bits
	r.bitLen -= bits
	return uint32(val)
}

func writeVarFreq(w *BitWriter, f uint32) {
	if f == 0 {
		w.WriteBits(0, 2)
	} else if f == 1 {
		w.WriteBits(1, 2)
	} else if f < 10 {
		w.WriteBits(2, 2)
		w.WriteBits(uint64(f-2), 3)
	} else {
		w.WriteBits(3, 2)
		w.WriteBits(uint64(f-10), 12)
	}
}

func readVarFreq(r *BitReader) uint32 {
	code := r.ReadBits(2)
	switch code {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return r.ReadBits(3) + 2
	case 3:
		return r.ReadBits(12) + 10
	}
	return 0
}

func writeMode(w *BitWriter, mode int) {
	switch mode {
	case MODE_MAJORITY:
		w.WriteBits(0, 1)
	case MODE_DC:
		w.WriteBits(1, 1)
		w.WriteBits(0, 1)
		w.WriteBits(0, 1)
	case MODE_HORIZ_PLANAR:
		w.WriteBits(1, 1)
		w.WriteBits(0, 1)
		w.WriteBits(1, 1)
	case MODE_NORTH:
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(0, 1)
		w.WriteBits(0, 1)
	case MODE_WEST:
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(0, 1)
		w.WriteBits(1, 1)
	case MODE_VERT_X_PLANAR:
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(0, 1)
		w.WriteBits(0, 1)
	case MODE_VERT_Z_PLANAR:
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(0, 1)
		w.WriteBits(1, 1)
	case MODE_HORIZ_MAJORITY:
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(0, 1)
	case MODE_DOWN:
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
		w.WriteBits(1, 1)
	}
}

func readMode(r *BitReader) int {
	if r.ReadBits(1) == 0 {
		return MODE_MAJORITY
	}
	if r.ReadBits(1) == 0 {
		if r.ReadBits(1) == 0 {
			return MODE_DC
		}
		return MODE_HORIZ_PLANAR
	}
	if r.ReadBits(1) == 0 {
		if r.ReadBits(1) == 0 {
			return MODE_NORTH
		}
		return MODE_WEST
	}
	if r.ReadBits(1) == 0 {
		if r.ReadBits(1) == 0 {
			return MODE_VERT_X_PLANAR
		}
		return MODE_VERT_Z_PLANAR
	}
	if r.ReadBits(1) == 0 {
		return MODE_HORIZ_MAJORITY
	}
	return MODE_DOWN
}

// getSubBlockIndices returns the 1D indices for an 8x8x8 sub-block in a 16x16x16 chunk section.
// sbIdx ranges from 0 to 7.
func getSubBlockIndices(sbIdx int) []int {
	return subBlockIndices[sbIdx][:]
}

// Map actual residual index [0, K-1] to mapped index [0, K-2] by skipping pred.
func mapResidual(actual, pred uint16) uint16 {
	if actual < pred {
		return actual
	}
	return actual - 1
}

// Unmap mapped residual index [0, K-2] back to actual index [0, K-1] based on pred.
func unmapResidual(mapped, pred uint16) uint16 {
	if mapped < pred {
		return mapped
	}
	return mapped + 1
}

// mapResidualCand maps a residual's local palette index to a coding symbol using a
// per-voxel permutation that front-loads the causal candidates. The ordered,
// deduplicated candidate local indices (cands[:nCand], none equal to localPred)
// occupy symbols [0, nCand); every other palette value (excluding localPred and the
// candidates) follows in ascending local-index order. Because 73%+ of residuals
// equal the first causal candidate, this maps the most likely values onto the
// lowest, highest-probability symbols. localPred is K when pred is not in palette.
func mapResidualCand(localActual, localPred uint16, cands *[6]uint16, nCand int) uint16 {
	for j := range nCand {
		if cands[j] == localActual {
			return uint16(j)
		}
	}
	extra := uint16(0)
	for i := range localActual {
		if i == localPred {
			continue
		}
		isCand := false
		for j := range nCand {
			if cands[j] == i {
				isCand = true
				break
			}
		}
		if !isCand {
			extra++
		}
	}
	return uint16(nCand) + extra
}

// unmapResidualCand inverts mapResidualCand.
func unmapResidualCand(symbol, localPred uint16, cands *[6]uint16, nCand int) uint16 {
	if int(symbol) < nCand {
		return cands[symbol]
	}
	target := symbol - uint16(nCand)
	for i := uint16(0); ; i++ {
		if i == localPred {
			continue
		}
		isCand := false
		for j := range nCand {
			if cands[j] == i {
				isCand = true
				break
			}
		}
		if isCand {
			continue
		}
		if target == 0 {
			return i
		}
		target--
	}
}

// findBestDC finds the most frequent local palette index in the sub-block.
func findBestDC(localIndices []uint16, subBlockIndices []int, dcCounts []int) uint16 {
	for _, idx := range subBlockIndices {
		dcCounts[localIndices[idx]]++
	}
	bestVal := uint16(0)
	bestCount := -1
	for _, idx := range subBlockIndices {
		val := localIndices[idx]
		count := dcCounts[val]
		if count > bestCount {
			bestCount = count
			bestVal = val
		}
	}
	for _, idx := range subBlockIndices {
		dcCounts[localIndices[idx]] = 0
	}
	return bestVal
}

// packBytesToUint64 packs a byte slice into a uint64 slice.
func packBytesToUint64(b []byte) []uint64 {
	n := (len(b) + 7) / 8
	res := make([]uint64, n)
	for i := range b {
		res[i/8] |= uint64(b[i]) << (8 * (i % 8))
	}
	return res
}

// unpackBytesFromUint64 unpacks a uint64 slice to a byte slice of target length.
func unpackBytesFromUint64(pd []uint64, byteLen int) []byte {
	res := make([]byte, byteLen)
	for i := range byteLen {
		res[i] = byte((pd[i/8] >> (8 * (i % 8))) & 0xff)
	}
	return res
}

// getVoxelGlobal performs flat boundary checks and reads from the unified reconstructed region array.
func getVoxelGlobal(rx, ry, rz int, height int, reconstructedRegion []uint16) uint16 {
	// Bitwise trick equivalent to rx >= 0 && rx < 512 && rz >= 0 && rz < 512 && ry >= 0 && ry < height
	if uint(rx|rz)>>9 == 0 && uint(ry) < uint(height) {
		return reconstructedRegion[ry*262144+rz*512+rx]
	}
	return 0
}

func classifyContextAdaptive(w, n, d uint16) int {
	var agreement int
	if w == n && n == d {
		agreement = 2
	} else if w == n || w == d || n == d {
		agreement = 1
	} else {
		agreement = 0
	}
	var wIsSolid, nIsSolid, dIsSolid int
	if w != 0 {
		wIsSolid = 1
	}
	if n != 0 {
		nIsSolid = 1
	}
	if d != 0 {
		dIsSolid = 1
	}
	solidCtx := (wIsSolid << 2) | (nIsSolid << 1) | dIsSolid
	return agreement*8 + solidCtx
}

func predictMode(mode int, dcVal uint16, w, n, d, nw, dw, dn uint16) uint16 {
	switch mode {
	case MODE_DC:
		return dcVal
	case MODE_WEST:
		return w
	case MODE_NORTH:
		return n
	case MODE_DOWN:
		return d
	case MODE_MAJORITY:
		if w == n || w == d {
			return w
		}
		if n == d {
			return n
		}
		return d
	case MODE_HORIZ_PLANAR:
		if w == nw {
			return n
		}
		if n == nw {
			return w
		}
		return w
	case MODE_HORIZ_MAJORITY:
		if w == n || w == nw {
			return w
		}
		if n == nw {
			return n
		}
		return nw
	case MODE_VERT_X_PLANAR:
		if w == dw {
			return d
		}
		if d == dw {
			return w
		}
		return w
	case MODE_VERT_Z_PLANAR:
		if n == dn {
			return d
		}
		if d == dn {
			return n
		}
		return n
	}
	return 0
}

func PredictVoxelPrecalculated(mode int, dcVal uint16, idx int, wArray, nArray, dArray, nwArray, dwArray, dnArray *[4096]uint16) uint16 {
	return predictMode(mode, dcVal, wArray[idx], nArray[idx], dArray[idx], nwArray[idx], dwArray[idx], dnArray[idx])
}

// isAirSection reports whether every voxel in the section is air (0).
func isAirSection(blocks []uint16) bool {
	for _, v := range blocks {
		if v != 0 {
			return false
		}
	}
	return true
}

// causalNeighborsAir reports whether the three causal neighbor planes that an
// air section would read during prediction (the west, north and down faces just
// outside the section) are entirely air. Out-of-region planes count as air,
// matching getVoxelGlobal. When true, encoding the section is independent of its
// position, so a cached snapshot can be reused.
func causalNeighborsAir(reconstructedRegion []uint16, height, cx, cz, secIdx int) bool {
	baseX := cx * 16
	baseY := secIdx * 16
	baseZ := cz * 16

	// West face: x = baseX-1, over the section's y,z extent.
	if baseX > 0 {
		rx := baseX - 1
		for dy := range 16 {
			ry := baseY + dy
			base := ry*262144 + baseZ*512 + rx
			for dz := range 16 {
				if reconstructedRegion[base+dz*512] != 0 {
					return false
				}
			}
		}
	}
	// North face: z = baseZ-1, over the section's x,y extent.
	if baseZ > 0 {
		rz := baseZ - 1
		for dy := range 16 {
			ry := baseY + dy
			base := ry*262144 + rz*512 + baseX
			for dx := range 16 {
				if reconstructedRegion[base+dx] != 0 {
					return false
				}
			}
		}
	}
	// Down face: y = baseY-1, over the section's x,z extent.
	if baseY > 0 {
		ry := baseY - 1
		for dz := range 16 {
			rz := baseZ + dz
			base := ry*262144 + rz*512 + baseX
			for dx := range 16 {
				if reconstructedRegion[base+dx] != 0 {
					return false
				}
			}
		}
	}
	return true
}

// EncodeSection3DPredRegion encodes a section with region-level causal checks.
// predSeen, predCounts and predValToLocal are caller-provided scratch buffers
// that must be fully zeroed on entry; the function restores that invariant
// before returning.
// matchN0/matchN1 hold the binary-match-coder adaptive counts. When non-nil they
// persist across sections within a region (M1: counts warm up once per region
// instead of resetting per section); when nil the function allocates and seeds a
// fresh per-section pair (used by the unit tests, which encode one section).
func EncodeSection3DPredRegion(blocks []uint16, zr *ZVRegion, cx, cz, secIdx int, reconstructedRegion []uint16, height int, dcCounts []int, predSeen *[65536]bool, predCounts *[65536]int, predValToLocal *[65536]uint16, matchN0, matchN1 []uint32) Snapshot {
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

	// Constant section: every voxel is the same value, so the length-1 palette
	// entry already fully determines the contents. Skip the match/residual coder
	// entirely and emit only the palette reference with empty packed data; the
	// decoder fills the section from palette[0]. We still write the value into
	// reconstructedRegion so later sections see correct causal context.
	if K == 1 {
		val := unique[0]
		palIdx := findOrCreatePalette(zr, unique)
		for y := range 16 {
			ry := secIdx*16 + y
			for z := range 16 {
				rz := cz*16 + z
				base := ry*262144 + rz*512 + cx*16
				for x := range 16 {
					reconstructedRegion[base+x] = val
				}
			}
		}
		predSeen[val] = false
		predCounts[val] = 0
		return Snapshot{
			DataType:     10,
			PackedLength: 0,
			PackedData:   nil,
			PaletteIndex: palIdx,
		}
	}

	palIdx := findOrCreatePalette(zr, unique)

	for i, v := range unique {
		predValToLocal[v] = uint16(i)
	}

	// Copy current section blocks to reconstructedRegion at the start, and build
	// a local-palette-index view of the section so DC selection can use a small,
	// cache-hot count array instead of indexing a 65536-entry table by raw value.
	var localBlocks [4096]uint16
	for y := range 16 {
		for z := range 16 {
			for x := range 16 {
				idx := y*256 + z*16 + x
				val := blocks[idx]
				localBlocks[idx] = predValToLocal[val]
				rx := cx*16 + x
				ry := secIdx*16 + y
				rz := cz*16 + z
				reconstructedRegion[ry*262144+rz*512+rx] = val
			}
		}
	}

	// Precalculate neighbors and contexts for all 4096 voxels in this section
	var wArray, nArray, dArray, nwArray, dwArray, dnArray [4096]uint16
	var ctxArray [4096]int
	baseX := cx * 16
	baseY := secIdx * 16
	baseZ := cz * 16

	for y := range 16 {
		ry := baseY + y
		for z := range 16 {
			rz := baseZ + z
			for x := range 16 {
				idx := y*256 + z*16 + x

				// Interior neighbors live in the contiguous blocks[] array
				// (which equals reconstructedRegion within this section); only
				// the -x/-z/-y faces require strided global reads.
				var wVal, nVal, dVal, nwVal, dwVal, dnVal uint16
				if x > 0 && z > 0 && y > 0 {
					wVal = blocks[idx-1]
					nVal = blocks[idx-16]
					dVal = blocks[idx-256]
					nwVal = blocks[idx-17]
					dwVal = blocks[idx-257]
					dnVal = blocks[idx-272]
				} else {
					rx := baseX + x
					if x > 0 {
						wVal = blocks[idx-1]
					} else {
						wVal = getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion)
					}
					if z > 0 {
						nVal = blocks[idx-16]
					} else {
						nVal = getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion)
					}
					if y > 0 {
						dVal = blocks[idx-256]
					} else {
						dVal = getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion)
					}
					if x > 0 && z > 0 {
						nwVal = blocks[idx-17]
					} else {
						nwVal = getVoxelGlobal(rx-1, ry, rz-1, height, reconstructedRegion)
					}
					if x > 0 && y > 0 {
						dwVal = blocks[idx-257]
					} else {
						dwVal = getVoxelGlobal(rx-1, ry-1, rz, height, reconstructedRegion)
					}
					if y > 0 && z > 0 {
						dnVal = blocks[idx-272]
					} else {
						dnVal = getVoxelGlobal(rx, ry-1, rz-1, height, reconstructedRegion)
					}
				}

				wArray[idx] = wVal
				nArray[idx] = nVal
				dArray[idx] = dVal
				nwArray[idx] = nwVal
				dwArray[idx] = dwVal
				dnArray[idx] = dnVal

				ctxArray[idx] = classifyContextAdaptive(wVal, nVal, dVal)
			}
		}
	}

	type subBlockHeader struct {
		mode  int
		dcVal uint16
	}
	subBlocks := make([]subBlockHeader, 8)
	subBlockIdxs := make([][]int, 8)
	var predDCVals [8]uint16
	lastDC := uint16(0)
	for sb := range 8 {
		subBlockIdxs[sb] = getSubBlockIndices(sb)
		dcVal := unique[findBestDC(localBlocks[:], subBlockIdxs[sb], dcCounts)]

		var bestMode int
		bestMatches := -1

		// Evaluate all 9 modes in parallel using two uint64 registers
		var c0, c1 uint64
		for _, idx := range subBlockIdxs[sb] {
			target := blocks[idx]
			w := wArray[idx]
			n := nArray[idx]
			d := dArray[idx]
			nw := nwArray[idx]
			dw := dwArray[idx]
			dn := dnArray[idx]

			if target == dcVal {
				c0++
			}
			if target == w {
				c0 += 1 << 12
			}
			if target == n {
				c0 += 1 << 24
			}
			if target == d {
				c0 += 1 << 36
			}
			// MODE_MAJORITY
			var predMajority uint16
			if w == n || w == d {
				predMajority = w
			} else if n == d {
				predMajority = n
			} else {
				predMajority = d
			}
			if target == predMajority {
				c0 += 1 << 48
			}

			// MODE_HORIZ_PLANAR
			var predHorizPlanar uint16
			if w == nw {
				predHorizPlanar = n
			} else {
				predHorizPlanar = w
			}
			if target == predHorizPlanar {
				c1++
			}

			// MODE_HORIZ_MAJORITY
			var predHorizMajority uint16
			if w == n || w == nw {
				predHorizMajority = w
			} else if n == nw {
				predHorizMajority = n
			} else {
				predHorizMajority = nw
			}
			if target == predHorizMajority {
				c1 += 1 << 12
			}

			// MODE_VERT_X_PLANAR
			var predVertXPlanar uint16
			if w == dw {
				predVertXPlanar = d
			} else {
				predVertXPlanar = w
			}
			if target == predVertXPlanar {
				c1 += 1 << 24
			}

			// MODE_VERT_Z_PLANAR
			var predVertZPlanar uint16
			if n == dn {
				predVertZPlanar = d
			} else {
				predVertZPlanar = n
			}
			if target == predVertZPlanar {
				c1 += 1 << 36
			}
		}

		// Extract matches for each mode
		matchesDC := int(c0 & 0xfff)
		matchesWest := int((c0 >> 12) & 0xfff)
		matchesNorth := int((c0 >> 24) & 0xfff)
		matchesDown := int((c0 >> 36) & 0xfff)
		matchesMajority := int((c0 >> 48) & 0xfff)

		matchesHorizPlanar := int(c1 & 0xfff)
		matchesHorizMajority := int((c1 >> 12) & 0xfff)
		matchesVertXPlanar := int((c1 >> 24) & 0xfff)
		matchesVertZPlanar := int((c1 >> 36) & 0xfff)

		// Select the best mode, preserving ties in favor of smaller mode index
		if matchesDC > bestMatches {
			bestMatches = matchesDC
			bestMode = MODE_DC
		}
		if matchesWest > bestMatches {
			bestMatches = matchesWest
			bestMode = MODE_WEST
		}
		if matchesNorth > bestMatches {
			bestMatches = matchesNorth
			bestMode = MODE_NORTH
		}
		if matchesDown > bestMatches {
			bestMatches = matchesDown
			bestMode = MODE_DOWN
		}
		if matchesMajority > bestMatches {
			bestMatches = matchesMajority
			bestMode = MODE_MAJORITY
		}
		if matchesHorizPlanar > bestMatches {
			bestMatches = matchesHorizPlanar
			bestMode = MODE_HORIZ_PLANAR
		}
		if matchesHorizMajority > bestMatches {
			bestMatches = matchesHorizMajority
			bestMode = MODE_HORIZ_MAJORITY
		}
		if matchesVertXPlanar > bestMatches {
			bestMatches = matchesVertXPlanar
			bestMode = MODE_VERT_X_PLANAR
		}
		if matchesVertZPlanar > bestMatches {
			bestMatches = matchesVertZPlanar
			bestMode = MODE_VERT_Z_PLANAR
		}

		subBlocks[sb] = subBlockHeader{mode: bestMode, dcVal: dcVal}
		pred3dModeCounts[bestMode]++

		predDCVals[sb] = lastDC
		if bestMode == MODE_DC {
			lastDC = predValToLocal[dcVal]
		}
	}

	n0, n1 := matchN0, matchN1
	if n0 == nil {
		n0 = make([]uint32, matchCtxCount)
		n1 = make([]uint32, matchCtxCount)
		initMatchPriors(n0, n1)
	}

	var voxelF0 [4096]uint32
	var voxelMatch [4096]bool
	var voxelMapped [4096]uint16
	var voxelAgr [4096]uint8
	var voxelNCand [4096]uint8
	var mismatchAt [4096]bool
	voxelCount := 0
	residualCounts := make([]uint32, K)

	for sb := range 8 {
		sbH := subBlocks[sb]
		for _, idx := range subBlockIdxs[sb] {
			actual := blocks[idx]
			pred := PredictVoxelPrecalculated(sbH.mode, sbH.dcVal, idx, &wArray, &nArray, &dArray, &nwArray, &dwArray, &dnArray)
			base := ctxArray[idx]
			ctx := (base*yBucketCount+yBucket(secIdx, idx>>8))*clusterLevels + clusterCtx(idx, &mismatchAt)

			f0 := computeF0(n0[ctx], n1[ctx])
			voxelF0[voxelCount] = f0

			if actual == pred {
				voxelMatch[voxelCount] = true
				mismatchAt[idx] = false
				n1[ctx]++
				pred3dVoxelMatch++
			} else {
				mismatchAt[idx] = true
				n0[ctx]++
				pred3dVoxelMismatch++
				localActual := predValToLocal[actual]
				var localPred uint16
				if predSeen[pred] {
					localPred = predValToLocal[pred]
				} else {
					localPred = uint16(K)
				}
				// Build the causal candidate list (in-palette, deduped, != pred).
				rawCands := [6]uint16{wArray[idx], nArray[idx], dArray[idx], nwArray[idx], dwArray[idx], dnArray[idx]}
				var cands [6]uint16
				nCand := 0
				for _, rv := range rawCands {
					if !predSeen[rv] {
						continue
					}
					lc := predValToLocal[rv]
					if lc == localPred {
						continue
					}
					dup := false
					for j := 0; j < nCand; j++ {
						if cands[j] == lc {
							dup = true
							break
						}
					}
					if !dup {
						cands[nCand] = lc
						nCand++
					}
				}
				mapped := mapResidualCand(localActual, localPred, &cands, nCand)
				voxelMapped[voxelCount] = mapped
				voxelAgr[voxelCount] = uint8(base / 8)
				voxelNCand[voxelCount] = uint8(nCand)
				residualCounts[mapped]++
			}
			voxelCount++

			if n0[ctx]+n1[ctx] > matchCountCap {
				n0[ctx] = (n0[ctx] + 1) >> 1
				n1[ctx] = (n1[ctx] + 1) >> 1
			}
		}
	}

	// One residual freq/cum table per (agreement, nCand) context.
	var residualFreqsByCtx [3][7][]uint32
	var residualCumByCtx [3][7][]uint32
	for a := range 3 {
		for nc := range 7 {
			residualFreqsByCtx[a][nc] = GetResidualFreqs(a, nc, K)
			residualCumByCtx[a][nc] = BuildCumFreqs(residualFreqsByCtx[a][nc])
		}
	}

	enc := NewRANSEncoder()

	// Encode pass: reverse order, pure ANS using values cached above. No
	// prediction is recomputed here.
	for voxelCount = 4095; voxelCount >= 0; voxelCount-- {
		f0 := voxelF0[voxelCount]
		if voxelMatch[voxelCount] {
			enc.EncodeSymbol(f0, ANS_M-f0)
		} else {
			agr := voxelAgr[voxelCount]
			nc := voxelNCand[voxelCount]
			mapped := voxelMapped[voxelCount]
			enc.EncodeSymbol(residualCumByCtx[agr][nc][mapped], residualFreqsByCtx[agr][nc][mapped])
			enc.EncodeSymbol(0, f0)
		}
	}

	// Encode DC values for sub-blocks that use MODE_DC in reverse order: sb = 7 down to 0
	if K > 1 {
		dcFreqs := GetDCFreqs(K)
		dcCum := BuildCumFreqs(dcFreqs)
		for sb := 7; sb >= 0; sb-- {
			sbH := subBlocks[sb]
			if sbH.mode == MODE_DC {
				localDC := predValToLocal[sbH.dcVal]
				predDC := predDCVals[sb]
				mappedDC := (localDC - predDC + uint16(K)) % uint16(K)
				enc.EncodeSymbol(dcCum[mappedDC], dcFreqs[mappedDC])
			}
		}
	}

	ansBytes := enc.Flush()

	bw := &BitWriter{}
	for sb := range 8 {
		sbH := subBlocks[sb]
		writeMode(bw, sbH.mode)
	}
	headerBytes := bw.Flush()

	headerLen := len(headerBytes)
	totalLen := 4 + 2 + headerLen + len(ansBytes)
	serialized := make([]byte, totalLen)

	binary.LittleEndian.PutUint32(serialized[0:4], uint32(totalLen))
	binary.LittleEndian.PutUint16(serialized[4:6], uint16(headerLen))
	copy(serialized[6:6+headerLen], headerBytes)
	copy(serialized[6+headerLen:], ansBytes)

	packedData := packBytesToUint64(serialized)

	for _, v := range unique {
		predSeen[v] = false
		predCounts[v] = 0
		predValToLocal[v] = 0
	}

	return Snapshot{
		DataType:     10, // _3dpred region context datatype
		PackedLength: uint64(len(packedData)),
		PackedData:   packedData,
		PaletteIndex: palIdx,
	}
}

// DecodeSection3DPredRegion decodes a section with region-level causal checks.
// valToLocal is a caller-provided scratch buffer whose entries must all equal
// 0xFFFF on entry; this function restores that invariant before returning.
// matchN0/matchN1 carry the binary-match-coder counts across sections (M1),
// mirroring EncodeSection3DPredRegion; nil means allocate a fresh per-section pair.
func DecodeSection3DPredRegion(snap Snapshot, paletteTable []PaletteEntry, length int, cx, cz, secIdx int, reconstructedRegion []uint16, height int, valToLocal *[65536]uint16, matchN0, matchN1 []uint32) ([]uint16, error) {
	if length != 4096 {
		return nil, fmt.Errorf("invalid length for 3dpred decoder: %d", length)
	}
	if int(snap.PaletteIndex) >= len(paletteTable) {
		return nil, errors.New("palette index out of bounds")
	}
	palette := paletteTable[snap.PaletteIndex].Atoms
	if len(palette) == 0 && paletteTable[snap.PaletteIndex].Length > 256 {
		raw := paletteTable[snap.PaletteIndex].RawBytes
		palette = make([]uint16, len(raw)/2)
		for i := 0; i < len(palette); i++ {
			palette[i] = binary.LittleEndian.Uint16(raw[i*2 : (i+1)*2])
		}
	}
	K := len(palette)

	// Constant section: encoded as a length-1 palette reference with no packed
	// data (see EncodeSection3DPredRegion). Fill from palette[0] and update the
	// reconstruction so later sections get correct causal context.
	if K == 1 {
		val := palette[0]
		res := make([]uint16, 4096)
		for i := range res {
			res[i] = val
		}
		for y := range 16 {
			ry := secIdx*16 + y
			for z := range 16 {
				rz := cz*16 + z
				base := ry*262144 + rz*512 + cx*16
				for x := range 16 {
					reconstructedRegion[base+x] = val
				}
			}
		}
		return res, nil
	}

	if len(snap.PackedData) == 0 {
		return nil, errors.New("empty PackedData for 3dpred region")
	}

	totalByteLen := int(uint32(snap.PackedData[0] & 0xffffffff))
	if totalByteLen <= 0 || totalByteLen > len(snap.PackedData)*8 {
		return nil, fmt.Errorf("invalid total byte length: %d", totalByteLen)
	}

	serialized := unpackBytesFromUint64(snap.PackedData, totalByteLen)

	if len(serialized) < 6 {
		return nil, errors.New("malformed 3dpred section header: too short")
	}

	headerLen := int(binary.LittleEndian.Uint16(serialized[4:6]))
	if len(serialized) < 6+headerLen {
		return nil, errors.New("malformed 3dpred section header: header length out of bounds")
	}

	headerBytes := serialized[6 : 6+headerLen]
	ansBytes := serialized[6+headerLen:]

	br := &BitReader{buf: headerBytes}

	n0, n1 := matchN0, matchN1
	if n0 == nil {
		n0 = make([]uint32, matchCtxCount)
		n1 = make([]uint32, matchCtxCount)
		initMatchPriors(n0, n1)
	}

	// One residual freq/cum/slot table per (agreement, nCand) context.
	var residualFreqsByCtx [3][7][]uint32
	var residualCumByCtx [3][7][]uint32
	var residualSlot2SymByCtx [3][7][]uint16
	for a := range 3 {
		for nc := range 7 {
			residualFreqsByCtx[a][nc] = GetResidualFreqs(a, nc, K)
			residualCumByCtx[a][nc] = BuildCumFreqs(residualFreqsByCtx[a][nc])
			residualSlot2SymByCtx[a][nc] = getResidualSlotTable(a, nc, K, residualCumByCtx[a][nc])
		}
	}

	type subBlockHeader struct {
		mode  int
		dcVal uint16
	}
	subBlocks := make([]subBlockHeader, 8)
	for sb := range 8 {
		mode := readMode(br)
		subBlocks[sb] = subBlockHeader{mode: mode}
	}

	dec, err := NewRANSDecoder(ansBytes)
	if err != nil {
		return nil, err
	}

	dcFreqs := GetDCFreqs(K)
	dcCum := BuildCumFreqs(dcFreqs)
	lastDC := uint16(0)

	for sb := range 8 {
		if subBlocks[sb].mode == MODE_DC {
			var localDC uint16
			if K > 1 {
				resSlot := dec.GetCurrentFreq()
				var mappedDC uint16
				for sym := range K {
					if resSlot >= dcCum[sym] && resSlot < dcCum[sym+1] {
						mappedDC = uint16(sym)
						dec.Advance(dcCum[sym], dcFreqs[sym])
						break
					}
				}
				predDC := lastDC
				localDC = (mappedDC + predDC) % uint16(K)
			} else {
				localDC = 0
			}
			subBlocks[sb].dcVal = palette[localDC]
			lastDC = localDC
		}
	}

	localReconstructed := make([]uint16, length)
	var mismatchAt [4096]bool
	for i, v := range palette {
		valToLocal[v] = uint16(i)
	}

	for sb := range 8 {
		sbH := subBlocks[sb]
		idxs := getSubBlockIndices(sb)

		for _, idx := range idxs {
			y := idx / 256
			z := (idx % 256) / 16
			x := idx % 16

			var w, n, d, nw, dw, dn uint16
			if x > 0 && z > 0 && y > 0 {
				w = localReconstructed[idx-1]
				n = localReconstructed[idx-16]
				d = localReconstructed[idx-256]
				nw = localReconstructed[idx-17]
				dw = localReconstructed[idx-257]
				dn = localReconstructed[idx-272]
			} else {
				rx := cx*16 + x
				ry := secIdx*16 + y
				rz := cz*16 + z

				if x > 0 {
					w = localReconstructed[idx-1]
				} else {
					w = getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion)
				}

				if z > 0 {
					n = localReconstructed[idx-16]
				} else {
					n = getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion)
				}

				if y > 0 {
					d = localReconstructed[idx-256]
				} else {
					d = getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion)
				}

				if x > 0 && z > 0 {
					nw = localReconstructed[idx-17]
				} else {
					nw = getVoxelGlobal(rx-1, ry, rz-1, height, reconstructedRegion)
				}

				if x > 0 && y > 0 {
					dw = localReconstructed[idx-257]
				} else {
					dw = getVoxelGlobal(rx-1, ry-1, rz, height, reconstructedRegion)
				}

				if y > 0 && z > 0 {
					dn = localReconstructed[idx-272]
				} else {
					dn = getVoxelGlobal(rx, ry-1, rz-1, height, reconstructedRegion)
				}
			}
			var agreement int
			if w == n && n == d {
				agreement = 2
			} else if w == n || w == d || n == d {
				agreement = 1
			} else {
				agreement = 0
			}
			var wIsSolid, nIsSolid, dIsSolid int
			if w != 0 {
				wIsSolid = 1
			}
			if n != 0 {
				nIsSolid = 1
			}
			if d != 0 {
				dIsSolid = 1
			}
			solidCtx := (wIsSolid << 2) | (nIsSolid << 1) | dIsSolid
			base := agreement*8 + solidCtx
			ctx := (base*yBucketCount+yBucket(secIdx, y))*clusterLevels + clusterCtx(idx, &mismatchAt)
			pred := predictMode(sbH.mode, sbH.dcVal, w, n, d, nw, dw, dn)

			f0 := computeF0(n0[ctx], n1[ctx])
			f1 := ANS_M - f0

			isMatchSlot := dec.GetCurrentFreq()
			var isMatch uint32
			if isMatchSlot < f0 {
				isMatch = 0
				dec.Advance(0, f0)
				n0[ctx]++
				mismatchAt[idx] = true
			} else {
				isMatch = 1
				dec.Advance(f0, f1)
				n1[ctx]++
				mismatchAt[idx] = false
			}

			if n0[ctx]+n1[ctx] > matchCountCap {
				n0[ctx] = (n0[ctx] + 1) >> 1
				n1[ctx] = (n1[ctx] + 1) >> 1
			}

			var val uint16
			if isMatch == 1 {
				val = pred
			} else {
				agr := base / 8
				localPred := valToLocal[pred]
				if localPred == 0xFFFF {
					localPred = uint16(K)
				}
				// Rebuild the same causal candidate list the encoder used. This
				// must happen before decoding the residual symbol because nCand
				// selects the residual context (and is fully causal).
				rawCands := [6]uint16{w, n, d, nw, dw, dn}
				var cands [6]uint16
				nCand := 0
				for _, rv := range rawCands {
					lc := valToLocal[rv]
					if lc == 0xFFFF || lc == localPred {
						continue
					}
					dup := false
					for j := 0; j < nCand; j++ {
						if cands[j] == lc {
							dup = true
							break
						}
					}
					if !dup {
						cands[nCand] = lc
						nCand++
					}
				}
				resSlot := dec.GetCurrentFreq()
				mapped := residualSlot2SymByCtx[agr][nCand][resSlot]
				dec.Advance(residualCumByCtx[agr][nCand][mapped], residualFreqsByCtx[agr][nCand][mapped])
				localActual := unmapResidualCand(mapped, localPred, &cands, nCand)
				if int(localActual) < K {
					val = palette[localActual]
				} else {
					val = 0
				}
			}

			localReconstructed[idx] = val
			rx := cx*16 + x
			ry := secIdx*16 + y
			rz := cz*16 + z
			reconstructedRegion[ry*262144+rz*512+rx] = val
		}
	}

	// Restore the all-0xFFFF invariant for the next caller.
	for _, v := range palette {
		valToLocal[v] = 0xFFFF
	}

	return localReconstructed, nil
}
