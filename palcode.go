package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sort"
)

// Palette table coding for version >= 9.
//
// The legacy format stores each entry as uint16 length + length raw uint16
// atoms. Only a few hundred distinct block-state IDs appear region-wide, yet
// they are stored as raw 16-bit atoms, so the table is highly compressible.
// We replace it with an order-0 rANS code: a per-region atom dictionary
// (ranked by descending frequency) plus two rANS streams — one for the atom
// dictionary indices and one for the per-entry lengths.
//
// A raw-fallback mode (mode 0, byte-identical to the legacy layout) keeps the
// format robust for pathological palettes: if the atom or length alphabet is
// too large to fit a single rANS frequency table, we fall back to raw.

const (
	palModeRaw   = 0
	palModeRANS0 = 1
	// Leave headroom below ANS_M for the +1 frequency floors NormalizeCounts
	// applies to every active symbol.
	palMaxAlphabet = 4000
)

// encodePaletteTable serializes the palette table into buf (numEntries already
// excluded — written here). Used for version >= 9.
func encodePaletteTable(buf *bytes.Buffer, table []PaletteEntry) {
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], uint32(len(table)))
	buf.Write(u32[:])

	// Materialize atoms for every entry and gather alphabets.
	entryAtoms := make([][]uint16, len(table))
	atomCount := map[uint16]int{}
	lenSet := map[uint16]struct{}{}
	for i, e := range table {
		atoms := entryAtomsOf(e)
		entryAtoms[i] = atoms
		lenSet[uint16(len(atoms))] = struct{}{}
		for _, a := range atoms {
			atomCount[a]++
		}
	}

	if len(table) == 0 || len(atomCount) > palMaxAlphabet || len(lenSet) > palMaxAlphabet {
		buf.WriteByte(palModeRaw)
		writePaletteRaw(buf, table)
		return
	}

	buf.WriteByte(palModeRANS0)

	// Atom dictionary, ranked by descending frequency (then value for
	// determinism). dict[rank] = atom value; valToRank inverts it.
	type ac struct {
		a uint16
		c int
	}
	acs := make([]ac, 0, len(atomCount))
	for a, c := range atomCount {
		acs = append(acs, ac{a, c})
	}
	sort.Slice(acs, func(i, j int) bool {
		if acs[i].c != acs[j].c {
			return acs[i].c > acs[j].c
		}
		return acs[i].a < acs[j].a
	})
	dictSize := len(acs)
	valToRank := make(map[uint16]uint16, dictSize)
	atomCounts := make([]uint32, dictSize)
	binary.LittleEndian.PutUint16(u32[:2], uint16(dictSize))
	buf.Write(u32[:2])
	for rank, x := range acs {
		valToRank[x.a] = uint16(rank)
		atomCounts[rank] = uint32(x.c)
		binary.LittleEndian.PutUint16(u32[:2], x.a)
		buf.Write(u32[:2])
	}
	atomFreqs := NormalizeCounts(atomCounts)
	writeFreqs(buf, atomFreqs)

	// Length alphabet (sorted distinct lengths), with frequencies.
	lenVals := make([]uint16, 0, len(lenSet))
	for l := range lenSet {
		lenVals = append(lenVals, l)
	}
	sort.Slice(lenVals, func(i, j int) bool { return lenVals[i] < lenVals[j] })
	lenToSym := make(map[uint16]uint16, len(lenVals))
	lenCounts := make([]uint32, len(lenVals))
	binary.LittleEndian.PutUint16(u32[:2], uint16(len(lenVals)))
	buf.Write(u32[:2])
	for sym, l := range lenVals {
		lenToSym[l] = uint16(sym)
		binary.LittleEndian.PutUint16(u32[:2], l)
		buf.Write(u32[:2])
	}
	for i := range table {
		lenCounts[lenToSym[uint16(len(entryAtoms[i]))]]++
	}
	lenFreqs := NormalizeCounts(lenCounts)
	writeFreqs(buf, lenFreqs)

	// Length stream: encode one symbol per entry, in reverse so decode is
	// forward.
	lenCum := BuildCumFreqs(lenFreqs)
	lenc := NewRANSEncoder()
	for i := len(entryAtoms) - 1; i >= 0; i-- {
		sym := lenToSym[uint16(len(entryAtoms[i]))]
		lenc.EncodeSymbol(lenCum[sym], lenFreqs[sym])
	}
	writeBlock(buf, lenc.Flush())

	// Atom stream: flatten atoms in entry order, encode in reverse.
	atomCum := BuildCumFreqs(atomFreqs)
	aenc := NewRANSEncoder()
	for i := len(entryAtoms) - 1; i >= 0; i-- {
		atoms := entryAtoms[i]
		for j := len(atoms) - 1; j >= 0; j-- {
			rank := valToRank[atoms[j]]
			aenc.EncodeSymbol(atomCum[rank], atomFreqs[rank])
		}
	}
	writeBlock(buf, aenc.Flush())
}

