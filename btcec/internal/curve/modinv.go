// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

import (
	"math/bits"
)

// This file is a port of libsecp256k1's variable-time modular inversion
// (modinv32_impl.h, secp256k1_modinv32_var), the "safegcd" algorithm of
// Bernstein and Yang with the refinements by Wuille described in
// libsecp256k1's doc/safegcd_implementation.md. It works on numbers in
// signed 30-bit limbs so that every product fits in an int64.
//
// Callers check every result by multiplying back (inverse * x == 1) and fall
// back to another method if the check fails, so a flaw here could cost time
// but never change a result.

type signed30 [9]int32

const m30 = int32(0x3FFFFFFF)

type modInfo struct {
	modulus signed30
	inv30   uint32 // modulus^-1 mod 2^30
}

// toSigned30 converts a 256-bit little-endian value to signed 30-bit limbs.
func toSigned30(a *[4]uint64) signed30 {
	var r signed30
	for i := 0; i < 9; i++ {
		bit := uint(i * 30)
		idx, sh := bit/64, bit%64
		v := a[idx] >> sh
		if sh > 34 && idx < 3 {
			v |= a[idx+1] << (64 - sh)
		}
		r[i] = int32(v & uint64(m30))
	}
	return r
}

// fromSigned30 converts limbs in [0, 2^30) with value < 2^256 back.
func fromSigned30(a *signed30) [4]uint64 {
	var r [4]uint64
	for i := 0; i < 9; i++ {
		bit := uint(i * 30)
		idx, sh := bit/64, bit%64
		v := uint64(uint32(a[i]))
		r[idx] |= v << sh
		if sh > 34 && idx < 3 {
			r[idx+1] |= v >> (64 - sh)
		}
	}
	return r
}

func newModInfo(m [4]uint64) modInfo {
	// Newton iteration for the inverse of m mod 2^32.
	m0 := uint32(m[0])
	x := m0 // correct to 3 bits for odd m0
	for i := 0; i < 5; i++ {
		x *= 2 - m0*x
	}
	return modInfo{modulus: toSigned30(&m), inv30: x & uint32(m30)}
}

// inv256[i] = -(2i+1)^-1 mod 256.
var inv256 = func() [128]uint8 {
	var t [128]uint8
	for i := 0; i < 128; i++ {
		f := uint8(2*i + 1)
		x := f
		for j := 0; j < 3; j++ {
			x *= 2 - f*x
		}
		t[i] = -x
	}
	return t
}()

type trans2x2 struct {
	u, v, q, r int32
}

// divsteps30Var performs 30 divsteps on the low bits of f and g, returning
// the new eta and the transition matrix scaled by 2^30.
func divsteps30Var(eta int32, f0, g0 uint32, t *trans2x2) int32 {
	u, v, q, r := uint32(1), uint32(0), uint32(0), uint32(1)
	f, g := f0, g0
	i := 30
	for {
		// Use a sentinel bit to count zeros only up to i.
		zeros := bits.TrailingZeros32(g | (^uint32(0) << uint(i)))
		g >>= uint(zeros)
		u <<= uint(zeros)
		v <<= uint(zeros)
		eta -= int32(zeros)
		i -= zeros
		if i == 0 {
			break
		}
		// If eta is negative, negate it and replace f,g with g,-f.
		if eta < 0 {
			eta = -eta
			f, g = g, -f
			u, q = q, -u
			v, r = r, -v
		}
		// Cancel the bottom min(limit, 8) bits of g.
		limit := int(eta) + 1
		if limit > i {
			limit = i
		}
		m := (^uint32(0) >> uint(32-limit)) & 255
		w := (g * uint32(inv256[(f>>1)&127])) & m
		g += f * w
		q += u * w
		r += v * w
	}
	t.u, t.v, t.q, t.r = int32(u), int32(v), int32(q), int32(r)
	return eta
}

// updateDE sets (d, e) = t*(d, e)/2^30 mod the modulus, keeping both in
// (-2*modulus, modulus).
func updateDE(d, e *signed30, t *trans2x2, mi *modInfo) {
	u, v, q, r := int64(t.u), int64(t.v), int64(t.q), int64(t.r)
	sd := d[8] >> 31
	se := e[8] >> 31
	md := (t.u & sd) + (t.v & se)
	me := (t.q & sd) + (t.r & se)
	di, ei := int64(d[0]), int64(e[0])
	cd := u*di + v*ei
	ce := q*di + r*ei
	md -= int32((mi.inv30*uint32(cd) + uint32(md)) & uint32(m30))
	me -= int32((mi.inv30*uint32(ce) + uint32(me)) & uint32(m30))
	cd += int64(mi.modulus[0]) * int64(md)
	ce += int64(mi.modulus[0]) * int64(me)
	cd >>= 30
	ce >>= 30
	for i := 1; i < 9; i++ {
		di, ei = int64(d[i]), int64(e[i])
		cd += u*di + v*ei
		ce += q*di + r*ei
		cd += int64(mi.modulus[i]) * int64(md)
		ce += int64(mi.modulus[i]) * int64(me)
		d[i-1] = int32(cd) & m30
		cd >>= 30
		e[i-1] = int32(ce) & m30
		ce >>= 30
	}
	d[8] = int32(cd)
	e[8] = int32(ce)
}

