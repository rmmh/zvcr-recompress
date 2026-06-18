package main

// allZeroU16SIMD reports whether every uint16 in s is zero.
func allZeroU16SIMD(s []uint16) bool

// causalNeighborsAirSIMD reports whether the west, north, and down causal
// neighbor planes for a 16x16x16 section are all zero.
func causalNeighborsAirSIMD(reconstructedRegion []uint16, baseX, baseY, baseZ int) bool
