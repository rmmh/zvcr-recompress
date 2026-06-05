package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
)

var DebugFlagValue string

func isDebug(flag string) bool {
	return strings.Contains(DebugFlagValue, flag)
}

func main() {
	seedFlag := flag.Int64("seed", 0, "set rng seed")
	percentFlag := flag.Float64("percent", 100.0, "percent of input to decode and process")
	debugFlag := flag.String("debug", "", "comma-separated debug flags")
	dumpFlag := flag.Bool("dump", false, "dump decoded file info and block statistics")
	transcodeFlag := flag.Bool("transcode", false, "decode and re-encode/recompress, printing stats")
	pred3DFlag := flag.Bool("pred3d", false, "use 3D-prediction and ANS format version 9")
	region3DFlag := flag.Bool("region3d", false, "use region-level 3D prediction and ANS format version 10")
	verifyFlag := flag.Bool("verify", false, "verify roundtrip correctness")
	zstdLevelFlag := flag.Int("zstd-level", 19, "zstd compression level (1-22)")
	cpuprofile := flag.String("cpuprofile", "", "write cpu profile to file")

	flag.Parse()

	if *cpuprofile != "" {
		f, err := os.Create(*cpuprofile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating CPU profile: %v\n", err)
			os.Exit(1)
		}
		pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
	}

	// Validate zstd level
	if *zstdLevelFlag < 1 || *zstdLevelFlag > 22 {
		fmt.Fprintln(os.Stderr, "Error: -zstd-level must be between 1 and 22")
		os.Exit(1)
	}
	zstdLevel := zstd.EncoderLevelFromZstd(*zstdLevelFlag)

	// Parse debug flags
	debugMap := make(map[string]bool)
	if *debugFlag != "" {
		for _, f := range strings.Split(*debugFlag, ",") {
			debugMap[strings.TrimSpace(f)] = true
		}
	}
	DebugFlagValue = *debugFlag

	// Validate mutual exclusivity
	if (*dumpFlag && *transcodeFlag) || (!*dumpFlag && !*transcodeFlag) {
		fmt.Fprintln(os.Stderr, "Error: exactly one of -dump or -transcode must be specified")
		flag.Usage()
		os.Exit(1)
	}

	mutuallyExclusiveCount := 0
	if *pred3DFlag {
		mutuallyExclusiveCount++
	}
	if *region3DFlag {
		mutuallyExclusiveCount++
	}
	if mutuallyExclusiveCount > 1 {
		fmt.Fprintln(os.Stderr, "Error: at most one of -pred3d or -region3d may be specified")
		os.Exit(1)
	}

	if *percentFlag < 0.0 || *percentFlag > 100.0 {
		fmt.Fprintln(os.Stderr, "Error: -percent must be between 0.0 and 100.0")
		os.Exit(1)
	}

	args := flag.Args()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Error: no input files or directories specified")
		os.Exit(1)
	}

	// Gather files
	var files []string
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error accessing path %q: %v\n", arg, err)
			continue
		}
		if info.IsDir() {
			err := filepath.Walk(arg, func(path string, walkInfo os.FileInfo, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if !walkInfo.IsDir() && strings.HasSuffix(walkInfo.Name(), ".zvcr3") {
					files = append(files, path)
				}
				return nil
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error walking directory %q: %v\n", arg, err)
			}
		} else {
			files = append(files, arg)
		}
	}

	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "No .zvcr3 files found to process")
		os.Exit(0)
	}

	// Sample region files based on percentage and seed
	selectedFiles := getWantedFiles(files, *percentFlag, *seedFlag)

	if len(selectedFiles) == 0 {
		fmt.Fprintln(os.Stderr, "No files selected after applying percentage filter")
		os.Exit(0)
	}

	if debugMap["verbose"] {
		fmt.Printf("Seed: %d\n", *seedFlag)
		fmt.Printf("Percent: %.2f%%\n", *percentFlag)
		fmt.Printf("Total files found: %d, selected: %d\n", len(files), len(selectedFiles))
		fmt.Printf("Files to process: %v\n", selectedFiles)
	}

	if *dumpFlag {
		runDump(selectedFiles, *pred3DFlag, *region3DFlag, debugMap)
	} else if *transcodeFlag {
		runTranscode(selectedFiles, *pred3DFlag, *region3DFlag, *verifyFlag, debugMap, zstdLevel)
	}
}

func getWantedFiles(files []string, percent float64, seed int64) []string {
	if percent >= 100.0 {
		return files
	}
	r := rand.New(rand.NewSource(seed))
	numFiles := int(math.Round(float64(len(files)) * percent / 100.0))
	if numFiles < 0 {
		numFiles = 0
	}
	if numFiles > len(files) {
		numFiles = len(files)
	}
	indices := r.Perm(len(files))
	var result []string
	for i := 0; i < numFiles; i++ {
		result = append(result, files[indices[i]])
	}
	sort.Strings(result)
	return result
}

