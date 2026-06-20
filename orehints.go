package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"time"
)

const (
	oreHintModeNone    = 0
	oreHintModeParam   = 3
	oreHintModeCatalog = 4

	oreParamDirBits    = 6
	oreParamNoiseBits  = 4
	oreParamCoordSub   = 4
	oreParamMinVoxels  = 96
	oreParamMinSize    = 33
	oreParamMinJaccard = 0.95
)

// oreParamEnabled opts in to the (slow) parametric ore-body recovery. It is off
// by default and turned on only by the -oresize flag, so ordinary runs do zero
// ore-body work. oreSizeMin/oreSizeMax then gate which body sizes are fit.
var (
	oreParamEnabled bool
	oreSizeMin      = 0
	oreSizeMax      = math.MaxInt
)

// Ore-fit timing instrumentation (-debug orefit). Accumulated across regions and
// reported by printOreFitSummary so it is visible which body sizes dominate the
// recovery cost.
var (
	oreFitDebug   bool
	oreFitBySize  = map[int]*oreFitStat{}
	oreFitRegions int
)

type oreFitStat struct {
	considered int   // components passing the voxel/size/range gate
	kept       int   // components that produced a kept record
	voxels     int64 // total voxels over considered components
	fitNanos   int64 // FitOreBlob + refine time
	canonNanos int64 // canonicalization time
}

type oreHintVoxel struct {
	x, y, z int
	atom    uint16
}

type oreHintRecord struct {
	atom   uint16
	size   int
	voxels []oreHintVoxel
}

type oreParamRecord struct {
	Atom         uint16
	Size         uint8
	QX, QY, QZ   int16
	Dir          uint8
	YOff0, YOff1 int8
	Noise        []uint8
}

func buildOreHints(zr *ZVRegion, blocks *[1024][][]uint16, sectionCount int) ([1024][][]uint16, []oreParamRecord, []oreCatRecord) {
	var seed [1024][][]uint16
	// All ore paths are opt-in (-oresize / -orecat / -oreinband); ordinary runs skip.
	if !oreParamEnabled && !oreCatEnabled && !oreInbandEnabled {
		return seed, nil, nil
	}
	bc := getBlockClass(zr.ProtocolVersion)
	if bc.oreFeatureSize == nil {
		return seed, nil, nil
	}
	for seg := range 1024 {
		if zr.Segments[seg].HasSegment == 0 {
			continue
		}
		secs := blocks[seg]
		for secIdx, sec := range secs {
			for idx, atom := range sec {
				if int(atom) >= len(bc.oreFeatureSize) || bc.oreFeatureSize[atom] == 0 {
					continue
				}
				if seed[seg] == nil {
					seed[seg] = make([][]uint16, len(secs))
				}
				if seed[seg][secIdx] == nil {
					seed[seg][secIdx] = make([]uint16, 4096)
				}
				seed[seg][secIdx][idx] = atom
			}
		}
	}

	if oreInbandEnabled {
		// In-band path uses no precomputed overlay or side-channel records: the
		// trigger map is consumed directly by the anvil encoder, which builds the
		// skip overlay incrementally as it codes.
		zr.OreInbandTrig = buildInbandTriggers(&seed, bc, sectionCount)
		var empty [1024][][]uint16
		return empty, nil, nil
	}

	if oreCatEnabled {
		cat := matchCatalogRecords(&seed, bc, sectionCount)
		return renderOreCatRecords(cat, sectionCount), nil, cat
	}

	records := fitOreParamRecords(&seed, bc, sectionCount)
	hints := renderOreParamRecords(records, sectionCount)
	return hints, records, nil
}

func encodeOreHints(buf *bytes.Buffer, records []oreParamRecord, catRecords []oreCatRecord) {
	var payload bytes.Buffer
	switch {
	case len(catRecords) > 0:
		payload.WriteByte(oreHintModeCatalog)
		writeBlock(&payload, marshalOreCatRecords(catRecords))
	case len(records) > 0:
		payload.WriteByte(oreHintModeParam)
		writeRANSByteBlock(&payload, marshalOreParamRecords(records))
	default:
		payload.WriteByte(oreHintModeNone)
	}
	writeBlock(buf, payload.Bytes())
}

