package main

import (
	"strings"
	"sync"
)

// Feature-stripping is a measurement/characterization tool: it destructively
// rewrites common worldgen features into low-entropy fill so we can measure the
// *maximum* ratio win available from templatizing those features (ore bodies,
// trees) instead of compressing them blind. It is lossy by design and gated
// behind the -strip-* flags; with both flags off stripFeatures is a no-op and
// the normal codec path is untouched.
//
// The transform runs on the unpacked 3D block arrays ([1024][][]uint16, indexed
// [segment][section][y*256+z*16+x]) so it can reason about full vertical columns
// that span section boundaries. It is applied identically on the encode side and
// in the verify path, so -verify still round-trips on the transformed data.
var (
	stripTrees bool
	stripOres  bool
)

// strip counters (reset per transcode run) for the -debug strip summary.
var (
	stripTreeBlocks int64
	stripOreBlocks  int64
	stripColumns    int64
)

// blockClass holds per-atom feature classification for one protocol version.
type blockClass struct {
	isOre          []bool
	oreFeatureSize []int
	isTree         []bool // logs, wood, leaves, stems, hyphae — i.e. tree material
}

var (
	blockClassCache   = map[uint16]*blockClass{}
	blockClassCacheMu sync.Mutex
)

// baseName strips the "minecraft:" prefix (if any) and the "[state...]" suffix,
// returning just the block id (e.g. "deepslate_gold_ore").
func baseName(name string) string {
	name = strings.TrimPrefix(name, "minecraft:")
	if i := strings.IndexByte(name, '['); i >= 0 {
		name = name[:i]
	}
	return name
}

func classifyOre(base string) bool {
	// All vanilla ores share the "_ore" suffix except ancient_debris.
	return strings.HasSuffix(base, "_ore") || base == "ancient_debris"
}

func oreFeatureSize(base string) int {
	switch base {
	case "granite", "diorite", "andesite", "tuff":
		return 64
	case "dirt", "gravel", "clay":
		return 33
	case "coal_ore", "deepslate_coal_ore":
		return 17
	case "copper_ore", "deepslate_copper_ore":
		return 20
	case "iron_ore", "deepslate_iron_ore", "gold_ore", "deepslate_gold_ore", "infested_stone", "infested_deepslate":
		return 9
	case "redstone_ore", "deepslate_redstone_ore":
		return 8
	case "lapis_ore", "deepslate_lapis_ore":
		return 7
	case "diamond_ore", "deepslate_diamond_ore":
		return 8
	case "emerald_ore", "deepslate_emerald_ore":
		return 3
	}
	return 0
}

func classifyTree(base string) bool {
	// Trunk material and foliage for every wood type, including nether "trees".
	for _, suf := range []string{"_log", "_wood", "_leaves", "_stem", "_hyphae"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	// Nether tree foliage equivalents.
	return base == "nether_wart_block" || base == "warped_wart_block"
}

func getBlockClass(protocolVersion uint16) *blockClass {
	blockClassCacheMu.Lock()
	defer blockClassCacheMu.Unlock()
	if bc, ok := blockClassCache[protocolVersion]; ok {
		return bc
	}
	names, err := getDecompressedNames(protocolVersion)
	if err != nil {
		// Without names we cannot classify; return all-false (no-op transform).
		bc := &blockClass{isOre: nil, isTree: nil}
		blockClassCache[protocolVersion] = bc
		return bc
	}
	bc := &blockClass{
		isOre:          make([]bool, len(names)),
		oreFeatureSize: make([]int, len(names)),
		isTree:         make([]bool, len(names)),
	}
	for atom, name := range names {
		if name == "" {
			continue
		}
		base := baseName(name)
		bc.isOre[atom] = classifyOre(base)
		bc.oreFeatureSize[atom] = oreFeatureSize(base)
		bc.isTree[atom] = classifyTree(base)
	}
	blockClassCache[protocolVersion] = bc
	return bc
}

func classBit(table []bool, atom uint16) bool {
	return int(atom) < len(table) && table[atom]
}

// stripFeatures destructively rewrites the requested features in place:
//   - trees: every log/wood/leaf/stem voxel becomes air (atom 0).
//   - ores:  every ore voxel becomes whatever block sits below the ore body in
//     its column. Columns are walked bottom-up so a vertical run of ore all
//     collapses to the non-ore block beneath the run ("the bottom block").
//
// Both passes happen in one bottom-up sweep per (segment, x, z) column.
func stripFeatures(zr *ZVRegion, blocks *[1024][][]uint16) {
	if !stripTrees && !stripOres {
		return
	}
	bc := getBlockClass(zr.ProtocolVersion)
	if (stripOres && bc.isOre == nil) || (stripTrees && bc.isTree == nil) {
		return
	}

	for seg := range 1024 {
		if zr.Segments[seg].HasSegment == 0 {
			continue
		}
		secs := blocks[seg]
		sectionCount := len(secs)
		if sectionCount == 0 {
			continue
		}
		height := sectionCount * 16
		for z := 0; z < 16; z++ {
			for x := 0; x < 16; x++ {
				stripColumns++
				for gy := 0; gy < height; gy++ {
					sec := secs[gy/16]
					if len(sec) == 0 {
						continue
					}
					idx := (gy%16)*256 + z*16 + x
					atom := sec[idx]
					if stripTrees && classBit(bc.isTree, atom) {
						sec[idx] = 0 // air
						stripTreeBlocks++
						continue
					}
					if stripOres && classBit(bc.isOre, atom) {
						var below uint16 // air at the world floor
						if gy > 0 {
							psec := secs[(gy-1)/16]
							if len(psec) != 0 {
								below = psec[((gy-1)%16)*256+z*16+x]
							}
						}
						sec[idx] = below
						stripOreBlocks++
					}
				}
			}
		}
	}
}
