// simple ZVCR loader
// see https://github.com/2b2tplace/zvcr for official

package main

import (
	"bytes"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

//go:embed data/*.zstd
var embeddedData embed.FS

var MinWorldY = -64

type ChunkDatum struct {
	Blocks [][]uint16
}

var (
	decompressedCache   = make(map[uint16][]string)
	decompressedCacheMu sync.Mutex
)

func getDecompressedNames(protocolVersion uint16) ([]string, error) {
	decompressedCacheMu.Lock()
	defer decompressedCacheMu.Unlock()

	if names, ok := decompressedCache[protocolVersion]; ok {
		return names, nil
	}

	fileName := fmt.Sprintf("data/blockstates%d.txt.zstd", protocolVersion)
	compressedBytes, err := embeddedData.ReadFile(fileName)
	if err != nil {
		return nil, fmt.Errorf("blockstates for protocol version %d not available: %w", protocolVersion, err)
	}

	zr, err := zstd.NewReader(bytes.NewReader(compressedBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create zstd reader: %w", err)
	}
	defer zr.Close()

	decompressedBytes, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress blockstates: %w", err)
	}

	lines := strings.Split(string(decompressedBytes), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	decompressedCache[protocolVersion] = lines
	return lines, nil
}

type reader struct {
	data []byte
	off  int
}

func (r *reader) readByte() byte {
	if r.off >= len(r.data) {
		return 0
	}
	b := r.data[r.off]
	r.off++
	return b
}

func (r *reader) readUint16() uint16 {
	if r.off+2 > len(r.data) {
		return 0
	}
	v := binary.LittleEndian.Uint16(r.data[r.off : r.off+2])
	r.off += 2
	return v
}

func (r *reader) readUint32() uint32 {
	if r.off+4 > len(r.data) {
		return 0
	}
	v := binary.LittleEndian.Uint32(r.data[r.off : r.off+4])
	r.off += 4
	return v
}

func (r *reader) readUint64() uint64 {
	if r.off+8 > len(r.data) {
		return 0
	}
	v := binary.LittleEndian.Uint64(r.data[r.off : r.off+8])
	r.off += 8
	return v
}

func (r *reader) readUvarint() (uint64, bool) {
	v, n := binary.Uvarint(r.data[r.off:])
	if n <= 0 {
		r.off = len(r.data)
		return 0, false
	}
	r.off += n
	return v, true
}

func (r *reader) skip(n int) {
	if r.off+n > len(r.data) {
		r.off = len(r.data)
		return
	}
	r.off += n
}

func getBitsPerIndex(paletteSize int) int {
	if paletteSize <= 1 {
		return 1
	}
	bits := 0
	val := paletteSize - 1
	for val > 0 {
		bits++
		val >>= 1
	}
	if bits < 1 {
		return 1
	}
	return bits
}

func unpack(packedData []uint64, bits int, snapshotLength int, palette []uint16, direct bool) []uint16 {
	unpacked := make([]uint16, snapshotLength)
	valuesPerLong := 64 / bits
	mask := uint64(1<<bits) - 1
	usableBits := 64 - bits

	for cellIdx := range packedData {
		cell := packedData[cellIdx]
		i := cellIdx * valuesPerLong
		for bitIndex := 0; bitIndex <= usableBits && i < snapshotLength; bitIndex += bits {
			slice := (cell >> bitIndex) & mask
			if !direct {
				if int(slice) < len(palette) {
					unpacked[i] = palette[slice]
				} else {
					unpacked[i] = 0
				}
			} else {
				unpacked[i] = uint16(slice)
			}
			i++
		}
	}
	return unpacked
}

func getTotalTileEntities(protocolVersion uint16) int {
	if protocolVersion >= 768 {
		return 45
	}
	if protocolVersion >= 766 {
		return 44
	}
	if protocolVersion >= 765 {
		return 41
	}
	return 0
}

func ReadZVCR(filePath string, wanted []int) ([]ChunkDatum, error) {
	cdata := make([]ChunkDatum, 1024)

	var wantedChunks [1024]bool
	if len(wanted) > 0 {
		for _, w := range wanted {
			if w >= 0 && w < 1024 {
				wantedChunks[w] = true
			}
		}
	} else {
		for i := range wantedChunks {
			wantedChunks[i] = true
		}
	}

	f, err := os.Open(filePath)
	if err != nil {
		return cdata, err
	}
	defer f.Close()

	decoder, err := zstd.NewReader(f)
	if err != nil {
		return cdata, err
	}
	defer decoder.Close()

	decompressed, err := io.ReadAll(decoder)
	if err != nil {
		return cdata, err
	}

	if len(decompressed) < 10 {
		return cdata, errors.New("decompressed file too small")
	}

	r := &reader{data: decompressed, off: 0}

	// 1. Magic prefix
	prefix := string(r.data[r.off : r.off+8])
	if prefix != "ZVRegion" {
		return cdata, fmt.Errorf("invalid ZVRegion prefix: %q", prefix)
	}
	r.skip(8)

	// 2. Version
	version := r.readByte()
	if version > 10 {
		return cdata, fmt.Errorf("unsupported ZVCR3 version: %d", version)
	}
	if version == 7 || version == 8 {
		return cdata, fmt.Errorf("version %d is no longer supported", version)
	}

	supportBiomes := version >= 2
	supportDynamicVersioning := version >= 3
	supportSingleValuePalette := version >= 5
	supportTileEntities := version >= 6

	// 3. Dimension Type
	dimType := r.readByte()
	if dimType > 2 {
		return cdata, fmt.Errorf("invalid dimension type: %d", dimType)
	}

	var sectionCount int
	var minY int
	switch dimType {
	case 0: // Overworld
		sectionCount = 24
		minY = -64
	case 1: // Nether
		sectionCount = 16
		minY = 0
	case 2: // End
		sectionCount = 16
		minY = 0
	}

	// 4. Protocol Version
	var protocolVersion uint16
	if supportDynamicVersioning {
		protocolVersion = r.readUint16()
	} else if version == 1 {
		protocolVersion = 765
	}

	// 5. Palette Table
	paletteTableLen := r.readUint32()
	paletteTable := make([][]uint16, paletteTableLen)

	for i := 0; i < int(paletteTableLen); i++ {
		palLen := r.readUint16()
		atoms := make([]uint16, palLen)
		for j := 0; j < int(palLen); j++ {
			atoms[j] = r.readUint16()
		}
		paletteTable[i] = atoms
	}

	// Unpack helper
	unpackSnapshot := func(snapshotLength int) ([]uint16, error) {
		_ = r.readUint64() // timestamp

		if supportSingleValuePalette {
			dataType := r.readByte()
			if dataType == 0 {
				singleValue := r.readUint16()
				res := make([]uint16, snapshotLength)
				for k := range res {
					res[k] = singleValue
				}
				return res, nil
			}
		}

		packedLength := r.readUint64()
		packedData := make([]uint64, packedLength)
		for k := 0; k < int(packedLength); k++ {
			packedData[k] = r.readUint64()
		}

		paletteIndex := r.readUint32()

		if paletteIndex == 0xffffffff {
			return unpack(packedData, 16, snapshotLength, nil, true), nil
		}

		if int(paletteIndex) >= len(paletteTable) {
			return nil, fmt.Errorf("palette index out of bounds: %d", paletteIndex)
		}

		palette := paletteTable[paletteIndex]
		if palette == nil {
			return unpack(packedData, 16, snapshotLength, nil, true), nil
		}

		if len(palette) == 1 {
			singleValue := palette[0]
			res := make([]uint16, snapshotLength)
			for k := range res {
				res[k] = singleValue
			}
			return res, nil
		}

		bits := getBitsPerIndex(len(palette))
		return unpack(packedData, bits, snapshotLength, palette, false), nil
	}

	// Skip helper
	skipSnapshot := func() {
		_ = r.readUint64() // timestamp

		if supportSingleValuePalette {
			dataType := r.readByte()
			if dataType == 0 {
				r.skip(2)
				return
			}
		}

		packedLength := r.readUint64()
		r.skip(int(packedLength) * 8)
		r.skip(4) // palette index
	}

	// 6. Region container segments
	for segmentIndex := range 1024 {
		hasSegment := r.readByte()
		if hasSegment == 0 {
			continue
		}

		cx := segmentIndex / 32
		cz := segmentIndex % 32
		chunkNum := cx + cz*32

		isWanted := wantedChunks[chunkNum]

		var nblocks [][]uint16
		fileSectionBase := int8(minY / 16) // section Y of nblocks[0] in this file

		if isWanted {
			nblocks = make([][]uint16, sectionCount)
		}

		// Block sections
		for sectionIdx := 0; sectionIdx < sectionCount; sectionIdx++ {
			deltaLength := r.readUint64()
			var unpackedBlocks []uint16
			var err error

			for dIdx := 0; dIdx < int(deltaLength); dIdx++ {
				if isWanted && dIdx == 0 {
					unpackedBlocks, err = unpackSnapshot(4096)
					if err != nil {
						return cdata, err
					}
				} else {
					skipSnapshot()
				}
			}

			if isWanted && len(unpackedBlocks) == 4096 {
				nblocks[sectionIdx] = unpackedBlocks
			}
		}

		// Biome sections
		if supportBiomes {
			for sectionIdx := 0; sectionIdx < sectionCount; sectionIdx++ {
				deltaLength := r.readUint64()
				for dIdx := 0; dIdx < int(deltaLength); dIdx++ {
					skipSnapshot()
				}
			}
		}

		// Segment Info
		statesLength := r.readUint64()
		r.skip(int(statesLength) * 9)

		tileEntitiesLength := r.readUint64()
		totalTE := getTotalTileEntities(protocolVersion)
		r.skip(int(tileEntitiesLength) * (totalTE*2 + 8))

		// Tile Entities
		if supportTileEntities {
			tileEntityDeltasLength := r.readUint64()
			for dIdx := 0; dIdx < int(tileEntityDeltasLength); dIdx++ {
				_ = r.readUint64()
				listLen := r.readUint64()
				for lIdx := 0; lIdx < int(listLen); lIdx++ {
					_ = r.readUint32()
					op := r.readByte()
					if op != 0 {
						_ = r.readUint32()
						nbtLen := r.readUint64()
						r.skip(int(nbtLen))
					}
				}
			}
		}

		if isWanted {
			// Normalize from fileSectionBase to MinWorldY's section.
			targetSectionY := int8(MinWorldY >> 4)

			emptyBlocks := make([]uint16, 4096)

			chunk := ChunkDatum{
				Blocks: nblocks,
			}
			chunk.Normalize(fileSectionBase, targetSectionY, emptyBlocks)
			cdata[chunkNum] = chunk
		}
	}

	return cdata, nil
}

func (chunk *ChunkDatum) Normalize(base, targetSectionY int8, emptyBlocks []uint16) {
	if base > targetSectionY {
		// Chunk starts above targetSectionY: prepend empty sections.
		padCount := int(base - targetSectionY)
		chunk.Blocks = append(make([][]uint16, padCount), chunk.Blocks...)
		for j := range padCount {
			chunk.Blocks[j] = emptyBlocks
		}
	} else if base < targetSectionY {
		// Chunk has sections below targetSectionY: trim them.
		trim := int(targetSectionY - base)
		if trim >= len(chunk.Blocks) {
			chunk.Blocks = nil
		} else {
			chunk.Blocks = chunk.Blocks[trim:]
		}
	}
}

// ZVRegion structured representation for lossless roundtrip / transoding.

type Snapshot struct {
	Timestamp    uint64
	DataType     uint8  // Only used if version >= 5
	SingleValue  uint16 // Only used if version >= 5 and DataType == 0
	PackedLength uint64 // Only used if DataType != 0 (or version < 5)
	PackedData   []uint64
	PaletteIndex uint32
}

type TileEntityItem struct {
	Pos       uint32
	Op        uint8
	TagTypeId uint32 // Only if Op != 0
	NbtLen    uint64 // Only if Op != 0
	NbtData   []byte // Only if Op != 0
}

type TileEntityDelta struct {
	Timestamp uint64
	Items     []TileEntityItem
}

type Segment struct {
	HasSegment         uint8
	BlockSections      [][]Snapshot // [sectionIdx][deltaIdx]
	BiomeSections      [][]Snapshot // [sectionIdx][deltaIdx], only if version >= 2
	StatesLength       uint64
	StatesData         []byte
	TileEntitiesLength uint64
	TileEntitiesData   []byte
	TileEntityDeltas   []TileEntityDelta // only if version >= 6
}

type PaletteEntry struct {
	Length   uint16
	Atoms    []uint16 // if Length <= 256
	RawBytes []byte   // if Length > 256
}

type ZVRegion struct {
	Version         uint8
	LoadedVersion   uint8 // Original version loaded from file
	DimensionType   uint8
	ProtocolVersion uint16 // only if version >= 3
	PaletteTable    []PaletteEntry
	OreHints        [1024][][]uint16 // version >= 10, [segment][section][y*256+z*16+x], 0 = no hint
	OreHintParams   []oreParamRecord
	Segments        [1024]Segment

	// paletteIndex maps a palette's raw little-endian bytes to its index in
	// PaletteTable, so findOrCreatePalette is O(1) instead of scanning the
	// whole (potentially thousands-long) table per section. Built lazily and
	// kept in sync with PaletteTable by findOrCreatePalette.
	paletteIndex map[string]uint32
}

func DecodeZVRegion(data []byte) (*ZVRegion, error) {
	if len(data) < 10 {
		return nil, errors.New("data too small")
	}
	r := &reader{data: data, off: 0}

	prefix := string(r.data[r.off : r.off+8])
	if prefix != "ZVRegion" {
		return nil, fmt.Errorf("invalid ZVRegion prefix: %q", prefix)
	}
	r.skip(8)

	version := r.readByte()
	if version > 10 {
		return nil, fmt.Errorf("unsupported ZVCR3 version: %d", version)
	}
	if version == 7 || version == 8 {
		return nil, fmt.Errorf("version %d is no longer supported", version)
	}

	supportBiomes := version >= 2
	supportDynamicVersioning := version >= 3
	supportSingleValuePalette := version >= 5
	supportTileEntities := version >= 6
	supportOreHints := version >= 10

	dimType := r.readByte()
	if dimType > 2 {
		return nil, fmt.Errorf("invalid dimension type: %d", dimType)
	}

	var sectionCount int
	switch dimType {
	case 0: // Overworld
		sectionCount = 24
	case 1: // Nether
		sectionCount = 16
	case 2: // End
		sectionCount = 16
	}

	var protocolVersion uint16
	if supportDynamicVersioning {
		protocolVersion = r.readUint16()
	} else if version == 1 {
		protocolVersion = 765
	}

	var paletteTable []PaletteEntry
	if version >= 9 {
		var err error
		paletteTable, err = decodePaletteTable(r)
		if err != nil {
			return nil, err
		}
	} else {
		paletteTableLen := r.readUint32()
		paletteTable = make([]PaletteEntry, paletteTableLen)

		for i := 0; i < int(paletteTableLen); i++ {
			palLen := r.readUint16()
			if palLen > 256 {
				raw := make([]byte, int(palLen)*2)
				copy(raw, r.data[r.off:r.off+int(palLen)*2])
				r.skip(int(palLen) * 2)

				atoms := make([]uint16, palLen)
				for j := 0; j < int(palLen); j++ {
					atoms[j] = binary.LittleEndian.Uint16(raw[j*2 : (j+1)*2])
				}

				paletteTable[i] = PaletteEntry{
					Length:   palLen,
					Atoms:    atoms,
					RawBytes: raw,
				}
			} else {
				atoms := make([]uint16, palLen)
				for j := 0; j < int(palLen); j++ {
					atoms[j] = r.readUint16()
				}
				paletteTable[i] = PaletteEntry{
					Length: palLen,
					Atoms:  atoms,
				}
			}
		}
	}

	var oreHints [1024][][]uint16
	var oreHintParams []oreParamRecord
	if supportOreHints {
		var err error
		oreHints, oreHintParams, err = decodeOreHints(r, sectionCount, getBlockClass(protocolVersion))
		if err != nil {
			return nil, err
		}
	}

	zr := &ZVRegion{
		Version:         version,
		LoadedVersion:   version,
		DimensionType:   dimType,
		ProtocolVersion: protocolVersion,
		PaletteTable:    paletteTable,
		OreHints:        oreHints,
		OreHintParams:   oreHintParams,
	}

	decodeSnapshot := func() (Snapshot, error) {
		ts := r.readUint64()
		if supportSingleValuePalette {
			dt := r.readByte()
			if dt == 0 {
				sv := r.readUint16()
				return Snapshot{
					Timestamp:   ts,
					DataType:    dt,
					SingleValue: sv,
				}, nil
			}
			pl := r.readUint64()
			pd := make([]uint64, pl)
			for k := 0; k < int(pl); k++ {
				pd[k] = r.readUint64()
			}
			pi := r.readUint32()
			return Snapshot{
				Timestamp:    ts,
				DataType:     dt,
				PackedLength: pl,
				PackedData:   pd,
				PaletteIndex: pi,
			}, nil
		} else {
			pl := r.readUint64()
			pd := make([]uint64, pl)
			for k := 0; k < int(pl); k++ {
				pd[k] = r.readUint64()
			}
			pi := r.readUint32()
			return Snapshot{
				Timestamp:    ts,
				PackedLength: pl,
				PackedData:   pd,
				PaletteIndex: pi,
			}, nil
		}
	}

	for segmentIndex := range 1024 {
		hasSegment := r.readByte()
		if hasSegment == 0 {
			continue
		}

		seg := Segment{
			HasSegment: hasSegment,
		}

		// Block sections
		seg.BlockSections = make([][]Snapshot, sectionCount)
		for sectionIdx := 0; sectionIdx < sectionCount; sectionIdx++ {
			deltaLength := r.readUint64()
			seg.BlockSections[sectionIdx] = make([]Snapshot, deltaLength)
			for dIdx := 0; dIdx < int(deltaLength); dIdx++ {
				snap, err := decodeSnapshot()
				if err != nil {
					return nil, err
				}
				seg.BlockSections[sectionIdx][dIdx] = snap
			}
		}

		// Biome sections
		if supportBiomes {
			seg.BiomeSections = make([][]Snapshot, sectionCount)
			for sectionIdx := 0; sectionIdx < sectionCount; sectionIdx++ {
				deltaLength := r.readUint64()
				seg.BiomeSections[sectionIdx] = make([]Snapshot, deltaLength)
				for dIdx := 0; dIdx < int(deltaLength); dIdx++ {
					snap, err := decodeSnapshot()
					if err != nil {
						return nil, err
					}
					seg.BiomeSections[sectionIdx][dIdx] = snap
				}
			}
		}

		// Segment Info
		statesLength := r.readUint64()
		seg.StatesLength = statesLength
		seg.StatesData = make([]byte, statesLength*9)
		copy(seg.StatesData, r.data[r.off:r.off+int(statesLength)*9])
		r.skip(int(statesLength) * 9)

		tileEntitiesLength := r.readUint64()
		seg.TileEntitiesLength = tileEntitiesLength
		totalTE := getTotalTileEntities(protocolVersion)
		teBytes := int(tileEntitiesLength) * (totalTE*2 + 8)
		seg.TileEntitiesData = make([]byte, teBytes)
		copy(seg.TileEntitiesData, r.data[r.off:r.off+teBytes])
		r.skip(teBytes)

		// Tile Entities
		if supportTileEntities {
			tileEntityDeltasLength := r.readUint64()
			seg.TileEntityDeltas = make([]TileEntityDelta, tileEntityDeltasLength)
			for dIdx := 0; dIdx < int(tileEntityDeltasLength); dIdx++ {
				ts := r.readUint64()
				listLen := r.readUint64()
				items := make([]TileEntityItem, listLen)
				for lIdx := 0; lIdx < int(listLen); lIdx++ {
					pos := r.readUint32()
					op := r.readByte()
					var tagTypeId uint32
					var nbtLen uint64
					var nbtData []byte
					if op != 0 {
						tagTypeId = r.readUint32()
						nbtLen = r.readUint64()
						nbtData = make([]byte, nbtLen)
						copy(nbtData, r.data[r.off:r.off+int(nbtLen)])
						r.skip(int(nbtLen))
					}
					items[lIdx] = TileEntityItem{
						Pos:       pos,
						Op:        op,
						TagTypeId: tagTypeId,
						NbtLen:    nbtLen,
						NbtData:   nbtData,
					}
				}
				seg.TileEntityDeltas[dIdx] = TileEntityDelta{
					Timestamp: ts,
					Items:     items,
				}
			}
		}

		zr.Segments[segmentIndex] = seg
	}

	return zr, nil
}

func EncodeZVRegion(zr *ZVRegion) ([]byte, error) {
	var buf bytes.Buffer

	buf.WriteString("ZVRegion")
	buf.WriteByte(zr.Version)
	buf.WriteByte(zr.DimensionType)

	supportBiomes := zr.Version >= 2
	supportDynamicVersioning := zr.Version >= 3
	supportSingleValuePalette := zr.Version >= 5
	supportTileEntities := zr.Version >= 6
	supportOreHints := zr.Version >= 10

	var sectionCount int
	switch zr.DimensionType {
	case 0: // Overworld
		sectionCount = 24
	case 1: // Nether
		sectionCount = 16
	case 2: // End
		sectionCount = 16
	}

	var allOriginalBlocks [1024][][]uint16
	var allDeltaSections [1024][][]Snapshot

	if zr.Version >= 9 {
		var err error
		allOriginalBlocks, err = UnpackZVRegionBlocks(zr)
		if err != nil {
			return nil, err
		}
		// Optional destructive feature-stripping for ratio characterization
		// (no-op unless -strip-trees/-strip-ores). Applied to the unpacked
		// blocks before re-encoding; the verify path strips the same way so the
		// round-trip still matches.
		stripFeatures(zr, &allOriginalBlocks)
		originalPaletteTable := zr.PaletteTable
		originalOreHints := zr.OreHints
		originalOreHintParams := zr.OreHintParams
		zr.PaletteTable = nil
		zr.paletteIndex = nil // rebuilt fresh for the encode palette table
		if supportOreHints {
			zr.OreHints, zr.OreHintParams = buildOreHints(zr, &allOriginalBlocks, sectionCount)
		} else {
			zr.OreHints = [1024][][]uint16{}
			zr.OreHintParams = nil
		}
		defer func() {
			zr.PaletteTable = originalPaletteTable
			zr.OreHints = originalOreHints
			zr.OreHintParams = originalOreHintParams
			zr.paletteIndex = nil
		}()

		height := sectionCount * 16
		reconstructedRegion := make([]uint16, 512*height*512)
		dcCounts := make([]int, 65536)

		// Reusable scratch buffers for EncodeSection3DPredRegion. These are kept
		// fully zeroed between calls (the encoder cleans up the entries it touches),
		// so they can be shared instead of re-zeroing ~700KB per section.
		var predSeen [65536]bool
		var predCounts [65536]int
		var predValToLocal [65536]uint16

		// M1: persist the binary-match-coder adaptive counts across all sections
		// in this region so each context warms up once per region instead of
		// resetting every 4096 voxels. Constant (K==1) sections never touch these
		// counts on either side, so encode/decode stay symmetric.
		matchN0 := make([]uint32, matchCtxCount)
		matchN1 := make([]uint32, matchCtxCount)
		initMatchPriors(matchN0, matchN1)

		var anvilMdl *anvilModel
		if anvilEnabled {
			anvilMdl = acquireAnvilModel()
		}

		// An all-air section whose causal (west/north/down) neighbor planes are
		// also all air produces a position-independent snapshot: every voxel
		// matches the air prediction in the same constant context. We compute
		// that snapshot once and reuse it byte-for-byte, skipping the full
		// 4096-voxel encode for the common empty-sky case with no ratio cost.
		var emptyAirSnap *Snapshot

		for segmentIndex := range 1024 {
			seg := zr.Segments[segmentIndex]
			if seg.HasSegment == 0 {
				continue
			}
			cx := segmentIndex / 32
			cz := segmentIndex % 32
			originalChunk := allOriginalBlocks[segmentIndex]
			deltaSections := make([][]Snapshot, sectionCount)
			for sectionIdx := 0; sectionIdx < sectionCount; sectionIdx++ {
				origSec := originalChunk[sectionIdx]
				var snap Snapshot
				if isAirSection(origSec) && causalNeighborsAir(reconstructedRegion, height, cx, cz, sectionIdx) {
					// reconstructedRegion is zero-initialized and this section's
					// cube has never been written, so it already holds air.
					if emptyAirSnap == nil {
						s := EncodeSection3DPredRegion(origSec, zr, cx, cz, sectionIdx, reconstructedRegion, height, dcCounts, &predSeen, &predCounts, &predValToLocal, matchN0, matchN1)
						emptyAirSnap = &s
					}
					snap = *emptyAirSnap
				} else if anvilEnabled {
					var expected []uint16
					if supportOreHints && len(zr.OreHints[segmentIndex]) > sectionIdx {
						expected = zr.OreHints[segmentIndex][sectionIdx]
					}
					snap = EncodeSection3DAnvilExpected(origSec, expected, zr, cx, cz, sectionIdx, reconstructedRegion, height, &predSeen, &predCounts, &predValToLocal, anvilMdl)
				} else {
					snap = EncodeSection3DPredRegion(origSec, zr, cx, cz, sectionIdx, reconstructedRegion, height, dcCounts, &predSeen, &predCounts, &predValToLocal, matchN0, matchN1)
				}
				deltaSections[sectionIdx] = []Snapshot{snap}
			}
			allDeltaSections[segmentIndex] = deltaSections
		}
	}

	if supportDynamicVersioning {
		var pvBuf [2]byte
		binary.LittleEndian.PutUint16(pvBuf[:], zr.ProtocolVersion)
		buf.Write(pvBuf[:])
	}

	if zr.Version >= 9 {
		encodePaletteTable(&buf, zr.PaletteTable)
	} else {
		var u32Buf [4]byte
		binary.LittleEndian.PutUint32(u32Buf[:], uint32(len(zr.PaletteTable)))
		buf.Write(u32Buf[:])

		for _, entry := range zr.PaletteTable {
			var u16Buf [2]byte
			binary.LittleEndian.PutUint16(u16Buf[:], entry.Length)
			buf.Write(u16Buf[:])
			if entry.Length > 256 {
				buf.Write(entry.RawBytes)
			} else {
				for _, atom := range entry.Atoms {
					binary.LittleEndian.PutUint16(u16Buf[:], atom)
					buf.Write(u16Buf[:])
				}
			}
		}
	}
	if supportOreHints {
		encodeOreHints(&buf, zr.OreHintParams)
	}

	writeSnapshot := func(snap Snapshot) {
		var u64Buf [8]byte
		binary.LittleEndian.PutUint64(u64Buf[:], snap.Timestamp)
		buf.Write(u64Buf[:])

		if supportSingleValuePalette {
			buf.WriteByte(snap.DataType)
			if snap.DataType == 0 {
				var u16Buf [2]byte
				binary.LittleEndian.PutUint16(u16Buf[:], snap.SingleValue)
				buf.Write(u16Buf[:])
				return
			}
		}

		binary.LittleEndian.PutUint64(u64Buf[:], snap.PackedLength)
		buf.Write(u64Buf[:])
		for _, pd := range snap.PackedData {
			binary.LittleEndian.PutUint64(u64Buf[:], pd)
			buf.Write(u64Buf[:])
		}
		var u32Buf [4]byte
		binary.LittleEndian.PutUint32(u32Buf[:], snap.PaletteIndex)
		buf.Write(u32Buf[:])
	}

	for segmentIndex := range 1024 {
		seg := zr.Segments[segmentIndex]
		buf.WriteByte(seg.HasSegment)
		if seg.HasSegment == 0 {
			continue
		}

		// Block sections
		sectionsToEncode := seg.BlockSections
		if zr.Version >= 9 {
			sectionsToEncode = allDeltaSections[segmentIndex]
		}

		for _, deltaList := range sectionsToEncode {
			var u64Buf [8]byte
			binary.LittleEndian.PutUint64(u64Buf[:], uint64(len(deltaList)))
			buf.Write(u64Buf[:])
			for _, snap := range deltaList {
				writeSnapshot(snap)
			}
		}

		// Biome sections
		if supportBiomes {
			for _, deltaList := range seg.BiomeSections {
				var u64Buf [8]byte
				binary.LittleEndian.PutUint64(u64Buf[:], uint64(len(deltaList)))
				buf.Write(u64Buf[:])
				for _, snap := range deltaList {
					writeSnapshot(snap)
				}
			}
		}

		// Segment Info
		var u64Buf [8]byte
		binary.LittleEndian.PutUint64(u64Buf[:], seg.StatesLength)
		buf.Write(u64Buf[:])
		buf.Write(seg.StatesData)

		binary.LittleEndian.PutUint64(u64Buf[:], seg.TileEntitiesLength)
		buf.Write(u64Buf[:])
		buf.Write(seg.TileEntitiesData)

		// Tile Entities
		if supportTileEntities {
			binary.LittleEndian.PutUint64(u64Buf[:], uint64(len(seg.TileEntityDeltas)))
			buf.Write(u64Buf[:])
			for _, delta := range seg.TileEntityDeltas {
				binary.LittleEndian.PutUint64(u64Buf[:], delta.Timestamp)
				buf.Write(u64Buf[:])

				binary.LittleEndian.PutUint64(u64Buf[:], uint64(len(delta.Items)))
				buf.Write(u64Buf[:])

				for _, item := range delta.Items {
					var u32Buf [4]byte
					binary.LittleEndian.PutUint32(u32Buf[:], item.Pos)
					buf.Write(u32Buf[:])

					buf.WriteByte(item.Op)
					if item.Op != 0 {
						binary.LittleEndian.PutUint32(u32Buf[:], item.TagTypeId)
						buf.Write(u32Buf[:])

						binary.LittleEndian.PutUint64(u64Buf[:], item.NbtLen)
						buf.Write(u64Buf[:])

						buf.Write(item.NbtData)
					}
				}
			}
		}
	}

	return buf.Bytes(), nil
}

func UnpackSnapshot(snap Snapshot, paletteTable []PaletteEntry, version uint8, length int) ([]uint16, error) {
	if version >= 5 && snap.DataType == 0 {
		res := make([]uint16, length)
		for k := range res {
			res[k] = snap.SingleValue
		}
		return res, nil
	}

	if snap.PaletteIndex == 0xffffffff {
		return unpack(snap.PackedData, 16, length, nil, true), nil
	}

	if int(snap.PaletteIndex) >= len(paletteTable) {
		return nil, fmt.Errorf("palette index out of bounds: %d", snap.PaletteIndex)
	}

	palette := paletteTable[snap.PaletteIndex].Atoms
	if len(palette) == 0 {
		return unpack(snap.PackedData, 16, length, nil, true), nil
	}

	if len(palette) == 1 {
		singleValue := palette[0]
		res := make([]uint16, length)
		for k := range res {
			res[k] = singleValue
		}
		return res, nil
	}

	bits := getBitsPerIndex(len(palette))
	return unpack(snap.PackedData, bits, length, palette, false), nil
}

func uint64SliceEqual(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func allZeroU16(s []uint16) bool {
	return allZeroU16SIMD(s)
}

func UnpackSnapshotRegion(snap Snapshot, paletteTable []PaletteEntry, version uint8, length int, cx, cz, secIdx int, reconstructedRegion []uint16, height int, valToLocal *[65536]uint16, matchN0, matchN1 []uint32) ([]uint16, error) {
	if version >= 5 && snap.DataType == 0 {
		res := make([]uint16, length)
		for k := range res {
			res[k] = snap.SingleValue
		}
		return res, nil
	}

	return DecodeSection3DPredRegion(snap, paletteTable, length, cx, cz, secIdx, reconstructedRegion, height, valToLocal, matchN0, matchN1)
}

func pack(unpacked []uint16, bits int, palette []uint16, direct bool) []uint64 {
	valuesPerLong := 64 / bits
	numCells := (len(unpacked) + valuesPerLong - 1) / valuesPerLong
	packedData := make([]uint64, numCells)

	var valToPaletteIndex map[uint16]int
	if !direct {
		valToPaletteIndex = make(map[uint16]int)
		for idx, val := range palette {
			valToPaletteIndex[val] = idx
		}
	}

	for i := range unpacked {
		cellIdx := i / valuesPerLong
		valIdx := i % valuesPerLong
		bitIndex := valIdx * bits

		var index uint64
		if direct {
			index = uint64(unpacked[i])
		} else {
			index = uint64(valToPaletteIndex[unpacked[i]])
		}

		packedData[cellIdx] |= index << bitIndex
	}
	return packedData
}

// paletteKey returns a string of a palette's little-endian bytes, usable as a
// map key.
func paletteKey(pal []uint16) string {
	b := make([]byte, len(pal)*2)
	for i, v := range pal {
		b[i*2] = byte(v)
		b[i*2+1] = byte(v >> 8)
	}
	return string(b)
}

func findOrCreatePalette(zr *ZVRegion, pal []uint16) uint32 {
	// Build the index lazily from any pre-existing entries (e.g. a palette
	// table loaded during decode) the first time it is needed.
	if zr.paletteIndex == nil {
		zr.paletteIndex = make(map[string]uint32, len(zr.PaletteTable)+64)
		for idx, entry := range zr.PaletteTable {
			var key string
			if entry.Length > 256 && len(entry.RawBytes) > 0 {
				key = string(entry.RawBytes)
			} else {
				key = paletteKey(entry.Atoms)
			}
			if _, ok := zr.paletteIndex[key]; !ok {
				zr.paletteIndex[key] = uint32(idx)
			}
		}
	}

	key := paletteKey(pal)
	if idx, ok := zr.paletteIndex[key]; ok {
		return idx
	}

	var raw []byte
	if len(pal) > 256 {
		raw = make([]byte, len(pal)*2)
		for i, v := range pal {
			binary.LittleEndian.PutUint16(raw[i*2:(i+1)*2], v)
		}
	}
	zr.PaletteTable = append(zr.PaletteTable, PaletteEntry{
		Length:   uint16(len(pal)),
		Atoms:    pal,
		RawBytes: raw,
	})
	idx := uint32(len(zr.PaletteTable) - 1)
	zr.paletteIndex[key] = idx
	return idx
}

func PackSnapshot(blocks []uint16, zr *ZVRegion) Snapshot {
	allSame := true
	firstVal := blocks[0]
	for _, v := range blocks {
		if v != firstVal {
			allSame = false
			break
		}
	}

	if allSame {
		return Snapshot{
			DataType:    0,
			SingleValue: firstVal,
		}
	}

	// Collect unique values
	var unique []uint16
	seen := make(map[uint16]bool)
	for _, v := range blocks {
		if !seen[v] {
			seen[v] = true
			unique = append(unique, v)
		}
	}

	sort.Slice(unique, func(i, j int) bool {
		return unique[i] < unique[j]
	})

	if len(unique) <= 256 {
		palIdx := findOrCreatePalette(zr, unique)
		bits := getBitsPerIndex(len(unique))
		packed := pack(blocks, bits, unique, false)
		return Snapshot{
			DataType:     1,
			PackedLength: uint64(len(packed)),
			PackedData:   packed,
			PaletteIndex: palIdx,
		}
	}

	packed := pack(blocks, 16, nil, true)
	return Snapshot{
		DataType:     1,
		PackedLength: uint64(len(packed)),
		PackedData:   packed,
		PaletteIndex: 0xffffffff,
	}
}

func UnpackZVRegionBlocks(zr *ZVRegion) ([1024][][]uint16, error) {
	var sectionCount int
	switch zr.DimensionType {
	case 0:
		sectionCount = 24
	case 1, 2:
		sectionCount = 16
	}

	var allBlocks [1024][][]uint16
	for segmentIdx := range 1024 {
		allBlocks[segmentIdx] = make([][]uint16, sectionCount)
		for secIdx := 0; secIdx < sectionCount; secIdx++ {
			allBlocks[segmentIdx][secIdx] = make([]uint16, 4096)
		}
	}

	unpackVersion := zr.Version
	if (unpackVersion == 7 || unpackVersion == 8 || unpackVersion >= 9) && zr.LoadedVersion != 0 {
		unpackVersion = zr.LoadedVersion
	}

	if unpackVersion >= 9 || zr.LoadedVersion >= 9 {
		height := sectionCount * 16
		reconstructedRegion := make([]uint16, 512*height*512)

		var valToLocal [65536]uint16
		for i := range valToLocal {
			valToLocal[i] = 0xFFFF
		}

		// M1: persist the binary-match-coder counts across sections, mirroring the
		// encoder. Constant sections and the empty-air fast path never touch these.
		matchN0 := make([]uint32, matchCtxCount)
		matchN1 := make([]uint32, matchCtxCount)
		initMatchPriors(matchN0, matchN1)

		// Anvil rank-codec state persists across the region, mirroring the
		// encoder. Allocated whenever any DataType-11 section may appear; constant
		// (DataType-10) sections never touch it, so it stays symmetric.
		anvilMdl := acquireAnvilModel()

		// Empty-air fast path: most sections are empty sky encoded with a
		// single shared snapshot that always decodes to all-air when the
		// causal neighbors are air. Decode it once, then reuse the result for
		// byte-identical snapshots instead of re-running the per-voxel loop.
		var emptyAirPacked []uint64
		var emptyAirPalIdx uint32
		haveEmptyAir := false

		for segmentIdx := range 1024 {
			seg := zr.Segments[segmentIdx]
			if seg.HasSegment == 0 {
				continue
			}
			cx := segmentIdx / 32
			cz := segmentIdx % 32
			for secIdx := 0; secIdx < sectionCount; secIdx++ {
				if secIdx >= len(seg.BlockSections) || len(seg.BlockSections[secIdx]) == 0 {
					continue
				}
				snap := seg.BlockSections[secIdx][0]

				if snap.DataType == 10 && haveEmptyAir && snap.PaletteIndex == emptyAirPalIdx &&
					uint64SliceEqual(snap.PackedData, emptyAirPacked) &&
					causalNeighborsAir(reconstructedRegion, height, cx, cz, secIdx) {
					// All-air, and reconstructedRegion already holds air here.
					allBlocks[segmentIdx][secIdx] = make([]uint16, 4096)
					continue
				}

				var unpacked []uint16
				var err error
				if snap.DataType == 11 {
					var expected []uint16
					if (unpackVersion >= 10 || zr.LoadedVersion >= 10) && len(zr.OreHints[segmentIdx]) > secIdx {
						expected = zr.OreHints[segmentIdx][secIdx]
					}
					unpacked, err = DecodeSection3DAnvilExpected(snap, expected, paletteAtoms(zr.PaletteTable[snap.PaletteIndex]), cx, cz, secIdx, reconstructedRegion, height, anvilMdl)
				} else {
					unpacked, err = UnpackSnapshotRegion(snap, zr.PaletteTable, unpackVersion, 4096, cx, cz, secIdx, reconstructedRegion, height, &valToLocal, matchN0, matchN1)
				}
				if err != nil {
					return allBlocks, err
				}
				allBlocks[segmentIdx][secIdx] = unpacked

				if snap.DataType == 10 && !haveEmptyAir && allZeroU16(unpacked) &&
					causalNeighborsAir(reconstructedRegion, height, cx, cz, secIdx) {
					emptyAirPacked = snap.PackedData
					emptyAirPalIdx = snap.PaletteIndex
					haveEmptyAir = true
				}

				// Copy to reconstructed cache if not already done by DecodeSection3DPredRegion
				if snap.DataType != 10 {
					for y := range 16 {
						for z := range 16 {
							for x := range 16 {
								val := unpacked[y*256+z*16+x]
								rx := cx*16 + x
								ry := secIdx*16 + y
								rz := cz*16 + z
								reconstructedRegion[ry*262144+rz*512+rx] = val
							}
						}
					}
				}
			}
		}
		return allBlocks, nil
	}

	for segmentIdx := range 1024 {
		seg := zr.Segments[segmentIdx]
		if seg.HasSegment == 0 {
			continue
		}
		for secIdx := 0; secIdx < sectionCount; secIdx++ {
			if secIdx >= len(seg.BlockSections) || len(seg.BlockSections[secIdx]) == 0 {
				continue
			}
			snap := seg.BlockSections[secIdx][0]
			unpacked, err := UnpackSnapshot(snap, zr.PaletteTable, unpackVersion, 4096)
			if err != nil {
				return allBlocks, err
			}
			allBlocks[segmentIdx][secIdx] = unpacked
		}
	}
	return allBlocks, nil
}