func decodeOreHints(r *reader, sectionCount int, bc *blockClass) ([1024][][]uint16, []oreParamRecord, error) {
	var hints [1024][][]uint16
	payload := readBlock(r)
	if len(payload) == 0 {
		return hints, nil, nil
	}
	rr := &reader{data: payload}
	mode := rr.readByte()
	if mode == oreHintModeNone {
		return hints, nil, nil
	}
	var oreFeatureSize []int
	if bc != nil {
		oreFeatureSize = bc.oreFeatureSize
	}
	if mode == oreHintModeCatalog {
		cat := unmarshalOreCatRecords(readBlock(rr), oreFeatureSize)
		return renderOreCatRecords(cat, sectionCount), nil, nil
	}
	if mode != oreHintModeParam {
		return hints, nil, nil
	}
	raw, err := readRANSByteBlock(rr)
	if err != nil {
		return hints, nil, err
	}
	records := unmarshalOreParamRecords(raw, oreFeatureSize)
	hints = renderOreParamRecords(records, sectionCount)
	return hints, records, nil
}

func fitOreParamRecords(hints *[1024][][]uint16, bc *blockClass, sectionCount int) []oreParamRecord {
	components := oreHintComponents(hints, bc, sectionCount)
	records := make([]oreParamRecord, 0, len(components))
	if oreFitDebug {
		oreFitRegions++
	}
	for _, c := range components {
		if len(c.voxels) < oreParamMinVoxels || c.size < oreParamMinSize {
			continue
		}
		if c.size < oreSizeMin || c.size > oreSizeMax {
			continue
		}
		var stat *oreFitStat
		if oreFitDebug {
			stat = oreFitBySize[c.size]
			if stat == nil {
				stat = &oreFitStat{}
				oreFitBySize[c.size] = stat
			}
			stat.considered++
			stat.voxels += int64(len(c.voxels))
		}
		voxels := make([][3]int, len(c.voxels))
		for i, v := range c.voxels {
			voxels[i] = [3]int{v.x, v.y, v.z}
		}
		fitStart := time.Now()
		fit := FitOreBlob(voxels, c.size)
		refined := refineOreParamRecord(c.voxels, quantizeOreFit(c.atom, c.size, fit))
		canonStart := time.Now()
		rec := canonicalizeOreNoise(refined)
		if oreFitDebug {
			stat.fitNanos += canonStart.Sub(fitStart).Nanoseconds()
			stat.canonNanos += time.Since(canonStart).Nanoseconds()
		}
		rendered := renderOreParamRecord(rec)
		if len(rendered) == 0 {
			continue
		}
		if oreParamJaccard(c.voxels, rendered) < oreParamMinJaccard {
			continue
		}
		if oreFitDebug {
			stat.kept++
		}
		records = append(records, rec)
	}
	sort.Slice(records, func(i, j int) bool {
		ai := oreHintCoordPos(int(records[i].QX), int(records[i].QY), int(records[i].QZ))
		aj := oreHintCoordPos(int(records[j].QX), int(records[j].QY), int(records[j].QZ))
		return ai < aj
	})
	return records
}

