// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

// The point formulas here are ports of libsecp256k1's group_impl.h. They work
// on the curve y^2 = x^3 + 7 and also, unchanged, on its isomorphic copies
// y^2 = x^3 + 7*C^6, which ecmult uses to keep its tables in affine form
// without inverting.
//
// The magnitude comments and arguments come from libsecp256k1's 5x52 field,
// where they bound how far limbs may grow between normalizations. The 4x64
// field here keeps every value below 2^256 after each operation, so they
// carry no constraint; they are kept so the formulas can be compared with
// libsecp256k1 line by line.

// ge is an affine point.
type ge struct {
	x, y     fe
	infinity bool
}

// gej is a point in Jacobian coordinates: (x/z^2, y/z^3).
type gej struct {
	x, y, z  fe
	infinity bool
}

func (r *gej) setInfinity() {
	*r = gej{infinity: true}
}

func (r *gej) setGE(a *ge) {
	r.infinity = a.infinity
	r.x = a.x
	r.y = a.y
	r.z.setInt(1)
}

// setGEJZinv sets r to the affine point (a.x*zi^2, a.y*zi^3).
func (r *ge) setGEJZinv(a *gej, zi *fe) {
	var zi2, zi3 fe
	zi2.sqr(zi)
	zi3.mul(&zi2, zi)
	r.x.mul(&a.x, &zi2)
	r.y.mul(&a.y, &zi3)
	r.infinity = a.infinity
}

// setXY sets r to the affine point (x, y).
func (r *ge) setXY(x, y *fe) {
	r.x = *x
	r.y = *y
	r.infinity = false
}

// toAffine sets r to the affine form of a, with normalized coordinates.
func (r *ge) toAffine(a *gej) {
	if a.infinity {
		*r = ge{infinity: true}
		return
	}
	var zi fe
	zi.invVar(&a.z)
	r.setGEJZinv(a, &zi)
	r.x.normalize()
	r.y.normalize()
}

// neg sets r = -a.
func (r *ge) neg(a *ge) {
	r.x = a.x
	r.y.negate(&a.y, 1)
	r.infinity = a.infinity
}

// double sets r = 2a. Operations: 3 mul, 4 sqr.
func (r *gej) double(a *gej) {
	if a.infinity {
		r.setInfinity()
		return
	}
	var l, s, t, u fe
	r.infinity = false

	// L = (3/2) * X1^2, S = Y1^2, T = X1*S, X3 = L^2 - 2*T,
	// Y3 = L*(T - X3) - S^2, Z3 = Y1*Z1. These are the formulas of
	// libsecp256k1 with the opposite signs of T and Y3's terms, because a
	// subtraction costs no more than an addition here, and no separate
	// negation is needed.
	r.z.mul(&a.z, &a.y) // Z3 = Y1*Z1
	s.sqr(&a.y)         // S = Y1^2
	l.sqr(&a.x)         // L = X1^2
	t.mul(&s, &a.x)     // T = X1*S
	u.half(&l)
	l.add(&u)         // L = X1^2 + X1^2/2
	r.x.sqr(&l)       // X3 = L^2
	r.x.sub(&r.x, &t) // X3 = L^2 - T
	r.x.sub(&r.x, &t) // X3 = L^2 - 2*T
	s.sqr(&s)         // S' = S^2
	t.sub(&t, &r.x)   // T' = T - X3
	r.y.mul(&t, &l)   // Y3 = L*(T - X3)
	r.y.sub(&r.y, &s) // Y3 = L*(T - X3) - S^2
}

// addGE sets r = a + b where b is affine. If rzr is not nil it receives
// r.z/a.z, which is only meaningful when neither input is infinity and the
// result is not infinity; ok reports that the general addition formula was
// used (no infinity input or output, no doubling). r may alias a.
// Operations: 8 mul, 3 sqr.
func (r *gej) addGE(a *gej, b *ge, rzr *fe) (ok bool) {
	if a.infinity {
		r.setGE(b)
		return false
	}
	if b.infinity {
		*r = *a
		return false
	}
	var z12, u1, u2, s1, s2, h, i, h2, h3, t fe
	z12.sqr(&a.z)
	u1 = a.x
	u2.mul(&b.x, &z12)
	s1 = a.y
	s2.mul(&b.y, &z12)
	s2.mul(&s2, &a.z)
	h.sub(&u2, &u1)
	i.sub(&s1, &s2)
	if h.normalizesToZero() {
		if i.normalizesToZero() {
			r.double(a)
		} else {
			r.setInfinity()
		}
		return false
	}
	return r.addTail(a, &u1, &s1, &h, &i, &z12, &u2, &h2, &h3, &t, rzr)
}

