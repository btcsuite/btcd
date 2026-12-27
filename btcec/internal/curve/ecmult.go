// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

import (
	"sync"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// This file computes na*A + ng*G with the method of libsecp256k1's
// ecmult_impl.h (Strauss-Shamir with wNAF digits):
//
//   - na is split with the GLV endomorphism into two ~128-bit halves, one
//     for A and one for lambda*A = (beta*x, y), so they share one doubling
//     chain of ~129 steps.
//   - ng is split into its low and high 128 bits, used with precomputed
//     tables of odd multiples of G and of 2^128*G.
//   - The table of odd multiples of A is built on an isomorphic curve where
//     it is affine with no inversion, so every addition is a mixed
//     (Jacobian + affine) one; the G additions are rescaled on the fly
//     (addZinv) and the result's z is fixed once at the end.

const (
	// windowA is the wNAF width for the variable point (8 table entries).
	windowA    = 5
	tableSizeA = 1 << (windowA - 2)

	// windowG is the wNAF width for G. Each of the two G tables then has
	// 2^(windowG-2) entries of 80 bytes.
	windowG    = 15
	tableSizeG = 1 << (windowG - 2)
)

// beta is a nontrivial cube root of 1 mod p matching lambda.
var beta = fe{n: [4]uint64{0xc1396c28719501ee, 0x9cf0497512f58995,
	0x6e64479eac3434e9, 0x7ae96a2b657c0710}}

// gen is the generator.
var gen = func() ge {
	var g ge
	x := [32]byte{0x79, 0xbe, 0x66, 0x7e, 0xf9, 0xdc, 0xbb, 0xac, 0x55, 0xa0,
		0x62, 0x95, 0xce, 0x87, 0x0b, 0x07, 0x02, 0x9b, 0xfc, 0xdb, 0x2d,
		0xce, 0x28, 0xd9, 0x59, 0xf2, 0x81, 0x5b, 0x16, 0xf8, 0x17, 0x98}
	y := [32]byte{0x48, 0x3a, 0xda, 0x77, 0x26, 0xa3, 0xc4, 0x65, 0x5d, 0xa4,
		0xfb, 0xfc, 0x0e, 0x11, 0x08, 0xa8, 0xfd, 0x17, 0xb4, 0x48, 0xa6,
		0x85, 0x54, 0x19, 0x9c, 0x47, 0xd0, 0x8f, 0xfb, 0x10, 0xd4, 0xb8}
	g.x.setB32(&x)
	g.y.setB32(&y)
	return g
}()

// gTables holds the odd multiples (2i+1)*G and (2i+1)*2^128*G in affine
// form with normalized coordinates. They are built on first use (a few
// milliseconds) rather than shipped as data.
var (
	gTablesOnce sync.Once
	preG        []ge
	preG128     []ge
)

func gTables() ([]ge, []ge) {
	gTablesOnce.Do(func() {
		var g128 gej
		g128.setGE(&gen)
		for i := 0; i < 128; i++ {
			g128.double(&g128)
		}
		var g128a ge
		g128a.toAffine(&g128)
		preG = oddMultiples(&gen, tableSizeG)
		preG128 = oddMultiples(&g128a, tableSizeG)
	})
	return preG, preG128
}

// oddMultiples returns a, 3a, 5a, ..., (2n-1)a in affine form, with one
// field inversion for the whole table.
func oddMultiples(a *ge, n int) []ge {
	jac := make([]gej, n)
	var d gej
	jac[0].setGE(a)
	d.double(&jac[0])
	var dAff ge
	dAff.toAffine(&d)
	for i := 1; i < n; i++ {
		jac[i].addGE(&jac[i-1], &dAff, nil)
	}
	return batchToAffine(jac)
}

// batchToAffine converts points to affine with a single inversion
// (Montgomery's trick). None of the points may be infinity.
func batchToAffine(p []gej) []ge {
	n := len(p)
	out := make([]ge, n)
	if n == 0 {
		return out
	}
	acc := make([]fe, n)
	acc[0] = p[0].z
	for i := 1; i < n; i++ {
		acc[i].mul(&acc[i-1], &p[i].z)
	}
	var inv fe
	inv.invVar(&acc[n-1])
	for i := n - 1; i >= 0; i-- {
		var zi fe
		if i > 0 {
			zi.mul(&inv, &acc[i-1])
			inv.mul(&inv, &p[i].z)
		} else {
			zi = inv
		}
		out[i].setGEJZinv(&p[i], &zi)
		out[i].x.normalize()
		out[i].y.normalize()
	}
	return out
}

// pTable holds the odd multiples of a variable point A on an isomorphic
// curve, sharing the implied z coordinate z.
type pTable struct {
	pre [tableSizeA]ge
	lam [tableSizeA]fe // beta * pre[i].x
	z   fe
}

// build fills t from the affine point a (not infinity). It returns false
// only if a degenerate addition occurs, which cannot happen for a point of
// prime order n; callers fall back to the reference code if it does.
func (t *pTable) build(a *ge) bool {
	var aj, d gej
	aj.setGE(a)
	d.double(&aj)

	// On the curve isomorphic under phi(x, y) = (x*C^2, y*C^3) with
	// C = d.z, d is the affine point (d.x, d.y) and a is
	// (a.x*C^2, a.y*C^3) with z = 1.
	var dGE ge
	dGE.setXY(&d.x, &d.y)
	t.pre[0].setGEJZinv(&aj, &d.z)

	var zr [tableSizeA]fe
	var ai gej
	ai.setGE(&t.pre[0])
	for i := 1; i < tableSizeA; i++ {
		if !ai.addGE(&ai, &dGE, &zr[i]) {
			return false
		}
		t.pre[i].setXY(&ai.x, &ai.y)
	}

	// Undo the isomorphism for the implied z of the last entry.
	t.z.mul(&ai.z, &d.z)

	// Bring every entry to the z of the last one, walking backwards with
	// the z ratios.
	last := tableSizeA - 1
	t.pre[last].y.normalizeWeak()
	zs := zr[last]
	for i := last; i > 0; {
		if i != last {
			zs.mul(&zs, &zr[i])
		}
		i--
		tmp := gej{x: t.pre[i].x, y: t.pre[i].y}
		t.pre[i].setGEJZinv(&tmp, &zs)
	}
	for i := range t.pre {
		t.lam[i].mul(&t.pre[i].x, &beta)
	}
	return true
}

func (t *pTable) get(r *ge, n int32) {
	if n > 0 {
		*r = t.pre[(n-1)/2]
		return
	}
	r.neg(&t.pre[(-n-1)/2])
}

func (t *pTable) getLambda(r *ge, n int32) {
	if n > 0 {
		i := (n - 1) / 2
		r.setXY(&t.lam[i], &t.pre[i].y)
		return
	}
	i := (-n - 1) / 2
	r.x = t.lam[i]
	r.y.negate(&t.pre[i].y, 1)
	r.infinity = false
}

func tableGetG(r *ge, tbl []ge, n int32) {
	if n > 0 {
		*r = tbl[(n-1)/2]
		return
	}
	r.neg(&tbl[(-n-1)/2])
}

// ecmult sets r = na*a + ng*G. a must be a valid affine point (on the
// curve, not infinity) with normalized coordinates. ok is false if an
// internal precondition failed; the result must then be recomputed with the
// reference implementation.
func ecmult(r *gej, a *ge, na, ng *Scalar) (ok bool) {
	pg, pg128 := gTables()

	var t pTable
	if !t.build(a) {
		return false
	}

	na1, naLam := splitLambda(na)
	ngBytes := ng.Bytes()
	var ng1, ng128 Scalar
	var lo, hi [32]byte
	copy(lo[16:], ngBytes[16:])
	copy(hi[16:], ngBytes[:16])
	ng1.SetBytes(&lo)
	ng128.SetBytes(&hi)

	var wA1, wALam, wG1, wG128 [wnafLen]int32
	var n1, n2, n3, n4 int
	if n1, ok = wnaf(&wA1, na1, windowA); !ok {
		return false
	}
	if n2, ok = wnaf(&wALam, naLam, windowA); !ok {
		return false
	}
	if n3, ok = wnaf(&wG1, ng1, windowG); !ok {
		return false
	}
	if n4, ok = wnaf(&wG128, ng128, windowG); !ok {
		return false
	}
	bits := max(n1, n2, n3, n4)

	r.setInfinity()
	var tmp ge
	for i := bits - 1; i >= 0; i-- {
		r.double(r)
		if n := wA1[i]; n != 0 {
			t.get(&tmp, n)
			r.addGE(r, &tmp, nil)
		}
		if n := wALam[i]; n != 0 {
			t.getLambda(&tmp, n)
			r.addGE(r, &tmp, nil)
		}
		if n := wG1[i]; n != 0 {
			tableGetG(&tmp, pg, n)
			r.addZinv(r, &tmp, &t.z)
		}
		if n := wG128[i]; n != 0 {
			tableGetG(&tmp, pg128, n)
			r.addZinv(r, &tmp, &t.z)
		}
	}
	if !r.infinity {
		r.z.mul(&r.z, &t.z)
	}
	return true
}

// toSecp converts a Jacobian point to dcrd's representation (for tests and
// fallbacks).
func (r *gej) toSecp() secp.JacobianPoint {
	var out secp.JacobianPoint
	if r.infinity {
		return out
	}
	var a ge
	a.toAffine(r)
	var xb, yb [32]byte
	a.x.putB32(&xb)
	a.y.putB32(&yb)
	out.X.SetBytes(&xb)
	out.Y.SetBytes(&yb)
	out.Z.SetInt(1)
	return out
}
