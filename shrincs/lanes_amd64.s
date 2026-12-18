//go:build !purego

#include "go_asm.h"
#include "textflag.h"

// The SHA-256 round constants, four to a vector.
DATA roundK<>+0x00(SB)/8, $0x71374491428a2f98
DATA roundK<>+0x08(SB)/8, $0xe9b5dba5b5c0fbcf
DATA roundK<>+0x10(SB)/8, $0x59f111f13956c25b
DATA roundK<>+0x18(SB)/8, $0xab1c5ed5923f82a4
DATA roundK<>+0x20(SB)/8, $0x12835b01d807aa98
DATA roundK<>+0x28(SB)/8, $0x550c7dc3243185be
DATA roundK<>+0x30(SB)/8, $0x80deb1fe72be5d74
DATA roundK<>+0x38(SB)/8, $0xc19bf1749bdc06a7
DATA roundK<>+0x40(SB)/8, $0xefbe4786e49b69c1
DATA roundK<>+0x48(SB)/8, $0x240ca1cc0fc19dc6
DATA roundK<>+0x50(SB)/8, $0x4a7484aa2de92c6f
DATA roundK<>+0x58(SB)/8, $0x76f988da5cb0a9dc
DATA roundK<>+0x60(SB)/8, $0xa831c66d983e5152
DATA roundK<>+0x68(SB)/8, $0xbf597fc7b00327c8
DATA roundK<>+0x70(SB)/8, $0xd5a79147c6e00bf3
DATA roundK<>+0x78(SB)/8, $0x1429296706ca6351
DATA roundK<>+0x80(SB)/8, $0x2e1b213827b70a85
DATA roundK<>+0x88(SB)/8, $0x53380d134d2c6dfc
DATA roundK<>+0x90(SB)/8, $0x766a0abb650a7354
DATA roundK<>+0x98(SB)/8, $0x92722c8581c2c92e
DATA roundK<>+0xa0(SB)/8, $0xa81a664ba2bfe8a1
DATA roundK<>+0xa8(SB)/8, $0xc76c51a3c24b8b70
DATA roundK<>+0xb0(SB)/8, $0xd6990624d192e819
DATA roundK<>+0xb8(SB)/8, $0x106aa070f40e3585
DATA roundK<>+0xc0(SB)/8, $0x1e376c0819a4c116
DATA roundK<>+0xc8(SB)/8, $0x34b0bcb52748774c
DATA roundK<>+0xd0(SB)/8, $0x4ed8aa4a391c0cb3
DATA roundK<>+0xd8(SB)/8, $0x682e6ff35b9cca4f
DATA roundK<>+0xe0(SB)/8, $0x78a5636f748f82ee
DATA roundK<>+0xe8(SB)/8, $0x8cc7020884c87814
DATA roundK<>+0xf0(SB)/8, $0xa4506ceb90befffa
DATA roundK<>+0xf8(SB)/8, $0xc67178f2bef9a3f7
GLOBL roundK<>(SB), NOPTR|RODATA, $256

// flipMask reverses the bytes of each 32-bit word, turning the big-endian
// words of a block into the native order the SHA instructions take.
DATA flipMask<>+0x00(SB)/8, $0x0405060700010203
DATA flipMask<>+0x08(SB)/8, $0x0c0d0e0f08090a0b
GLOBL flipMask<>(SB), NOPTR|RODATA, $16

// SHA-NI keeps the state in two vectors, ABEF and CDGH, rather than abcd and
// efgh. Register use while a pair of lanes is compressed:
//
//	X0		the message words plus round constants of two rounds,
//			which SHA256RNDS2 always reads from X0
//	X1, X2		ABEF and CDGH of the first lane
//	X3 to X6	its 16-word message window
//	X7, X8		ABEF and CDGH of the second lane
//	X9 to X12	its message window
//	X13		scratch
//	X14		flipMask
//
// The stack frame holds what the two pairs share:
//
//	0(SP)		ABEF of the given state, added back at the end
//	16(SP)		CDGH of the given state
//	32(SP)		ABEF after the four rounds all lanes share
//	48(SP)		CDGH after those rounds
//	64(SP)		the first four message words, which all lanes share

// ROUNDS does four rounds on the message words w, with the constants at
// koff(AX).
#define ROUNDS(w, abef, cdgh, koff) \
	MOVO	w, X0 \
	PADDD	koff(AX), X0 \
	SHA256RNDS2	X0, abef, cdgh \
	PSHUFD	$0x0e, X0, X0 \
	SHA256RNDS2	X0, cdgh, abef

// SCHED replaces the oldest four words of the window, w0, with the next four
// of the message schedule. X13 holds W[t-7..t-4] on the way.
#define SCHED(w0, w1, w2, w3) \
	SHA256MSG1	w1, w0 \
	MOVO	w3, X13 \
	PALIGNR	$4, w2, X13 \
	PADDD	X13, w0 \
	SHA256MSG2	w3, w0