func runDump(files []string, pred3d bool, region3d bool, debug map[string]bool) {
	for _, file := range files {
		fmt.Printf("==================================================\n")
		fmt.Printf("File: %s\n", file)

		// Decode 100% of chunks for selected files
		chunks, err := ReadZVCR(file, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error decoding %q: %v\n", file, err)
			continue
		}

		// Read whole region structure for general header info
		origCompressed, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading file %q: %v\n", file, err)
			continue
		}
		zrReader, err := zstd.NewReader(bytes.NewReader(origCompressed))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating zstd reader: %v\n", err)
			continue
		}
		origDecompressed, err := io.ReadAll(zrReader)
		zrReader.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error decompressing %q: %v\n", file, err)
			continue
		}

		zvRegion, err := DecodeZVRegion(origDecompressed)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing ZVRegion %q: %v\n", file, err)
			continue
		}

		fmt.Printf("ZVCR3 File Version: %d\n", zvRegion.Version)
		fmt.Printf("Dimension Type: %d\n", zvRegion.DimensionType)
		fmt.Printf("Protocol Version: %d\n", zvRegion.ProtocolVersion)
		fmt.Printf("Palette Table Entries: %d\n", len(zvRegion.PaletteTable))

		// Count segments
		hasSegCount := 0
		for i := 0; i < 1024; i++ {
			if zvRegion.Segments[i].HasSegment != 0 {
				hasSegCount++
			}
		}
		fmt.Printf("Segments in file: %d / 1024\n", hasSegCount)

		var names []string
		if zvRegion.ProtocolVersion > 0 {
			var err error
			names, err = getDecompressedNames(zvRegion.ProtocolVersion)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error getting decompressed names for version %d: %v\n", zvRegion.ProtocolVersion, err)
			}
		}

		// Block stats
		blockCounts := make(map[string]uint64)
		totalBlocks := uint64(0)
		nonAirBlocks := uint64(0)
		activeChunksCount := 0

		for _, chunk := range chunks {
			if len(chunk.Blocks) == 0 {
				continue
			}
			activeChunksCount++
			for _, section := range chunk.Blocks {
				if len(section) == 0 {
					continue
				}
				for _, atom := range section {
					totalBlocks++
					name := ""
					if zvRegion.ProtocolVersion > 0 {
						if int(atom) < len(names) {
							name = names[atom]
							if !strings.HasPrefix(name, "minecraft:") && name != "" {
								name = "minecraft:" + name
							}
						} else {
							name = fmt.Sprintf("unknown_atom_%d", atom)
						}
					} else {
						id := atom >> 5
						meta := atom & 31
						if id == 0 {
							name = "minecraft:air"
						} else {
							name = fmt.Sprintf("legacy_%d:%d", id, meta)
						}
					}
					blockCounts[name]++
					if name != "minecraft:air" && name != "" {
						nonAirBlocks++
					}
				}
			}
		}

		fmt.Printf("Processed Chunks: %d\n", activeChunksCount)
		fmt.Printf("Total Blocks Checked: %d\n", totalBlocks)
		fmt.Printf("Non-Air Blocks: %d (%.2f%%)\n", nonAirBlocks, float64(nonAirBlocks)*100.0/float64(totalBlocks+1))

		// Sort and display top 10 blocks
		type blockStat struct {
			Name  string
			Count uint64
		}
		var stats []blockStat
		for k, v := range blockCounts {
			stats = append(stats, blockStat{k, v})
		}
		sort.Slice(stats, func(i, j int) bool {
			return stats[i].Count > stats[j].Count
		})

		fmt.Println("Top 10 Block Types:")
		for i := 0; i < len(stats) && i < 10; i++ {
			fmt.Printf("  - %s: %d\n", stats[i].Name, stats[i].Count)
		}
	}
}

