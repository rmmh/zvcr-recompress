package main

import (
	"bytes"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// Ore-layer measurement (-debug orelayer): a lossless-in-spirit accounting of
// whether splitting ore bodies into their own layer beats coding them inline.
//
// The strip experiment (todo.md) showed that replacing ore voxels with the
// block below drops the block stream ~15%, but that transform is lossy. To make
// it reversible we must re-encode the ore information somewhere. The cheapest
// reversible representation that reuses the existing anvil codec is a second
// "overlay" block field: ore voxels carry their real atom, every other voxel is
// air (atom 0). Decode = decode the stripped base, then overlay the non-air
// voxels back on top. Air is never a real ore, so 0 is a safe "no ore" sentinel.
//
// This measures three anvil encodes over the same region and reports the ANS
// payload bytes (the entropy floor per todo.md) for each:
//   - baseline: the blocks as-is (what we ship today)
//   - base:     blocks with ores stripped to the block below
//   - overlay:  ore atoms only, air elsewhere
// The split wins iff base+overlay < baseline. Payloads are summed raw and also
// zstd'd as a concatenation to capture the cross-section dedup zstd already
// exploits on identical (e.g. empty) section payloads.

var (
	oreMeasBaselineRaw  int64
	oreMeasBaselineZstd int64
	oreMeasBaseRaw      int64
	oreMeasBaseZstd     int64
	oreMeasOverlayRaw   int64
	oreMeasOverlayZstd  int64
	oreMeasHintRaw      int64
	oreMeasHintZstd     int64
	oreMeasRegions      int
)

// encodeLayerPayload runs the anvil section encoder over one set of unpacked
// region blocks and returns the concatenated ANS PackedData across all
// non-constant sections. It mirrors the encode loop in EncodeZVRegion but
// collects only the payload; constant (K==1) and air sections contribute empty
// payloads, exactly as in the real encoder. zr.PaletteTable / paletteIndex are
// saved and restored so repeated calls on the same region stay independent.
func encodeLayerPayload(zr *ZVRegion, blocks *[1024][][]uint16, sectionCount int) []byte {
	return encodeLayerPayloadExpected(zr, blocks, nil, sectionCount)
}

func encodeLayerPayloadExpected(zr *ZVRegion, blocks *[1024][][]uint16, expected *[1024][][]uint16, sectionCount int) []byte {
	savedPal := zr.PaletteTable
	savedIdx := zr.paletteIndex
	zr.PaletteTable = nil
	zr.paletteIndex = nil
	defer func() {
		zr.PaletteTable = savedPal
		zr.paletteIndex = savedIdx
	}()

	height := sectionCount * 16
	reconstructedRegion := make([]uint16, 512*height*512)

	var predSeen [65536]bool
	var predCounts [65536]int
	var predValToLocal [65536]uint16

	model := acquireAnvilModel()

	var payload []byte
	for segmentIndex := range 1024 {
		if zr.Segments[segmentIndex].HasSegment == 0 {
			continue
		}
		cx := segmentIndex / 32
		cz := segmentIndex % 32
		chunk := blocks[segmentIndex]
		for sectionIdx := 0; sectionIdx < sectionCount; sectionIdx++ {
			origSec := chunk[sectionIdx]
			var expSec []uint16
			if expected != nil {
				expSec = expected[segmentIndex][sectionIdx]
			}
			snap := EncodeSection3DAnvilExpected(origSec, expSec, zr, cx, cz, sectionIdx, reconstructedRegion, height, &predSeen, &predCounts, &predValToLocal, model, nil)
			if len(snap.PackedData) == 0 {
				continue
			}
			totalByteLen := int(uint32(snap.PackedData[0] & 0xffffffff))
			payload = append(payload, unpackBytesFromUint64(snap.PackedData, totalByteLen)...)
		}
	}
	return payload
}

func zstdLen(b []byte) int64 {
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return int64(len(b))
	}
	zw.Write(b)
	zw.Close()
	return int64(buf.Len())
}

