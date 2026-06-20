package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
)

// mcSinTable is Minecraft's 65536-entry sine lookup table (Mth.SIN).
// Index i holds float32(math.Sin(float64(i) / 10430.378350470453)).
var mcSinTable [65536]float32

func init() {
	const scale = 10430.378350470453
	for i := range mcSinTable {
		mcSinTable[i] = float32(math.Sin(float64(i) / scale))
	}
}

// mcSin replicates Mth.sin: table lookup with 65536-entry quantization.
func mcSin(x float64) float32 {
	return mcSinTable[int(int64(x*10430.378350470453))&65535]
}

// mcOreSin computes the sin term in the ore radius formula the way MC does:
// Mth.sin((double)(3.1415927F * step)). The float32 cast of Pi matters.
func mcOreSin(t float64) float64 {
	return float64(mcSin(float64(float32(math.Pi) * float32(t))))
}

// OreType describes a configured ore feature for shape generation and encoding.
type OreType struct {
	Name string
	Size int     // OreConfiguration.size — controls blob length and sphere count
	DAE  float32 // discardChanceOnAirExposure (0 = never discard)

	// Placement parameters (per chunk):
	CountPerChunk int  // 0 means use RarityOneIn
	RarityOneIn   int  // average once every N chunks
	HeightMin     int  // inclusive
	HeightMax     int  // inclusive
	Triangle      bool // triangle distribution vs uniform

	// Subtraction order: lower = placed earlier in worldgen = subtracted last.
	// We subtract in reverse placement order (highest Layer first).
	Layer int
}

// Overworld ore catalog, derived from OreFeatures.java + OrePlacements.java.
// Each variant (upper/lower/buried/etc) is a separate entry because they have
// different placement counts and height ranges.
//
// Layer ordering: stone blobs (0) < dirt/gravel/clay (1) < coal (2) < iron (3)
// < gold (4) < copper (5) < redstone (6) < diamond (7) < lapis (8)
// < infested (9) < emerald (10)
//
// For subtraction during encoding, process highest Layer first.
var OverworldOres = []OreType{
	// --- Layer 0: large stone blobs (size 64) ---
	{Name: "granite_upper", Size: 64, CountPerChunk: 0, RarityOneIn: 6, HeightMin: 64, HeightMax: 128, Triangle: false, Layer: 0},
	{Name: "granite_lower", Size: 64, CountPerChunk: 2, HeightMin: 0, HeightMax: 60, Triangle: false, Layer: 0},
	{Name: "diorite_upper", Size: 64, CountPerChunk: 0, RarityOneIn: 6, HeightMin: 64, HeightMax: 128, Triangle: false, Layer: 0},
	{Name: "diorite_lower", Size: 64, CountPerChunk: 2, HeightMin: 0, HeightMax: 60, Triangle: false, Layer: 0},
	{Name: "andesite_upper", Size: 64, CountPerChunk: 0, RarityOneIn: 6, HeightMin: 64, HeightMax: 128, Triangle: false, Layer: 0},
	{Name: "andesite_lower", Size: 64, CountPerChunk: 2, HeightMin: 0, HeightMax: 60, Triangle: false, Layer: 0},
	{Name: "tuff", Size: 64, CountPerChunk: 2, HeightMin: -64, HeightMax: 0, Triangle: false, Layer: 0},

	// --- Layer 1: dirt/gravel/clay (size 33) ---
	{Name: "dirt", Size: 33, CountPerChunk: 7, HeightMin: 0, HeightMax: 160, Triangle: false, Layer: 1},
	{Name: "gravel", Size: 33, CountPerChunk: 14, HeightMin: -64, HeightMax: 320, Triangle: false, Layer: 1},
	{Name: "clay", Size: 33, CountPerChunk: 46, HeightMin: -64, HeightMax: 320, Triangle: false, Layer: 1},

	// --- Layer 2: coal (size 17) ---
	{Name: "coal_upper", Size: 17, CountPerChunk: 30, HeightMin: 136, HeightMax: 320, Triangle: false, Layer: 2},
	{Name: "coal_lower", Size: 17, DAE: 0.5, CountPerChunk: 20, HeightMin: 0, HeightMax: 192, Triangle: true, Layer: 2},

	// --- Layer 3: iron ---
	{Name: "iron_upper", Size: 9, CountPerChunk: 90, HeightMin: 80, HeightMax: 384, Triangle: true, Layer: 3},
	{Name: "iron_middle", Size: 9, CountPerChunk: 10, HeightMin: -24, HeightMax: 56, Triangle: true, Layer: 3},
	{Name: "iron_small", Size: 4, CountPerChunk: 10, HeightMin: -64, HeightMax: 72, Triangle: false, Layer: 3},

	// --- Layer 4: gold ---
	{Name: "gold_extra", Size: 9, CountPerChunk: 50, HeightMin: 32, HeightMax: 256, Triangle: false, Layer: 4},
	{Name: "gold", Size: 9, DAE: 0.5, CountPerChunk: 4, HeightMin: -64, HeightMax: 32, Triangle: true, Layer: 4},

	// --- Layer 5: copper ---
	{Name: "copper_small", Size: 10, CountPerChunk: 16, HeightMin: -16, HeightMax: 112, Triangle: true, Layer: 5},
	{Name: "copper_large", Size: 20, CountPerChunk: 16, HeightMin: -16, HeightMax: 112, Triangle: true, Layer: 5},

	// --- Layer 6: redstone ---
	{Name: "redstone", Size: 8, CountPerChunk: 4, HeightMin: -64, HeightMax: 15, Triangle: false, Layer: 6},
	{Name: "redstone_lower", Size: 8, CountPerChunk: 8, HeightMin: -96, HeightMax: -32, Triangle: true, Layer: 6},

	// --- Layer 7: diamond ---
	{Name: "diamond_small", Size: 4, DAE: 0.5, CountPerChunk: 7, HeightMin: -144, HeightMax: -64, Triangle: true, Layer: 7},
	{Name: "diamond_medium", Size: 8, DAE: 0.5, CountPerChunk: 2, HeightMin: -64, HeightMax: -4, Triangle: false, Layer: 7},
	{Name: "diamond_large", Size: 12, DAE: 0.7, CountPerChunk: 0, RarityOneIn: 9, HeightMin: -144, HeightMax: -64, Triangle: true, Layer: 7},
	{Name: "diamond_buried", Size: 8, DAE: 1.0, CountPerChunk: 4, HeightMin: -144, HeightMax: -64, Triangle: true, Layer: 7},

	// --- Layer 8: lapis ---
	{Name: "lapis", Size: 7, CountPerChunk: 2, HeightMin: -32, HeightMax: 32, Triangle: true, Layer: 8},
	{Name: "lapis_buried", Size: 7, DAE: 1.0, CountPerChunk: 4, HeightMin: -64, HeightMax: 64, Triangle: false, Layer: 8},

	// --- Layer 9: infested ---
	{Name: "infested", Size: 9, CountPerChunk: 14, HeightMin: -64, HeightMax: 63, Triangle: false, Layer: 9},

	// --- Layer 10: emerald ---
	{Name: "emerald", Size: 3, CountPerChunk: 100, HeightMin: -16, HeightMax: 480, Triangle: true, Layer: 10},
}

// SubtractionOrder returns ore types sorted for encoding subtraction:
// highest layer first (most recently placed ores subtracted first).
func SubtractionOrder() []OreType {
	ores := make([]OreType, len(OverworldOres))
	copy(ores, OverworldOres)
	sort.Slice(ores, func(i, j int) bool {
		return ores[i].Layer > ores[j].Layer
	})
	return ores
}

// OreBlob is the set of voxel positions produced by one OreFeature invocation.
type OreBlob struct {
	Voxels [][3]int // (x, y, z) relative to origin
	// The generating parameters (for encoding):
	Dir     float64 // angle in [0, π)
	YOff0   int     // y0 offset in [-2, +2]
	YOff1   int     // y1 offset in [-2, +2]
	Noise   []float64
	Size    int
	OriginX int
	OriginY int
	OriginZ int
}

