package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

const (
	MODE_DC             = 0
	MODE_WEST           = 1
	MODE_NORTH          = 2
	MODE_DOWN           = 3
	MODE_MAJORITY       = 4
	MODE_HORIZ_PLANAR   = 5
	MODE_HORIZ_MAJORITY = 6
	MODE_VERT_X_PLANAR  = 7
	MODE_VERT_Z_PLANAR  = 8

	NUM_MODES = 9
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

// isCausal checks if the neighbor voxel at (nx, ny, nz) is reconstructed before the current voxel at (x, y, z).
func isCausal(nx, ny, nz, x, y, z int) bool {
	if nx < 0 || nx >= 16 || ny < 0 || ny >= 16 || nz < 0 || nz >= 16 {
		return false
	}
	sb := ((y >> 3) << 2) | ((z >> 3) << 1) | (x >> 3)
	nsb := ((ny >> 3) << 2) | ((nz >> 3) << 1) | (nx >> 3)
	if nsb != sb {
		return nsb < sb
	}
	if ny != y {
		return ny < y
	}
	if nz != z {
		return nz < z
	}
	return nx < x
}

// getNeighbor returns the voxel value at (x+dx, y+dy, z+dz) if it is causal, falling back to 0.
func getNeighbor(x, y, z, dx, dy, dz int, reconstructed []uint16) uint16 {
	nx := x + dx
	ny := y + dy
	nz := z + dz
	if isCausal(nx, ny, nz, x, y, z) {
		return reconstructed[ny*256+nz*16+nx]
	}
	return 0
}

// PredictVoxel calculates the predicted local index for the voxel at (x, y, z).
func PredictVoxel(x, y, z int, mode int, dcVal uint16, reconstructed []uint16) uint16 {
	var w, n, d, nw, dw, dn uint16

	if x > 0 {
		w = reconstructed[y*256+z*16+(x-1)]
	}
	if z > 0 {
		n = reconstructed[y*256+(z-1)*16+x]
	}
	if y > 0 {
		d = reconstructed[(y-1)*256+z*16+x]
	}
	if x > 0 && z > 0 {
		nw = reconstructed[y*256+(z-1)*16+(x-1)]
	}
	if x > 0 && y > 0 {
		dw = reconstructed[(y-1)*256+z*16+(x-1)]
	}
	if y > 0 && z > 0 {
		dn = reconstructed[(y-1)*256+(z-1)*16+x]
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

// GetVoxelContext determines the 1-of-4 elevation-relative depth contexts based on W, N, D neighbors.
func GetVoxelContext(x, y, z int, reconstructedLocal []uint16, palette []uint16) int {
	var wIsSolid, nIsSolid, dIsSolid int
	// West
	if x > 0 {
		wIdx := reconstructedLocal[y*256+z*16+(x-1)]
		if int(wIdx) < len(palette) && palette[wIdx] != 0 {
			wIsSolid = 1
		}
	}
	// North
	if z > 0 {
		nIdx := reconstructedLocal[y*256+(z-1)*16+x]
		if int(nIdx) < len(palette) && palette[nIdx] != 0 {
			nIsSolid = 1
		}
	}
	// Down
	if y > 0 {
		dIdx := reconstructedLocal[(y-1)*256+z*16+x]
		if int(dIdx) < len(palette) && palette[dIdx] != 0 {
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


// evaluateMode runs a prediction mode on the sub-block and returns the number of matches.
func evaluateMode(mode int, dcVal uint16, subBlockIndices []int, localIndices []uint16) int {
	matches := 0
	for _, idx := range subBlockIndices {
		y := idx / 256
		z := (idx % 256) / 16
		x := idx % 16

		actual := localIndices[idx]
		pred := PredictVoxel(x, y, z, mode, dcVal, localIndices)
		if actual == pred {
			matches++
		}
	}
	return matches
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

// EncodeSection3DPred encodes a 16x16x16 block section using 3D spatial prediction and ANS.
func EncodeSection3DPred(blocks []uint16, zr *ZVRegion, dcCounts []int) Snapshot {
	// 1. Collect unique block types (local palette)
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

	// Map blocks to local indices
	valToLocal := make(map[uint16]uint16)
	for i, v := range unique {
		valToLocal[v] = uint16(i)
	}
	localIndices := make([]uint16, len(blocks))
	for i, v := range blocks {
		localIndices[i] = valToLocal[v]
	}

	// 2. Sub-block mode decisions
	type subBlockHeader struct {
		mode  int
		dcVal uint16
	}
	subBlocks := make([]subBlockHeader, 8)
	subBlockIdxs := make([][]int, 8)
	for sb := 0; sb < 8; sb++ {
		subBlockIdxs[sb] = getSubBlockIndices(sb)
		dcVal := findBestDC(localIndices, subBlockIdxs[sb], dcCounts)

		bestMode := 0
		bestMatches := -1
		for mode := 0; mode < NUM_MODES; mode++ {
			matches := evaluateMode(mode, dcVal, subBlockIdxs[sb], localIndices)
			if matches > bestMatches {
				bestMatches = matches
				bestMode = mode
			}
		}
		subBlocks[sb] = subBlockHeader{mode: bestMode, dcVal: dcVal}
		pred3dModeCounts[bestMode]++
	}

	// 3. Count frequencies for ANS coding (partitioned by causal voxel context)
	isMatchCounts := make([][]uint32, 4)
	for i := range isMatchCounts {
		isMatchCounts[i] = make([]uint32, 2)
	}
	// Residual counts alphabet is of size K-1 since we exclude the predicted block
	residualCounts := make([]uint32, K-1)

	for sb := 0; sb < 8; sb++ {
		sbH := subBlocks[sb]
		for _, idx := range subBlockIdxs[sb] {
			y := idx / 256
			z := (idx % 256) / 16
			x := idx % 16

			actual := localIndices[idx]
			pred := PredictVoxel(x, y, z, sbH.mode, sbH.dcVal, localIndices)
			ctx := GetVoxelContext(x, y, z, localIndices, unique)

			if actual == pred {
				isMatchCounts[ctx][1]++
				pred3dVoxelMatch++
			} else {
				isMatchCounts[ctx][0]++
				mapped := mapResidual(actual, pred)
				residualCounts[mapped]++
				pred3dVoxelMismatch++
			}
		}
	}

	// Normalize counts to sum to ANS_M (4096)
	isMatchFreqs := make([][]uint32, 4)
	isMatchCum := make([][]uint32, 4)
	for ctx := 0; ctx < 4; ctx++ {
		isMatchFreqs[ctx] = NormalizeCounts(isMatchCounts[ctx])
		isMatchCum[ctx] = BuildCumFreqs(isMatchFreqs[ctx])
	}
	residualFreqs := NormalizeCounts(residualCounts)
	residualCum := BuildCumFreqs(residualFreqs)

	// 4. Initialize RANSEncoder
	enc := NewRANSEncoder()

	// Encode in reverse: from sub-block 7 down to 0
	for sb := 7; sb >= 0; sb-- {
		sbH := subBlocks[sb]
		idxs := subBlockIdxs[sb]

		// Encode voxels in reverse: from idxs[511] down to idxs[0]
		for i := len(idxs) - 1; i >= 0; i-- {
			idx := idxs[i]
			y := idx / 256
			z := (idx % 256) / 16
			x := idx % 16

			actual := localIndices[idx]
			pred := PredictVoxel(x, y, z, sbH.mode, sbH.dcVal, localIndices)
			ctx := GetVoxelContext(x, y, z, localIndices, unique)

			if actual == pred {
				enc.EncodeSymbol(isMatchCum[ctx][1], isMatchFreqs[ctx][1])
			} else {
				mapped := mapResidual(actual, pred)
				enc.EncodeSymbol(residualCum[mapped], residualFreqs[mapped])
				enc.EncodeSymbol(isMatchCum[ctx][0], isMatchFreqs[ctx][0])
			}
		}
	}

	ansBytes := enc.Flush()

	// 5. Serialize section header using BitWriter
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
			bw.WriteBits(uint64(sbH.dcVal), dcBits)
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
		DataType:     9, // 3dpred datatype
		PackedLength: uint64(len(packedData)),
		PackedData:   packedData,
		PaletteIndex: palIdx,
	}
}

// DecodeSection3DPred decodes a 16x16x16 block section using 3D spatial prediction and ANS.
func DecodeSection3DPred(snap Snapshot, paletteTable []PaletteEntry, length int) ([]uint16, error) {
	if length != 4096 {
		return nil, fmt.Errorf("invalid length for 3dpred decoder: %d", length)
	}
	if int(snap.PaletteIndex) >= len(paletteTable) {
		return nil, errors.New("palette index out of bounds")
	}
	palette := paletteTable[snap.PaletteIndex].Atoms
	K := len(palette)

	if len(snap.PackedData) == 0 {
		return nil, errors.New("empty PackedData for 3dpred")
	}

	// Read total byte length from the first uint64 of PackedData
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

	// Parse header
	isMatchFreqs := make([][]uint32, 4)
	isMatchCum := make([][]uint32, 4)
	for ctx := 0; ctx < 4; ctx++ {
		f0 := readVarFreq(br)
		isMatchFreqs[ctx] = []uint32{f0, ANS_M - f0}
		isMatchCum[ctx] = BuildCumFreqs(isMatchFreqs[ctx])
	}

	residualFreqs := make([]uint32, K-1)
	for i := 0; i < K-1; i++ {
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
			dcVal = uint16(br.ReadBits(dcBits))
		}
		subBlocks[sb] = subBlockHeader{mode: mode, dcVal: dcVal}
	}

	// Initialize RANSDecoder
	dec, err := NewRANSDecoder(ansBytes)
	if err != nil {
		return nil, err
	}

	reconstructedLocal := make([]uint16, length)

	// Loop sub-blocks from 0 to 7 to decode and reconstruct
	for sb := 0; sb < 8; sb++ {
		sbH := subBlocks[sb]
		idxs := getSubBlockIndices(sb)

		// Decode voxels in sb from 0 to 511
		for _, idx := range idxs {
			y := idx / 256
			z := (idx % 256) / 16
			x := idx % 16

			ctx := GetVoxelContext(x, y, z, reconstructedLocal, palette)
			pred := PredictVoxel(x, y, z, sbH.mode, sbH.dcVal, reconstructedLocal)

			// Decode IsMatch
			isMatchSlot := dec.GetCurrentFreq()
			var isMatch uint32
			if isMatchSlot < isMatchCum[ctx][1] {
				isMatch = 0
				dec.Advance(isMatchCum[ctx][0], isMatchFreqs[ctx][0])
			} else {
				isMatch = 1
				dec.Advance(isMatchCum[ctx][1], isMatchFreqs[ctx][1])
			}

			if isMatch == 1 {
				reconstructedLocal[idx] = pred
			} else {
				// Decode actual value from residual table (alphabet size K-1)
				resSlot := dec.GetCurrentFreq()
				var mapped uint16
				for sym := 0; sym < K-1; sym++ {
					if resSlot >= residualCum[sym] && resSlot < residualCum[sym+1] {
						mapped = uint16(sym)
						dec.Advance(residualCum[sym], residualFreqs[sym])
						break
					}
				}
				reconstructedLocal[idx] = unmapResidual(mapped, pred)
			}
		}
	}

	// Map local indices back to global palette values/atoms
	reconstructed := make([]uint16, length)
	for i, localIdx := range reconstructedLocal {
		if int(localIdx) < len(palette) {
			reconstructed[i] = palette[localIdx]
		} else {
			reconstructed[i] = 0
		}
	}

	return reconstructed, nil
}

// getVoxelGlobal performs flat boundary checks and reads from the unified reconstructed region array.
func getVoxelGlobal(rx, ry, rz int, height int, reconstructedRegion []uint16) uint16 {
	if rx >= 0 && rx < 512 && ry >= 0 && ry < height && rz >= 0 && rz < 512 {
		return reconstructedRegion[ry*262144+rz*512+rx]
	}
	return 0
}

// PredictVoxelRegionContext calculates the predicted global block ID for the voxel at (x, y, z) in a section using region context.
func PredictVoxelRegionContext(cx, cz, secIdx int, x, y, z int, mode int, dcVal uint16, reconstructedRegion []uint16, height int) uint16 {
	rx := cx*16 + x
	ry := secIdx*16 + y
	rz := cz*16 + z

	w := getVoxelGlobal(rx-1, ry, rz, height, reconstructedRegion)
	n := getVoxelGlobal(rx, ry, rz-1, height, reconstructedRegion)
	d := getVoxelGlobal(rx, ry-1, rz, height, reconstructedRegion)
	nw := getVoxelGlobal(rx-1, ry, rz-1, height, reconstructedRegion)
	dw := getVoxelGlobal(rx-1, ry-1, rz, height, reconstructedRegion)
	dn := getVoxelGlobal(rx, ry-1, rz-1, height, reconstructedRegion)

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
	valToLocal := make(map[uint16]uint16)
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

			ctx := GetVoxelContextRegionContext(cx, cz, secIdx, x, y, z, reconstructedRegion, height)
			pred := PredictVoxelRegionContext(cx, cz, secIdx, x, y, z, sbH.mode, sbH.dcVal, reconstructedRegion, height)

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
				var localPred uint16
				if lp, ok := valToLocal[pred]; ok {
					localPred = lp
				} else {
					localPred = uint16(K)
				}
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
