#include "textflag.h"

// func allZeroU16SIMD(s []uint16) bool
TEXT ·allZeroU16SIMD(SB), NOSPLIT, $0-32
	MOVQ s_base+0(FP), SI
	MOVQ s_len+8(FP), CX
	SHLQ $1, CX
	PXOR X0, X0

loop16:
	CMPQ CX, $16
	JB tail8
	MOVOU (SI), X1
	POR X1, X0
	ADDQ $16, SI
	SUBQ $16, CX
	JMP loop16

tail8:
	PXOR X1, X1
	PCMPEQB X1, X0
	PMOVMSKB X0, AX
	CMPQ AX, $0xffff
	JNE false

	CMPQ CX, $8
	JB tail4
	MOVQ (SI), AX
	TESTQ AX, AX
	JNE false
	ADDQ $8, SI
	SUBQ $8, CX

tail4:
	CMPQ CX, $4
	JB tail2
	MOVL (SI), AX
	TESTL AX, AX
	JNE false
	ADDQ $4, SI
	SUBQ $4, CX

tail2:
	CMPQ CX, $2
	JB true
	MOVW (SI), AX
	TESTW AX, AX
	JNE false

true:
	MOVB $1, ret+24(FP)
	RET

false:
	MOVB $0, ret+24(FP)
	RET

// func prefetchT0(p unsafe.Pointer)
// Issues a PREFETCHT0 (prefetch into all cache levels) for the address p. Used
// by the anvil encoder to fetch a future voxel's context arrays one iteration
// ahead, hiding the random-access miss into the context store.
TEXT ·prefetchT0(SB), NOSPLIT, $0-8
	MOVQ p+0(FP), AX
	PREFETCHT0 (AX)
	RET

// func causalNeighborsAirSIMD(reconstructedRegion []uint16, baseX, baseY, baseZ int) bool
TEXT ·causalNeighborsAirSIMD(SB), NOSPLIT, $0-56
	MOVQ reconstructedRegion_base+0(FP), R8
	MOVQ baseX+24(FP), R9
	MOVQ baseY+32(FP), R10
	MOVQ baseZ+40(FP), R11

	// West face: x = baseX-1, 16 rows of 16 uint16 values spaced by z stride.
	CMPQ R9, $0
	JE north
	MOVQ R10, AX
	SHLQ $19, AX
	MOVQ R11, BX
	SHLQ $10, BX
	ADDQ BX, AX
	MOVQ R9, BX
	DECQ BX
	SHLQ $1, BX
	ADDQ BX, AX
	LEAQ (R8)(AX*1), SI
	MOVQ $16, CX
westY:
	MOVQ SI, DX
	MOVQ $16, BX
westZ:
	MOVW (DX), AX
	TESTW AX, AX
	JNE simdFalse
	ADDQ $1024, DX
	DECQ BX
	JNE westZ
	ADDQ $524288, SI
	DECQ CX
	JNE westY

north:
	// North face: z = baseZ-1, 16 contiguous uint16 values per y row.
	CMPQ R11, $0
	JE down
	MOVQ R10, AX
	SHLQ $19, AX
	MOVQ R11, BX
	DECQ BX
	SHLQ $10, BX
	ADDQ BX, AX
	MOVQ R9, BX
	SHLQ $1, BX
	ADDQ BX, AX
	LEAQ (R8)(AX*1), SI
	PXOR X0, X0
	MOVQ $16, CX
northY:
	MOVOU (SI), X1
	POR X1, X0
	MOVOU 16(SI), X1
	POR X1, X0
	ADDQ $524288, SI
	DECQ CX
	JNE northY
	PXOR X1, X1
	PCMPEQB X1, X0
	PMOVMSKB X0, AX
	CMPQ AX, $0xffff
	JNE simdFalse

down:
	// Down face: y = baseY-1, 16 contiguous uint16 values per z row.
	CMPQ R10, $0
	JE simdTrue
	MOVQ R10, AX
	DECQ AX
	SHLQ $19, AX
	MOVQ R11, BX
	SHLQ $10, BX
	ADDQ BX, AX
	MOVQ R9, BX
	SHLQ $1, BX
	ADDQ BX, AX
	LEAQ (R8)(AX*1), SI
	PXOR X0, X0
	MOVQ $16, CX
downZ:
	MOVOU (SI), X1
	POR X1, X0
	MOVOU 16(SI), X1
	POR X1, X0
	ADDQ $1024, SI
	DECQ CX
	JNE downZ
	PXOR X1, X1
	PCMPEQB X1, X0
	PMOVMSKB X0, AX
	CMPQ AX, $0xffff
	JNE simdFalse

simdTrue:
	MOVB $1, ret+48(FP)
	RET

simdFalse:
	MOVB $0, ret+48(FP)
	RET
