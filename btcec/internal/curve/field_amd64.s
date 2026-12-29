// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

//go:build amd64 && !purego

#include "textflag.h"

// Field multiplication and squaring with MULX/ADCX/ADOX. They compute the
// same 512-bit product t0..t7 as feMul in field.go and reduce it with the
// same steps, so the results agree limb for limb (TestFieldAsmMatchesGo).
//
// Registers: t0..t7 = R8 R9 R10 R11 R12 R13 CX DI; AX, BX scratch;
// DX multiplicand; SI = a, and for mul the b pointer lives in DI until the
// last row is loaded.

// REDUCE folds t4..t7 into t0..t3 (t += t[4..7]*K, then w*K, then the last
// carry) and stores t0..t3 to the result pointer at r+0(FP).
#define REDUCE \
	MOVQ $0x1000003D1, DX \
	XORL SI, SI \
	MULXQ R12, AX, BX \
	ADCXQ AX, R8 \
	ADOXQ BX, R9 \
	MULXQ R13, AX, BX \
	ADCXQ AX, R9 \
	ADOXQ BX, R10 \
	MULXQ CX, AX, BX \
	ADCXQ AX, R10 \
	ADOXQ BX, R11 \
	MULXQ DI, AX, BX \
	ADCXQ AX, R11 \
	ADOXQ SI, BX \
	ADCXQ SI, BX \
	MULXQ BX, AX, BX \
	ADDQ AX, R8 \
	ADCQ BX, R9 \
	ADCQ $0, R10 \
	ADCQ $0, R11 \
	SBBQ AX, AX \
	ANDQ DX, AX \
	ADDQ AX, R8 \
	ADCQ $0, R9 \
	ADCQ $0, R10 \
	ADCQ $0, R11 \
	MOVQ r+0(FP), SI \
	MOVQ R8, 0(SI) \
	MOVQ R9, 8(SI) \
	MOVQ R10, 16(SI) \
	MOVQ R11, 24(SI)

// func feMulADX(r, a, b *fe)
TEXT ·feMulADX(SB), NOSPLIT, $0-24
	CMPB ·hasADX(SB), $0
	JNE  adx
	JMP  ·feMul(SB)

adx:
	MOVQ a+8(FP), SI
	MOVQ b+16(FP), DI

	// Row 0: t0..t4 = b0*a.
	MOVQ 0(DI), DX
	MULXQ 0(SI), R8, R9
	MULXQ 8(SI), AX, R10
	ADDQ AX, R9
	MULXQ 16(SI), AX, R11
	ADCQ AX, R10
	MULXQ 24(SI), AX, R12
	ADCQ AX, R11
	ADCQ $0, R12

	// Row 1: t1..t5 += b1*a.
	MOVQ 8(DI), DX
	XORL R13, R13
	MULXQ 0(SI), AX, BX
	ADCXQ AX, R9
	ADOXQ BX, R10
	MULXQ 8(SI), AX, BX
	ADCXQ AX, R10
	ADOXQ BX, R11
	MULXQ 16(SI), AX, BX
	ADCXQ AX, R11
	ADOXQ BX, R12
	MULXQ 24(SI), AX, BX
	ADCXQ AX, R12
	ADOXQ R13, BX
	ADCXQ R13, BX
	MOVQ BX, R13

	// Row 2: t2..t6 += b2*a.
	MOVQ 16(DI), DX
	XORL CX, CX
	MULXQ 0(SI), AX, BX
	ADCXQ AX, R10
	ADOXQ BX, R11
	MULXQ 8(SI), AX, BX
	ADCXQ AX, R11
	ADOXQ BX, R12
	MULXQ 16(SI), AX, BX
	ADCXQ AX, R12
	ADOXQ BX, R13
	MULXQ 24(SI), AX, BX
	ADCXQ AX, R13
	ADOXQ CX, BX
	ADCXQ CX, BX
	MOVQ BX, CX

	// Row 3: t3..t7 += b3*a.
	MOVQ 24(DI), DX
	XORL DI, DI
	MULXQ 0(SI), AX, BX
	ADCXQ AX, R11
	ADOXQ BX, R12
	MULXQ 8(SI), AX, BX
	ADCXQ AX, R12
	ADOXQ BX, R13
	MULXQ 16(SI), AX, BX
	ADCXQ AX, R13
	ADOXQ BX, CX
	MULXQ 24(SI), AX, BX
	ADCXQ AX, CX
	ADOXQ DI, BX
	ADCXQ DI, BX
	MOVQ BX, DI

	REDUCE
	RET

// func feSqrADX(r, a *fe)
TEXT ·feSqrADX(SB), NOSPLIT, $0-16
	CMPB ·hasADX(SB), $0
	JNE  adx
	JMP  ·feSqr(SB)

adx:
	MOVQ a+8(FP), SI

	// Cross products a_i*a_j, i < j, into t1..t6.
	MOVQ 0(SI), DX
	MULXQ 8(SI), R9, R10
	MULXQ 16(SI), AX, R11
	ADDQ AX, R10
	MULXQ 24(SI), AX, R12
	ADCQ AX, R11
	ADCQ $0, R12

	MOVQ 8(SI), DX
	XORL R13, R13
	MULXQ 16(SI), AX, BX
	ADCXQ AX, R11
	ADOXQ BX, R12
	MULXQ 24(SI), AX, BX
	ADCXQ AX, R12
	ADOXQ R13, BX
	ADCXQ R13, BX
	MOVQ BX, R13

	MOVQ 16(SI), DX
	MULXQ 24(SI), AX, CX
	ADDQ AX, R13
	ADCQ $0, CX

	// Double: t1..t7 = 2*t1..t6.
	XORL DI, DI
	ADDQ R9, R9
	ADCQ R10, R10
	ADCQ R11, R11
	ADCQ R12, R12
	ADCQ R13, R13
	ADCQ CX, CX
	ADCQ $0, DI

	// Add the squares a_i^2 at t[2i], t[2i+1].
	MOVQ 0(SI), DX
	MULXQ DX, R8, BX
	ADDQ BX, R9
	MOVQ 8(SI), DX
	MULXQ DX, AX, BX
	ADCQ AX, R10
	ADCQ BX, R11
	MOVQ 16(SI), DX
	MULXQ DX, AX, BX
	ADCQ AX, R12
	ADCQ BX, R13
	MOVQ 24(SI), DX
	MULXQ DX, AX, BX
	ADCQ AX, CX
	ADCQ BX, DI

	REDUCE
	RET

// func cpuid(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)
TEXT ·cpuid(SB), NOSPLIT, $0-24
	MOVL eaxArg+0(FP), AX
	MOVL ecxArg+4(FP), CX
	CPUID
	MOVL AX, eax+8(FP)
	MOVL BX, ebx+12(FP)
	MOVL CX, ecx+16(FP)
	MOVL DX, edx+20(FP)
	RET
