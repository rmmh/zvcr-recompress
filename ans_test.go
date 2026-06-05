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
	for i := 0; i < 1000; i++ {
		slot := uint32(r.Intn(ANS_M))
		// find symbol
		for sym := 0; sym < len(freqs); sym++ {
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

	// Decode symbols (should be in forward order since we encoded in forward order? No!
	// Wait! If we encode in forward order: S0, S1, S2...
	// Then the decoder decodes: ..., S2, S1, S0!
	// Let's verify if the decoded symbols match symbols in reverse order.
	for i := len(symbols) - 1; i >= 0; i-- {
		slot := dec.GetCurrentFreq()
		var decoded uint32
		found := false
		for sym := 0; sym < len(freqs); sym++ {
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

func Test3DPredRoundtrip(t *testing.T) {
	// Create a mock 16x16x16 section (4096 blocks) with some structure
	blocks := make([]uint16, 4096)
	r := rand.New(rand.NewSource(1234))
	for y := 0; y < 16; y++ {
		for z := 0; z < 16; z++ {
			for x := 0; x < 16; x++ {
				idx := y*256 + z*16 + x
				if y < 4 {
					blocks[idx] = 1 // stone
				} else if y < 8 {
					blocks[idx] = 2 // dirt
				} else {
					// Some random noise
					if r.Float64() < 0.1 {
						blocks[idx] = 3 // grass
					} else {
						blocks[idx] = 0 // air
					}
				}
			}
		}
	}

	zr := &ZVRegion{
		Version: 9,
	}

	// Encode
	snap := EncodeSection3DPred(blocks, zr, make([]int, 65536))

	// Decode
	decoded, err := DecodeSection3DPred(snap, zr.PaletteTable, 4096)
	if err != nil {
		t.Fatalf("DecodeSection3DPred failed: %v", err)
	}

	// Check mismatches
	mismatches := 0
	for i := 0; i < 4096; i++ {
		if blocks[i] != decoded[i] {
			mismatches++
			if mismatches < 10 {
				t.Errorf("mismatch at %d: expected %d, got %d", i, blocks[i], decoded[i])
			}
		}
	}
	if mismatches > 0 {
		t.Fatalf("Total mismatches: %d", mismatches)
	}
}

func TestRegion3DPredRoundtrip(t *testing.T) {
	// Create a mock region blocks array of size 512 x 16 x 512 (4.19 million blocks)
	height := 16
	blocks := make([]uint16, 512*height*512)
	
	// Create some patterns (e.g. layers, slopes, noise)
	r := rand.New(rand.NewSource(9876))
	for y := 0; y < height; y++ {
		for z := 0; z < 512; z++ {
			for x := 0; x < 512; x++ {
				idx := y*262144 + z*512 + x
				if y < 4 {
					blocks[idx] = 1 // stone
				} else if y < 8 {
					// Add a slope pattern crossing chunk boundaries (every 16 blocks)
					if (x+z)/8%2 == 0 {
						blocks[idx] = 2 // dirt
					} else {
						blocks[idx] = 3 // sand
					}
				} else {
					if r.Float64() < 0.05 {
						blocks[idx] = 4 // coal_ore
					} else {
						blocks[idx] = 0 // air
					}
				}
			}
		}
	}

	zr := &ZVRegion{
		Version: 10,
	}

	// Encoded snapshots for each segment
	snapshots := make([]Snapshot, 1024)
	reconstructedRegion := make([]uint16, 512*height*512)

	dcCounts := make([]int, 65536)

	// Encode all segments sequentially
	for segmentIdx := 0; segmentIdx < 1024; segmentIdx++ {
		cx := segmentIdx / 32
		cz := segmentIdx % 32

		// Extract section blocks
		secBlocks := make([]uint16, 4096)
		for y := 0; y < 16; y++ {
			for z := 0; z < 16; z++ {
				for x := 0; x < 16; x++ {
					rx := cx*16 + x
					ry := y
					rz := cz*16 + z
					secBlocks[y*256+z*16+x] = blocks[ry*262144+rz*512+rx]
				}
			}
		}

		snap := EncodeSection3DPredRegion(secBlocks, zr, cx, cz, 0, reconstructedRegion, height, dcCounts)
		snapshots[segmentIdx] = snap
	}

	// Decode region sequentially
	decodedRegion := make([]uint16, 512*height*512)
	for segmentIdx := 0; segmentIdx < 1024; segmentIdx++ {
		cx := segmentIdx / 32
		cz := segmentIdx % 32
		snap := snapshots[segmentIdx]

		unpacked, err := DecodeSection3DPredRegion(snap, zr.PaletteTable, 4096, cx, cz, 0, decodedRegion, height)
		if err != nil {
			t.Fatalf("DecodeSection3DPredRegion failed at segment %d: %v", segmentIdx, err)
		}

		// Verify decoded section matches original blocks
		for y := 0; y < 16; y++ {
			for z := 0; z < 16; z++ {
				for x := 0; x < 16; x++ {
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
