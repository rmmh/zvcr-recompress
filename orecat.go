package main

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
)

// Catalog-based ore matching & extraction.
//
// Small ores (sizes 3-10: emerald, iron/gold, lapis, redstone, diamond,
// copper-small, ...) are exactly enumerable: each OreFeature blob renders to one
// of a bounded set of shapes whose distribution is highly skewed. We bake those
// enumerated shape catalogs into the binary (shapes/shapes_N.txt, sorted by
// frequency descending) so encoder and decoder share an identical dictionary.
//
// Matching is a hash lookup: take each 6-connected ore component, compute its
// translation-normalized canonical bitset, and look it up in the catalog for that
// ore's size. A hit is emitted as (atom, world bbox-min offset, shape index); the
// shape index is entropy-coded against the size's enumeration distribution and the
// offset is delta-coded, grouped per ore kind. On decode we re-render the exact
// matched bitset at its offset into the anvil `expected` overlay, so any component
// whose bitset is in the catalog is reproduced losslessly. Non-matching components
// are left untouched in the residual block stream.
//
// RESULT: this REGRESSES the ratio and is kept opt-in (-orecat, off by default) as
// a documented dead-end. Measured at -percent 2: baseline 0.4565 -> 0.4636 (+1.5%).
// The shape-index ANS is cheap, but each body needs a position (~5 B/body over
// ~4.2-voxel bodies), and the AnvilPacker rank coder already encodes scattered ore
// specks more cheaply from causal context. Skip-coding (omitting matched voxels
// from the anvil stream entirely, anvilModel.skipExpected) gave 0.4636 too —
// identical — proving the per-voxel match-bits were already near-free and the whole
// regression is the position side-channel. A min-size gate sweep was monotonic
// (fewer bodies -> closer to baseline), so no size class is profitable. Any future
// attempt must avoid storing per-body positions, or target the uncatalogued large
// blobs (sizes 33/64) that drove the 15% -strip-ores win.

//go:embed shapes/shapes_3.txt shapes/shapes_4.txt shapes/shapes_5.txt shapes/shapes_6.txt shapes/shapes_7.txt shapes/shapes_8.txt shapes/shapes_9.txt shapes/shapes_10.txt
var oreShapeFS embed.FS

const (
	oreCatMaxSize = 10 // largest enumerated size class
	// Cap codable shapes per size to the rANS precision: NormalizeCounts drops
	// any symbols beyond ANS_M, so only the top oreCatCap shapes are codable.
	// Components whose canonical bitset falls outside this head are simply not
	// extracted (left in the residual stream).
	oreCatCap = ANS_M
)

// oreCatEnabled opts in to catalog-based ore extraction (-orecat). Off by default
// so the standard -pred3d path is unchanged until the win is measured. Mutually
// exclusive with the parametric path (-oresize / oreParamEnabled).
var oreCatEnabled bool

type sizeCatalog struct {
	bitsets [][]byte       // index -> canonicalShape bytes ([w,h,d]+bitmap)
	lookup  map[string]int // canonical bytes (string) -> index, codable head only
	freqs   []uint32       // normalized rANS frequencies over the codable head
	cum     []uint32       // cumulative freqs (len = len(freqs)+1)
	slot    []uint16       // rANS slot -> symbol
}

// oreCatalog[size] is the catalog for that ore size class (nil if none enumerated).
var oreCatalog [oreCatMaxSize + 1]*sizeCatalog

// catalogForSize returns the catalog for a size class, or nil if the size is out of
// range (large blobs like size 33/64 have no enumerated catalog).
func catalogForSize(size int) *sizeCatalog {
	if size < 0 || size > oreCatMaxSize {
		return nil
	}
	return oreCatalog[size]
}

func init() {
	for size := 3; size <= oreCatMaxSize; size++ {
		data, err := oreShapeFS.ReadFile("shapes/shapes_" + strconv.Itoa(size) + ".txt")
		if err != nil || len(data) == 0 {
			continue
		}
		oreCatalog[size] = parseSizeCatalog(data)
	}
}

