// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package curve is a fast, variable-time implementation of the secp256k1
// operations needed to verify signatures: a 4x64-bit field, Jacobian point
// arithmetic, and a Strauss-wNAF multi-scalar multiplication using the GLV
// endomorphism and precomputed generator tables. It follows the algorithms
// of libsecp256k1 closely.
//
// Everything here is for public data only (signatures, keys, messages); none
// of it is constant time and none of it may be used with secrets.
//
// Functions return ok = false when an internal precondition fails that
// cannot fail for valid inputs (a degenerate addition while building a
// table, a GLV half that is out of range). Callers must then recompute with
// the reference implementation, so such a case can cost time but never
// change a result.
package curve

// Point is an affine curve point with normalized coordinates, ready to be
// used by the verification functions.
type Point struct {
	p ge
}

// PointFromXY builds a point from big-endian affine coordinates. It reports
// false if either coordinate is >= p or the point is not on the curve.
func PointFromXY(x, y *[32]byte) (Point, bool) {
	var pt Point
	if pt.p.x.setB32(x) || pt.p.y.setB32(y) {
		return Point{}, false
	}
	if !pt.p.isOnCurve() {
		return Point{}, false
	}
	return pt, true
}

// DecompressPoint returns the point with x coordinate x and a y of the
// given parity. It reports false if x >= p or there is no such point.
func DecompressPoint(x *[32]byte, odd bool) (Point, bool) {
	var fx fe
	if fx.setB32(x) {
		return Point{}, false
	}
	var pt Point
	if !pt.p.setXOVar(&fx, odd) {
		return Point{}, false
	}
	return pt, true
}

// XY returns the big-endian affine coordinates of the point.
func (pt *Point) XY() (x, y [32]byte) {
	pt.p.x.putB32(&x)
	pt.p.y.putB32(&y)
	return x, y
}

// HasEvenY reports whether the y coordinate is even.
func (pt *Point) HasEvenY() bool {
	return !pt.p.y.isOdd()
}

// VerifySchnorr checks the BIP-340 equation for a public key P with even y:
// R = s*G - e*P must not be infinity, must have even y, and x(R) must equal
// rx. The caller has already parsed rx (< p) and s (< n), lifted P and
// computed the challenge e.
func VerifySchnorr(rx *[32]byte, s, e *Scalar, pub *Point) (valid, ok bool) {
	var r fe
	if r.setB32(rx) {
		return false, true
	}
	var negE Scalar
	negE.NegateVal(e)

	var R gej
	if !ecmult(&R, &pub.p, &negE, s) {
		return false, false
	}
	if R.infinity {
		return false, true
	}

	// x(R) == r is checked first in Jacobian form (r*z^2 == X), which needs
	// no inversion and rejects most invalid signatures.
	var z2, rz2 fe
	z2.sqr(&R.z)
	rz2.mul(&r, &z2)
	if !rz2.equalVar(&R.x) {
		return false, true
	}

	// The y parity needs the affine y = Y/z^3.
	var zi, zi3, y fe
	zi.invVar(&R.z)
	zi3.sqr(&zi).mul(&zi3, &zi)
	y.mul(&R.y, &zi3).normalize()
	return !y.isOdd(), true
}

// orderAsFe is the group order n as a field element, and pMinusN = p - n.
var orderAsFe = fe{n: [4]uint64{0xbfd25e8cd0364141, 0xbaaedce6af48a03b,
	0xfffffffffffffffe, 0xffffffffffffffff}}

// VerifyECDSA checks an ECDSA signature (r, s), both already known to be in
// [1, n-1], over the message scalar e for the public key pub.
func VerifyECDSA(rs, ss, e *Scalar, pub *Point) (valid, ok bool) {
	if rs.IsZero() || ss.IsZero() {
		return false, true
	}
	var u1, u2 Scalar
	w := scalarInvVar(ss)
	u1.Mul2(e, &w)
	u2.Mul2(rs, &w)

	var X gej
	if !ecmult(&X, &pub.p, &u2, &u1) {
		return false, false
	}
	if X.infinity {
		return false, true
	}

	// x(X) mod n == r. Since n < p < 2n, x(X) is either r or r+n (the
	// latter only when r+n < p). Check r*z^2 == X.x, then (r+n)*z^2.
	rb := rs.Bytes()
	var r, z2, t fe
	r.setB32(&rb)
	z2.sqr(&X.z)
	t.mul(&r, &z2)
	if t.equalVar(&X.x) {
		return true, true
	}
	// r + n < p iff r < p - n.
	if !lessThanPMinusN(&rb) {
		return false, true
	}
	r.add(&orderAsFe)
	t.mul(&r, &z2)
	return t.equalVar(&X.x), true
}

// pMinusN is p - n in big-endian form.
var pMinusN = [32]byte{
	0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1,
	0x45, 0x51, 0x23, 0x19, 0x50, 0xb7, 0x5f, 0xc4,
	0x40, 0x2d, 0xa1, 0x72, 0x2f, 0xc9, 0xba, 0xee,
}

func lessThanPMinusN(b *[32]byte) bool {
	for i := 0; i < 32; i++ {
		if b[i] != pMinusN[i] {
			return b[i] < pMinusN[i]
		}
	}
	return false
}

// SchnorrBatchItem is one signature of a batch: rx and s from the
// signature, the challenge e, the public key (with even y) and the
// randomizer a. The randomizers must be unpredictable to whoever chose the
// signatures (BIP-340 derives them from a hash of the whole batch); the
// first item's randomizer is ignored and taken to be 1.
type SchnorrBatchItem struct {
	RX  [32]byte
	S   Scalar
	E   Scalar
	Pub Point
	A   Scalar
}

// VerifySchnorrBatch checks the BIP-340 batch equation
//
//	(sum a_i*s_i)*G - sum a_i*R_i - sum (a_i*e_i)*P_i = 0
//
// where R_i is the point with x coordinate rx_i and even y. If every
// signature is valid the equation holds and valid is true; if any is not,
// valid is false except with probability about 2^-128 over the choice of
// randomizers. ok is false if an internal precondition failed (the caller
// must then verify the signatures one by one).
func VerifySchnorrBatch(items []SchnorrBatchItem) (valid, ok bool) {
	if len(items) == 0 {
		return true, true
	}
	terms := make([]msmTerm, 0, 3*len(items)+2)
	var sumS Scalar
	for i := range items {
		it := &items[i]
		var a Scalar
		if i == 0 {
			a.SetInt(1)
		} else {
			a = it.A
		}

		var rx fe
		if rx.setB32(&it.RX) {
			return false, true
		}
		var R ge
		if !R.setXOVar(&rx, false) {
			return false, true
		}

		var t Scalar
		t.Mul2(&a, &it.S)
		sumS.Add(&t)

		var negA Scalar
		negA.NegateVal(&a)
		if terms, ok = appendSmallTerm(terms, &R, &negA); !ok {
			return false, false
		}

		var ae Scalar
		ae.Mul2(&a, &it.E).Negate()
		if terms, ok = appendTerms(terms, &it.Pub.p, &ae); !ok {
			return false, false
		}
	}
	if terms, ok = appendTerms(terms, &gen, &sumS); !ok {
		return false, false
	}
	r := msm(terms)
	return r.infinity, true
}