func runTranscode(files []string, pred3d bool, region3d bool, verify bool, debug map[string]bool, zstdLevel zstd.EncoderLevel) {
	pred3dModeCounts = [NUM_MODES]int{}
	pred3dVoxelMatch = 0
	pred3dVoxelMismatch = 0

	var originalSizes []float64
	var recompressedSizes []float64
	var ratios []float64

	fmt.Printf("%-35s %-12s %-12s %-10s\n", "File", "Orig Size", "New Size", "Ratio")
	fmt.Printf("-----------------------------------------------------------------------\n")

	for _, file := range files {
		origCompressed, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading file %q: %v\n", file, err)
			continue
		}

		zrReader, err := zstd.NewReader(bytes.NewReader(origCompressed))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating zstd reader: %v\n", err)
			continue
		}
		origDecompressed, err := io.ReadAll(zrReader)
		zrReader.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error decompressing %q: %v\n", file, err)
			continue
		}

		zvRegion, err := DecodeZVRegion(origDecompressed)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing ZVRegion %q: %v\n", file, err)
			continue
		}

		if pred3d {
			zvRegion.Version = 9
		} else if region3d {
			zvRegion.Version = 10
		}

		newDecompressed, err := EncodeZVRegion(zvRegion)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error encoding ZVRegion %q: %v\n", file, err)
			continue
		}

		// Verify decompression roundtrip for the selected files
		if pred3d || region3d {
			if verify {
				zvRegionRec, err := DecodeZVRegion(newDecompressed)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error decoding transcoded file: %v\n", err)
					os.Exit(1)
				}

				origBlocks, err := UnpackZVRegionBlocks(zvRegion)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error unpacking original blocks: %v\n", err)
					os.Exit(1)
				}
				recBlocks, err := UnpackZVRegionBlocks(zvRegionRec)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error unpacking reconstructed blocks: %v\n", err)
					os.Exit(1)
				}

				mismatchCount := 0
				for segmentIndex := 0; segmentIndex < 1024; segmentIndex++ {
					if zvRegion.Segments[segmentIndex].HasSegment == 0 {
						continue
					}
					for secIdx := 0; secIdx < len(origBlocks[segmentIndex]); secIdx++ {
						origSec := origBlocks[segmentIndex][secIdx]
						recSec := recBlocks[segmentIndex][secIdx]
						for i := 0; i < 4096; i++ {
							if origSec[i] != recSec[i] {
								mismatchCount++
							}
						}
					}
				}

				if mismatchCount != 0 {
					fmt.Fprintf(os.Stderr, "VERIFICATION FAILED: %d mismatches found!\n", mismatchCount)
					os.Exit(1)
				}
			}
		} else {
			if !bytes.Equal(origDecompressed, newDecompressed) {
				fmt.Fprintf(os.Stderr, "WARNING: Lossless roundtrip byte verification failed for %q!\n", file)
			}
		}

		// Recompress
		var recompressedBuf bytes.Buffer
		zw, err := zstd.NewWriter(&recompressedBuf, zstd.WithEncoderLevel(zstdLevel))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating zstd writer: %v\n", err)
			continue
		}
		_, err = zw.Write(newDecompressed)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error compressing: %v\n", err)
			zw.Close()
			continue
		}
		zw.Close()

		origSize := float64(len(origCompressed))
		newSize := float64(recompressedBuf.Len())
		ratio := newSize / origSize

		originalSizes = append(originalSizes, origSize)
		recompressedSizes = append(recompressedSizes, newSize)
		ratios = append(ratios, ratio)

		filename := filepath.Base(file)
		fmt.Printf("%-35s %-12.0f %-12.0f %-10.4f\n", filename, origSize, newSize, ratio)
	}

	if len(ratios) > 0 {
		geomRatio := geomean(ratios)
		geomOrig := geomean(originalSizes)
		geomNew := geomean(recompressedSizes)

		fmt.Printf("-----------------------------------------------------------------------\n")
		fmt.Printf("%-35s %-12.0f %-12.0f %-10.4f\n", "Geometric Mean", geomOrig, geomNew, geomRatio)
	}

	if isDebug("pred3d") {
		fmt.Printf("\n--- 3D Prediction Statistics ---\n")
		totalModes := 0
		for i := 0; i < NUM_MODES; i++ {
			totalModes += pred3dModeCounts[i]
		}
		modeNames := []string{
			"DC", "West", "North", "Down", "Majority",
			"Horiz-Planar", "Horiz-Majority", "Vert-X-Planar", "Vert-Z-Planar",
		}
		for i := 0; i < NUM_MODES; i++ {
			pct := 0.0
			if totalModes > 0 {
				pct = float64(pred3dModeCounts[i]) * 100.0 / float64(totalModes)
			}
			fmt.Printf("  - Mode %d (%s): %d (%.2f%%)\n", i, modeNames[i], pred3dModeCounts[i], pct)
		}
		totalVoxels := pred3dVoxelMatch + pred3dVoxelMismatch
		matchPct := 0.0
		if totalVoxels > 0 {
			matchPct = float64(pred3dVoxelMatch) * 100.0 / float64(totalVoxels)
		}
		fmt.Printf("  - Matches: %d / %d (%.2f%%)\n", pred3dVoxelMatch, totalVoxels, matchPct)
		fmt.Printf("  - Mismatches (residuals): %d (%.2f%%)\n\n", pred3dVoxelMismatch, 100.0-matchPct)
	}
}

func geomean(values []float64) float64 {
	if len(values) == 0 {
		return 0.0
	}
	var sum float64
	for _, val := range values {
		if val <= 0 {
			continue
		}
		sum += math.Log(val)
	}
	return math.Exp(sum / float64(len(values)))
}