// decodePaletteTable reads a palette table written by encodePaletteTable.
func decodePaletteTable(r *reader) ([]PaletteEntry, error) {
	numEntries := int(r.readUint32())
	mode := r.readByte()
	if mode == palModeRaw {
		return readPaletteRaw(r, numEntries), nil
	}
	if mode != palModeRANS0 {
		return nil, errors.New("unknown palette mode")
	}

	dictSize := int(r.readUint16())
	dict := make([]uint16, dictSize)
	for i := range dict {
		dict[i] = r.readUint16()
	}
	atomFreqs := readFreqs(r, dictSize)
	atomCum := BuildCumFreqs(atomFreqs)
	atomSlot := buildSlotTable(atomCum)

	numLens := int(r.readUint16())
	lenVals := make([]uint16, numLens)
	for i := range lenVals {
		lenVals[i] = r.readUint16()
	}
	lenFreqs := readFreqs(r, numLens)
	lenCum := BuildCumFreqs(lenFreqs)
	lenSlot := buildSlotTable(lenCum)

	lenBytes := readBlock(r)
	atomBytes := readBlock(r)

	// Decode lengths (forward).
	ldec, err := NewRANSDecoder(lenBytes)
	if err != nil {
		return nil, err
	}
	lengths := make([]int, numEntries)
	for i := range numEntries {
		slot := ldec.GetCurrentFreq()
		sym := lenSlot[slot]
		ldec.Advance(lenCum[sym], lenFreqs[sym])
		lengths[i] = int(lenVals[sym])
	}

	// Decode atoms (forward).
	adec, err := NewRANSDecoder(atomBytes)
	if err != nil {
		return nil, err
	}
	table := make([]PaletteEntry, numEntries)
	for i := range numEntries {
		n := lengths[i]
		atoms := make([]uint16, n)
		for j := range n {
			slot := adec.GetCurrentFreq()
			rank := atomSlot[slot]
			adec.Advance(atomCum[rank], atomFreqs[rank])
			atoms[j] = dict[rank]
		}
		entry := PaletteEntry{Length: uint16(n), Atoms: atoms}
		if n > 256 {
			raw := make([]byte, n*2)
			for j, v := range atoms {
				binary.LittleEndian.PutUint16(raw[j*2:], v)
			}
			entry.RawBytes = raw
		}
		table[i] = entry
	}
	return table, nil
}

func entryAtomsOf(e PaletteEntry) []uint16 {
	if e.Length > 256 && len(e.Atoms) == 0 && len(e.RawBytes) > 0 {
		atoms := make([]uint16, len(e.RawBytes)/2)
		for i := range atoms {
			atoms[i] = binary.LittleEndian.Uint16(e.RawBytes[i*2:])
		}
		return atoms
	}
	return e.Atoms
}

func writePaletteRaw(buf *bytes.Buffer, table []PaletteEntry) {
	var u16 [2]byte
	for _, entry := range table {
		binary.LittleEndian.PutUint16(u16[:], entry.Length)
		buf.Write(u16[:])
		if entry.Length > 256 {
			buf.Write(entry.RawBytes)
		} else {
			for _, atom := range entry.Atoms {
				binary.LittleEndian.PutUint16(u16[:], atom)
				buf.Write(u16[:])
			}
		}
	}
}

func readPaletteRaw(r *reader, numEntries int) []PaletteEntry {
	table := make([]PaletteEntry, numEntries)
	for i := range numEntries {
		palLen := r.readUint16()
		if palLen > 256 {
			raw := make([]byte, int(palLen)*2)
			copy(raw, r.data[r.off:r.off+int(palLen)*2])
			r.skip(int(palLen) * 2)
			atoms := make([]uint16, palLen)
			for j := range atoms {
				atoms[j] = binary.LittleEndian.Uint16(raw[j*2:])
			}
			table[i] = PaletteEntry{Length: palLen, Atoms: atoms, RawBytes: raw}
		} else {
			atoms := make([]uint16, palLen)
			for j := range atoms {
				atoms[j] = r.readUint16()
			}
			table[i] = PaletteEntry{Length: palLen, Atoms: atoms}
		}
	}
	return table
}

// writeFreqs writes a normalized frequency table as uint16 values.
func writeFreqs(buf *bytes.Buffer, freqs []uint32) {
	var u16 [2]byte
	for _, f := range freqs {
		binary.LittleEndian.PutUint16(u16[:], uint16(f))
		buf.Write(u16[:])
	}
}

func readFreqs(r *reader, n int) []uint32 {
	freqs := make([]uint32, n)
	for i := range freqs {
		freqs[i] = uint32(r.readUint16())
	}
	return freqs
}

// writeBlock writes a uint32 length-prefixed byte block.
func writeBlock(buf *bytes.Buffer, b []byte) {
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], uint32(len(b)))
	buf.Write(u32[:])
	buf.Write(b)
}

func readBlock(r *reader) []byte {
	n := int(r.readUint32())
	if r.off+n > len(r.data) {
		n = len(r.data) - r.off
	}
	b := r.data[r.off : r.off+n]
	r.skip(n)
	return b
}

// buildSlotTable maps each rANS slot [0,ANS_M) to its symbol index.
func buildSlotTable(cum []uint32) []uint16 {
	slots := make([]uint16, ANS_M)
	for sym := 0; sym+1 < len(cum); sym++ {
		for s := cum[sym]; s < cum[sym+1]; s++ {
			slots[s] = uint16(sym)
		}
	}
	return slots
}