// GenerateOreBlob produces the voxel set for an OreFeature invocation,
// faithfully porting the Minecraft OreFeature.doPlace() algorithm.
// origin is the placement origin; rng is the random source.
// Returns the blob with all parameters recorded for later encoding.
func GenerateOreBlob(ot OreType, originX, originY, originZ int, rng *rand.Rand) OreBlob {
	size := ot.Size

	dir := rng.Float64() * math.Pi
	spreadXY := float64(size) / 8.0
	x0 := float64(originX) + math.Sin(dir)*spreadXY
	x1 := float64(originX) - math.Sin(dir)*spreadXY
	z0 := float64(originZ) + math.Cos(dir)*spreadXY
	z1 := float64(originZ) - math.Cos(dir)*spreadXY
	yOff0 := rng.IntN(3) - 2 // [-2, -1, 0]
	yOff1 := rng.IntN(3) - 2
	y0 := float64(originY + yOff0)
	y1 := float64(originY + yOff1)

	// Build sphere chain: center (cx, cy, cz) and radius r for each step.
	type sphere struct {
		cx, cy, cz, r float64
	}
	spheres := make([]sphere, size)
	noise := make([]float64, size)

	for i := 0; i < size; i++ {
		t := float64(i) / float64(size)
		cx := lerp(t, x0, x1)
		cy := lerp(t, y0, y1)
		cz := lerp(t, z0, z1)
		n := rng.Float64()
		noise[i] = n
		rr := n * float64(size) / 16.0
		r := ((mcOreSin(t)+1.0)*rr + 1.0) / 2.0
		spheres[i] = sphere{cx, cy, cz, r}
	}

	// Cull spheres fully contained in others.
	for i := 0; i < size-1; i++ {
		if spheres[i].r <= 0 {
			continue
		}
		for j := i + 1; j < size; j++ {
			if spheres[j].r <= 0 {
				continue
			}
			dx := spheres[i].cx - spheres[j].cx
			dy := spheres[i].cy - spheres[j].cy
			dz := spheres[i].cz - spheres[j].cz
			dr := spheres[i].r - spheres[j].r
			if dr*dr > dx*dx+dy*dy+dz*dz {
				if dr > 0 {
					spheres[j].r = -1
				} else {
					spheres[i].r = -1
				}
			}
		}
	}

	// Rasterize: collect all voxels inside any surviving sphere.
	maxR := 0.0
	for _, s := range spheres {
		if s.r > maxR {
			maxR = s.r
		}
	}
	iMaxR := int(math.Ceil(maxR)) + 1

	// Use a map to deduplicate voxels.
	type v3 [3]int
	voxelSet := make(map[v3]bool)

	for _, s := range spheres {
		if s.r < 0 {
			continue
		}
		xMin := int(math.Floor(s.cx - s.r))
		xMax := int(math.Floor(s.cx + s.r))
		yMin := int(math.Floor(s.cy - s.r))
		yMax := int(math.Floor(s.cy + s.r))
		zMin := int(math.Floor(s.cz - s.r))
		zMax := int(math.Floor(s.cz + s.r))
		_ = iMaxR

		for x := xMin; x <= xMax; x++ {
			xd := (float64(x) + 0.5 - s.cx) / s.r
			if xd*xd >= 1.0 {
				continue
			}
			for y := yMin; y <= yMax; y++ {
				yd := (float64(y) + 0.5 - s.cy) / s.r
				if xd*xd+yd*yd >= 1.0 {
					continue
				}
				for z := zMin; z <= zMax; z++ {
					zd := (float64(z) + 0.5 - s.cz) / s.r
					if xd*xd+yd*yd+zd*zd < 1.0 {
						voxelSet[v3{x - originX, y - originY, z - originZ}] = true
					}
				}
			}
		}
	}

	voxels := make([][3]int, 0, len(voxelSet))
	for v := range voxelSet {
		voxels = append(voxels, v)
	}

	return OreBlob{
		Voxels:  voxels,
		Dir:     dir,
		YOff0:   yOff0,
		YOff1:   yOff1,
		Noise:   noise,
		Size:    size,
		OriginX: originX,
		OriginY: originY,
		OriginZ: originZ,
	}
}

func lerp(t, a, b float64) float64 {
	return a + t*(b-a)
}

// OreShapeStats collects statistics about ore blob shapes for a given ore type.
type OreShapeStats struct {
	Name        string
	Size        int
	Samples     int
	MeanVoxels  float64
	MinVoxels   int
	MaxVoxels   int
	MeanExtentX float64 // bounding box width
	MeanExtentY float64
	MeanExtentZ float64
	ZeroCount   int // how often the blob has 0 voxels
}