func parseSizeCatalog(data []byte) *sizeCatalog {
	c := &sizeCatalog{lookup: map[string]int{}}
	var counts []uint32
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		sp := strings.IndexByte(line, ' ')
		if sp < 0 {
			continue
		}
		bs, err := hex.DecodeString(line[:sp])
		if err != nil {
			continue
		}
		cnt, err := strconv.ParseUint(strings.TrimSpace(line[sp+1:]), 10, 64)
		if err != nil {
			continue
		}
		idx := len(c.bitsets)
		c.bitsets = append(c.bitsets, bs)
		if idx < oreCatCap {
			c.lookup[string(bs)] = idx
			counts = append(counts, uint32(cnt))
		}
	}
	c.freqs = NormalizeCounts(counts)
	c.cum = BuildCumFreqs(c.freqs)
	c.slot = buildSlotTable(c.cum)
	return c
}

type oreCatRecord struct {
	Atom     uint16
	Size     uint8
	X, Y, Z  int // world bbox-min corner (section-relative y, as in the seed array)
	ShapeIdx int
}

// canonicalShape returns a canonical bitset representation of a voxel set,
// translation-normalized to have its bounding box minimum at the origin.
// Format: [w, h, d] followed by ceil(w*h*d/8) bitmap bytes, bit index =
// x + z*w + y*w*d (x-fastest, then z, then y).
func canonicalShape(voxels [][3]int) []byte {
	if len(voxels) == 0 {
		return nil
	}
	minX, minY, minZ := voxels[0][0], voxels[0][1], voxels[0][2]
	maxX, maxY, maxZ := minX, minY, minZ
	for _, v := range voxels[1:] {
		if v[0] < minX {
			minX = v[0]
		}
		if v[0] > maxX {
			maxX = v[0]
		}
		if v[1] < minY {
			minY = v[1]
		}
		if v[1] > maxY {
			maxY = v[1]
		}
		if v[2] < minZ {
			minZ = v[2]
		}
		if v[2] > maxZ {
			maxZ = v[2]
		}
	}
	w := maxX - minX + 1
	h := maxY - minY + 1
	d := maxZ - minZ + 1
	nbits := w * h * d
	nbytes := (nbits + 7) / 8
	out := make([]byte, 3+nbytes)
	out[0] = byte(w)
	out[1] = byte(h)
	out[2] = byte(d)
	for _, v := range voxels {
		x := v[0] - minX
		y := v[1] - minY
		z := v[2] - minZ
		idx := x + z*w + y*w*d
		out[3+idx/8] |= 1 << (idx % 8)
	}
	return out
}

// catalogShapeVoxels decodes a canonical bitset into its local voxel offsets,
// the inverse of canonicalShape's index packing.
func catalogShapeVoxels(bs []byte) [][3]int {
	if len(bs) < 3 {
		return nil
	}
	w := int(bs[0])
	h := int(bs[1])
	d := int(bs[2])
	nbits := w * h * d
	out := make([][3]int, 0, nbits)
	for idx := 0; idx < nbits; idx++ {
		if bs[3+idx/8]&(1<<(idx%8)) == 0 {
			continue
		}
		x := idx % w
		z := (idx / w) % d
		y := idx / (w * d)
		out = append(out, [3]int{x, y, z})
	}
	return out
}

// matchCatalogRecords builds 6-connected ore components from the seed array and,
// for each whose canonical bitset is in the catalog for its size, emits a record.
func matchCatalogRecords(seed *[1024][][]uint16, bc *blockClass, sectionCount int) []oreCatRecord {
	components := oreHintComponents(seed, bc, sectionCount)
	records := make([]oreCatRecord, 0, len(components))
	for _, c := range components {
		cat := catalogForSize(c.size)
		if cat == nil {
			continue
		}
		voxels := make([][3]int, len(c.voxels))
		minX, minY, minZ := c.voxels[0].x, c.voxels[0].y, c.voxels[0].z
		for i, v := range c.voxels {
			voxels[i] = [3]int{v.x, v.y, v.z}
			if v.x < minX {
				minX = v.x
			}
			if v.y < minY {
				minY = v.y
			}
			if v.z < minZ {
				minZ = v.z
			}
		}
		idx, ok := cat.lookup[string(canonicalShape(voxels))]
		if !ok {
			continue
		}
		records = append(records, oreCatRecord{
			Atom:     c.atom,
			Size:     uint8(c.size),
			X:        minX,
			Y:        minY,
			Z:        minZ,
			ShapeIdx: idx,
		})
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Atom != records[j].Atom {
			return records[i].Atom < records[j].Atom
		}
		return oreHintCoordPos(records[i].X, records[i].Y, records[i].Z) <
			oreHintCoordPos(records[j].X, records[j].Y, records[j].Z)
	})
	return records
}