// addTail is the shared general case of addGE and addZinv, with
// h = u2 - u1 and i = s1 - s2 (both nonzero).
func (r *gej) addTail(a *gej, u1, s1, h, i, _, _, h2, h3, t *fe,
	rzr *fe) bool {

	if rzr != nil {
		*rzr = *h
	}
	r.infinity = false
	r.z.mul(&a.z, h)

	// X3 = i^2 - h^3 - 2*T with T = u1*h^2, and Y3 = i*(X3 - T) - s1*h^3,
	// where i has the opposite sign of the usual formulas.
	h2.sqr(h)
	h3.mul(h2, h)
	t.mul(u1, h2)
	r.x.sqr(i)
	r.x.sub(&r.x, h3)
	r.x.sub(&r.x, t)
	r.x.sub(&r.x, t)
	t.sub(&r.x, t)
	r.y.mul(t, i)
	h3.mul(h3, s1)
	r.y.sub(&r.y, h3)
	return true
}

// addZinv sets r = a + (b.x, b.y, 1/bzinv), that is a plus the point whose
// affine coordinates are b scaled by bzinv. It is used to add true affine
// points to an accumulator that lives on the isomorphic curve of a table
// with global z = 1/bzinv. r may alias a.
func (r *gej) addZinv(a *gej, b *ge, bzinv *fe) {
	if a.infinity {
		var bzinv2, bzinv3 fe
		r.infinity = b.infinity
		bzinv2.sqr(bzinv)
		bzinv3.mul(&bzinv2, bzinv)
		r.x.mul(&b.x, &bzinv2)
		r.y.mul(&b.y, &bzinv3)
		r.z.setInt(1)
		return
	}
	if b.infinity {
		*r = *a
		return
	}

	// We need (rx,ry,rz) = (ax,ay,az) + (bx,by,1/bzinv). Due to the
	// isomorphism we can multiply the z coordinates on both sides by
	// bzinv and get (rx,ry,rz*bzinv) = (ax,ay,az*bzinv) + (bx,by,1).
	var az, z12, u1, u2, s1, s2, h, i, h2, h3, t fe
	az.mul(&a.z, bzinv)
	z12.sqr(&az)
	u1 = a.x
	u2.mul(&b.x, &z12)
	s1 = a.y
	s2.mul(&b.y, &z12)
	s2.mul(&s2, &az)
	h.sub(&u2, &u1)
	i.sub(&s1, &s2)
	if h.normalizesToZero() {
		if i.normalizesToZero() {
			r.double(a)
		} else {
			r.setInfinity()
		}
		return
	}
	r.addTail(a, &u1, &s1, &h, &i, nil, nil, &h2, &h3, &t, nil)
}

// addVar sets r = a + b for two Jacobian points (12 mul, 4 sqr). It is only
// used off the hot path (table generation, batch sums of few points).
func (r *gej) addVar(a, b *gej) {
	if a.infinity {
		*r = *b
		return
	}
	if b.infinity {
		*r = *a
		return
	}
	var z22, z12, u1, u2, s1, s2, h, i, h2, h3, t fe
	z22.sqr(&b.z)
	z12.sqr(&a.z)
	u1.mul(&a.x, &z22)
	u2.mul(&b.x, &z12)
	s1.mul(&a.y, &z22)
	s1.mul(&s1, &b.z)
	s2.mul(&b.y, &z12)
	s2.mul(&s2, &a.z)
	h.sub(&u2, &u1)
	i.sub(&s1, &s2)
	if h.normalizesToZero() {
		if i.normalizesToZero() {
			r.double(a)
		} else {
			r.setInfinity()
		}
		return
	}
	var bz fe
	bz = b.z
	r.infinity = false
	r.z.mul(&a.z, &bz)
	r.z.mul(&r.z, &h)
	h2.sqr(&h)
	h3.mul(&h2, &h)
	t.mul(&u1, &h2)
	r.x.sqr(&i)
	r.x.sub(&r.x, &h3)
	r.x.sub(&r.x, &t)
	r.x.sub(&r.x, &t)
	t.sub(&r.x, &t)
	r.y.mul(&t, &i)
	h3.mul(&h3, &s1)
	r.y.sub(&r.y, &h3)
}

// isOnCurve reports whether the affine point with normalized coordinates is
// on the curve.
func (a *ge) isOnCurve() bool {
	var y2, x3, seven fe
	y2.sqr(&a.y)
	x3.sqr(&a.x).mul(&x3, &a.x)
	seven.setInt(7)
	x3.add(&seven)
	y2.normalize()
	x3.normalize()
	return y2.equal(&x3)
}

// setXOVar sets r to the point with x coordinate x and a y coordinate of
// the given parity, and reports whether such a point exists. x must be
// normalized; the result has normalized coordinates.
func (r *ge) setXOVar(x *fe, odd bool) bool {
	var x3, c fe
	x3.sqr(x).mul(&x3, x)
	c.setInt(7)
	x3.add(&c)
	if !r.y.sqrt(&x3) {
		return false
	}
	r.x = *x
	r.infinity = false
	r.y.normalize()
	if r.y.isOdd() != odd {
		r.y.negate(&r.y, 1)
		r.y.normalize()
	}
	return true
}
