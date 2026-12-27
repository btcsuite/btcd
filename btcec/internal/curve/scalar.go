// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

import (
	"encoding/binary"
	"math/bits"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// Scalar is an integer modulo the group order n. Arithmetic is delegated to
// dcrd's ModNScalar; this file adds the GLV split and the signed-digit
// (wNAF) recoding that ecmult needs.
type Scalar = secp.ModNScalar

// limbs returns s as four little-endian 64-bit limbs.
func limbs(s *Scalar) [4]uint64 {
	b := s.Bytes()
	return [4]uint64{
		binary.BigEndian.Uint64(b[24:32]),
		binary.BigEndian.Uint64(b[16:24]),
		binary.BigEndian.Uint64(b[8:16]),
		binary.BigEndian.Uint64(b[0:8]),
	}
}

func scalarFromLimbs(l [4]uint64) Scalar {
	var b [32]byte
	binary.BigEndian.PutUint64(b[0:8], l[3])
	binary.BigEndian.PutUint64(b[8:16], l[2])
	binary.BigEndian.PutUint64(b[16:24], l[1])
	binary.BigEndian.PutUint64(b[24:32], l[0])
	var s Scalar
	s.SetBytes(&b)
	return s
}

// GLV constants from libsecp256k1's scalar_impl.h. TestGLVConstants
// re-derives each of them from n and lambda.
var (
	// lambda is a nontrivial cube root of 1 mod n: lambda*(x,y) =
	// (beta*x, y).
	lambda = scalarFromLimbs([4]uint64{
		0xdf02967c1b23bd72, 0x122e22ea20816678,
		0xa5261c028812645a, 0x5363ad4cc05c30e0,
	})

	minusB1 = scalarFromLimbs([4]uint64{
		0x6f547fa90abfe4c3, 0xe4437ed6010e8828, 0, 0,
	})
	minusB2 = scalarFromLimbs([4]uint64{
		0xd765cda83db1562c, 0x8a280ac50774346d,
		0xfffffffffffffffe, 0xffffffffffffffff,
	})
	g1 = [4]uint64{
		0xe893209a45dbb031, 0x3daa8a1471e8ca7f,
		0xe86c90e49284eb15, 0x3086d221a7d46bcd,
	}
	g2 = [4]uint64{
		0x1571b4ae8ac47f71, 0x221208ac9df506c6,
		0x6f547fa90abfe4c4, 0xe4437ed6010e8828,
	}
)

// mulShift384 returns round(k*g / 2^384) for 256-bit k and g.
func mulShift384(k, g *[4]uint64) [4]uint64 {
	var t [8]uint64
	for i := 0; i < 4; i++ {
		var carry uint64
		for j := 0; j < 4; j++ {
			hi, lo := bits.Mul64(k[i], g[j])
			var c uint64
			lo, c = bits.Add64(lo, t[i+j], 0)
			hi += c
			lo, c = bits.Add64(lo, carry, 0)
			hi += c
			t[i+j] = lo
			carry = hi
		}
		t[i+4] = carry
	}
	// Bits 384..511 plus the rounding bit 383.
	round := t[5] >> 63
	r0, c := bits.Add64(t[6], round, 0)
	r1, _ := bits.Add64(t[7], 0, c)
	return [4]uint64{r0, r1, 0, 0}
}

// splitLambda returns r1, r2 with r1 + r2*lambda = k (mod n), each either
// small or the negation of something small; see libsecp256k1's
// secp256k1_scalar_split_lambda for the bound (both |r1|, |r2| < 2^128).
// The bound is enforced again by wnaf, which refuses digits past bit 129.
func splitLambda(k *Scalar) (r1, r2 Scalar) {
	kl := limbs(k)
	c1 := scalarFromLimbs(mulShift384(&kl, &g1))
	c2 := scalarFromLimbs(mulShift384(&kl, &g2))
	c1.Mul(&minusB1)
	c2.Mul(&minusB2)
	r2.Add2(&c1, &c2)
	r1.Mul2(&r2, &lambda).Negate().Add(k)
	return r1, r2
}

// wnafLen is the number of signed digits produced for a 129-bit value.
const wnafLen = 129

// wnaf writes the width-w non-adjacent form of s into out, treating s as
// negative (and negating it) when its top bit is set, and returns the
// number of digits used. Every nonzero digit is odd with absolute value
// below 2^(w-1). ok is false if the value (after the sign adjustment) does
// not fit in wnafLen bits; callers then fall back to the reference code.
// This is a port of secp256k1_ecmult_wnaf.
func wnaf(out *[wnafLen]int32, s Scalar, w uint) (n int, ok bool) {
	*out = [wnafLen]int32{}
	sign := int32(1)
	if s.IsOverHalfOrder() {
		s.Negate()
		sign = -1
	}
	l := limbs(&s)
	if l[3] != 0 || l[2]>>(wnafLen-128) != 0 {
		return 0, false
	}
	getBits := func(bit, count uint) uint32 {
		v := l[bit/64] >> (bit % 64)
		if bit%64+count > 64 && bit/64 < 3 {
			v |= l[bit/64+1] << (64 - bit%64)
		}
		return uint32(v & (1<<count - 1))
	}

	lastSet := -1
	carry := uint32(0)
	for bit := uint(0); bit < wnafLen; {
		if getBits(bit, 1) == carry {
			bit++
			continue
		}
		now := w
		if now > wnafLen-bit {
			now = wnafLen - bit
		}
		word := int32(getBits(bit, now) + carry)
		carry = uint32(word>>(w-1)) & 1
		word -= int32(carry << w)
		out[bit] = sign * word
		lastSet = int(bit)
		bit += now
	}
	if carry != 0 {
		return 0, false
	}
	return lastSet + 1, true
}