// STEP does four rounds of both lanes, on the window vectors numbered i (the
// one holding the current words) and the three after it.
#define STEP(a0, a1, a2, a3, b0, b1, b2, b3, koff) \
	SCHED(a0, a1, a2, a3) \
	SCHED(b0, b1, b2, b3) \
	ROUNDS(a0, X1, X2, koff) \
	ROUNDS(b0, X7, X8, koff)

#define STEP0(koff) STEP(X3, X4, X5, X6, X9, X10, X11, X12, koff)
#define STEP1(koff) STEP(X4, X5, X6, X3, X10, X11, X12, X9, koff)
#define STEP2(koff) STEP(X5, X6, X3, X4, X11, X12, X9, X10, koff)
#define STEP3(koff) STEP(X6, X3, X4, X5, X12, X9, X10, X11, koff)

// LOAD reads the 48 bytes of a block that belong to one lane, at off(SI),
// and starts the lane from the shared words and the shared state.
#define LOAD(off, abef, cdgh, w0, w1, w2, w3) \
	MOVOU	64(SP), w0 \
	MOVOU	off(SI), w1 \
	MOVOU	off+16(SI), w2 \
	MOVOU	off+32(SI), w3 \
	PSHUFB	X14, w1 \
	PSHUFB	X14, w2 \
	PSHUFB	X14, w3 \
	MOVOU	32(SP), abef \
	MOVOU	48(SP), cdgh

// STORE adds the given state back into a lane, and writes a, b, c and d of
// the result to off(DI) as big-endian words.
#define STORE(off, abef, cdgh) \
	MOVOU	0(SP), X13 \
	PADDD	X13, abef \
	MOVOU	16(SP), X13 \
	PADDD	X13, cdgh \
	PSHUFD	$0x0b, abef, abef \
	PSHUFD	$0x0b, cdgh, cdgh \
	PUNPCKLQDQ	cdgh, abef \
	PSHUFB	X14, abef \
	MOVOU	abef, off(DI)

// func compress4(state *[8]uint32, l *lanes)
TEXT ·compress4(SB), NOSPLIT, $80-16
	MOVQ	state+0(FP), BX
	MOVQ	l+8(FP), SI
	LEAQ	roundK<>(SB), AX
	MOVOU	flipMask<>(SB), X14

	// Convert the state from abcd and efgh to ABEF and CDGH, as the
	// standard library does, and keep it for the end.
	MOVOU	0(BX), X1
	MOVOU	16(BX), X2
	PSHUFD	$0xb1, X1, X1
	PSHUFD	$0x1b, X2, X2
	MOVO	X1, X7
	PALIGNR	$8, X2, X1
	PBLENDW	$0xf0, X7, X2
	MOVOU	X1, 0(SP)
	MOVOU	X2, 16(SP)

	// The first four rounds use only the 16 bytes the lanes share, so they
	// are done once.
	MOVOU	lanes_head(SI), X3
	PSHUFB	X14, X3
	MOVOU	X3, 64(SP)
	ROUNDS(X3, X1, X2, 0)
	MOVOU	X1, 32(SP)
	MOVOU	X2, 48(SP)

	LEAQ	lanes_out(SI), DI
	LEAQ	lanes_tail(SI), SI
	MOVQ	$2, CX

pair:
	LOAD(0, X1, X2, X3, X4, X5, X6)
	LOAD(48, X7, X8, X9, X10, X11, X12)

	// Rounds 4 to 15 use the block as it is.
	ROUNDS(X4, X1, X2, 16)
	ROUNDS(X10, X7, X8, 16)
	ROUNDS(X5, X1, X2, 32)
	ROUNDS(X11, X7, X8, 32)
	ROUNDS(X6, X1, X2, 48)
	ROUNDS(X12, X7, X8, 48)

	// Rounds 16 to 63.
	STEP0(64)
	STEP1(80)
	STEP2(96)
	STEP3(112)
	STEP0(128)
	STEP1(144)
	STEP2(160)
	STEP3(176)
	STEP0(192)
	STEP1(208)
	STEP2(224)
	STEP3(240)

	STORE(0, X1, X2)
	STORE(16, X7, X8)

	ADDQ	$96, SI
	ADDQ	$32, DI
	DECQ	CX
	JNZ	pair

	RET

// func hasSHANI() bool
TEXT ·hasSHANI(SB), NOSPLIT, $0-1
	MOVB	$0, ret+0(FP)
	MOVL	$0, AX
	CPUID
	CMPL	AX, $7
	JCS	done
	MOVL	$7, AX
	MOVL	$0, CX
	CPUID
	BTL	$29, BX
	JCC	done
	MOVB	$1, ret+0(FP)

done:
	RET