func oreParamJaccard(actual []oreHintVoxel, rendered [][3]int) float64 {
	if len(actual) == 0 && len(rendered) == 0 {
		return 1
	}
	a := make(map[uint64]bool, len(actual))
	for _, v := range actual {
		a[oreHintCoordPos(v.x, v.y, v.z)] = true
	}
	inter := 0
	for _, v := range rendered {
		if a[oreHintCoordPos(v[0], v[1], v[2])] {
			inter++
		}
	}
	union := len(a) + len(rendered) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func oreParamJaccardSet(actual map[uint64]bool, rendered [][3]int) float64 {
	if len(actual) == 0 && len(rendered) == 0 {
		return 1
	}
	seen := make(map[uint64]bool, len(rendered))
	inter := 0
	for _, v := range rendered {
		k := oreHintCoordPos(v[0], v[1], v[2])
		if seen[k] {
			continue
		}
		seen[k] = true
		if actual[k] {
			inter++
		}
	}
	union := len(actual) + len(seen) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func quantizeOreFit(atom uint16, size int, fit FittedOreParams) oreParamRecord {
	levels := 1 << oreParamDirBits
	dir := fit.Dir
	for dir < 0 {
		dir += math.Pi
	}
	for dir >= math.Pi {
		dir -= math.Pi
	}
	dirIdx := int(math.Floor(dir / math.Pi * float64(levels)))
	if dirIdx < 0 {
		dirIdx = 0
	}
	if dirIdx >= levels {
		dirIdx = levels - 1
	}
	rec := oreParamRecord{
		Atom:  atom,
		Size:  uint8(size),
		QX:    int16(math.Round(fit.OriginX * oreParamCoordSub)),
		QY:    int16(math.Round(fit.OriginY * oreParamCoordSub)),
		QZ:    int16(math.Round(fit.OriginZ * oreParamCoordSub)),
		Dir:   uint8(dirIdx),
		YOff0: int8(clampInt(fit.YOff0, -2, 0)),
		YOff1: int8(clampInt(fit.YOff1, -2, 0)),
		Noise: make([]uint8, size),
	}
	nLevels := (1 << oreParamNoiseBits) - 1
	for i := range rec.Noise {
		n := 0.0
		if i < len(fit.Noise) {
			n = fit.Noise[i]
		}
		q := int(math.Round(n * float64(nLevels)))
		if q < 0 {
			q = 0
		}
		if q > nLevels {
			q = nLevels
		}
		rec.Noise[i] = uint8(q)
	}
	return rec
}

func refineOreParamRecord(actual []oreHintVoxel, rec oreParamRecord) oreParamRecord {
	actualSet := make(map[uint64]bool, len(actual))
	for _, v := range actual {
		actualSet[oreHintCoordPos(v.x, v.y, v.z)] = true
	}

	best := rec
	bestScore := oreParamJaccardSet(actualSet, renderOreParamRecord(best))
	try := func(cand oreParamRecord) {
		score := oreParamJaccardSet(actualSet, renderOreParamRecord(cand))
		if score > bestScore {
			best = cand
			bestScore = score
		}
	}

	// Encoder-only local refinement of the serialized, quantized record.
	// The decoder still renders exactly these fields with no extra search.
	for _, dx := range []int16{-1, 0, 1} {
		for _, dy := range []int16{-1, 0, 1} {
			for _, dz := range []int16{-1, 0, 1} {
				if dx == 0 && dy == 0 && dz == 0 {
					continue
				}
				cand := best
				cand.QX += dx
				cand.QY += dy
				cand.QZ += dz
				try(cand)
			}
		}
	}

	dirLevels := 1 << oreParamDirBits
	for _, dd := range []int{-2, -1, 1, 2} {
		cand := best
		cand.Dir = uint8((int(cand.Dir) + dd + dirLevels) % dirLevels)
		try(cand)
	}

	for y0 := int8(-2); y0 <= 0; y0++ {
		for y1 := int8(-2); y1 <= 0; y1++ {
			if y0 == best.YOff0 && y1 == best.YOff1 {
				continue
			}
			cand := best
			cand.YOff0 = y0
			cand.YOff1 = y1
			try(cand)
		}
	}

	for _, span := range [][2]int{{0, len(best.Noise)}, {0, len(best.Noise) / 3}, {len(best.Noise) / 3, 2 * len(best.Noise) / 3}, {2 * len(best.Noise) / 3, len(best.Noise)}} {
		for _, dq := range []int{-1, 1} {
			cand := best
			cand.Noise = shiftedOreNoise(best.Noise, span[0], span[1], dq)
			try(cand)
		}
	}

	return best
}

func shiftedOreNoise(noise []uint8, start, end, delta int) []uint8 {
	if start < 0 {
		start = 0
	}
	if end > len(noise) {
		end = len(noise)
	}
	out := append([]uint8(nil), noise...)
	limit := int((1 << oreParamNoiseBits) - 1)
	for i := start; i < end; i++ {
		q := int(out[i]) + delta
		if q < 0 {
			q = 0
		}
		if q > limit {
			q = limit
		}
		out[i] = uint8(q)
	}
	return out
}

func renderOreParamRecords(records []oreParamRecord, sectionCount int) [1024][][]uint16 {
	var hints [1024][][]uint16
	for _, rec := range records {
		for _, v := range renderOreParamRecord(rec) {
			setOreHint(&hints, sectionCount, v[0], v[1], v[2], rec.Atom)
		}
	}
	return hints
}

func renderOreParamRecord(rec oreParamRecord) [][3]int {
	levels := 1 << oreParamDirBits
	noiseLevels := (1 << oreParamNoiseBits) - 1
	p := FittedOreParams{
		OriginX: float64(rec.QX) / oreParamCoordSub,
		OriginY: float64(rec.QY) / oreParamCoordSub,
		OriginZ: float64(rec.QZ) / oreParamCoordSub,
		Dir:     (float64(rec.Dir) + 0.5) * math.Pi / float64(levels),
		YOff0:   int(rec.YOff0),
		YOff1:   int(rec.YOff1),
		Noise:   make([]float64, int(rec.Size)),
	}
	for i := range p.Noise {
		if i < len(rec.Noise) {
			p.Noise[i] = float64(rec.Noise[i]) / float64(noiseLevels)
		}
	}
	return RenderFittedBlob(p, int(rec.Size))
}

// sameVoxelSet reports whether two voxel lists describe the same set.
func sameVoxelSet(a, b [][3]int) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[[3]int]bool, len(a))
	for _, v := range a {
		set[v] = true
	}
	for _, v := range b {
		if !set[v] {
			return false
		}
	}
	return true
}

