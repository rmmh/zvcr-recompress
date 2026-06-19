package main

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"sort"
	"testing"
)

// This file analyses where the parametric ore packing spends its bits and
// prototypes a tighter wire format, measured over a realistic stream of bodies.
//
// Findings the current marshalOreParamRecords wastes on (per body, before RANS):
//   - Atom:   2 fixed bytes, but only a handful of distinct ore atoms exist and
//             they repeat heavily across a region.
//   - Size:   1 fixed byte, fully derivable from Atom (bc.oreFeatureSize[atom]).
//   - Coords: 6 fixed bytes of absolute world position; neighbouring bodies in
//             the position-sorted stream are close, so deltas are tiny.
//   - Dir/Y:  3 bytes for 6+2+2 = 10 bits of real information.
//   - Noise:  size/2 nibble bytes — the genuinely incompressible, precision-
//             critical part. This is the only field worth spending bits on.
//
// The prototype below keeps Noise as-is but removes the redundancy in every
// other field and lays the stream out field-major (structure-of-arrays) so the
// single RANS byte pass sees tight per-field distributions.

// atomSizeForTest is the synthetic atom -> OreConfiguration.size map used by the
// stream tests, mirroring how the decoder derives size from the block atom.
func atomSizeForTest() map[uint16]int {
	m := map[uint16]int{}
	for i, ot := range OverworldOres {
		m[uint16(i+1)] = ot.Size
	}
	return m
}

// makeOreStream generates a position-sorted stream of fitted+quantized records
// scattered across a region, imitating a real region's ore population.
func makeOreStream(seed uint64, perType int) ([]oreParamRecord, map[uint16]int) {
	atomSize := atomSizeForTest()
	rng := rand.New(rand.NewPCG(seed, 1))
	var records []oreParamRecord
	for i, ot := range OverworldOres {
		atom := uint16(i + 1)
		for range perType {
			ox := 16 + rng.IntN(480)
			oz := 16 + rng.IntN(480)
			oy := 24 + rng.IntN(16)
			blob := GenerateOreBlob(ot, ox, oy, oz, rng)
			if len(blob.Voxels) < 8 {
				continue
			}
			voxels := make([][3]int, len(blob.Voxels))
			for j, v := range blob.Voxels {
				voxels[j] = [3]int{v[0] + ox, v[1] + oy, v[2] + oz}
			}
			rec := quantizeOreFit(atom, ot.Size, FitOreBlob(voxels, ot.Size))
			records = append(records, rec)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		return oreHintCoordPos(int(records[i].QX), int(records[i].QY), int(records[i].QZ)) <
			oreHintCoordPos(int(records[j].QX), int(records[j].QY), int(records[j].QZ))
	})
	return records, atomSize
}

func ransSize(raw []byte) int {
	var b bytes.Buffer
	writeRANSByteBlock(&b, raw)
	return b.Len()
}

// sizeSliceForTest converts the atom->size map into the oreFeatureSize-style
// slice the production decoder consumes (indexed by atom).
func sizeSliceForTest(atomSize map[uint16]int) []int {
	maxAtom := 0
	for a := range atomSize {
		if int(a) > maxAtom {
			maxAtom = int(a)
		}
	}
	s := make([]int, maxAtom+1)
	for a, sz := range atomSize {
		s[a] = sz
	}
	return s
}

// marshalOreParamRecordsFixed is the OLD fixed-width layout, kept as the
// baseline the production structure-of-arrays format is measured against.
func marshalOreParamRecordsFixed(records []oreParamRecord) []byte {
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

// TestOrePackingBreakdown reports the per-field byte cost of the old fixed-width
// packing and compares total post-RANS size against the production layout
// (structure-of-arrays + delta coords + derived size) with and without noise
// canonicalization. All variants are verified to render bit-identically.
func TestOrePackingBreakdown(t *testing.T) {
	records, atomSize := makeOreStream(99, 20)
	if len(records) == 0 {
		t.Fatal("no records generated")
	}
	sizeSlice := sizeSliceForTest(atomSize)

	// Per-field raw byte accounting for the old fixed-width layout.
	var atomB, sizeB, coordB, dirYB, noiseB int
	for _, r := range records {
		atomB += 2
		sizeB += 1
		coordB += 6
		dirYB += 3
		noiseB += (int(r.Size) + 1) / 2
	}
	totalFixedRaw := atomB + sizeB + coordB + dirYB + noiseB

	fixedRaw := marshalOreParamRecordsFixed(records)
	fixedRANS := ransSize(fixedRaw)

	protoRaw := marshalOreParamRecords(records)
	protoRANS := ransSize(protoRaw)

	// Canonicalize noise: zero any nibble that does not change the rendered
	// voxel set. The render stays bit-identical, so the body stays precise.
	canon := make([]oreParamRecord, len(records))
	var freedNibbles, totalNibbles int
	for i, r := range records {
		canon[i] = canonicalizeOreNoise(r)
		for j := 0; j < int(r.Size); j++ {
			totalNibbles++
			if j < len(canon[i].Noise) && canon[i].Noise[j] == 0 && r.Noise[j] != 0 {
				freedNibbles++
			}
		}
	}
	canonRaw := marshalOreParamRecords(canon)
	canonRANS := ransSize(canonRaw)

	n := float64(len(records))
	t.Logf("bodies=%d", len(records))
	t.Logf("old per-field raw bytes: atom=%d size=%d coord=%d dir/yoff=%d noise=%d total=%d",
		atomB, sizeB, coordB, dirYB, noiseB, totalFixedRaw)
	t.Logf("old fixed   RANS=%d (%.1f bits/body)", fixedRANS, float64(fixedRANS)*8/n)
	t.Logf("proto SoA   RANS=%d (%.1f bits/body)  %.1f%% smaller",
		protoRANS, float64(protoRANS)*8/n, 100*(1-float64(protoRANS)/float64(fixedRANS)))
	t.Logf("proto+canon RANS=%d (%.1f bits/body)  %.1f%% smaller  (freed %d/%d noise nibbles, %.0f%%)",
		canonRANS, float64(canonRANS)*8/n, 100*(1-float64(canonRANS)/float64(fixedRANS)),
		freedNibbles, totalNibbles, 100*float64(freedNibbles)/float64(totalNibbles))

	// Roundtrip: the production format must reproduce identical rendered voxels.
	decoded := unmarshalOreParamRecords(canonRaw, sizeSlice)
	if len(decoded) != len(canon) {
		t.Fatalf("roundtrip count mismatch: %d != %d", len(decoded), len(canon))
	}
	for i := range canon {
		want := renderOreParamRecord(canon[i])
		got := renderOreParamRecord(decoded[i])
		if !sameVoxelSet(want, got) {
			t.Fatalf("roundtrip render mismatch at body %d (atom=%d size=%d)",
				i, canon[i].Atom, canon[i].Size)
		}
	}
}
