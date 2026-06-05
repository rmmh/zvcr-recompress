package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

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

var (
	pred3dModeCounts    [NUM_MODES]int
	pred3dVoxelMatch    int
	pred3dVoxelMismatch int
)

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
	sbY := (sbIdx >> 2) & 1
	sbZ := (sbIdx >> 1) & 1
	sbX := sbIdx & 1

	x0 := sbX * 8
	z0 := sbZ * 8
	y0 := sbY * 8

	indices := make([]int, 512)
	i := 0
	for dy := 0; dy < 8; dy++ {
		y := y0 + dy
		for dz := 0; dz < 8; dz++ {
			z := z0 + dz
			for dx := 0; dx < 8; dx++ {
				x := x0 + dx
				indices[i] = y*256 + z*16 + x
				i++
			}
		}
	}
	return indices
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
	for i := 0; i < len(b); i++ {
		res[i/8] |= uint64(b[i]) << (8 * (i % 8))
	}
	return res
}

// unpackBytesFromUint64 unpacks a uint64 slice to a byte slice of target length.
func unpackBytesFromUint64(pd []uint64, byteLen int) []byte {
	res := make([]byte, byteLen)
	for i := 0; i < byteLen; i++ {
		res[i] = byte((pd[i/8] >> (8 * (i % 8))) & 0xff)
	}
	return res
}

// getVoxelGlobal performs flat boundary checks and reads from the unified reconstructed region array.
func getVoxelGlobal(rx, ry, rz int, height int, reconstructedRegion []uint16) uint16 {
	if rx >= 0 && rx < 512 && ry >= 0 && ry < height && rz >= 0 && rz < 512 {
		return reconstructedRegion[ry*262144+rz*512+rx]
	}
	return 0
}

// GetVoxelContextRegionContext determines the 1-of-4 context using region context.
func GetVoxelContextRegionContext(cx, cz, secIdx int, x, y, z int, reconstructedRegion []uint16, height int) int {
	rx := cx*16 + x
	ry := secIdx*16 + y
	rz := cz*16 + z

	var wIsSolid, nIsSolid, dIsSolid int
	if getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion) != 0 {
		wIsSolid = 1
	}
	if getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion) != 0 {
		nIsSolid = 1
	}
	if getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion) != 0 {
		dIsSolid = 1
	}

	if dIsSolid == 0 {
		if wIsSolid == 0 && nIsSolid == 0 {
			return 0 // Open Air
		}
		return 1 // Air near wall
	} else {
		if wIsSolid == 0 || nIsSolid == 0 {
			return 2 // Surface/Slope
		}
		return 3 // Solid interior
	}
}

// PredictVoxelRegionContextLocal calculates prediction using local section memory when neighbors are within the chunk.
func PredictVoxelRegionContextLocal(cx, cz, secIdx int, x, y, z int, idx int, mode int, dcVal uint16, reconstructedRegion []uint16, height int, localReconstructed []uint16) uint16 {
	if x > 0 && z > 0 && y > 0 {
		w := localReconstructed[idx-1]
		n := localReconstructed[idx-16]
		d := localReconstructed[idx-256]
		nw := localReconstructed[idx-17]
		dw := localReconstructed[idx-257]
		dn := localReconstructed[idx-272]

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

	var w, n, d, nw, dw, dn uint16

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

// GetVoxelContextRegionContextLocal determines contexts using local section memory when neighbors are within the chunk.
func GetVoxelContextRegionContextLocal(cx, cz, secIdx int, x, y, z int, idx int, reconstructedRegion []uint16, height int, localReconstructed []uint16) int {
	if x > 0 && z > 0 && y > 0 {
		var wIsSolid, nIsSolid, dIsSolid int
		if localReconstructed[idx-1] != 0 {
			wIsSolid = 1
		}
		if localReconstructed[idx-16] != 0 {
			nIsSolid = 1
		}
		if localReconstructed[idx-256] != 0 {
			dIsSolid = 1
		}

		if dIsSolid == 0 {
			if wIsSolid == 0 && nIsSolid == 0 {
				return 0 // Open Air
			}
			return 1 // Air near wall
		} else {
			if wIsSolid == 0 || nIsSolid == 0 {
				return 2 // Surface/Slope
			}
			return 3 // Solid interior
		}
	}

	rx := cx*16 + x
	ry := secIdx*16 + y
	rz := cz*16 + z

	var wIsSolid, nIsSolid, dIsSolid int

	if x > 0 {
		if localReconstructed[idx-1] != 0 {
			wIsSolid = 1
		}
	} else {
		if getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion) != 0 {
			wIsSolid = 1
		}
	}

	if z > 0 {
		if localReconstructed[idx-16] != 0 {
			nIsSolid = 1
		}
	} else {
		if getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion) != 0 {
			nIsSolid = 1
		}
	}

	if y > 0 {
		if localReconstructed[idx-256] != 0 {
			dIsSolid = 1
		}
	} else {
		if getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion) != 0 {
			dIsSolid = 1
		}
	}

	if dIsSolid == 0 {
		if wIsSolid == 0 && nIsSolid == 0 {
			return 0 // Open Air
		}
		return 1 // Air near wall
	} else {
		if wIsSolid == 0 || nIsSolid == 0 {
			return 2 // Surface/Slope
		}
		return 3 // Solid interior
	}
}