// canonicalizeOreNoise returns a copy of rec with every noise nibble that does
// not affect the rendered voxel set set to 0. The render stays bit-identical, so
// the body is still encoded precisely; this only makes the noise stream more
// compressible (endpoint/culled spheres are dominated by the +1 radius floor and
// ignore their noise value). ~60% of nibbles are freed on real data.
func canonicalizeOreNoise(rec oreParamRecord) oreParamRecord {
	out := rec
	out.Noise = append([]uint8(nil), rec.Noise...)
	target := renderOreParamRecord(rec)
	for i := range out.Noise {
		if out.Noise[i] == 0 {
			continue
		}
		saved := out.Noise[i]
		out.Noise[i] = 0
		if !sameVoxelSet(renderOreParamRecord(out), target) {
			out.Noise[i] = saved
		}
	}
	return out
}

// marshalOreParamRecords serializes records in a structure-of-arrays layout so
// the single RANS byte pass sees tight per-field distributions:
//
//	uvarint count
//	atoms[count]                       : uvarint each (few distinct, heavy repeats)
//	dQX[count], dQY[count], dQZ[count] : zigzag varint deltas from the previous body
//	dir[count]                         : 1 byte each (oreParamDirBits used)
//	yoff[count]                        : 1 byte each, (YOff0+2) | (YOff1+2)<<2
//	noise                              : per body ceil(size/2) nibble bytes
//
// Size is not stored — the decoder derives it from the atom via the block class,
// exactly as the codec already knows each ore block's OreConfiguration.size.
func marshalOreParamRecords(records []oreParamRecord) []byte {
	var buf bytes.Buffer
	var tmp [binary.MaxVarintLen64]byte
	putU := func(v uint64) { buf.Write(tmp[:binary.PutUvarint(tmp[:], v)]) }
	putZ := func(v int64) { buf.Write(tmp[:binary.PutVarint(tmp[:], v)]) }

	putU(uint64(len(records)))
	for _, r := range records {
		putU(uint64(r.Atom))
	}
	var px, py, pz int16
	for _, r := range records {
		putZ(int64(r.QX - px))
		px = r.QX
	}
	for _, r := range records {
		putZ(int64(r.QY - py))
		py = r.QY
	}
	for _, r := range records {
		putZ(int64(r.QZ - pz))
		pz = r.QZ
	}
	for _, r := range records {
		buf.WriteByte(r.Dir)
	}
	for _, r := range records {
		buf.WriteByte(byte(r.YOff0+2) | byte(r.YOff1+2)<<2)
	}
	for _, r := range records {
		for i := 0; i < int(r.Size); i += 2 {
			a := byte(0)
			if i < len(r.Noise) {
				a = r.Noise[i] & 15
			}
			b := byte(0)
			if i+1 < len(r.Noise) {
				b = r.Noise[i+1] & 15
			}
			buf.WriteByte(a | b<<4)
		}
	}
	return buf.Bytes()
}

