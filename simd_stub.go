//go:build !amd64

package main

import "unsafe"

func prefetchT0(p unsafe.Pointer) { _ = p }

func allZeroU16SIMD(s []uint16) bool {
	for _, v := range s {
		if v != 0 {
			return false
		}
	}
	return true
}

func causalNeighborsAirSIMD(reconstructedRegion []uint16, baseX, baseY, baseZ int) bool {
	if baseX > 0 {
		rx := baseX - 1
		for dy := range 16 {
			ry := baseY + dy
			base := ry*262144 + baseZ*512 + rx
			for dz := range 16 {
				if reconstructedRegion[base+dz*512] != 0 {
					return false
				}
			}
		}
	}
	if baseZ > 0 {
		rz := baseZ - 1
		for dy := range 16 {
			ry := baseY + dy
			base := ry*262144 + rz*512 + baseX
			for dx := range 16 {
				if reconstructedRegion[base+dx] != 0 {
					return false
				}
			}
		}
	}
	if baseY > 0 {
		ry := baseY - 1
		for dz := range 16 {
			rz := baseZ + dz
			base := ry*262144 + rz*512 + baseX
			for dx := range 16 {
				if reconstructedRegion[base+dx] != 0 {
					return false
				}
			}
		}
	}
	return true
}
