// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

import (
	"encoding/binary"
	"math/bits"
)

// fe is an element of the secp256k1 base field GF(p), p = 2^256 - K with
// K = 2^32 + 977, held as four little-endian 64-bit limbs:
//
//	value = n[0] + n[1]*2^64 + n[2]*2^128 + n[3]*2^192
//
// The limbs of a result are computed in variables and stored one by one. A local
// array that is then copied as a whole would cost more than the arithmetic: the
// compiler copies with 16-byte loads, and those have to wait until the two 8-byte
// stores that they cover have left the store buffer.
//
// Every function keeps value < 2^256, but not necessarily < p; a value is
// normalized when it is < p, which equality, parity and encoding need.
// Since 2^256 = K (mod p), carries out of the top limb are folded back in
// as multiples of K.
//
// The multiplication is the one step that needs real care. feMul below is
// the reference, and verify/fieldcheck.py proves from its source lines that
// no step overflows and that its output is a*b mod p for all inputs, and
// with Z3 that the final carry it drops is always zero. The proof is about
// this Go code only. On amd64 an assembly version using MULX/ADCX/ADOX
// computes the same steps; it is not proved, but tested against feMul limb
// for limb.
//
// The type is only used for signature verification on public data, so no
// function here is constant time.
type fe struct {
	n [4]uint64
}

const (
	// feK = 2^256 mod p.
	feK = 0x1000003D1

	feP0 = 0xFFFFFFFEFFFFFC2F
	feP1 = 0xFFFFFFFFFFFFFFFF
)

// setInt sets r to the small integer v.
func (r *fe) setInt(v uint64) *fe {
	*r = fe{n: [4]uint64{v, 0, 0, 0}}
	return r
}

// setB32 sets r from a 32-byte big-endian encoding and reports whether the
// encoded integer was >= p (r then holds it unreduced, which is still a
// valid representation; callers that need canonical input reject it).
func (r *fe) setB32(b *[32]byte) (overflow bool) {
	r.n[3] = binary.BigEndian.Uint64(b[0:8])
	r.n[2] = binary.BigEndian.Uint64(b[8:16])
	r.n[1] = binary.BigEndian.Uint64(b[16:24])
	r.n[0] = binary.BigEndian.Uint64(b[24:32])
	return r.geP()
}

// putB32 writes the 32-byte big-endian encoding of the normalized r.
func (r *fe) putB32(b *[32]byte) {
	binary.BigEndian.PutUint64(b[0:8], r.n[3])
	binary.BigEndian.PutUint64(b[8:16], r.n[2])
	binary.BigEndian.PutUint64(b[16:24], r.n[1])
	binary.BigEndian.PutUint64(b[24:32], r.n[0])
}

// geP reports whether the value is >= p.
func (r *fe) geP() bool {
	return r.n[3] == feP1 && r.n[2] == feP1 && r.n[1] == feP1 &&
		r.n[0] >= feP0
}

// normalize reduces r below p. Since r < 2^256 < 2p, one subtraction is
// enough.
func (r *fe) normalize() *fe {
	if r.geP() {
		var b uint64
		r.n[0], b = bits.Sub64(r.n[0], feP0, 0)
		r.n[1], b = bits.Sub64(r.n[1], feP1, b)
		r.n[2], b = bits.Sub64(r.n[2], feP1, b)
		r.n[3], _ = bits.Sub64(r.n[3], feP1, b)
	}
	return r
}

// normalizeWeak is a no-op in this representation; it is kept so the point
// formulas read as in libsecp256k1.
func (r *fe) normalizeWeak() *fe {
	return r
}

// normalizesToZero reports whether r is 0 mod p, i.e. r is 0 or p.
func (r *fe) normalizesToZero() bool {
	n := &r.n
	if n[0]|n[1]|n[2]|n[3] == 0 {
		return true
	}
	return n[0] == feP0 && n[1] == feP1 && n[2] == feP1 && n[3] == feP1
}

// isZero reports whether the normalized r is zero.
func (r *fe) isZero() bool {
	return r.n[0]|r.n[1]|r.n[2]|r.n[3] == 0
}

// isOdd reports whether the normalized r is odd.
func (r *fe) isOdd() bool {
	return r.n[0]&1 == 1
}

// equal reports whether the normalized a and b are equal.
func (a *fe) equal(b *fe) bool {
	return a.n == b.n
}