func PredictVoxelPrecalculated(mode int, dcVal uint16, idx int, wArray, nArray, dArray, nwArray, dwArray, dnArray *[4096]uint16) uint16 {
	w := wArray[idx]
	n := nArray[idx]
	d := dArray[idx]
	nw := nwArray[idx]
	dw := dwArray[idx]
	dn := dnArray[idx]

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

func evaluateModeRegionContext(mode int, dcVal uint16, subBlockIndices []int, blocks []uint16, wArray, nArray, dArray, nwArray, dwArray, dnArray *[4096]uint16) int {
	matches := 0
	for _, idx := range subBlockIndices {
		actual := blocks[idx]
		pred := PredictVoxelPrecalculated(mode, dcVal, idx, wArray, nArray, dArray, nwArray, dwArray, dnArray)
		if actual == pred {
			matches++
		}
	}
	return matches
}

// EncodeSection3DPredRegion encodes a section with region-level causal checks.
func EncodeSection3DPredRegion(blocks []uint16, zr *ZVRegion, cx, cz, secIdx int, reconstructedRegion []uint16, height int, dcCounts []int) Snapshot {
	var unique []uint16
	seen := make(map[uint16]bool)
	for _, v := range blocks {
		if !seen[v] {
			seen[v] = true
			unique = append(unique, v)
		}
	}
	counts := make(map[uint16]int)
	for _, v := range blocks {
		counts[v]++
	}
	sort.Slice(unique, func(i, j int) bool {
		if counts[unique[i]] != counts[unique[j]] {
			return counts[unique[i]] > counts[unique[j]]
		}
		return unique[i] < unique[j]
	})

	palIdx := findOrCreatePalette(zr, unique)
	K := len(unique)

	valToLocal := make(map[uint16]uint16)
	for i, v := range unique {
		valToLocal[v] = uint16(i)
	}

	// Copy current section blocks to reconstructedRegion at the start
	for y := 0; y < 16; y++ {
		for z := 0; z < 16; z++ {
			for x := 0; x < 16; x++ {
				val := blocks[y*256+z*16+x]
				rx := cx*16 + x
				ry := secIdx*16 + y
				rz := cz*16 + z
				reconstructedRegion[ry*262144+rz*512+rx] = val
			}
		}
	}

	// Precalculate neighbors for all 4096 voxels in this section
	var wArray, nArray, dArray, nwArray, dwArray, dnArray [4096]uint16
	for y := 0; y < 16; y++ {
		for z := 0; z < 16; z++ {
			for x := 0; x < 16; x++ {
				idx := y*256 + z*16 + x
				rx := cx*16 + x
				ry := secIdx*16 + y
				rz := cz*16 + z

				wArray[idx] = getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion)
				nArray[idx] = getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion)
				dArray[idx] = getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion)
				nwArray[idx] = getVoxelGlobal(rx-1, ry, rz-1, height, reconstructedRegion)
				dwArray[idx] = getVoxelGlobal(rx-1, ry-1, rz, height, reconstructedRegion)
				dnArray[idx] = getVoxelGlobal(rx, ry-1, rz-1, height, reconstructedRegion)
			}
		}
	}

	// Precalculate contexts for all 4096 voxels in this section
	var ctxArray [4096]int
	for y := 0; y < 16; y++ {
		for z := 0; z < 16; z++ {
			for x := 0; x < 16; x++ {
				idx := y*256 + z*16 + x
				ctxArray[idx] = GetVoxelContextRegionContext(cx, cz, secIdx, x, y, z, reconstructedRegion, height)
			}
		}
	}

	type subBlockHeader struct {
		mode  int
		dcVal uint16
	}
	subBlocks := make([]subBlockHeader, 8)
	subBlockIdxs := make([][]int, 8)
	for sb := 0; sb < 8; sb++ {
		subBlockIdxs[sb] = getSubBlockIndices(sb)
		dcVal := findBestDC(blocks, subBlockIdxs[sb], dcCounts)

		bestMode := 0
		bestMatches := -1
		for mode := 0; mode < NUM_MODES; mode++ {
			matches := evaluateModeRegionContext(mode, dcVal, subBlockIdxs[sb], blocks, &wArray, &nArray, &dArray, &nwArray, &dwArray, &dnArray)
			if matches > bestMatches {
				bestMatches = matches
				bestMode = mode
			}
		}
		subBlocks[sb] = subBlockHeader{mode: bestMode, dcVal: dcVal}
		pred3dModeCounts[bestMode]++
	}

	isMatchCounts := make([][]uint32, 4)
	for i := range isMatchCounts {
		isMatchCounts[i] = make([]uint32, 2)
	}
	residualCounts := make([]uint32, K)

	for sb := 0; sb < 8; sb++ {
		sbH := subBlocks[sb]
		for _, idx := range subBlockIdxs[sb] {
			actual := blocks[idx]
			pred := PredictVoxelPrecalculated(sbH.mode, sbH.dcVal, idx, &wArray, &nArray, &dArray, &nwArray, &dwArray, &dnArray)
			ctx := ctxArray[idx]

			if actual == pred {
				isMatchCounts[ctx][1]++
				pred3dVoxelMatch++
			} else {
				isMatchCounts[ctx][0]++
				pred3dVoxelMismatch++
				localActual := valToLocal[actual]
				var localPred uint16
				if lp, ok := valToLocal[pred]; ok {
					localPred = lp
				} else {
					localPred = uint16(K)
				}
				mapped := mapResidual(localActual, localPred)
				residualCounts[mapped]++
			}
		}
	}

	isMatchFreqs := make([][]uint32, 4)
	isMatchCum := make([][]uint32, 4)
	for ctx := 0; ctx < 4; ctx++ {
		isMatchFreqs[ctx] = NormalizeCounts(isMatchCounts[ctx])
		isMatchCum[ctx] = BuildCumFreqs(isMatchFreqs[ctx])
	}
	residualFreqs := NormalizeCounts(residualCounts)
	residualCum := BuildCumFreqs(residualFreqs)

	enc := NewRANSEncoder()

	for sb := 7; sb >= 0; sb-- {
		sbH := subBlocks[sb]
		idxs := subBlockIdxs[sb]

		for i := len(idxs) - 1; i >= 0; i-- {
			idx := idxs[i]
			actual := blocks[idx]
			pred := PredictVoxelPrecalculated(sbH.mode, sbH.dcVal, idx, &wArray, &nArray, &dArray, &nwArray, &dwArray, &dnArray)
			ctx := ctxArray[idx]

			if actual == pred {
				enc.EncodeSymbol(isMatchCum[ctx][1], isMatchFreqs[ctx][1])
			} else {
				localActual := valToLocal[actual]
				var localPred uint16
				if lp, ok := valToLocal[pred]; ok {
					localPred = lp
				} else {
					localPred = uint16(K)
				}
				mapped := mapResidual(localActual, localPred)
				enc.EncodeSymbol(residualCum[mapped], residualFreqs[mapped])
				enc.EncodeSymbol(isMatchCum[ctx][0], isMatchFreqs[ctx][0])
			}
		}
	}

	ansBytes := enc.Flush()

	bw := &BitWriter{}
	for ctx := 0; ctx < 4; ctx++ {
		writeVarFreq(bw, isMatchFreqs[ctx][0])
	}
	for _, f := range residualFreqs {
		writeVarFreq(bw, f)
	}
	dcBits := getBitsPerIndex(K)
	for sb := 0; sb < 8; sb++ {
		sbH := subBlocks[sb]
		writeMode(bw, sbH.mode)
		if sbH.mode == MODE_DC {
			localDC := valToLocal[sbH.dcVal]
			bw.WriteBits(uint64(localDC), dcBits)
		}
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
	return Snapshot{
		DataType:     10, // _3dpred region context datatype
		PackedLength: uint64(len(packedData)),
		PackedData:   packedData,
		PaletteIndex: palIdx,
	}
}