// CharacterizeOreType generates N random blobs for the given ore type
// and returns shape statistics.
func CharacterizeOreType(ot OreType, n int, seed uint64) OreShapeStats {
	rng := rand.New(rand.NewPCG(seed, 0))
	stats := OreShapeStats{Name: ot.Name, Size: ot.Size, Samples: n, MinVoxels: math.MaxInt}

	totalVoxels := 0
	totalX, totalY, totalZ := 0.0, 0.0, 0.0

	for i := 0; i < n; i++ {
		blob := GenerateOreBlob(ot, 0, 0, 0, rng)
		nv := len(blob.Voxels)
		totalVoxels += nv
		if nv < stats.MinVoxels {
			stats.MinVoxels = nv
		}
		if nv > stats.MaxVoxels {
			stats.MaxVoxels = nv
		}
		if nv == 0 {
			stats.ZeroCount++
			continue
		}

		minX, maxX := blob.Voxels[0][0], blob.Voxels[0][0]
		minY, maxY := blob.Voxels[0][1], blob.Voxels[0][1]
		minZ, maxZ := blob.Voxels[0][2], blob.Voxels[0][2]
		for _, v := range blob.Voxels[1:] {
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
		totalX += float64(maxX - minX + 1)
		totalY += float64(maxY - minY + 1)
		totalZ += float64(maxZ - minZ + 1)
	}

	nonZero := float64(n - stats.ZeroCount)
	if nonZero > 0 {
		stats.MeanVoxels = float64(totalVoxels) / float64(n)
		stats.MeanExtentX = totalX / nonZero
		stats.MeanExtentY = totalY / nonZero
		stats.MeanExtentZ = totalZ / nonZero
	}
	return stats
}

// BitsToEncode estimates the minimum bits needed to encode an ore blob
// parametrically vs. raw voxel encoding within a 16x16x16 section.
type BitsEstimate struct {
	Name           string
	Size           int
	MeanVoxels     float64
	ParametricBits float64 // estimated bits for parametric encoding
	RawBits        float64 // bits if we just flag each voxel (entropy-coded)
	Savings        float64 // ratio: parametric / raw (< 1 means parametric wins)
}

// EstimateBits computes rough bit costs for parametric vs raw encoding
// of ore blobs for a given ore type.
func EstimateBits(ot OreType, meanVoxels float64) BitsEstimate {
	// Parametric encoding cost:
	// - dir: ~5 bits (quantize to 32 angles; exact isn't needed, delta corrects)
	// - yOff0, yOff1: ~2.3 bits each (uniform over 5 values)
	// - noise[i]: the expensive part. But we can quantize coarsely.
	//   With 3-bit quantization per sphere: size * 3 bits
	//   Many spheres produce r≈0 (especially at endpoints where sin(πt)≈0),
	//   so we could use a zero/nonzero flag + quantized value.
	//   Estimate: ~2 bits per sphere on average (many are zero-radius)
	dirBits := 5.0
	yOffBits := 2.0 * 2.32 // 2 * log2(5)
	noiseBits := float64(ot.Size) * 2.0
	parametric := dirBits + yOffBits + noiseBits

	// Raw voxel encoding cost (within 16^3 = 4096 positions):
	// Entropy of a Bernoulli(p) source with p = meanVoxels/4096.
	// H = -p*log2(p) - (1-p)*log2(1-p), total bits = 4096 * H
	// But this is per-section; an ore blob typically spans 1-2 sections.
	// Simpler: just encoding the voxel count + positions.
	// Positions: log2(C(4096, k)) ≈ k * log2(4096/k) for small k.
	raw := 0.0
	if meanVoxels > 0 {
		// Combinatorial: log2(C(4096, k)) ~ k * (log2(4096) - log2(k) + log2(e))
		k := meanVoxels
		raw = k * (math.Log2(4096) - math.Log2(k) + math.Log2(math.E))
	}

	savings := 0.0
	if raw > 0 {
		savings = parametric / raw
	}

	return BitsEstimate{
		Name:           ot.Name,
		Size:           ot.Size,
		MeanVoxels:     meanVoxels,
		ParametricBits: parametric,
		RawBits:        raw,
		Savings:        savings,
	}
}

// PrintBlobSlices prints Y-slice views of a single ore blob for visual inspection.
func PrintBlobSlices(blob OreBlob) {
	if len(blob.Voxels) == 0 {
		fmt.Println("  (empty blob)")
		return
	}
	voxelSet := make(map[[3]int]bool)
	minX, maxX := blob.Voxels[0][0], blob.Voxels[0][0]
	minY, maxY := blob.Voxels[0][1], blob.Voxels[0][1]
	minZ, maxZ := blob.Voxels[0][2], blob.Voxels[0][2]
	for _, v := range blob.Voxels {
		voxelSet[v] = true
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

	fmt.Printf("  %d voxels, bbox [%d..%d, %d..%d, %d..%d]\n",
		len(blob.Voxels), minX, maxX, minY, maxY, minZ, maxZ)
	fmt.Printf("  dir=%.2f° yOff=%d,%d\n", blob.Dir*180/math.Pi, blob.YOff0, blob.YOff1)

	for y := minY; y <= maxY; y++ {
		fmt.Printf("  y=%+d: ", y)
		for z := minZ; z <= maxZ; z++ {
			for x := minX; x <= maxX; x++ {
				if voxelSet[[3]int{x, y, z}] {
					fmt.Print("#")
				} else {
					fmt.Print("·")
				}
			}
			if z < maxZ {
				fmt.Print(" ")
			}
		}
		fmt.Println()
	}
}

// SimplifiedBlob generates a blob using a simplified model: instead of
// per-sphere noise, use a single average noise value. Returns (predicted, actual)
// voxel counts for measuring how well the simplified model fits.
func SimplifiedBlobAccuracy(ot OreType, n int, seed uint64) (meanJaccard float64) {
	rng := rand.New(rand.NewPCG(seed, 0))
	totalJaccard := 0.0
	counted := 0

	for i := 0; i < n; i++ {
		// Generate the real blob.
		realBlob := GenerateOreBlob(ot, 0, 0, 0, rng)
		if len(realBlob.Voxels) == 0 {
			continue
		}

		// Build simplified version: same dir/yOff but uniform noise = mean(noise).
		avgNoise := 0.0
		for _, n := range realBlob.Noise {
			avgNoise += n
		}
		avgNoise /= float64(len(realBlob.Noise))

		simpBlob := generateBlobFromParams(ot.Size, realBlob.Dir,
			realBlob.YOff0, realBlob.YOff1, avgNoise)

		// Jaccard similarity.
		realSet := make(map[[3]int]bool, len(realBlob.Voxels))
		for _, v := range realBlob.Voxels {
			realSet[v] = true
		}
		simpSet := make(map[[3]int]bool, len(simpBlob))
		for _, v := range simpBlob {
			simpSet[v] = true
		}

		inter := 0
		for v := range realSet {
			if simpSet[v] {
				inter++
			}
		}
		union := len(realSet) + len(simpSet) - inter
		if union > 0 {
			totalJaccard += float64(inter) / float64(union)
			counted++
		}
	}

	if counted > 0 {
		return totalJaccard / float64(counted)
	}
	return 0
}

// generateBlobFromParams creates voxels using uniform noise instead of per-sphere random.
func generateBlobFromParams(size int, dir float64, yOff0, yOff1 int, uniformNoise float64) [][3]int {
	spreadXY := float64(size) / 8.0
	x0 := math.Sin(dir) * spreadXY
	x1 := -math.Sin(dir) * spreadXY
	z0 := math.Cos(dir) * spreadXY
	z1 := -math.Cos(dir) * spreadXY
	y0 := float64(yOff0)
	y1 := float64(yOff1)

	type sphere struct{ cx, cy, cz, r float64 }
	spheres := make([]sphere, size)

	for i := range size {
		t := float64(i) / float64(size)
		cx := lerp(t, x0, x1)
		cy := lerp(t, y0, y1)
		cz := lerp(t, z0, z1)
		rr := uniformNoise * float64(size) / 16.0
		r := ((mcOreSin(t)+1.0)*rr + 1.0) / 2.0
		spheres[i] = sphere{cx, cy, cz, r}
	}

	// Same culling pass.
	for i := 0; i < size-1; i++ {
		if spheres[i].r <= 0 {
			continue
		}
		for j := i + 1; j < size; j++ {
			if spheres[j].r <= 0 {
				continue
			}
			dx := spheres[i].cx - spheres[j].cx
			dy := spheres[i].cy - spheres[j].cy
			dz := spheres[i].cz - spheres[j].cz
			dr := spheres[i].r - spheres[j].r
			if dr*dr > dx*dx+dy*dy+dz*dz {
				if dr > 0 {
					spheres[j].r = -1
				} else {
					spheres[i].r = -1
				}
			}
		}
	}

	type v3 [3]int
	voxelSet := make(map[v3]bool)
	for _, s := range spheres {
		if s.r < 0 {
			continue
		}
		xMin := int(math.Floor(s.cx - s.r))
		xMax := int(math.Floor(s.cx + s.r))
		yMin := int(math.Floor(s.cy - s.r))
		yMax := int(math.Floor(s.cy + s.r))
		zMin := int(math.Floor(s.cz - s.r))
		zMax := int(math.Floor(s.cz + s.r))
		for x := xMin; x <= xMax; x++ {
			xd := (float64(x) + 0.5 - s.cx) / s.r
			if xd*xd >= 1.0 {
				continue
			}
			for y := yMin; y <= yMax; y++ {
				yd := (float64(y) + 0.5 - s.cy) / s.r
				if xd*xd+yd*yd >= 1.0 {
					continue
				}
				for z := zMin; z <= zMax; z++ {
					zd := (float64(z) + 0.5 - s.cz) / s.r
					if xd*xd+yd*yd+zd*zd < 1.0 {
						voxelSet[v3{x, y, z}] = true
					}
				}
			}
		}
	}

	voxels := make([][3]int, 0, len(voxelSet))
	for v := range voxelSet {
		voxels = append(voxels, v)
	}
	return voxels
}

// FittedOreParams holds the recovered parameters from fitting an OreFeature
// model to an observed voxel set.
type FittedOreParams struct {
	OriginX, OriginY, OriginZ float64
	Dir                       float64 // [0, π)
	YOff0, YOff1              int     // [-2, +2]
	Noise                     []float64
}

// FitOreBlob recovers OreFeature parameters from observed voxels.
// size is the OreConfiguration.size for this ore type (known from block ID).
// Voxels are in absolute coordinates.
func FitOreBlob(voxels [][3]int, size int) FittedOreParams {
	n := len(voxels)
	if n == 0 {
		return FittedOreParams{Noise: make([]float64, size)}
	}

	// Step 1: Centroid.
	var cx, cy, cz float64
	for _, v := range voxels {
		cx += float64(v[0]) + 0.5
		cy += float64(v[1]) + 0.5
		cz += float64(v[2]) + 0.5
	}
	cx /= float64(n)
	cy /= float64(n)
	cz /= float64(n)

	// Step 2: PCA on XZ to find dir.
	// Covariance matrix [[Sxx, Sxz], [Sxz, Szz]]
	var sxx, sxz, szz float64
	for _, v := range voxels {
		dx := float64(v[0]) + 0.5 - cx
		dz := float64(v[2]) + 0.5 - cz
		sxx += dx * dx
		sxz += dx * dz
		szz += dz * dz
	}

	// Principal angle of the XZ ellipse.
	// atan2(2*Sxz, Sxx-Szz)/2 gives the angle of the major axis.
	pcaAngle := 0.5 * math.Atan2(2*sxz, sxx-szz)

	// pcaAngle is the angle of the major axis from X axis.
	// In the MC model, the line direction vector in XZ is (sin(dir), cos(dir)).
	// sin(dir) is the X component, cos(dir) is the Z component.
	// The PCA axis direction vector is (cos(pcaAngle), sin(pcaAngle)).
	// So: sin(dir) = cos(pcaAngle), cos(dir) = sin(pcaAngle)
	// → dir = π/2 - pcaAngle
	dir := math.Pi/2 - pcaAngle
	// Normalize to [0, π). The line is symmetric so dir and dir+π produce
	// the same shape — we just need to pick the canonical half.
	for dir < 0 {
		dir += math.Pi
	}
	for dir >= math.Pi {
		dir -= math.Pi
	}

	// Step 3: Project voxels onto the line to find the endpoints and Y slope.
	// Line direction unit vector in XZ: (sin(dir), cos(dir)).
	spreadXY := float64(size) / 8.0
	lineDir := [2]float64{math.Sin(dir), math.Cos(dir)}

	// Project each voxel onto the line axis (signed distance from centroid).
	type projected struct {
		t    float64 // projection along line
		perp float64 // perpendicular distance from line
		y    float64
	}
	projs := make([]projected, n)
	for i, v := range voxels {
		dx := float64(v[0]) + 0.5 - cx
		dz := float64(v[2]) + 0.5 - cz
		along := dx*lineDir[0] + dz*lineDir[1]
		perpX := dx - along*lineDir[0]
		perpZ := dz - along*lineDir[1]
		projs[i] = projected{
			t:    along,
			perp: math.Sqrt(perpX*perpX + perpZ*perpZ),
			y:    float64(v[1]) + 0.5,
		}
	}

	// Find the line extent. The MC line goes from -spreadXY to +spreadXY
	// relative to origin. The voxels extend a bit beyond due to sphere radii.
	// We estimate the origin as the centroid, and the line goes ±spreadXY from there.
	// The Y at the tips tells us yOff0, yOff1.

	// Bin voxels by their projection into "tip" regions (outer 25% at each end)
	// to estimate the Y at each end.
	sort.Slice(projs, func(i, j int) bool { return projs[i].t < projs[j].t })

	tipFrac := max(1, n/4)
	var yLow, yHigh float64
	for _, p := range projs[:tipFrac] {
		yLow += p.y
	}
	yLow /= float64(tipFrac)
	for _, p := range projs[n-tipFrac:] {
		yHigh += p.y
	}
	yHigh /= float64(tipFrac)

	// The MC model: t=0 maps to (origin + sin(dir)*spread, y0, origin + cos(dir)*spread)
	// t=1 maps to (origin - sin(dir)*spread, y1, origin - cos(dir)*spread)
	// In our projection, positive along = +sin(dir)*dx + cos(dir)*dz direction.
	// At t=0 (start), the offset from centroid along the line is +spreadXY (since x0-cx = sin(dir)*spread when origin≈cx).
	// At t=1 (end), it's -spreadXY.
	// So positive projection → t=0 (start) side, negative → t=1 (end) side.
	// projs is sorted ascending, so projs[0] is most negative → end side → y1.
	// projs[n-1] is most positive → start side → y0.
	y0Est := yHigh // positive projection = start
	y1Est := yLow  // negative projection = end

	// origin_y = cy (centroid), yOff = y_endpoint - origin_y
	// But actually origin_y should be (y0+y1)/2 approximately... origin is the
	// placement origin. The centroid is close to the midpoint of the line.
	originY := cy
	yOff0 := int(math.Round(y0Est - originY))
	yOff1 := int(math.Round(y1Est - originY))
	yOff0 = clampInt(yOff0, -2, 2)
	yOff1 = clampInt(yOff1, -2, 2)

	// Step 4: Recover per-sphere noise from cross-section areas.
	// Divide the line into `size` bins, measure the max perpendicular distance
	// in each bin, back-solve for noise.
	noise := make([]float64, size)

	// Map projection range to [0, size) sphere indices.
	// The line in MC goes from +spreadXY to -spreadXY along our projection axis.
	// t_mc = 0 → proj = +spreadXY, t_mc = 1 → proj = -spreadXY
	// sphere index i corresponds to t_mc = i/size
	// proj(i) = spreadXY - 2*spreadXY*(i/size) = spreadXY*(1 - 2*i/size)

	// For each sphere, collect the max perpendicular distance of voxels in its bin.
	binMaxPerp := make([]float64, size)
	binMaxY := make([]float64, size) // track max |y - cy_at_t| for Y radius too
	binCounts := make([]int, size)

	for _, p := range projs {
		// Convert projection to sphere index.
		// proj = spreadXY*(1 - 2*t_mc), so t_mc = (1 - proj/spreadXY)/2
		tMC := 0.5
		if spreadXY > 0.01 {
			tMC = (1.0 - p.t/spreadXY) / 2.0
		}
		idx := int(tMC * float64(size))
		if idx < 0 {
			idx = 0
		}
		if idx >= size {
			idx = size - 1
		}

		binCounts[idx]++
		if p.perp > binMaxPerp[idx] {
			binMaxPerp[idx] = p.perp
		}

		// Also track Y spread for better radius estimation.
		tClamped := float64(idx) / float64(size)
		expectedY := lerp(tClamped, float64(yOff0)+originY, float64(yOff1)+originY)
		yDist := math.Abs(p.y - expectedY)
		if yDist > binMaxY[idx] {
			binMaxY[idx] = yDist
		}
	}

	for i := range size {
		t := float64(i) / float64(size)
		sinTerm := mcOreSin(t) + 1.0

		// Observed radius ≈ max(perpDist, yDist) + 0.5 (voxel center offset).
		// The sphere test is dist < r with dist measured from voxel center,
		// so the outermost voxel center is at roughly r - 0.5.
		obsR := math.Max(binMaxPerp[i], binMaxY[i]) + 0.5
		if binCounts[i] == 0 {
			obsR = 0.5 // minimum radius (from the +1 in formula)
		}

		// r = (sinTerm * rr + 1) / 2, where rr = noise * size/16
		// → rr = (2*r - 1) / sinTerm
		// → noise = rr / (size/16) = rr * 16 / size
		rr := (2*obsR - 1) / sinTerm
		if rr < 0 {
			rr = 0
		}
		n := rr * 16.0 / float64(size)
		if n > 1 {
			n = 1
		}
		noise[i] = n
	}

	return FittedOreParams{
		OriginX: cx,
		OriginY: originY,
		OriginZ: cz,
		Dir:     dir,
		YOff0:   yOff0,
		YOff1:   yOff1,
		Noise:   noise,
	}
}

// FitOreBlobRefined recovers OreFeature parameters and locally optimizes the
// full-precision rendered shape against the observed voxel set.
func FitOreBlobRefined(voxels [][3]int, size int) FittedOreParams {
	base := FitOreBlob(voxels, size)
	if len(voxels) == 0 {
		return base
	}

	scorer := newOreFitScorer(voxels, size)
	best := base
	bestScore := scorer.score(best)
	try := func(cand FittedOreParams) {
		cand.Noise = estimateOreNoiseForFrame(voxels, size, cand)
		score := scorer.score(cand)
		if score > bestScore {
			best = cand
			bestScore = score
		}
	}

	for _, ox := range nearbyInts(base.OriginX, 2) {
		for _, oy := range nearbyInts(base.OriginY, 4) {
			for _, oz := range nearbyInts(base.OriginZ, 2) {
				for y0 := -2; y0 <= 0; y0++ {
					for y1 := -2; y1 <= 0; y1++ {
						cand := best
						cand.OriginX = float64(ox)
						cand.OriginY = float64(oy)
						cand.OriginZ = float64(oz)
						cand.YOff0 = y0
						cand.YOff1 = y1
						try(cand)
					}
				}
			}
		}
	}

	for _, step := range []float64{math.Pi / 128, math.Pi / 512, math.Pi / 2048} {
		for improved := true; improved; {
			improved = false
			for _, delta := range []float64{-step, step} {
				cand := best
				cand.Dir = normalizeOreDir(best.Dir + delta)
				prev := bestScore
				try(cand)
				if bestScore > prev {
					improved = true
				}
			}
		}
	}

	safe := best
	safe.Noise = estimateOreSafeMaxNoiseForFrameScorer(size, best, scorer)
	if score := scorer.score(safe); score > bestScore {
		best = safe
		bestScore = score
	}
	best = refineOreFrameWithSafeNoise(voxels, size, best, &bestScore, scorer)
	best = refineOreDirGridWithSafeNoise(voxels, size, best, &bestScore, scorer)
	if size <= 20 {
		best = refineOreSmallFrameGridWithSafeNoise(voxels, size, best, &bestScore, scorer)
	}
	return best
}

func nearbyInts(center float64, radius int) []int {
	mid := int(math.Round(center))
	out := make([]int, 0, radius*2+1)
	for v := mid - radius; v <= mid+radius; v++ {
		out = append(out, v)
	}
	return out
}

func normalizeOreDir(dir float64) float64 {
	for dir < 0 {
		dir += math.Pi
	}
	for dir >= math.Pi {
		dir -= math.Pi
	}
	return dir
}

func estimateOreNoiseForFrame(voxels [][3]int, size int, p FittedOreParams) []float64 {
	spreadXY := float64(size) / 8.0
	lineDir := [2]float64{math.Sin(p.Dir), math.Cos(p.Dir)}
	binMax := make([]float64, size)
	binCounts := make([]int, size)

	for _, v := range voxels {
		dx := float64(v[0]) + 0.5 - p.OriginX
		dz := float64(v[2]) + 0.5 - p.OriginZ
		along := dx*lineDir[0] + dz*lineDir[1]
		tMC := 0.5
		if spreadXY > 0.01 {
			tMC = (1.0 - along/spreadXY) / 2.0
		}
		idx := clampInt(int(math.Round(tMC*float64(size))), 0, size-1)
		t := float64(idx) / float64(size)
		cx := lerp(t, p.OriginX+lineDir[0]*spreadXY, p.OriginX-lineDir[0]*spreadXY)
		cy := lerp(t, p.OriginY+float64(p.YOff0), p.OriginY+float64(p.YOff1))
		cz := lerp(t, p.OriginZ+lineDir[1]*spreadXY, p.OriginZ-lineDir[1]*spreadXY)
		xd := float64(v[0]) + 0.5 - cx
		yd := float64(v[1]) + 0.5 - cy
		zd := float64(v[2]) + 0.5 - cz
		d := math.Sqrt(xd*xd + yd*yd + zd*zd)
		if d > binMax[idx] {
			binMax[idx] = d
		}
		binCounts[idx]++
	}

	noise := make([]float64, size)
	for i := range noise {
		t := float64(i) / float64(size)
		sinTerm := mcOreSin(t) + 1.0
		r := binMax[i] + 1e-6
		if binCounts[i] == 0 {
			r = 0.5
		}
		n := ((2*r - 1) / sinTerm) * 16.0 / float64(size)
		if n < 0 {
			n = 0
		}
		if n > 1 {
			n = 1
		}
		noise[i] = n
	}
	return noise
}

func estimateOreSafeMaxNoiseForFrame(voxels [][3]int, size int, p FittedOreParams) []float64 {
	return estimateOreSafeMaxNoiseForFrameScorer(size, p, newOreFitScorer(voxels, size))
}

func estimateOreSafeMaxNoiseForFrameScorer(size int, p FittedOreParams, scorer *oreFitScorer) []float64 {
	minX := scorer.actualMinX - 2
	minY := scorer.actualMinY - 2
	minZ := scorer.actualMinZ - 2
	maxX := scorer.actualMaxX + 2
	maxY := scorer.actualMaxY + 2
	maxZ := scorer.actualMaxZ + 2

	noise := make([]float64, size)
	for i, c := range oreSphereCenters(p, size) {
		t := float64(i) / float64(size)
		sinTerm := mcOreSin(t) + 1.0
		maxRadius := (sinTerm*float64(size)/16.0 + 1.0) / 2.0
		safeRadius2 := maxRadius * maxRadius
		for x := minX; x <= maxX; x++ {
			for y := minY; y <= maxY; y++ {
				row := ((y-scorer.minY)*scorer.dz + (minZ - scorer.minZ)) * scorer.dx
				for z := minZ; z <= maxZ; z++ {
					if scorer.actual[row+(z-minZ)*scorer.dx+(x-scorer.minX)] {
						continue
					}
					dx := float64(x) + 0.5 - c[0]
					dy := float64(y) + 0.5 - c[1]
					dz := float64(z) + 0.5 - c[2]
					d2 := dx*dx + dy*dy + dz*dz
					if d2 < safeRadius2 {
						safeRadius2 = d2
					}
				}
			}
		}
		r := math.Sqrt(safeRadius2) - 1e-6
		if r < 0.5 {
			r = 0.5
		}
		n := ((2*r - 1) / sinTerm) * 16.0 / float64(size)
		if n < 0 {
			n = 0
		}
		if n > 1 {
			n = 1
		}
		noise[i] = n
	}
	return noise
}

func refineOreFrameWithSafeNoise(voxels [][3]int, size int, p FittedOreParams, bestScore *float64, scorer *oreFitScorer) FittedOreParams {
	best := p
	try := func(cand FittedOreParams) bool {
		cand.Noise = estimateOreSafeMaxNoiseForFrameScorer(size, cand, scorer)
		score := scorer.score(cand)
		if score > *bestScore {
			best = cand
			*bestScore = score
			return true
		}
		return false
	}

	for _, step := range []float64{math.Pi / 256, math.Pi / 1024, math.Pi / 4096, math.Pi / 16384} {
		for improved := true; improved; {
			improved = false
			for _, delta := range []float64{-step, step} {
				cand := best
				cand.Dir = normalizeOreDir(best.Dir + delta)
				if try(cand) {
					improved = true
				}
			}
		}
	}

	for _, oy := range nearbyInts(best.OriginY, 1) {
		for y0 := -2; y0 <= 0; y0++ {
			for y1 := -2; y1 <= 0; y1++ {
				cand := best
				cand.OriginY = float64(oy)
				cand.YOff0 = y0
				cand.YOff1 = y1
				try(cand)
			}
		}
	}

	return best
}

func refineOreDirGridWithSafeNoise(voxels [][3]int, size int, p FittedOreParams, bestScore *float64, scorer *oreFitScorer) FittedOreParams {
	best := p
	center := p.Dir
	step := math.Pi / 2048
	for i := -32; i <= 32; i++ {
		cand := best
		cand.Dir = normalizeOreDir(center + float64(i)*step)
		cand.Noise = estimateOreSafeMaxNoiseForFrameScorer(size, cand, scorer)
		score := scorer.score(cand)
		if score > *bestScore {
			best = cand
			*bestScore = score
		}
	}
	return best
}

func refineOreSmallFrameGridWithSafeNoise(voxels [][3]int, size int, p FittedOreParams, bestScore *float64, scorer *oreFitScorer) FittedOreParams {
	if *bestScore == 1 {
		return p
	}
	best := p
	try := func(cand FittedOreParams) {
		cand.Noise = estimateOreSafeMaxNoiseForFrameScorer(size, cand, scorer)
		score := scorer.score(cand)
		if score > *bestScore {
			best = cand
			*bestScore = score
		}
	}

	for _, dir := range oreDirWindow(best.Dir, 128, math.Pi/2048) {
		cand := best
		cand.Dir = dir
		try(cand)
		if *bestScore == 1 {
			return best
		}
	}

	for _, oy := range nearbyInts(best.OriginY, 4) {
		for y0 := -2; y0 <= 0; y0++ {
			for y1 := -2; y1 <= 0; y1++ {
				for _, dir := range oreDirWindow(best.Dir, 128, math.Pi/2048) {
					cand := best
					cand.OriginY = float64(oy)
					cand.Dir = dir
					cand.YOff0 = y0
					cand.YOff1 = y1
					try(cand)
					if *bestScore == 1 {
						return best
					}
				}
			}
		}
	}

	for _, ox := range nearbyInts(best.OriginX, 2) {
		for _, oy := range nearbyInts(best.OriginY, 4) {
			for _, oz := range nearbyInts(best.OriginZ, 2) {
				for y0 := -2; y0 <= 0; y0++ {
					for y1 := -2; y1 <= 0; y1++ {
						for _, dir := range oreDirGrid(128) {
							cand := best
							cand.OriginX = float64(ox)
							cand.OriginY = float64(oy)
							cand.OriginZ = float64(oz)
							cand.Dir = dir
							cand.YOff0 = y0
							cand.YOff1 = y1
							try(cand)
							if *bestScore == 1 {
								return best
							}
						}
					}
				}
			}
		}
	}
	return best
}

func oreDirWindow(center float64, radius int, step float64) []float64 {
	dirs := make([]float64, 0, radius*2+1)
	for i := -radius; i <= radius; i++ {
		dirs = append(dirs, normalizeOreDir(center+float64(i)*step))
	}
	return dirs
}

func oreDirGrid(n int) []float64 {
	dirs := make([]float64, n)
	for i := range dirs {
		dirs[i] = (float64(i) + 0.5) * math.Pi / float64(n)
	}
	return dirs
}

func oreSphereCenters(p FittedOreParams, size int) [][3]float64 {
	spreadXY := float64(size) / 8.0
	x0 := p.OriginX + math.Sin(p.Dir)*spreadXY
	x1 := p.OriginX - math.Sin(p.Dir)*spreadXY
	z0 := p.OriginZ + math.Cos(p.Dir)*spreadXY
	z1 := p.OriginZ - math.Cos(p.Dir)*spreadXY
	y0 := p.OriginY + float64(p.YOff0)
	y1 := p.OriginY + float64(p.YOff1)
	centers := make([][3]float64, size)
	for i := range size {
		t := float64(i) / float64(size)
		centers[i] = [3]float64{lerp(t, x0, x1), lerp(t, y0, y1), lerp(t, z0, z1)}
	}
	return centers
}

type oreFitScorer struct {
	actualCount      int
	minX, minY, minZ int
	dx, dy, dz       int
	actualMinX       int
	actualMaxX       int
	actualMinY       int
	actualMaxY       int
	actualMinZ       int
	actualMaxZ       int
	actual           []bool
	marks            []uint32
	stamp            uint32
}

func newOreFitScorer(voxels [][3]int, size int) *oreFitScorer {
	minX, maxX := voxels[0][0], voxels[0][0]
	minY, maxY := voxels[0][1], voxels[0][1]
	minZ, maxZ := voxels[0][2], voxels[0][2]
	for _, v := range voxels {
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
	pad := int(math.Ceil(float64(size)/8.0)) + 8
	minX -= pad
	minY -= pad
	minZ -= pad
	maxX += pad
	maxY += pad
	maxZ += pad
	dx := maxX - minX + 1
	dy := maxY - minY + 1
	dz := maxZ - minZ + 1
	s := &oreFitScorer{
		actualCount: len(voxels),
		minX:        minX,
		minY:        minY,
		minZ:        minZ,
		dx:          dx,
		dy:          dy,
		dz:          dz,
		actualMinX:  minX + pad,
		actualMaxX:  maxX - pad,
		actualMinY:  minY + pad,
		actualMaxY:  maxY - pad,
		actualMinZ:  minZ + pad,
		actualMaxZ:  maxZ - pad,
		actual:      make([]bool, dx*dy*dz),
		marks:       make([]uint32, dx*dy*dz),
	}
	for _, v := range voxels {
		s.actual[s.index(v[0], v[1], v[2])] = true
	}
	return s
}

func (s *oreFitScorer) index(x, y, z int) int {
	return ((y-s.minY)*s.dz+(z-s.minZ))*s.dx + (x - s.minX)
}

func (s *oreFitScorer) inBounds(x, y, z int) bool {
	return x >= s.minX && x < s.minX+s.dx &&
		y >= s.minY && y < s.minY+s.dy &&
		z >= s.minZ && z < s.minZ+s.dz
}

func (s *oreFitScorer) score(p FittedOreParams) float64 {
	s.stamp++
	if s.stamp == 0 {
		for i := range s.marks {
			s.marks[i] = 0
		}
		s.stamp = 1
	}

	type sphere struct{ cx, cy, cz, r float64 }
	size := len(p.Noise)
	centers := oreSphereCenters(p, size)
	spheres := make([]sphere, size)
	for i, c := range centers {
		t := float64(i) / float64(size)
		rr := p.Noise[i] * float64(size) / 16.0
		r := ((mcOreSin(t)+1.0)*rr + 1.0) / 2.0
		spheres[i] = sphere{c[0], c[1], c[2], r}
	}

	for i := 0; i < size-1; i++ {
		if spheres[i].r <= 0 {
			continue
		}
		for j := i + 1; j < size; j++ {
			if spheres[j].r <= 0 {
				continue
			}
			dx := spheres[i].cx - spheres[j].cx
			dy := spheres[i].cy - spheres[j].cy
			dz := spheres[i].cz - spheres[j].cz
			dr := spheres[i].r - spheres[j].r
			if dr*dr > dx*dx+dy*dy+dz*dz {
				if dr > 0 {
					spheres[j].r = -1
				} else {
					spheres[i].r = -1
				}
			}
		}
	}

	rendered := 0
	inter := 0
	for _, sp := range spheres {
		if sp.r < 0 {
			continue
		}
		xMin := int(math.Floor(sp.cx - sp.r))
		xMax := int(math.Floor(sp.cx + sp.r))
		yMin := int(math.Floor(sp.cy - sp.r))
		yMax := int(math.Floor(sp.cy + sp.r))
		zMin := int(math.Floor(sp.cz - sp.r))
		zMax := int(math.Floor(sp.cz + sp.r))

		if xMin >= s.minX && xMax < s.minX+s.dx &&
			yMin >= s.minY && yMax < s.minY+s.dy &&
			zMin >= s.minZ && zMax < s.minZ+s.dz {
			for x := xMin; x <= xMax; x++ {
				xd := (float64(x) + 0.5 - sp.cx) / sp.r
				if xd*xd >= 1.0 {
					continue
				}
				xOff := x - s.minX
				for y := yMin; y <= yMax; y++ {
					yd := (float64(y) + 0.5 - sp.cy) / sp.r
					if xd*xd+yd*yd >= 1.0 {
						continue
					}
					row := ((y-s.minY)*s.dz + (zMin - s.minZ)) * s.dx
					for z := zMin; z <= zMax; z++ {
						zd := (float64(z) + 0.5 - sp.cz) / sp.r
						if xd*xd+yd*yd+zd*zd >= 1.0 {
							continue
						}
						idx := row + (z-zMin)*s.dx + xOff
						if s.marks[idx] == s.stamp {
							continue
						}
						s.marks[idx] = s.stamp
						rendered++
						if s.actual[idx] {
							inter++
						}
					}
				}
			}
		} else {
			for x := xMin; x <= xMax; x++ {
				xd := (float64(x) + 0.5 - sp.cx) / sp.r
				if xd*xd >= 1.0 {
					continue
				}
				for y := yMin; y <= yMax; y++ {
					yd := (float64(y) + 0.5 - sp.cy) / sp.r
					if xd*xd+yd*yd >= 1.0 {
						continue
					}
					for z := zMin; z <= zMax; z++ {
						zd := (float64(z) + 0.5 - sp.cz) / sp.r
						if xd*xd+yd*yd+zd*zd >= 1.0 {
							continue
						}
						if !s.inBounds(x, y, z) {
							rendered++
							continue
						}
						idx := s.index(x, y, z)
						if s.marks[idx] == s.stamp {
							continue
						}
						s.marks[idx] = s.stamp
						rendered++
						if s.actual[idx] {
							inter++
						}
					}
				}
			}
		}
	}
	union := s.actualCount + rendered - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func oreVoxelJaccard(actual, rendered [][3]int) float64 {
	if len(actual) == 0 && len(rendered) == 0 {
		return 1
	}
	a := make(map[[3]int]bool, len(actual))
	for _, v := range actual {
		a[v] = true
	}
	seen := make(map[[3]int]bool, len(rendered))
	inter := 0
	for _, v := range rendered {
		if seen[v] {
			continue
		}
		seen[v] = true
		if a[v] {
			inter++
		}
	}
	union := len(a) + len(seen) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// RenderFittedBlob generates voxels from fitted parameters (same as
// generateBlobFromParams but using per-sphere noise).
func RenderFittedBlob(p FittedOreParams, size int) [][3]int {
	spreadXY := float64(size) / 8.0
	x0 := p.OriginX + math.Sin(p.Dir)*spreadXY
	x1 := p.OriginX - math.Sin(p.Dir)*spreadXY
	z0 := p.OriginZ + math.Cos(p.Dir)*spreadXY
	z1 := p.OriginZ - math.Cos(p.Dir)*spreadXY
	y0 := p.OriginY + float64(p.YOff0)
	y1 := p.OriginY + float64(p.YOff1)

	type sphere struct{ cx, cy, cz, r float64 }
	spheres := make([]sphere, size)
	for i := range size {
		t := float64(i) / float64(size)
		cx := lerp(t, x0, x1)
		cy := lerp(t, y0, y1)
		cz := lerp(t, z0, z1)
		rr := p.Noise[i] * float64(size) / 16.0
		r := ((mcOreSin(t)+1.0)*rr + 1.0) / 2.0
		spheres[i] = sphere{cx, cy, cz, r}
	}

	for i := 0; i < size-1; i++ {
		if spheres[i].r <= 0 {
			continue
		}
		for j := i + 1; j < size; j++ {
			if spheres[j].r <= 0 {
				continue
			}
			dx := spheres[i].cx - spheres[j].cx
			dy := spheres[i].cy - spheres[j].cy
			dz := spheres[i].cz - spheres[j].cz
			dr := spheres[i].r - spheres[j].r
			if dr*dr > dx*dx+dy*dy+dz*dz {
				if dr > 0 {
					spheres[j].r = -1
				} else {
					spheres[i].r = -1
				}
			}
		}
	}

	type v3 [3]int
	voxelSet := make(map[v3]bool)
	for _, s := range spheres {
		if s.r < 0 {
			continue
		}
		xMin := int(math.Floor(s.cx - s.r))
		xMax := int(math.Floor(s.cx + s.r))
		yMin := int(math.Floor(s.cy - s.r))
		yMax := int(math.Floor(s.cy + s.r))
		zMin := int(math.Floor(s.cz - s.r))
		zMax := int(math.Floor(s.cz + s.r))
		for x := xMin; x <= xMax; x++ {
			xd := (float64(x) + 0.5 - s.cx) / s.r
			if xd*xd >= 1.0 {
				continue
			}
			for y := yMin; y <= yMax; y++ {
				yd := (float64(y) + 0.5 - s.cy) / s.r
				if xd*xd+yd*yd >= 1.0 {
					continue
				}
				for z := zMin; z <= zMax; z++ {
					zd := (float64(z) + 0.5 - s.cz) / s.r
					if xd*xd+yd*yd+zd*zd < 1.0 {
						voxelSet[v3{x, y, z}] = true
					}
				}
			}
		}
	}

	voxels := make([][3]int, 0, len(voxelSet))
	for v := range voxelSet {
		voxels = append(voxels, v)
	}
	return voxels
}

// FittedBlobAccuracy measures how well the geometric fitter recovers ore shapes.
// For each trial: generate a real blob, fit parameters from its voxels, render
// the fit, and measure Jaccard similarity.
func FittedBlobAccuracy(ot OreType, n int, seed uint64) (meanJaccard float64, meanDirErr float64) {
	rng := rand.New(rand.NewPCG(seed, 0))
	totalJaccard := 0.0
	totalDirErr := 0.0
	counted := 0

	for i := 0; i < n; i++ {
		realBlob := GenerateOreBlob(ot, 0, 0, 0, rng)
		if len(realBlob.Voxels) == 0 {
			continue
		}

		// Fit from observed voxels only.
		fitted := FitOreBlob(realBlob.Voxels, ot.Size)
		rendered := RenderFittedBlob(fitted, ot.Size)

		// Jaccard.
		realSet := make(map[[3]int]bool, len(realBlob.Voxels))
		for _, v := range realBlob.Voxels {
			realSet[v] = true
		}
		fitSet := make(map[[3]int]bool, len(rendered))
		for _, v := range rendered {
			fitSet[v] = true
		}
		inter := 0
		for v := range realSet {
			if fitSet[v] {
				inter++
			}
		}
		union := len(realSet) + len(fitSet) - inter
		if union > 0 {
			totalJaccard += float64(inter) / float64(union)
		}

		// Dir error (mod π since the line is symmetric).
		dErr := math.Abs(fitted.Dir - realBlob.Dir)
		if dErr > math.Pi/2 {
			dErr = math.Pi - dErr
		}
		totalDirErr += dErr * 180 / math.Pi
		counted++
	}

	if counted > 0 {
		return totalJaccard / float64(counted), totalDirErr / float64(counted)
	}
	return 0, 0
}

// voxelSetFromBlob builds a set from voxel slice for fast comparison.
func voxelSetFromBlob(voxels [][3]int) map[[3]int]bool {
	s := make(map[[3]int]bool, len(voxels))
	for _, v := range voxels {
		s[v] = true
	}
	return s
}

func voxelSetsEqual(a, b map[[3]int]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for v := range a {
		if !b[v] {
			return false
		}
	}
	return true
}

// quantize rounds val ∈ [0, maxVal) to N uniform levels and returns the
// reconstructed midpoint value.
func quantize(val, maxVal float64, bits int) float64 {
	levels := 1 << bits
	idx := int(val / maxVal * float64(levels))
	if idx >= levels {
		idx = levels - 1
	}
	return (float64(idx) + 0.5) * maxVal / float64(levels)
}

// generateExactBlob produces voxels from the exact OreFeature parameters,
// matching the MC algorithm precisely. Origin at (0,0,0).
func generateExactBlob(size int, dir float64, yOff0, yOff1 int, noise []float64) [][3]int {
	spreadXY := float64(size) / 8.0
	x0 := math.Sin(dir) * spreadXY
	x1 := -math.Sin(dir) * spreadXY
	z0 := math.Cos(dir) * spreadXY
	z1 := -math.Cos(dir) * spreadXY
	y0 := float64(yOff0)
	y1 := float64(yOff1)

	type sphere struct{ cx, cy, cz, r float64 }
	spheres := make([]sphere, size)
	for i := range size {
		t := float64(i) / float64(size)
		rr := noise[i] * float64(size) / 16.0
		r := ((mcOreSin(t)+1.0)*rr + 1.0) / 2.0
		spheres[i] = sphere{
			lerp(t, x0, x1),
			lerp(t, y0, y1),
			lerp(t, z0, z1),
			r,
		}
	}

	for i := 0; i < size-1; i++ {
		if spheres[i].r <= 0 {
			continue
		}
		for j := i + 1; j < size; j++ {
			if spheres[j].r <= 0 {
				continue
			}
			dx := spheres[i].cx - spheres[j].cx
			dy := spheres[i].cy - spheres[j].cy
			dz := spheres[i].cz - spheres[j].cz
			dr := spheres[i].r - spheres[j].r
			if dr*dr > dx*dx+dy*dy+dz*dz {
				if dr > 0 {
					spheres[j].r = -1
				} else {
					spheres[i].r = -1
				}
			}
		}
	}

	type v3 [3]int
	voxelSet := make(map[v3]bool)
	for _, s := range spheres {
		if s.r < 0 {
			continue
		}
		xMin := int(math.Floor(s.cx - s.r))
		xMax := int(math.Floor(s.cx + s.r))
		yMin := int(math.Floor(s.cy - s.r))
		yMax := int(math.Floor(s.cy + s.r))
		zMin := int(math.Floor(s.cz - s.r))
		zMax := int(math.Floor(s.cz + s.r))
		for x := xMin; x <= xMax; x++ {
			xd := (float64(x) + 0.5 - s.cx) / s.r
			if xd*xd >= 1.0 {
				continue
			}
			for y := yMin; y <= yMax; y++ {
				yd := (float64(y) + 0.5 - s.cy) / s.r
				if xd*xd+yd*yd >= 1.0 {
					continue
				}
				for z := zMin; z <= zMax; z++ {
					zd := (float64(z) + 0.5 - s.cz) / s.r
					if xd*xd+yd*yd+zd*zd < 1.0 {
						voxelSet[v3{x, y, z}] = true
					}
				}
			}
		}
	}

	voxels := make([][3]int, 0, len(voxelSet))
	for v := range voxelSet {
		voxels = append(voxels, v)
	}
	return voxels
}

// QuantizationSensitivity measures the minimum bits needed for dir and noise
// to preserve the exact voxel set. Tests 1..maxBits for each parameter
// independently while keeping others exact.
type QuantResult struct {
	Size             int
	DirBitsExact     int     // min bits for dir to get 100% match (noise exact)
	NoiseBitsExact   int     // min bits per noise value to get 100% match (dir exact)
	CombinedBits     int     // min bits where both quantized together still match
	TotalBitsAtExact float64 // total encoding cost at the exact-match thresholds
}

func MeasureQuantization(ot OreType, nSamples int, seed uint64) QuantResult {
	rng := rand.New(rand.NewPCG(seed, 0))
	maxBits := 12
	size := ot.Size

	// Track: for each bit depth, what fraction of samples match exactly?
	dirMatchRate := make([]float64, maxBits+1)
	noiseMatchRate := make([]float64, maxBits+1)
	combinedMatchRate := make([]float64, maxBits+1)

	for i := 0; i < nSamples; i++ {
		blob := GenerateOreBlob(ot, 0, 0, 0, rng)
		if len(blob.Voxels) == 0 {
			continue
		}
		realSet := voxelSetFromBlob(blob.Voxels)

		for bits := 1; bits <= maxBits; bits++ {
			// Quantize dir only.
			qDir := quantize(blob.Dir, math.Pi, bits)
			dirOnly := generateExactBlob(size, qDir, blob.YOff0, blob.YOff1, blob.Noise)
			if voxelSetsEqual(realSet, voxelSetFromBlob(dirOnly)) {
				dirMatchRate[bits]++
			}

			// Quantize noise only.
			qNoise := make([]float64, size)
			for j := range size {
				qNoise[j] = quantize(blob.Noise[j], 1.0, bits)
			}
			noiseOnly := generateExactBlob(size, blob.Dir, blob.YOff0, blob.YOff1, qNoise)
			if voxelSetsEqual(realSet, voxelSetFromBlob(noiseOnly)) {
				noiseMatchRate[bits]++
			}

			// Quantize both.
			combined := generateExactBlob(size, qDir, blob.YOff0, blob.YOff1, qNoise)
			if voxelSetsEqual(realSet, voxelSetFromBlob(combined)) {
				combinedMatchRate[bits]++
			}
		}
	}

	// Normalize.
	for bits := 1; bits <= maxBits; bits++ {
		dirMatchRate[bits] /= float64(nSamples)
		noiseMatchRate[bits] /= float64(nSamples)
		combinedMatchRate[bits] /= float64(nSamples)
	}

	// Find min bits for ≥99% match.
	threshold := 0.99
	res := QuantResult{Size: size}
	for bits := 1; bits <= maxBits; bits++ {
		if res.DirBitsExact == 0 && dirMatchRate[bits] >= threshold {
			res.DirBitsExact = bits
		}
		if res.NoiseBitsExact == 0 && noiseMatchRate[bits] >= threshold {
			res.NoiseBitsExact = bits
		}
		if res.CombinedBits == 0 && combinedMatchRate[bits] >= threshold {
			res.CombinedBits = bits
		}
	}

	// Total bits at the combined threshold.
	if res.CombinedBits > 0 {
		dirB := float64(res.CombinedBits) // bits for dir
		yB := 2 * math.Log2(3)            // yOff0 + yOff1: 3 values each
		noiseB := float64(size) * float64(res.CombinedBits)
		res.TotalBitsAtExact = dirB + yB + noiseB
	}

	return res
}

func PrintQuantizationTable(ot OreType, nSamples int, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 0))
	maxBits := 10
	size := ot.Size

	dirMatch := make([]int, maxBits+1)
	noiseMatch := make([]int, maxBits+1)
	combinedMatch := make([]int, maxBits+1)
	total := 0

	for i := 0; i < nSamples; i++ {
		blob := GenerateOreBlob(ot, 0, 0, 0, rng)
		if len(blob.Voxels) == 0 {
			continue
		}
		total++
		realSet := voxelSetFromBlob(blob.Voxels)

		for bits := 1; bits <= maxBits; bits++ {
			qDir := quantize(blob.Dir, math.Pi, bits)
			qNoise := make([]float64, size)
			for j := range size {
				qNoise[j] = quantize(blob.Noise[j], 1.0, bits)
			}

			d := generateExactBlob(size, qDir, blob.YOff0, blob.YOff1, blob.Noise)
			if voxelSetsEqual(realSet, voxelSetFromBlob(d)) {
				dirMatch[bits]++
			}
			n := generateExactBlob(size, blob.Dir, blob.YOff0, blob.YOff1, qNoise)
			if voxelSetsEqual(realSet, voxelSetFromBlob(n)) {
				noiseMatch[bits]++
			}
			c := generateExactBlob(size, qDir, blob.YOff0, blob.YOff1, qNoise)
			if voxelSetsEqual(realSet, voxelSetFromBlob(c)) {
				combinedMatch[bits]++
			}
		}
	}

	fmt.Printf("  Size %d (%d non-empty samples):\n", size, total)
	fmt.Printf("  %4s  %8s  %8s  %8s  %8s\n", "Bits", "Dir%", "Noise%", "Both%", "TotalB")
	for bits := 1; bits <= maxBits; bits++ {
		totalBits := float64(bits) + 2*math.Log2(3) + float64(size)*float64(bits)
		fmt.Printf("  %4d  %7.1f%%  %7.1f%%  %7.1f%%  %8.1f\n",
			bits,
			100*float64(dirMatch[bits])/float64(total),
			100*float64(noiseMatch[bits])/float64(total),
			100*float64(combinedMatch[bits])/float64(total),
			totalBits)
	}
}

// PrintOreCharacterization generates and prints shape statistics for all
// overworld ore types. Useful for understanding what we're encoding.
func PrintOreCharacterization() {
	fmt.Println("=== Ore Shape Characterization (10000 samples each) ===")
	fmt.Println()
	fmt.Printf("%-20s %4s %8s %4s %4s %6s %6s %6s %5s\n",
		"Name", "Size", "MeanVox", "Min", "Max", "ExtX", "ExtY", "ExtZ", "Zero%")
	fmt.Println("----------------------------------------------------------------------")

	uniqueSizes := map[int]bool{}
	var estimates []BitsEstimate

	for _, ot := range OverworldOres {
		stats := CharacterizeOreType(ot, 10000, 42)
		fmt.Printf("%-20s %4d %8.1f %4d %4d %6.1f %6.1f %6.1f %5.1f\n",
			stats.Name, stats.Size, stats.MeanVoxels,
			stats.MinVoxels, stats.MaxVoxels,
			stats.MeanExtentX, stats.MeanExtentY, stats.MeanExtentZ,
			100.0*float64(stats.ZeroCount)/float64(stats.Samples))

		if !uniqueSizes[ot.Size] {
			uniqueSizes[ot.Size] = true
			est := EstimateBits(ot, stats.MeanVoxels)
			estimates = append(estimates, est)
		}
	}

	fmt.Println()
	fmt.Println("=== Parametric vs Raw Bit Cost Estimates ===")
	fmt.Println()
	fmt.Printf("%-20s %4s %8s %10s %8s %8s\n",
		"Name", "Size", "MeanVox", "Parametric", "Raw", "Ratio")
	fmt.Println("--------------------------------------------------------------")
	for _, e := range estimates {
		fmt.Printf("%-20s %4d %8.1f %10.1f %8.1f %8.3f\n",
			e.Name, e.Size, e.MeanVoxels, e.ParametricBits, e.RawBits, e.Savings)
	}

	// Quantization sensitivity: how many bits per parameter for exact voxel match?
	fmt.Println()
	fmt.Println("=== Quantization Sensitivity (500 samples each) ===")
	fmt.Println("  Dir%/Noise%/Both% = fraction of blobs with EXACT voxel match at that quantization.")
	fmt.Println("  TotalB = dir_bits + log2(3)*2 + size*noise_bits")
	fmt.Println()
	for _, size := range []int{64, 33, 20, 17, 12, 10, 9, 8, 7, 4, 3} {
		ot := OreType{Size: size}
		PrintQuantizationTable(ot, 500, 42)
		fmt.Println()
	}

	// Visual examples for representative sizes.
	fmt.Println()
	fmt.Println("=== Example Blob Shapes ===")
	vizRng := rand.New(rand.NewPCG(123, 0))
	for _, size := range []int{64, 33, 17, 9, 4} {
		ot := OreType{Name: fmt.Sprintf("size_%d", size), Size: size}
		fmt.Printf("\n--- Size %d ---\n", size)
		for ex := 0; ex < 3; ex++ {
			blob := GenerateOreBlob(ot, 0, 0, 0, vizRng)
			fmt.Printf("Example %d:\n", ex+1)
			PrintBlobSlices(blob)
		}
	}
}