// equalVar reports whether a and b are congruent modulo p.
func (a *fe) equalVar(b *fe) bool {
	x, y := *a, *b
	x.normalize()
	y.normalize()
	return x.n == y.n
}

// fold adds c*K to the four limbs t, where c is the carry out of t[3], 0 or 1 (so
// the exact value was t + c*2^256), and returns the result below 2^256. When that
// carries again, t was at least 2^256 - K and wrapped to below K, so the second
// addition of K cannot carry.
//
// For the values that occur, the first addition practically never carries out of
// the lowest limb, so the rest is behind a branch.
func fold(t *[4]uint64, c uint64) {
	// BEGIN CHECKED fold
	t[0], c = bits.Add64(t[0], -c&feK, 0)
	if c != 0 {
		t[1], c = bits.Add64(t[1], 0, c)
		t[2], c = bits.Add64(t[2], 0, c)
		t[3], c = bits.Add64(t[3], 0, c)
		t[0] += -c & feK
	}
	// END CHECKED
}

// add sets r = r + a.
func (r *fe) add(a *fe) *fe {
	var c uint64
	r.n[0], c = bits.Add64(r.n[0], a.n[0], 0)
	r.n[1], c = bits.Add64(r.n[1], a.n[1], c)
	r.n[2], c = bits.Add64(r.n[2], a.n[2], c)
	r.n[3], c = bits.Add64(r.n[3], a.n[3], c)
	fold(&r.n, c)
	return r
}

// sub sets r = a - b mod p. r may alias a or b. A borrow stands for -2^256, which
// is -K mod p. Taking K off borrows again only from a value below K, and what that
// gives is so close to 2^256 that taking off another K can't borrow.
func (r *fe) sub(a, b *fe) *fe {
	var t0, t1, t2, t3, c uint64
	// BEGIN CHECKED sub
	t0, c = bits.Sub64(a.n[0], b.n[0], 0)
	t1, c = bits.Sub64(a.n[1], b.n[1], c)
	t2, c = bits.Sub64(a.n[2], b.n[2], c)
	t3, c = bits.Sub64(a.n[3], b.n[3], c)
	t0, c = bits.Sub64(t0, -c&feK, 0)
	if c != 0 {
		t1, c = bits.Sub64(t1, 0, c)
		t2, c = bits.Sub64(t2, 0, c)
		t3, c = bits.Sub64(t3, 0, c)
		t0 -= -c & feK
	}
	r.n[0] = t0
	r.n[1] = t1
	r.n[2] = t2
	r.n[3] = t3
	// END CHECKED
	return r
}

// mulInt sets r = r * k for a small k (k < 2^31).
func (r *fe) mulInt(k uint64) *fe {
	var t0, t1, t2, t3, c, hi, lo, h uint64
	h, t0 = bits.Mul64(r.n[0], k)
	hi, lo = bits.Mul64(r.n[1], k)
	t1, c = bits.Add64(lo, h, 0)
	h = hi
	hi, lo = bits.Mul64(r.n[2], k)
	t2, c = bits.Add64(lo, h, c)
	h = hi
	hi, lo = bits.Mul64(r.n[3], k)
	t3, c = bits.Add64(lo, h, c)
	top := hi + c // < k

	// top*K < 2^64: add it with carry, then fold the carry.
	t0, c = bits.Add64(t0, top*feK, 0)
	t1, c = bits.Add64(t1, 0, c)
	t2, c = bits.Add64(t2, 0, c)
	t3, c = bits.Add64(t3, 0, c)
	r.n[0], r.n[1], r.n[2], r.n[3] = t0, t1, t2, t3
	fold(&r.n, c)
	return r
}

// negate sets r = -a mod p. The magnitude argument of the libsecp256k1 API
// is not needed in this representation and is ignored.
func (r *fe) negate(a *fe, _ uint64) *fe {
	var t0, t1, t2, t3, b uint64
	t0, b = bits.Sub64(feP0, a.n[0], 0)
	t1, b = bits.Sub64(feP1, a.n[1], b)
	t2, b = bits.Sub64(feP1, a.n[2], b)
	t3, b = bits.Sub64(feP1, a.n[3], b)
	if b != 0 {
		// a > p, so p - a wrapped; 2p - a = (p - a) + p is in (0, p).
		var c uint64
		t0, c = bits.Add64(t0, feP0, 0)
		t1, c = bits.Add64(t1, feP1, c)
		t2, c = bits.Add64(t2, feP1, c)
		t3, _ = bits.Add64(t3, feP1, c)
	}
	r.n[0], r.n[1], r.n[2], r.n[3] = t0, t1, t2, t3
	return r
}

