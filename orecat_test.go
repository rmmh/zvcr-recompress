package main

import (
	"reflect"
	"sort"
	"testing"
)

func sortVoxels(v [][3]int) {
	sort.Slice(v, func(i, j int) bool {
		if v[i][0] != v[j][0] {
			return v[i][0] < v[j][0]
		}
		if v[i][1] != v[j][1] {
			return v[i][1] < v[j][1]
		}
		return v[i][2] < v[j][2]
	})
}

// TestCanonicalShapeInverse checks that canonicalShape and catalogShapeVoxels are
// inverse up to translation (catalogShapeVoxels yields bbox-min-relative coords).
func TestCanonicalShapeInverse(t *testing.T) {
	cases := [][][3]int{
		{{0, 0, 0}},
		{{0, 0, 0}, {1, 0, 0}, {0, 1, 0}, {0, 0, 1}},
		{{5, -3, 7}, {6, -3, 7}, {5, -2, 7}, {5, -3, 8}, {6, -2, 8}},
	}
	for _, voxels := range cases {
		bs := canonicalShape(voxels)
		got := catalogShapeVoxels(bs)
		// Normalize input to bbox-min-relative for comparison.
		minX, minY, minZ := voxels[0][0], voxels[0][1], voxels[0][2]
		for _, v := range voxels {
			if v[0] < minX {
				minX = v[0]
			}
			if v[1] < minY {
				minY = v[1]
			}
			if v[2] < minZ {
				minZ = v[2]
			}
		}
		want := make([][3]int, len(voxels))
		for i, v := range voxels {
			want[i] = [3]int{v[0] - minX, v[1] - minY, v[2] - minZ}
		}
		sortVoxels(got)
		sortVoxels(want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("inverse mismatch\n in:  %v\n got: %v", want, got)
		}
	}
}

// TestCatalogLoaded sanity-checks that the embedded catalogs parsed for sizes 3-10.
func TestCatalogLoaded(t *testing.T) {
	for size := 3; size <= oreCatMaxSize; size++ {
		c := oreCatalog[size]
		if c == nil || len(c.bitsets) == 0 {
			t.Errorf("size %d: catalog empty", size)
			continue
		}
		if len(c.freqs) == 0 {
			t.Errorf("size %d: no freqs", size)
		}
		// Every codable shape must round-trip through the lookup.
		for i := 0; i < len(c.freqs); i++ {
			if c.lookup[string(c.bitsets[i])] != i {
				t.Errorf("size %d: lookup mismatch at %d", size, i)
				break
			}
		}
	}
}

// TestOreCatRecordsRoundTrip marshals catalog records, unmarshals them, and checks
// that the rendered voxel sets are identical (delta offsets + ANS shape indices).
func TestOreCatRecordsRoundTrip(t *testing.T) {
	// Pick a few real catalog shapes per size; use distinct atoms mapping to those
	// sizes via a synthetic oreFeatureSize table.
	oreFeatureSize := make([]int, 100)
	atomForSize := map[int]uint16{9: 10, 10: 11, 7: 12, 8: 13}
	for size, atom := range atomForSize {
		oreFeatureSize[atom] = size
	}

	var records []oreCatRecord
	pos := 1
	for size, atom := range atomForSize {
		c := oreCatalog[size]
		if c == nil {
			continue
		}
		for k := 0; k < 5 && k < len(c.freqs); k++ {
			idx := k * 7 % len(c.freqs)
			records = append(records, oreCatRecord{
				Atom:     atom,
				Size:     uint8(size),
				X:        pos % 400,
				Y:        (pos * 3) % 200,
				Z:        (pos * 5) % 400,
				ShapeIdx: idx,
			})
			pos += 13
		}
	}
	// Must be sorted by (atom, pos) as the marshaler expects.
	sort.Slice(records, func(i, j int) bool {
		if records[i].Atom != records[j].Atom {
			return records[i].Atom < records[j].Atom
		}
		return oreHintCoordPos(records[i].X, records[i].Y, records[i].Z) <
			oreHintCoordPos(records[j].X, records[j].Y, records[j].Z)
	})

	data := marshalOreCatRecords(records)
	got := unmarshalOreCatRecords(data, oreFeatureSize)

	if len(got) != len(records) {
		t.Fatalf("count mismatch: got %d want %d", len(got), len(records))
	}
	for i := range records {
		if got[i] != records[i] {
			t.Fatalf("record %d mismatch:\n got %+v\n want %+v", i, got[i], records[i])
		}
	}

	// The rendered hint overlays must match exactly.
	sectionCount := 24
	hWant := renderOreCatRecords(records, sectionCount)
	hGot := renderOreCatRecords(got, sectionCount)
	if !reflect.DeepEqual(hWant, hGot) {
		t.Fatal("rendered hints differ after round-trip")
	}
}
