package main

import (
	"bytes"
	"encoding/binary"
	"math"
	"sort"
)

const (
	oreHintModeNone  = 0
	oreHintModeParam = 3

	oreParamDirBits    = 6
	oreParamNoiseBits  = 4
	oreParamCoordSub   = 4
	oreParamMinVoxels  = 96
	oreParamMinSize    = 33
	oreParamMinJaccard = 0.95
)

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

func buildOreHints(zr *ZVRegion, blocks *[1024][][]uint16, sectionCount int) ([1024][][]uint16, []oreParamRecord) {
	var seed [1024][][]uint16
	bc := getBlockClass(zr.ProtocolVersion)
	if bc.oreFeatureSize == nil {
		return seed, nil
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

	records := fitOreParamRecords(&seed, bc, sectionCount)
	hints := renderOreParamRecords(records, sectionCount)
	return hints, records
}

func encodeOreHints(buf *bytes.Buffer, records []oreParamRecord) {
	var payload bytes.Buffer
	if len(records) == 0 {
		payload.WriteByte(oreHintModeNone)
		writeBlock(buf, payload.Bytes())
		return
	}

	payload.WriteByte(oreHintModeParam)
	raw := marshalOreParamRecords(records)
	writeRANSByteBlock(&payload, raw)
	writeBlock(buf, payload.Bytes())
}

func decodeOreHints(r *reader, sectionCount int) ([1024][][]uint16, []oreParamRecord, error) {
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
	if mode != oreHintModeParam {
		return hints, nil, nil
	}
	raw, err := readRANSByteBlock(rr)
	if err != nil {
		return hints, nil, err
	}
	records := unmarshalOreParamRecords(raw)
	hints = renderOreParamRecords(records, sectionCount)
	return hints, records, nil
}

func fitOreParamRecords(hints *[1024][][]uint16, bc *blockClass, sectionCount int) []oreParamRecord {
	components := oreHintComponents(hints, bc, sectionCount)
	records := make([]oreParamRecord, 0, len(components))
	for _, c := range components {
		if len(c.voxels) < oreParamMinVoxels || c.size < oreParamMinSize {
			continue
		}
		voxels := make([][3]int, len(c.voxels))
		for i, v := range c.voxels {
			voxels[i] = [3]int{v.x, v.y, v.z}
		}
		fit := FitOreBlob(voxels, c.size)
		rec := refineOreParamRecord(c.voxels, quantizeOreFit(c.atom, c.size, fit))
		rendered := renderOreParamRecord(rec)
		if len(rendered) == 0 {
			continue
		}
		if oreParamJaccard(c.voxels, rendered) < oreParamMinJaccard {
			continue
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

func marshalOreParamRecords(records []oreParamRecord) []byte {
	var buf bytes.Buffer
	var tmp [binary.MaxVarintLen64]byte
	var fixed [2]byte
	n := binary.PutUvarint(tmp[:], uint64(len(records)))
	buf.Write(tmp[:n])
	for _, rec := range records {
		binary.LittleEndian.PutUint16(fixed[:], rec.Atom)
		buf.Write(fixed[:])
		buf.WriteByte(rec.Size)
		binary.LittleEndian.PutUint16(fixed[:], uint16(rec.QX))
		buf.Write(fixed[:])
		binary.LittleEndian.PutUint16(fixed[:], uint16(rec.QY))
		buf.Write(fixed[:])
		binary.LittleEndian.PutUint16(fixed[:], uint16(rec.QZ))
		buf.Write(fixed[:])
		buf.WriteByte(rec.Dir)
		buf.WriteByte(byte(rec.YOff0 + 8))
		buf.WriteByte(byte(rec.YOff1 + 8))
		for i := 0; i < int(rec.Size); i += 2 {
			a := byte(0)
			if i < len(rec.Noise) {
				a = rec.Noise[i] & 15
			}
			b := byte(0)
			if i+1 < len(rec.Noise) {
				b = rec.Noise[i+1] & 15
			}
			buf.WriteByte(a | b<<4)
		}
	}
	return buf.Bytes()
}

func unmarshalOreParamRecords(data []byte) []oreParamRecord {
	r := &reader{data: data}
	nRec, ok := r.readUvarint()
	if !ok {
		return nil
	}
	records := make([]oreParamRecord, 0, nRec)
	for i := 0; i < int(nRec); i++ {
		rec := oreParamRecord{}
		rec.Atom = r.readUint16()
		rec.Size = r.readByte()
		rec.QX = int16(r.readUint16())
		rec.QY = int16(r.readUint16())
		rec.QZ = int16(r.readUint16())
		rec.Dir = r.readByte()
		rec.YOff0 = int8(r.readByte()) - 8
		rec.YOff1 = int8(r.readByte()) - 8
		rec.Noise = make([]uint8, int(rec.Size))
		for j := 0; j < int(rec.Size); j += 2 {
			packed := r.readByte()
			rec.Noise[j] = packed & 15
			if j+1 < int(rec.Size) {
				rec.Noise[j+1] = packed >> 4
			}
		}
		records = append(records, rec)
	}
	return records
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
