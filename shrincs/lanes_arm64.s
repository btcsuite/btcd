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

// Register use. Lane i holds its 16-word message window in four vectors
// from V(6i), then its state in the next two: abcd in V(6i+4) and efgh in
// V(6i+5).
//
//	V24, V25	the state after the four rounds all lanes share
//	V26		the first 16 bytes of the block, which they also share
//	V28		the round constants of the current four rounds
//	V29		abcd of the state compress4 was given
//	V30, V31	scratch

// LOAD reads the 48 bytes of a block that belong to one lane, and starts the
// lane from the shared words and the shared state.
#define LOAD(w0, w1, w2, w3, abcd, efgh) \
	VLD1.P	48(R1), [w1.B16, w2.B16, w3.B16] \
	VMOV	V26.B16, w0.B16 \
	VREV32	w1.B16, w1.B16 \
	VREV32	w2.B16, w2.B16 \
	VREV32	w3.B16, w3.B16 \
	VMOV	V24.B16, abcd.B16 \
	VMOV	V25.B16, efgh.B16

// SCHED replaces the oldest four words of the window, w0, with the next four
// of the message schedule.
#define SCHED(w0, w1, w2, w3) \
	SHA256SU0	w1.S4, w0.S4 \
	SHA256SU1	w3.S4, w2.S4, w0.S4

// ROUNDS does four rounds on the message words w.
#define ROUNDS(w, abcd, efgh) \
	VADD	V28.S4, w.S4, V30.S4 \
	VMOV	abcd.B16, V31.B16 \
	SHA256H	V30.S4, efgh, abcd \
	SHA256H2	V30.S4, V31, efgh

// LAST does the last four rounds, leaving out the half of the state that is
// not part of the truncated digest, and stores the digest.
#define LAST(w, abcd, efgh) \
	VADD	V28.S4, w.S4, V30.S4 \
	SHA256H	V30.S4, efgh, abcd \
	VADD	V29.S4, abcd.S4, abcd.S4 \
	VREV32	abcd.B16, abcd.B16 \
	VST1.P	[abcd.B16], 16(R3)

// NEXTK loads the constants of the next four rounds.
#define NEXTK VLD1.P 16(R2), [V28.S4]

// The macros below apply one step to all four lanes. The suffix says which
// vector of each window holds the oldest words: it moves on by one every four
// rounds and is back at the first after sixteen.
#define SCHED4_0 \
	SCHED(V0, V1, V2, V3) \
	SCHED(V6, V7, V8, V9) \
	SCHED(V12, V13, V14, V15) \
	SCHED(V18, V19, V20, V21)

#define SCHED4_1 \
	SCHED(V1, V2, V3, V0) \
	SCHED(V7, V8, V9, V6) \
	SCHED(V13, V14, V15, V12) \
	SCHED(V19, V20, V21, V18)

#define SCHED4_2 \
	SCHED(V2, V3, V0, V1) \
	SCHED(V8, V9, V6, V7) \
	SCHED(V14, V15, V12, V13) \
	SCHED(V20, V21, V18, V19)

#define SCHED4_3 \
	SCHED(V3, V0, V1, V2) \
	SCHED(V9, V6, V7, V8) \
	SCHED(V15, V12, V13, V14) \
	SCHED(V21, V18, V19, V20)

#define ROUNDS4_0 \
	NEXTK \
	ROUNDS(V0, V4, V5) \
	ROUNDS(V6, V10, V11) \
	ROUNDS(V12, V16, V17) \
	ROUNDS(V18, V22, V23)

#define ROUNDS4_1 \
	NEXTK \
	ROUNDS(V1, V4, V5) \
	ROUNDS(V7, V10, V11) \
	ROUNDS(V13, V16, V17) \
	ROUNDS(V19, V22, V23)

#define ROUNDS4_2 \
	NEXTK \
	ROUNDS(V2, V4, V5) \
	ROUNDS(V8, V10, V11) \
	ROUNDS(V14, V16, V17) \
	ROUNDS(V20, V22, V23)

#define ROUNDS4_3 \
	NEXTK \
	ROUNDS(V3, V4, V5) \
	ROUNDS(V9, V10, V11) \
	ROUNDS(V15, V16, V17) \
	ROUNDS(V21, V22, V23)

// func compress4(state *[8]uint32, l *lanes)
TEXT ·compress4(SB), NOSPLIT, $0-16
	MOVD	state+0(FP), R0
	MOVD	l+8(FP), R1
	MOVD	$roundK<>(SB), R2
	ADD	$lanes_out, R1, R3

	// The first four rounds use only the 16 bytes the lanes share, so they
	// are done once.
	VLD1	(R0), [V24.S4, V25.S4]
	VMOV	V24.B16, V29.B16
	VLD1.P	16(R1), [V26.B16]
	VREV32	V26.B16, V26.B16
	NEXTK
	ROUNDS(V26, V24, V25)

	LOAD(V0, V1, V2, V3, V4, V5)
	LOAD(V6, V7, V8, V9, V10, V11)
	LOAD(V12, V13, V14, V15, V16, V17)
	LOAD(V18, V19, V20, V21, V22, V23)

	// Rounds 4 to 15 use the block as it is.
	ROUNDS4_1
	ROUNDS4_2
	ROUNDS4_3

	// Rounds 16 to 59.
	SCHED4_0
	ROUNDS4_0
	SCHED4_1
	ROUNDS4_1
	SCHED4_2
	ROUNDS4_2
	SCHED4_3
	ROUNDS4_3
	SCHED4_0
	ROUNDS4_0
	SCHED4_1
	ROUNDS4_1
	SCHED4_2
	ROUNDS4_2
	SCHED4_3
	ROUNDS4_3
	SCHED4_0
	ROUNDS4_0
	SCHED4_1
	ROUNDS4_1
	SCHED4_2
	ROUNDS4_2

	// Rounds 60 to 63.
	SCHED4_3
	NEXTK
	LAST(V3, V4, V5)
	LAST(V9, V10, V11)
	LAST(V15, V16, V17)
	LAST(V21, V22, V23)

	RET