// half sets r = a/2 mod p. An odd a becomes even by adding p. Half of all values
// are odd, so a branch would be predicted badly.
func (r *fe) half(a *fe) *fe {
	var t0, t1, t2, t3, c, odd uint64
	// BEGIN CHECKED half
	odd = -(a.n[0] & 1)
	t0, c = bits.Add64(a.n[0], odd&feP0, 0)
	t1, c = bits.Add64(a.n[1], odd, c)
	t2, c = bits.Add64(a.n[2], odd, c)
	t3, c = bits.Add64(a.n[3], odd, c)
	r.n[0] = t0>>1 | t1<<63
	r.n[1] = t1>>1 | t2<<63
	r.n[2] = t2>>1 | t3<<63
	r.n[3] = t3>>1 | c<<63
	// END CHECKED
	return r
}

// feMul sets r = a*b mod p (r < 2^256). r may alias a or b.
//
// The lines between the CHECKED markers are read by verify/fieldcheck.py,
// so they must keep to its one-statement-per-line forms. A carry assigned
// to _ is one the checker proves is zero, except where marked FOLD, which
// verify/fieldcheck.py proves with Z3.
func feMul(r, a, b *fe) {
	a0, a1, a2, a3 := a.n[0], a.n[1], a.n[2], a.n[3]
	b0, b1, b2, b3 := b.n[0], b.n[1], b.n[2], b.n[3]
	var t0, t1, t2, t3, t4, t5, t6, t7 uint64
	var h0, h1, h2, h3, l0, l1, l2, l3, c, w uint64

	// BEGIN CHECKED feMul
	// Row 0: t[0..4] = a0*b.
	h0, l0 = bits.Mul64(a0, b0)
	h1, l1 = bits.Mul64(a0, b1)
	h2, l2 = bits.Mul64(a0, b2)
	h3, l3 = bits.Mul64(a0, b3)
	t0 = l0
	t1, c = bits.Add64(l1, h0, 0)
	t2, c = bits.Add64(l2, h1, c)
	t3, c = bits.Add64(l3, h2, c)
	t4, _ = bits.Add64(h3, 0, c)
	// Row 1: t[1..5] += a1*b.
	h0, l0 = bits.Mul64(a1, b0)
	h1, l1 = bits.Mul64(a1, b1)
	h2, l2 = bits.Mul64(a1, b2)
	h3, l3 = bits.Mul64(a1, b3)
	t1, c = bits.Add64(t1, l0, 0)
	t2, c = bits.Add64(t2, l1, c)
	t3, c = bits.Add64(t3, l2, c)
	t4, c = bits.Add64(t4, l3, c)
	t5 = c
	t2, c = bits.Add64(t2, h0, 0)
	t3, c = bits.Add64(t3, h1, c)
	t4, c = bits.Add64(t4, h2, c)
	t5, _ = bits.Add64(t5, h3, c)
	// Row 2: t[2..6] += a2*b.
	h0, l0 = bits.Mul64(a2, b0)
	h1, l1 = bits.Mul64(a2, b1)
	h2, l2 = bits.Mul64(a2, b2)
	h3, l3 = bits.Mul64(a2, b3)
	t2, c = bits.Add64(t2, l0, 0)
	t3, c = bits.Add64(t3, l1, c)
	t4, c = bits.Add64(t4, l2, c)
	t5, c = bits.Add64(t5, l3, c)
	t6 = c
	t3, c = bits.Add64(t3, h0, 0)
	t4, c = bits.Add64(t4, h1, c)
	t5, c = bits.Add64(t5, h2, c)
	t6, _ = bits.Add64(t6, h3, c)
	// Row 3: t[3..7] += a3*b.
	h0, l0 = bits.Mul64(a3, b0)
	h1, l1 = bits.Mul64(a3, b1)
	h2, l2 = bits.Mul64(a3, b2)
	h3, l3 = bits.Mul64(a3, b3)
	t3, c = bits.Add64(t3, l0, 0)
	t4, c = bits.Add64(t4, l1, c)
	t5, c = bits.Add64(t5, l2, c)
	t6, c = bits.Add64(t6, l3, c)
	t7 = c
	t4, c = bits.Add64(t4, h0, 0)
	t5, c = bits.Add64(t5, h1, c)
	t6, c = bits.Add64(t6, h2, c)
	t7, _ = bits.Add64(t7, h3, c)
	// Reduce: t[0..3] += t[4..7]*K, leaving w (< 2^34) above.
	h0, l0 = bits.Mul64(t4, feK)
	h1, l1 = bits.Mul64(t5, feK)
	h2, l2 = bits.Mul64(t6, feK)
	h3, l3 = bits.Mul64(t7, feK)
	t0, c = bits.Add64(t0, l0, 0)
	t1, c = bits.Add64(t1, l1, c)
	t2, c = bits.Add64(t2, l2, c)
	t3, c = bits.Add64(t3, l3, c)
	w, _ = bits.Add64(h3, 0, c)
	t1, c = bits.Add64(t1, h0, 0)
	t2, c = bits.Add64(t2, h1, c)
	t3, c = bits.Add64(t3, h2, c)
	w, _ = bits.Add64(w, 0, c)
	// t[0..3] += w*K (< 2^67); then fold the carry once more.
	h0, l0 = bits.Mul64(w, feK)
	t0, c = bits.Add64(t0, l0, 0)
	t1, c = bits.Add64(t1, h0, c)
	t2, c = bits.Add64(t2, 0, c)
	t3, c = bits.Add64(t3, 0, c)
	t0, c = bits.Add64(t0, c*feK, 0)
	t1, c = bits.Add64(t1, 0, c)
	t2, c = bits.Add64(t2, 0, c)
	t3, _ = bits.Add64(t3, 0, c) // FOLD
	r.n[0] = t0
	r.n[1] = t1
	r.n[2] = t2
	r.n[3] = t3
	// END CHECKED
}

