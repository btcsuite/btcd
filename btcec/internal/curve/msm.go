// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

// This file implements a multi-scalar multiplication sum(k_i * A_i) for many
// affine points with the bucket method of Pippenger (as described for
// instance in Bernstein et al., "Faster batch forgery identification"), used
// by batch Schnorr verification. Every scalar is first split with the GLV
// endomorphism into two signed halves of at most 129 bits, so each window
// pass covers half as many bits as it would for full scalars, and the
// lambda*A points cost one field multiplication each (beta*x).

// msmTerm is one point with a signed scalar of at most 129 bits.
type msmTerm struct {
	pt  ge        // affine
	k   [3]uint64 // little-endian magnitude, < 2^129
	neg bool
}

// scalarMag returns |s| (taking s > n/2 as negative) as three limbs, and
// whether it fits in 129 bits.
func scalarMag(s Scalar) (mag [3]uint64, neg, ok bool) {
	if s.IsOverHalfOrder() {
		s.Negate()
		neg = true
	}
	l := limbs(&s)
	if l[3] != 0 || l[2] > 1 {
		return mag, false, false
	}
	return [3]uint64{l[0], l[1], l[2]}, neg, true
}

// appendTerms appends the GLV halves of k*a to ts: k = k1 + k2*lambda, so
// k*a = k1*a + k2*(beta*a.x, a.y).
func appendTerms(ts []msmTerm, a *ge, k *Scalar) ([]msmTerm, bool) {
	k1, k2 := splitLambda(k)
	m1, n1, ok1 := scalarMag(k1)
	m2, n2, ok2 := scalarMag(k2)
	if !ok1 || !ok2 {
		return ts, false
	}
	var la ge
	la.x.mul(&a.x, &beta)
	la.y = a.y
	return append(ts,
		msmTerm{pt: *a, k: m1, neg: n1},
		msmTerm{pt: la, k: m2, neg: n2},
	), true
}

// appendSmallTerm appends k*a for a scalar k whose magnitude is already
// below 2^129 (such as a 128-bit batch randomizer), without a GLV split.
func appendSmallTerm(ts []msmTerm, a *ge, k *Scalar) ([]msmTerm, bool) {
	m, neg, ok := scalarMag(*k)
	if !ok {
		return appendTerms(ts, a, k)
	}
	return append(ts, msmTerm{pt: *a, k: m, neg: neg}), true
}

// msmBits is the number of scalar bits covered: 129 plus one for the final
// carry of the signed recoding.
const msmBits = 130

// pippengerWindow picks the bucket width for n terms by minimising the
// modelled cost windows * (n mixed additions + 2^c full additions).
func pippengerWindow(n int) uint {
	best, bestCost := uint(2), uint64(1<<63)
	for c := uint(2); c <= 16; c++ {
		windows := uint64((msmBits + c - 1) / c)
		// A full addition costs about 1.5 mixed ones.
		cost := windows * (uint64(n)*2 + 3*(uint64(1)<<(c-1)))
		if cost < bestCost {
			best, bestCost = c, cost
		}
	}
	return best
}

// signedDigits recodes the 129-bit magnitude k into windows of c bits with
// digits in [-2^(c-1), 2^(c-1)].
func signedDigits(out []int32, k *[3]uint64, c uint) {
	carry := uint64(0)
	mask := uint64(1)<<c - 1
	half := uint64(1) << (c - 1)
	for w := range out {
		bit := uint(w) * c
		var v uint64
		if bit < 192 {
			idx, sh := bit/64, bit%64
			v = k[idx] >> sh
			if sh+c > 64 && idx < 2 {
				v |= k[idx+1] << (64 - sh)
			}
		}
		v = (v & mask) + carry
		if v > half {
			out[w] = int32(v) - int32(mask+1)
			carry = 1
		} else {
			out[w] = int32(v)
			carry = 0
		}
	}
}

// msm returns sum(k_i * A_i) over the terms.
func msm(ts []msmTerm) gej {
	var r gej
	r.setInfinity()
	if len(ts) == 0 {
		return r
	}
	c := pippengerWindow(len(ts))
	windows := int((msmBits + c - 1) / c)
	digits := make([]int32, len(ts)*windows)
	for i := range ts {
		signedDigits(digits[i*windows:(i+1)*windows], &ts[i].k, c)
		if ts[i].neg {
			ts[i].pt.y.negate(&ts[i].pt.y, 1)
			ts[i].pt.y.normalizeWeak()
		}
	}

	nb := 1 << (c - 1)
	buckets := make([]gej, nb)
	var tmp ge
	for w := windows - 1; w >= 0; w-- {
		for j := uint(0); j < c && !r.infinity; j++ {
			r.double(&r)
		}
		for j := range buckets {
			buckets[j].setInfinity()
		}
		for i := range ts {
			d := digits[i*windows+w]
			switch {
			case d > 0:
				buckets[d-1].addGE(&buckets[d-1], &ts[i].pt, nil)
			case d < 0:
				tmp.neg(&ts[i].pt)
				buckets[-d-1].addGE(&buckets[-d-1], &tmp, nil)
			}
		}
		// sum_j (j+1)*bucket[j] via running sums.
		var run, sum gej
		run.setInfinity()
		sum.setInfinity()
		for j := nb - 1; j >= 0; j-- {
			run.addVar(&run, &buckets[j])
			sum.addVar(&sum, &run)
		}
		r.addVar(&r, &sum)
	}
	return r
}