// DecodeSection3DPredRegion decodes a section with region-level causal checks.
func DecodeSection3DPredRegion(snap Snapshot, paletteTable []PaletteEntry, length int, cx, cz, secIdx int, reconstructedRegion []uint16, height int) ([]uint16, error) {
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

	isMatchFreqs := make([][]uint32, 4)
	isMatchCum := make([][]uint32, 4)
	for ctx := 0; ctx < 4; ctx++ {
		f0 := readVarFreq(br)
		isMatchFreqs[ctx] = []uint32{f0, ANS_M - f0}
		isMatchCum[ctx] = BuildCumFreqs(isMatchFreqs[ctx])
	}

	residualFreqs := make([]uint32, K)
	for i := 0; i < K; i++ {
		residualFreqs[i] = readVarFreq(br)
	}
	residualCum := BuildCumFreqs(residualFreqs)

	type subBlockHeader struct {
		mode  int
		dcVal uint16
	}
	subBlocks := make([]subBlockHeader, 8)
	dcBits := getBitsPerIndex(K)
	for sb := 0; sb < 8; sb++ {
		mode := readMode(br)
		var dcVal uint16
		if mode == MODE_DC {
			localDC := uint16(br.ReadBits(dcBits))
			if int(localDC) < K {
				dcVal = palette[localDC]
			}
		}
		subBlocks[sb] = subBlockHeader{mode: mode, dcVal: dcVal}
	}

	dec, err := NewRANSDecoder(ansBytes)
	if err != nil {
		return nil, err
	}

	localReconstructed := make([]uint16, length)
	var valToLocal [65536]uint16
	for i := range valToLocal {
		valToLocal[i] = uint16(K)
	}
	for i, v := range palette {
		valToLocal[v] = uint16(i)
	}

	for sb := 0; sb < 8; sb++ {
		sbH := subBlocks[sb]
		idxs := getSubBlockIndices(sb)

		for _, idx := range idxs {
			y := idx / 256
			z := (idx % 256) / 16
			x := idx % 16

			ctx := GetVoxelContextRegionContextLocal(cx, cz, secIdx, x, y, z, idx, reconstructedRegion, height, localReconstructed)
			pred := PredictVoxelRegionContextLocal(cx, cz, secIdx, x, y, z, idx, sbH.mode, sbH.dcVal, reconstructedRegion, height, localReconstructed)

			isMatchSlot := dec.GetCurrentFreq()
			var isMatch uint32
			if isMatchSlot < isMatchCum[ctx][1] {
				isMatch = 0
				dec.Advance(isMatchCum[ctx][0], isMatchFreqs[ctx][0])
			} else {
				isMatch = 1
				dec.Advance(isMatchCum[ctx][1], isMatchFreqs[ctx][1])
			}

			var val uint16
			if isMatch == 1 {
				val = pred
			} else {
				resSlot := dec.GetCurrentFreq()
				var mapped uint16
				for sym := 0; sym < K; sym++ {
					if resSlot >= residualCum[sym] && resSlot < residualCum[sym+1] {
						mapped = uint16(sym)
						dec.Advance(residualCum[sym], residualFreqs[sym])
						break
					}
				}
				localPred := valToLocal[pred]
				localActual := unmapResidual(mapped, localPred)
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

	return localReconstructed, nil
}