func renderOreCatRecords(records []oreCatRecord, sectionCount int) [1024][][]uint16 {
	var hints [1024][][]uint16
	for _, rec := range records {
		cat := catalogForSize(int(rec.Size))
		if cat == nil || rec.ShapeIdx >= len(cat.bitsets) {
			continue
		}
		for _, v := range catalogShapeVoxels(cat.bitsets[rec.ShapeIdx]) {
			setOreHint(&hints, sectionCount, rec.X+v[0], rec.Y+v[1], rec.Z+v[2], rec.Atom)
		}
	}
	return hints
}

// marshalOreCatRecords serializes records grouped per ore kind:
//
//	uvarint nGroups
//	per group (sorted by atom):
//	  uvarint atom
//	  uvarint count
//	  dX[count], dY[count], dZ[count]   : zigzag-varint deltas of bbox-min coords
//	  rANS block of count shape indices  : coded with this size's baked distribution
//
// Size is derived from the atom via bc.oreFeatureSize, so it is not stored.
func marshalOreCatRecords(records []oreCatRecord) []byte {
	var buf bytes.Buffer
	var tmp [binary.MaxVarintLen64]byte
	putU := func(v uint64) { buf.Write(tmp[:binary.PutUvarint(tmp[:], v)]) }
	putZ := func(v int64) { buf.Write(tmp[:binary.PutVarint(tmp[:], v)]) }

	// records are pre-sorted by (atom, position); split into contiguous groups.
	groups := make([][]oreCatRecord, 0)
	for i := 0; i < len(records); {
		j := i
		for j < len(records) && records[j].Atom == records[i].Atom {
			j++
		}
		groups = append(groups, records[i:j])
		i = j
	}

	putU(uint64(len(groups)))
	for _, g := range groups {
		putU(uint64(g[0].Atom))
		putU(uint64(len(g)))
		var px, py, pz int
		for _, r := range g {
			putZ(int64(r.X - px))
			px = r.X
		}
		for _, r := range g {
			putZ(int64(r.Y - py))
			py = r.Y
		}
		for _, r := range g {
			putZ(int64(r.Z - pz))
			pz = r.Z
		}
		cat := catalogForSize(int(g[0].Size))
		enc := NewRANSEncoder()
		for i := len(g) - 1; i >= 0; i-- {
			s := g[i].ShapeIdx
			enc.EncodeSymbol(cat.cum[s], cat.freqs[s])
		}
		writeBlock(&buf, enc.Flush())
	}
	return buf.Bytes()
}

// unmarshalOreCatRecords inverts marshalOreCatRecords. oreFeatureSize maps an ore
// atom to its size class, required to pick the per-size shape distribution.
func unmarshalOreCatRecords(data []byte, oreFeatureSize []int) []oreCatRecord {
	r := &reader{data: data}
	nGroups, ok := r.readUvarint()
	if !ok {
		return nil
	}
	var records []oreCatRecord
	for gi := uint64(0); gi < nGroups; gi++ {
		atomU, _ := r.readUvarint()
		atom := uint16(atomU)
		size := 0
		if int(atom) < len(oreFeatureSize) {
			size = oreFeatureSize[atom]
		}
		cntU, _ := r.readUvarint()
		count := int(cntU)
		group := make([]oreCatRecord, count)
		var px, py, pz int
		for i := range group {
			px += int(readZigzag(r))
			group[i].X = px
		}
		for i := range group {
			py += int(readZigzag(r))
			group[i].Y = py
		}
		for i := range group {
			pz += int(readZigzag(r))
			group[i].Z = pz
		}
		ansBytes := readBlock(r)
		cat := catalogForSize(size)
		if cat != nil && count > 0 {
			dec, err := NewRANSDecoder(ansBytes)
			if err == nil {
				for i := 0; i < count; i++ {
					s := cat.slot[dec.GetCurrentFreq()]
					dec.Advance(cat.cum[s], cat.freqs[s])
					group[i].ShapeIdx = int(s)
				}
			}
		}
		for i := range group {
			group[i].Atom = atom
			group[i].Size = uint8(size)
		}
		records = append(records, group...)
	}
	return records
}