// measureOreLayer runs the three-way ore-layer accounting for one region and
// accumulates the totals into the package-level counters.
func measureOreLayer(zr *ZVRegion, sectionCount int) {
	bc := getBlockClass(zr.ProtocolVersion)
	if bc.isOre == nil {
		return
	}

	baseline, err := UnpackZVRegionBlocks(zr)
	if err != nil {
		return
	}

	// base = ores -> block below; overlay = ore atom else air (0);
	// hint = the same ore atom side information supplied as virtual rank 0.
	var base, overlay, hint [1024][][]uint16
	for seg := range 1024 {
		if zr.Segments[seg].HasSegment == 0 {
			continue
		}
		secs := baseline[seg]
		nsec := len(secs)
		base[seg] = make([][]uint16, nsec)
		overlay[seg] = make([][]uint16, nsec)
		hint[seg] = make([][]uint16, nsec)
		for s := range secs {
			base[seg][s] = make([]uint16, len(secs[s]))
			copy(base[seg][s], secs[s])
			overlay[seg][s] = make([]uint16, len(secs[s]))
			hint[seg][s] = make([]uint16, len(secs[s]))
		}
		height := nsec * 16
		for z := 0; z < 16; z++ {
			for x := 0; x < 16; x++ {
				for gy := 0; gy < height; gy++ {
					sec := base[seg][gy/16]
					if len(sec) == 0 {
						continue
					}
					idx := (gy%16)*256 + z*16 + x
					atom := sec[idx]
					if classBit(bc.isOre, atom) {
						overlay[seg][gy/16][idx] = atom
						hint[seg][gy/16][idx] = atom
						var below uint16
						if gy > 0 {
							psec := base[seg][(gy-1)/16]
							if len(psec) != 0 {
								below = psec[((gy-1)%16)*256+z*16+x]
							}
						}
						sec[idx] = below
					}
				}
			}
		}
	}

	blRaw := encodeLayerPayload(zr, &baseline, sectionCount)
	baseRaw := encodeLayerPayload(zr, &base, sectionCount)
	ovRaw := encodeLayerPayload(zr, &overlay, sectionCount)
	hintRaw := encodeLayerPayloadExpected(zr, &baseline, &hint, sectionCount)

	oreMeasBaselineRaw += int64(len(blRaw))
	oreMeasBaseRaw += int64(len(baseRaw))
	oreMeasOverlayRaw += int64(len(ovRaw))
	oreMeasHintRaw += int64(len(hintRaw))
	oreMeasBaselineZstd += zstdLen(blRaw)
	oreMeasBaseZstd += zstdLen(baseRaw)
	oreMeasOverlayZstd += zstdLen(ovRaw)
	oreMeasHintZstd += zstdLen(hintRaw)
	oreMeasRegions++
}

func printOreLayerSummary() {
	if oreMeasRegions == 0 {
		fmt.Printf("\n--- Ore-layer measurement: no regions (no ore class info) ---\n")
		return
	}
	splitRaw := oreMeasBaseRaw + oreMeasOverlayRaw
	splitZstd := oreMeasBaseZstd + oreMeasOverlayZstd
	fmt.Printf("\n--- Ore-layer measurement (%d regions, ANS payload bytes) ---\n", oreMeasRegions)
	fmt.Printf("  %-22s %12s %12s\n", "layer", "raw", "zstd-1")
	fmt.Printf("  %-22s %12d %12d\n", "baseline (inline)", oreMeasBaselineRaw, oreMeasBaselineZstd)
	fmt.Printf("  %-22s %12d %12d\n", "base (ore->below)", oreMeasBaseRaw, oreMeasBaseZstd)
	fmt.Printf("  %-22s %12d %12d\n", "overlay (ore atoms)", oreMeasOverlayRaw, oreMeasOverlayZstd)
	fmt.Printf("  %-22s %12d %12d\n", "split = base+overlay", splitRaw, splitZstd)
	fmt.Printf("  %-22s %12d %12d\n", "baseline + ore hint", oreMeasHintRaw, oreMeasHintZstd)
	fmt.Printf("  raw   split/baseline = %.4f  (%.2f%% %s)\n",
		float64(splitRaw)/float64(oreMeasBaselineRaw),
		100*(1-float64(splitRaw)/float64(oreMeasBaselineRaw)),
		winLabel(splitRaw, oreMeasBaselineRaw))
	fmt.Printf("  zstd  split/baseline = %.4f  (%.2f%% %s)\n",
		float64(splitZstd)/float64(oreMeasBaselineZstd),
		100*(1-float64(splitZstd)/float64(oreMeasBaselineZstd)),
		winLabel(splitZstd, oreMeasBaselineZstd))
	fmt.Printf("  raw   hint/baseline  = %.4f  (%.2f%% %s, free perfect side info)\n",
		float64(oreMeasHintRaw)/float64(oreMeasBaselineRaw),
		100*(1-float64(oreMeasHintRaw)/float64(oreMeasBaselineRaw)),
		winLabel(oreMeasHintRaw, oreMeasBaselineRaw))
	fmt.Printf("  zstd  hint/baseline  = %.4f  (%.2f%% %s, free perfect side info)\n",
		float64(oreMeasHintZstd)/float64(oreMeasBaselineZstd),
		100*(1-float64(oreMeasHintZstd)/float64(oreMeasBaselineZstd)),
		winLabel(oreMeasHintZstd, oreMeasBaselineZstd))
}

func winLabel(split, baseline int64) string {
	if split < baseline {
		return "saved"
	}
	return "WORSE"
}
