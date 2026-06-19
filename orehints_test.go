package main

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

func TestSyntheticOreOracleRenderExactMatch(t *testing.T) {
	for _, tc := range syntheticOreEstimateCases() {
		t.Run(fmt.Sprintf("size_%d", tc.size), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(tc.size), 99))
			for i := 0; i < tc.samples; i++ {
				originX := 128 + i%7
				originY := 64 + i%5
				originZ := 128 + i%11
				blob := GenerateOreBlob(OreType{Size: tc.size}, originX, originY, originZ, rng)
				want := syntheticOreVoxels(blob, originX, originY, originZ)
				got := RenderFittedBlob(FittedOreParams{
					OriginX: float64(originX),
					OriginY: float64(originY),
					OriginZ: float64(originZ),
					Dir:     blob.Dir,
					YOff0:   blob.YOff0,
					YOff1:   blob.YOff1,
					Noise:   blob.Noise,
				}, tc.size)
				if !sameVoxelSet(want, got) {
					t.Fatalf("oracle render mismatch sample=%d want=%d got=%d jaccard=%.6f",
						i, len(want), len(got), syntheticJaccard(want, got))
				}
			}
		})
	}
}

func TestSyntheticOreParamEstimationExactMatch(t *testing.T) {
	for _, tc := range syntheticOreEstimateCases() {
		t.Run(fmt.Sprintf("size_%d", tc.size), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(tc.size), 12345))
			matches := 0
			bestJaccard := 0.0
			worstJaccard := 1.0
			loggedMiss := false

			for i := 0; i < tc.samples; i++ {
				originX := 128 + i%7
				originY := 64 + i%5
				originZ := 128 + i%11
				blob := GenerateOreBlob(OreType{Size: tc.size}, originX, originY, originZ, rng)
				want := syntheticOreVoxels(blob, originX, originY, originZ)
				fit := FitOreBlobRefined(want, tc.size)
				got := RenderFittedBlob(fit, tc.size)

				j := syntheticJaccard(want, got)
				if j > bestJaccard {
					bestJaccard = j
				}
				if j < worstJaccard {
					worstJaccard = j
				}
				if sameVoxelSet(want, got) {
					matches++
					continue
				}

				if !loggedMiss {
					trueFrame := FittedOreParams{
						OriginX: float64(originX),
						OriginY: float64(originY),
						OriginZ: float64(originZ),
						Dir:     blob.Dir,
						YOff0:   blob.YOff0,
						YOff1:   blob.YOff1,
					}
					trueFrame.Noise = estimateOreNoiseForFrame(want, tc.size, trueFrame)
					trueFrameGot := RenderFittedBlob(trueFrame, tc.size)
					trueSafeFrame := trueFrame
					trueSafeFrame.Noise = estimateOreSafeMaxNoiseForFrame(want, tc.size, trueSafeFrame)
					trueSafeFrameGot := RenderFittedBlob(trueSafeFrame, tc.size)
					t.Logf("first miss size=%d sample=%d want=%d got=%d jaccard=%.6f true_frame_est_jaccard=%.6f true_frame_safe_jaccard=%.6f true={Origin:%d,%d,%d Dir:%.6f Y:%d,%d} fit={Origin:%.3f,%.3f,%.3f Dir:%.6f Y:%d,%d}",
						tc.size, i, len(want), len(got), j, syntheticJaccard(want, trueFrameGot), syntheticJaccard(want, trueSafeFrameGot), originX, originY, originZ, blob.Dir, blob.YOff0, blob.YOff1, fit.OriginX, fit.OriginY, fit.OriginZ, fit.Dir, fit.YOff0, fit.YOff1)
					loggedMiss = true
				}
			}

			if matches != tc.samples {
				t.Fatalf("synthetic ore param estimation exact matches=%d/%d best_jaccard=%.6f worst_jaccard=%.6f",
					matches, tc.samples, bestJaccard, worstJaccard)
			}
		})
	}
}

func syntheticOreEstimateCases() []struct {
	size, samples int
} {
	return []struct {
		size, samples int
	}{
		{size: 64, samples: 5},
		{size: 33, samples: 25},
		{size: 20, samples: 10},
		{size: 17, samples: 10},
		{size: 12, samples: 10},
		{size: 10, samples: 10},
		{size: 9, samples: 10},
		{size: 8, samples: 10},
		{size: 7, samples: 10},
		{size: 4, samples: 10},
		{size: 3, samples: 10},
	}
}

func TestRefineOreParamRecordImprovesOrKeepsFit(t *testing.T) {
	rng := rand.New(rand.NewPCG(1234, 5678))
	improved := 0

	for i := 0; i < 50; i++ {
		blob := GenerateOreBlob(OreType{Size: 33}, 128, 64, 128, rng)
		actual := make([]oreHintVoxel, len(blob.Voxels))
		voxels := make([][3]int, len(blob.Voxels))
		for j, v := range blob.Voxels {
			x := v[0] + 128
			y := v[1] + 64
			z := v[2] + 128
			actual[j] = oreHintVoxel{x: x, y: y, z: z, atom: 1}
			voxels[j] = [3]int{x, y, z}
		}

		initial := quantizeOreFit(1, 33, FitOreBlob(voxels, 33))
		refined := refineOreParamRecord(actual, initial)
		before := oreParamJaccard(actual, renderOreParamRecord(initial))
		after := oreParamJaccard(actual, renderOreParamRecord(refined))
		if after < before {
			t.Fatalf("refinement worsened fit on sample %d: before=%f after=%f", i, before, after)
		}
		if after > before {
			improved++
		}
	}

	if improved == 0 {
		t.Fatal("refinement did not improve any generated ore body")
	}
}

func syntheticOreVoxels(blob OreBlob, originX, originY, originZ int) [][3]int {
	voxels := make([][3]int, len(blob.Voxels))
	for i, v := range blob.Voxels {
		voxels[i] = [3]int{v[0] + originX, v[1] + originY, v[2] + originZ}
	}
	return voxels
}

func syntheticOreHintVoxels(voxels [][3]int, atom uint16) []oreHintVoxel {
	out := make([]oreHintVoxel, len(voxels))
	for i, v := range voxels {
		out[i] = oreHintVoxel{x: v[0], y: v[1], z: v[2], atom: atom}
	}
	return out
}

func sameVoxelSet(a, b [][3]int) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[[3]int]bool, len(a))
	for _, v := range a {
		set[v] = true
	}
	for _, v := range b {
		if !set[v] {
			return false
		}
	}
	return true
}

func syntheticJaccard(a, b [][3]int) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	set := make(map[[3]int]bool, len(a))
	for _, v := range a {
		set[v] = true
	}
	inter := 0
	seen := make(map[[3]int]bool, len(b))
	for _, v := range b {
		if seen[v] {
			continue
		}
		seen[v] = true
		if set[v] {
			inter++
		}
	}
	union := len(set) + len(seen) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