// updateFGVar sets (f, g) = t*(f, g)/2^30 on the first n limbs.
func updateFGVar(n int, f, g *signed30, t *trans2x2) {
	u, v, q, r := int64(t.u), int64(t.v), int64(t.q), int64(t.r)
	fi, gi := int64(f[0]), int64(g[0])
	cf := u*fi + v*gi
	cg := q*fi + r*gi
	cf >>= 30
	cg >>= 30
	for i := 1; i < n; i++ {
		fi, gi = int64(f[i]), int64(g[i])
		cf += u*fi + v*gi
		cg += q*fi + r*gi
		f[i-1] = int32(cf) & m30
		cf >>= 30
		g[i-1] = int32(cg) & m30
		cg >>= 30
	}
	f[n-1] = int32(cf)
	g[n-1] = int32(cg)
}

// normalize30 brings r from (-2*modulus, modulus) to [0, modulus),
// negating it first if sign is negative.
func normalize30(r *signed30, sign int32, mi *modInfo) {
	condAdd := r[8] >> 31
	for i := range r {
		r[i] += mi.modulus[i] & condAdd
	}
	condNeg := sign >> 31
	for i := range r {
		r[i] = (r[i] ^ condNeg) - condNeg
	}
	for i := 0; i < 8; i++ {
		r[i+1] += r[i] >> 30
		r[i] &= m30
	}
	condAdd = r[8] >> 31
	for i := range r {
		r[i] += mi.modulus[i] & condAdd
	}
	for i := 0; i < 8; i++ {
		r[i+1] += r[i] >> 30
		r[i] &= m30
	}
}

// modInvVar returns x^-1 mod the modulus (0 for x = 0). x must be below
// the modulus.
func modInvVar(x *[4]uint64, mi *modInfo) [4]uint64 {
	d := signed30{}
	e := signed30{1}
	f := mi.modulus
	g := toSigned30(x)
	n := 9
	eta := int32(-1)
	for {
		var t trans2x2
		eta = divsteps30Var(eta, uint32(f[0]), uint32(g[0]), &t)
		updateDE(&d, &e, &t, mi)
		updateFGVar(n, &f, &g, &t)
		if g[0] == 0 {
			cond := int32(0)
			for j := 1; j < n; j++ {
				cond |= g[j]
			}
			if cond == 0 {
				break
			}
		}
		fn, gn := f[n-1], g[n-1]
		cond := (int32(n) - 2) >> 31
		cond |= fn ^ (fn >> 31)
		cond |= gn ^ (gn >> 31)
		if cond == 0 {
			f[n-2] |= int32(uint32(fn) << 30)
			g[n-2] |= int32(uint32(gn) << 30)
			n--
		}
	}
	normalize30(&d, f[n-1], mi)
	return fromSigned30(&d)
}

var (
	feModInfo = newModInfo([4]uint64{feP0, feP1, feP1, feP1})
	scModInfo = newModInfo([4]uint64{0xbfd25e8cd0364141,
		0xbaaedce6af48a03b, 0xfffffffffffffffe, 0xffffffffffffffff})
)

// invVar sets r = 1/a mod p with safegcd, checking the result and falling
// back to exponentiation if the check fails. 0 maps to 0.
func (r *fe) invVar(a *fe) *fe {
	x := *a
	x.normalize()
	if x.isZero() {
		*r = fe{}
		return r
	}
	inv := fe{n: modInvVar(&x.n, &feModInfo)}
	var chk fe
	chk.mul(&inv, &x)
	chk.normalize()
	if chk.n != [4]uint64{1, 0, 0, 0} {
		return r.inv(a)
	}
	*r = inv
	return r
}

// scalarInvVar returns 1/s mod n, checked as for invVar (with dcrd's
// inversion as the fallback). s must not be zero.
func scalarInvVar(s *Scalar) Scalar {
	l := limbs(s)
	inv := scalarFromLimbs(modInvVar(&l, &scModInfo))
	var chk Scalar
	chk.Mul2(&inv, s)
	var one Scalar
	one.SetInt(1)
	if !chk.Equals(&one) {
		inv.InverseValNonConst(s)
	}
	return inv
}
