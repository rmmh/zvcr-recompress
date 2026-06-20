package main

import (
	"math/rand"
	"testing"
)

func TestANSBasic(t *testing.T) {
	// Test basic rANS roundtrip with random frequencies
	counts := []uint32{10, 20, 30, 40, 50, 100, 5}
	freqs := NormalizeCounts(counts)
	cumFreqs := BuildCumFreqs(freqs)

	// Generate random symbols based on frequencies
	var symbols []uint32
	r := rand.New(rand.NewSource(42))
	for range 1000 {
		slot := uint32(r.Intn(ANS_M))
		// find symbol
		for sym := range freqs {
			if slot >= cumFreqs[sym] && slot < cumFreqs[sym+1] {
				symbols = append(symbols, uint32(sym))
				break
			}
		}
	}

	// Encode
	enc := NewRANSEncoder()
	for _, sym := range symbols {
		enc.EncodeSymbol(cumFreqs[sym], freqs[sym])
	}
	data := enc.Flush()

	// Decode
	dec, err := NewRANSDecoder(data)
	if err != nil {
		t.Fatalf("failed to create decoder: %v", err)
	}

	for i := len(symbols) - 1; i >= 0; i-- {
		slot := dec.GetCurrentFreq()
		var decoded uint32
		found := false
		for sym := range freqs {
			if slot >= cumFreqs[sym] && slot < cumFreqs[sym+1] {
				decoded = uint32(sym)
				dec.Advance(cumFreqs[sym], freqs[sym])
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("symbol not found for slot %d", slot)
		}
		if decoded != symbols[i] {
			t.Fatalf("mismatch at %d: expected %d, got %d", i, symbols[i], decoded)
		}
	}
}

func TestRegionAnvilRoundtrip(t *testing.T) {
	height := 16
	blocks := make([]uint16, 512*height*512)

	r := rand.New(rand.NewSource(9876))
	for y := range height {
		for z := range 512 {
			for x := range 512 {
				idx := y*262144 + z*512 + x
				if y < 4 {
					blocks[idx] = 1
				} else if y < 8 {
					if (x+z)/8%2 == 0 {
						blocks[idx] = 2
					} else {
						blocks[idx] = 3
					}
				} else {
					if r.Float64() < 0.05 {
						blocks[idx] = 4
					} else {
						blocks[idx] = 0
					}
				}
			}
		}
	}

	zr := &ZVRegion{
		Version: 10,
	}

	snapshots := make([]Snapshot, 1024)
	reconstructedRegion := make([]uint16, 512*height*512)
	matchGrid := make([]uint8, 512*height*512)

	var predSeen [65536]bool
	var predCounts [65536]int
	var predValToLocal [65536]uint16
	model := acquireAnvilModel()

	for segmentIdx := range 1024 {
		cx := segmentIdx / 32
		cz := segmentIdx % 32

		secBlocks := make([]uint16, 4096)
		for y := range 16 {
			for z := range 16 {
				for x := range 16 {
					rx := cx*16 + x
					ry := y
					rz := cz*16 + z
					secBlocks[y*256+z*16+x] = blocks[ry*262144+rz*512+rx]
				}
			}
		}

		snap := EncodeSection3DAnvil(secBlocks, zr, cx, cz, 0, reconstructedRegion, matchGrid, &predSeen, &predCounts, &predValToLocal, model)
		snapshots[segmentIdx] = snap
	}

	decodedRegion := make([]uint16, 512*height*512)
	decMatchGrid := make([]uint8, 512*height*512)
	decModel := acquireAnvilModel()

	for segmentIdx := range 1024 {
		cx := segmentIdx / 32
		cz := segmentIdx % 32
		snap := snapshots[segmentIdx]

		var unpacked []uint16
		var err error
		if snap.DataType == 11 {
			unpacked, err = DecodeSection3DAnvil(snap, paletteAtoms(zr.PaletteTable[snap.PaletteIndex]), cx, cz, 0, decodedRegion, decMatchGrid, decModel)
		} else {
			palette := paletteAtoms(zr.PaletteTable[snap.PaletteIndex])
			unpacked = make([]uint16, 4096)
			if len(palette) > 0 {
				for i := range unpacked {
					unpacked[i] = palette[0]
				}
			}
			for y := range 16 {
				ry := y
				for z := range 16 {
					rz := cz*16 + z
					base := ry*262144 + rz*512 + cx*16
					for x := range 16 {
						decodedRegion[base+x] = unpacked[y*256+z*16+x]
					}
				}
			}
		}
		if err != nil {
			t.Fatalf("decode failed at segment %d: %v", segmentIdx, err)
		}

		for y := range 16 {
			for z := range 16 {
				for x := range 16 {
					rx := cx*16 + x
					ry := y
					rz := cz*16 + z
					origVal := blocks[ry*262144+rz*512+rx]
					decodedVal := unpacked[y*256+z*16+x]
					if decodedVal != origVal {
						t.Fatalf("Mismatch at segment %d, local x=%d, y=%d, z=%d: expected %d, got %d", segmentIdx, x, y, z, origVal, decodedVal)
					}
				}
			}
		}
	}
}

func BenchmarkRegionAnvilEncode(b *testing.B) {
	height := 16
	blocks := make([]uint16, 512*height*512)
	r := rand.New(rand.NewSource(9876))
	for y := range height {
		for z := range 512 {
			for x := range 512 {
				idx := y*262144 + z*512 + x
				if y < 4 {
					blocks[idx] = 1
				} else if y < 8 {
					if (x+z)/8%2 == 0 {
						blocks[idx] = 2
					} else {
						blocks[idx] = 3
					}
				} else {
					if r.Float64() < 0.05 {
						blocks[idx] = 4
					} else {
						blocks[idx] = 0
					}
				}
			}
		}
	}

	zr := &ZVRegion{Version: 10}
	reconstructedRegion := make([]uint16, 512*height*512)
	matchGrid := make([]uint8, 512*height*512)
	var predSeen [65536]bool
	var predCounts [65536]int
	var predValToLocal [65536]uint16

	sections := make([][]uint16, 1024)
	for segmentIdx := range 1024 {
		cx := segmentIdx / 32
		cz := segmentIdx % 32
		secBlocks := make([]uint16, 4096)
		for y := range 16 {
			for z := range 16 {
				for x := range 16 {
					rx := cx*16 + x
					ry := y
					rz := cz*16 + z
					secBlocks[y*256+z*16+x] = blocks[ry*262144+rz*512+rx]
				}
			}
		}
		sections[segmentIdx] = secBlocks
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range reconstructedRegion {
			reconstructedRegion[j] = 0
		}
		model := acquireAnvilModel()
		for segmentIdx := range 1024 {
			cx := segmentIdx / 32
			cz := segmentIdx % 32
			_ = EncodeSection3DAnvil(sections[segmentIdx], zr, cx, cz, 0, reconstructedRegion, matchGrid, &predSeen, &predCounts, &predValToLocal, model)
		}
	}
}

func BenchmarkRegionAnvilDecode(b *testing.B) {
	height := 16
	blocks := make([]uint16, 512*height*512)
	r := rand.New(rand.NewSource(9876))
	for y := range height {
		for z := range 512 {
			for x := range 512 {
				idx := y*262144 + z*512 + x
				if y < 4 {
					blocks[idx] = 1
				} else if y < 8 {
					if (x+z)/8%2 == 0 {
						blocks[idx] = 2
					} else {
						blocks[idx] = 3
					}
				} else {
					if r.Float64() < 0.05 {
						blocks[idx] = 4
					} else {
						blocks[idx] = 0
					}
				}
			}
		}
	}

	zr := &ZVRegion{Version: 10}
	reconstructedRegion := make([]uint16, 512*height*512)
	matchGrid := make([]uint8, 512*height*512)
	var predSeen [65536]bool
	var predCounts [65536]int
	var predValToLocal [65536]uint16

	snapshots := make([]Snapshot, 1024)
	model := acquireAnvilModel()
	for segmentIdx := range 1024 {
		cx := segmentIdx / 32
		cz := segmentIdx % 32
		secBlocks := make([]uint16, 4096)
		for y := range 16 {
			for z := range 16 {
				for x := range 16 {
					rx := cx*16 + x
					ry := y
					rz := cz*16 + z
					secBlocks[y*256+z*16+x] = blocks[ry*262144+rz*512+rx]
				}
			}
		}
		snapshots[segmentIdx] = EncodeSection3DAnvil(secBlocks, zr, cx, cz, 0, reconstructedRegion, matchGrid, &predSeen, &predCounts, &predValToLocal, model)
	}

	decodedRegion := make([]uint16, 512*height*512)
	decMatchGrid := make([]uint8, 512*height*512)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range decodedRegion {
			decodedRegion[j] = 0
		}
		decModel := acquireAnvilModel()
		for segmentIdx := range 1024 {
			cx := segmentIdx / 32
			cz := segmentIdx % 32
			snap := snapshots[segmentIdx]
			if snap.DataType == 11 {
				_, _ = DecodeSection3DAnvil(snap, paletteAtoms(zr.PaletteTable[snap.PaletteIndex]), cx, cz, 0, decodedRegion, decMatchGrid, decModel)
			}
		}
	}
}