// unmarshalOreParamRecords inverts marshalOreParamRecords. oreFeatureSize maps an
// ore atom to its OreConfiguration.size (bc.oreFeatureSize); it is required to
// reconstruct the per-body noise length that the writer omitted.
func unmarshalOreParamRecords(data []byte, oreFeatureSize []int) []oreParamRecord {
	r := &reader{data: data}
	nRec, ok := r.readUvarint()
	if !ok {
		return nil
	}
	records := make([]oreParamRecord, nRec)
	for i := range records {
		atom, _ := r.readUvarint()
		records[i].Atom = uint16(atom)
		size := 0
		if int(atom) < len(oreFeatureSize) {
			size = oreFeatureSize[atom]
		}
		records[i].Size = uint8(size)
	}
	var px, py, pz int16
	for i := range records {
		px += int16(readZigzag(r))
		records[i].QX = px
	}
	for i := range records {
		py += int16(readZigzag(r))
		records[i].QY = py
	}
	for i := range records {
		pz += int16(readZigzag(r))
		records[i].QZ = pz
	}
	for i := range records {
		records[i].Dir = r.readByte()
	}
	for i := range records {
		b := r.readByte()
		records[i].YOff0 = int8(b&3) - 2
		records[i].YOff1 = int8((b>>2)&3) - 2
	}
	for i := range records {
		size := int(records[i].Size)
		records[i].Noise = make([]uint8, size)
		for j := 0; j < size; j += 2 {
			packed := r.readByte()
			records[i].Noise[j] = packed & 15
			if j+1 < size {
				records[i].Noise[j+1] = packed >> 4
			}
		}
	}
	return records
}

// readZigzag reads a binary.PutVarint-encoded value via the reader's uvarint.
func readZigzag(r *reader) int64 {
	u, _ := r.readUvarint()
	return int64(u>>1) ^ -int64(u&1)
}