// feSqr sets r = a^2 mod p. Squaring gives the same 512-bit product as
// feMul(r, a, a) and is reduced the same way, so the two agree limb for
// limb; the assembly squaring is compared against feMul.
func feSqr(r, a *fe) {
	feMul(r, a, a)
}

// sqrN sets r = a^(2^n).
func (r *fe) sqrN(a *fe, n int) *fe {
	*r = *a
	for i := 0; i < n; i++ {
		r.sqr(r)
	}
	return r
}

// powChain computes the shared prefix of the inversion and square root
// addition chains from libsecp256k1: it returns a^(2^223-1), a^(2^22-1) and
// a^(2^2-1). The binary representations of p-2 and (p+1)/4 are made of
// blocks of ones of length 1, 2, 22 and 223.
func powChain(a *fe) (x223, x22, x2 fe) {
	var x3, x6, x9, x11, x44, x88, x176, x220, t fe
	x2.sqr(a).mul(&x2, a)
	x3.sqr(&x2).mul(&x3, a)
	x6.sqrN(&x3, 3).mul(&x6, &x3)
	x9.sqrN(&x6, 3).mul(&x9, &x3)
	x11.sqrN(&x9, 2).mul(&x11, &x2)
	x22.sqrN(&x11, 11).mul(&x22, &x11)
	x44.sqrN(&x22, 22).mul(&x44, &x22)
	x88.sqrN(&x44, 44).mul(&x88, &x44)
	x176.sqrN(&x88, 88).mul(&x176, &x88)
	x220.sqrN(&x176, 44).mul(&x220, &x44)
	t.sqrN(&x220, 3)
	x223.mul(&t, &x3)
	return x223, x22, x2
}

// inv sets r = a^(p-2) = 1/a mod p (0 maps to 0). The exponent is checked
// by TestAdditionChainExponents.
func (r *fe) inv(a *fe) *fe {
	x223, x22, x2 := powChain(a)
	var t fe
	t.sqrN(&x223, 23).mul(&t, &x22)
	t.sqrN(&t, 5).mul(&t, a)
	t.sqrN(&t, 3).mul(&t, &x2)
	t.sqrN(&t, 2)
	r.mul(&t, a)
	return r
}

// sqrt sets r to a square root of a, a^((p+1)/4), and reports whether a is
// a square. r must not alias a.
func (r *fe) sqrt(a *fe) bool {
	x223, x22, x2 := powChain(a)
	var t fe
	t.sqrN(&x223, 23).mul(&t, &x22)
	t.sqrN(&t, 6).mul(&t, &x2)
	r.sqrN(&t, 2)

	var check fe
	check.sqr(r)
	return check.equalVar(a)
}
