// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

import "sync"

// This file computes k*G with a fixed-base comb: k is written in signed
// base-256 digits d_0..d_32 with |d_i| <= 128, and
//
//	k*G = sum_i d_i * (256^i * G),
//
// where every d*(256^i*G) for 1 <= d <= 128 comes from a precomputed affine
// table. That is at most 33 mixed additions and no doublings, against the
// ~128 doublings of a Strauss pass. The table has 33*128 points (264 KiB)
// and is built on first use.

const (
	combWindows = 33
	combDigits  = 128
)

var (
	combOnce sync.Once
	combTbl  []ge // combTbl[i*combDigits+d-1] = d * 256^i * G
)

func combTable() []ge {
	combOnce.Do(func() {
		pts := make([]gej, combWindows*combDigits)
		var base gej
		base.setGE(&gen)
		for i := 0; i < combWindows; i++ {
			row := pts[i*combDigits : (i+1)*combDigits]
			row[0] = base
			for d := 1; d < combDigits; d++ {
				row[d].addVar(&row[d-1], &base)
			}
			for j := 0; j < 8; j++ {
				base.double(&base)
			}
		}
		combTbl = batchToAffine(pts)
	})
	return combTbl
}

// combDigitsOf writes k (< n < 2^256) in signed base-256 digits with
// -128 < d_i <= 128, least significant first.
func combDigitsOf(k *Scalar) (d [combWindows]int32) {
	b := k.Bytes()
	carry := int32(0)
	for i := 0; i < 32; i++ {
		v := int32(b[31-i]) + carry
		if v > combDigits {
			v -= 256
			carry = 1
		} else {
			carry = 0
		}
		d[i] = v
	}
	d[32] = carry
	return d
}

// baseMult sets r = k*G.
func baseMult(r *gej, k *Scalar) {
	tbl := combTable()
	d := combDigitsOf(k)
	r.setInfinity()
	var tmp ge
	for i, v := range d {
		switch {
		case v > 0:
			tmp = tbl[i*combDigits+int(v)-1]
		case v < 0:
			tmp.neg(&tbl[i*combDigits+int(-v)-1])
		default:
			continue
		}
		r.addGE(r, &tmp, nil)
	}
}

// TweakAdd returns the affine point p + k*G. It reports false if the result
// is the point at infinity.
func TweakAdd(p *Point, k *Scalar) (Point, bool) {
	var r gej
	baseMult(&r, k)
	r.addGE(&r, &p.p, nil)
	if r.infinity {
		return Point{}, false
	}
	var out Point
	var zi fe
	zi.invVar(&r.z)
	out.p.setGEJZinv(&r, &zi)
	out.p.x.normalize()
	out.p.y.normalize()
	return out, true
}