func oreHintComponents(hints *[1024][][]uint16, bc *blockClass, sectionCount int) []oreHintRecord {
	vox := map[uint64]uint16{}
	sizes := map[uint64]int{}
	keys := make([]uint64, 0)
	for seg := range 1024 {
		cx := seg / 32
		cz := seg % 32
		for secIdx := 0; secIdx < len(hints[seg]); secIdx++ {
			for idx, atom := range hints[seg][secIdx] {
				if atom == 0 {
					continue
				}
				x := cx*16 + (idx & 15)
				z := cz*16 + ((idx >> 4) & 15)
				y := secIdx*16 + (idx >> 8)
				k := oreHintCoordPos(x, y, z)
				vox[k] = atom
				sizes[k] = bc.oreFeatureSize[atom]
				keys = append(keys, k)
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	visited := make(map[uint64]bool, len(keys))
	records := make([]oreHintRecord, 0)
	queue := make([]uint64, 0, 64)
	for _, start := range keys {
		if visited[start] {
			continue
		}
		atom := vox[start]
		size := sizes[start]
		visited[start] = true
		queue = append(queue[:0], start)
		rec := oreHintRecord{atom: atom, size: size}
		for len(queue) > 0 {
			k := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			x, y, z := oreHintCoordFromPos(k)
			rec.voxels = append(rec.voxels, oreHintVoxel{x: x, y: y, z: z, atom: atom})
			for _, nb := range oreHintNeighbors(x, y, z, sectionCount) {
				if visited[nb] || vox[nb] != atom || sizes[nb] != size {
					continue
				}
				visited[nb] = true
				queue = append(queue, nb)
			}
		}
		records = append(records, rec)
	}
	return records
}

func writeRANSByteBlock(buf *bytes.Buffer, data []byte) {
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], uint32(len(data)))
	buf.Write(u32[:])
	if len(data) == 0 {
		writeFreqs(buf, make([]uint32, 256))
		writeBlock(buf, nil)
		return
	}
	counts := make([]uint32, 256)
	for _, b := range data {
		counts[b]++
	}
	freqs := NormalizeCounts(counts)
	writeFreqs(buf, freqs)
	cum := BuildCumFreqs(freqs)
	enc := NewRANSEncoder()
	for i := len(data) - 1; i >= 0; i-- {
		b := data[i]
		enc.EncodeSymbol(cum[b], freqs[b])
	}
	writeBlock(buf, enc.Flush())
}

func readRANSByteBlock(r *reader) ([]byte, error) {
	n := int(r.readUint32())
	freqs := readFreqs(r, 256)
	ansBytes := readBlock(r)
	if n == 0 {
		return nil, nil
	}
	cum := BuildCumFreqs(freqs)
	slot := buildSlotTable(cum)
	dec, err := NewRANSDecoder(ansBytes)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	for i := range out {
		s := slot[dec.GetCurrentFreq()]
		dec.Advance(cum[s], freqs[s])
		out[i] = byte(s)
	}
	return out, nil
}

func oreHintNeighbors(x, y, z, sectionCount int) []uint64 {
	height := sectionCount * 16
	res := make([]uint64, 0, 6)
	if x > 0 {
		res = append(res, oreHintCoordPos(x-1, y, z))
	}
	if x < 511 {
		res = append(res, oreHintCoordPos(x+1, y, z))
	}
	if y > 0 {
		res = append(res, oreHintCoordPos(x, y-1, z))
	}
	if y+1 < height {
		res = append(res, oreHintCoordPos(x, y+1, z))
	}
	if z > 0 {
		res = append(res, oreHintCoordPos(x, y, z-1))
	}
	if z < 511 {
		res = append(res, oreHintCoordPos(x, y, z+1))
	}
	return res
}

func setOreHint(hints *[1024][][]uint16, sectionCount, x, y, z int, atom uint16) {
	if x < 0 || x >= 512 || z < 0 || z >= 512 || y < 0 || y >= sectionCount*16 {
		return
	}
	seg := (x/16)*32 + z/16
	secIdx := y / 16
	idx := (y&15)*256 + (z&15)*16 + (x & 15)
	if hints[seg] == nil {
		hints[seg] = make([][]uint16, sectionCount)
	}
	if hints[seg][secIdx] == nil {
		hints[seg][secIdx] = make([]uint16, 4096)
	}
	hints[seg][secIdx][idx] = atom
}

func oreHintCoordPos(x, y, z int) uint64 {
	return uint64((y*512+z)*512 + x)
}

func oreHintCoordFromPos(pos uint64) (x, y, z int) {
	x = int(pos & 511)
	t := int(pos >> 9)
	z = t & 511
	y = t >> 9
	return x, y, z
}

// printOreFitSummary reports per-size ore-fit timing collected when -debug orefit
// is set, so it is clear which body sizes dominate the (slow) recovery.
func printOreFitSummary() {
	fmt.Printf("\n--- Ore fit timing (-debug orefit, %d regions) ---\n", oreFitRegions)
	if len(oreFitBySize) == 0 {
		fmt.Printf("  (no ore bodies fit; -oresize range may exclude everything, or recovery is disabled)\n")
		return
	}
	sizes := make([]int, 0, len(oreFitBySize))
	for s := range oreFitBySize {
		sizes = append(sizes, s)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sizes)))
	fmt.Printf("  %-6s %-11s %-6s %-10s %-10s %-10s %-10s\n",
		"size", "considered", "kept", "fit_ms", "canon_ms", "ms/body", "voxels/b")
	var totCons, totKept int
	var totFit, totCanon, totVox int64
	for _, s := range sizes {
		st := oreFitBySize[s]
		fitMs := float64(st.fitNanos) / 1e6
		canonMs := float64(st.canonNanos) / 1e6
		perBody := 0.0
		voxPerBody := 0.0
		if st.considered > 0 {
			perBody = (fitMs + canonMs) / float64(st.considered)
			voxPerBody = float64(st.voxels) / float64(st.considered)
		}
		fmt.Printf("  %-6d %-11d %-6d %-10.1f %-10.1f %-10.3f %-10.1f\n",
			s, st.considered, st.kept, fitMs, canonMs, perBody, voxPerBody)
		totCons += st.considered
		totKept += st.kept
		totFit += st.fitNanos
		totCanon += st.canonNanos
		totVox += st.voxels
	}
	totMs := float64(totFit+totCanon) / 1e6
	perBody := 0.0
	if totCons > 0 {
		perBody = totMs / float64(totCons)
	}
	fmt.Printf("  %-6s %-11d %-6d %-10.1f %-10.1f %-10.3f\n",
		"total", totCons, totKept, float64(totFit)/1e6, float64(totCanon)/1e6, perBody)
}
