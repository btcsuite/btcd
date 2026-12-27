package curve

import (
	"math/rand"
	"testing"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func TestSignedDigits(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for c := uint(2); c <= 16; c++ {
		windows := int((msmBits + c - 1) / c)
		for i := 0; i < 2000; i++ {
			k := [3]uint64{rng.Uint64(), rng.Uint64(), uint64(rng.Intn(2))}
			if i%5 == 0 {
				k = [3]uint64{^uint64(0), ^uint64(0), 1}
			}
			out := make([]int32, windows)
			signedDigits(out, &k, c)
			// Recompose: sum d_w * 2^(c*w) must equal k.
			var acc [4]uint64 // two's complement accumulator, 256 bits
			for w := windows - 1; w >= 0; w-- {
				d := out[w]
				if d > 1<<(c-1) || d < -(1<<(c-1)) {
					t.Fatalf("digit %d out of range for c=%d", d, c)
				}
				acc = shl(acc, c)
				acc = addSigned(acc, int64(d))
			}
			if acc != [4]uint64{k[0], k[1], k[2], 0} {
				t.Fatalf("c=%d: recomposition %x != %x", c, acc, k)
			}
		}
	}
}

func shl(a [4]uint64, c uint) [4]uint64 {
	var r [4]uint64
	for i := 3; i >= 0; i-- {
		r[i] = a[i] << c
		if i > 0 {
			r[i] |= a[i-1] >> (64 - c)
		}
	}
	return r
}

func addSigned(a [4]uint64, d int64) [4]uint64 {
	ext := uint64(0)
	if d < 0 {
		ext = ^uint64(0)
	}
	b := [4]uint64{uint64(d), ext, ext, ext}
	var carry uint64
	for i := 0; i < 4; i++ {
		s := a[i] + b[i]
		c1 := uint64(0)
		if s < a[i] {
			c1 = 1
		}
		s2 := s + carry
		if s2 < s {
			c1 = 1
		}
		a[i] = s2
		carry = c1
	}
	return a
}

// TestMSMMatchesReference compares msm with a sum of reference scalar
// multiplications for various sizes.
func TestMSMMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(12))
	for _, n := range []int{1, 2, 3, 7, 40, 300} {
		var want secp.JacobianPoint
		var terms []msmTerm
		for i := 0; i < n; i++ {
			k := randScalar(rng)
			var a secp.JacobianPoint
			kk := randScalar(rng)
			if kk.IsZero() {
				kk.SetInt(5)
			}
			secp.ScalarBaseMultNonConst(&kk, &a)
			ag := geFromSecp(&a)
			var ok bool
			if terms, ok = appendTerms(terms, &ag, &k); !ok {
				t.Fatal("appendTerms")
			}
			var ka, sum secp.JacobianPoint
			secp.ScalarMultNonConst(&k, &a, &ka)
			secp.AddNonConst(&want, &ka, &sum)
			want = sum
		}
		want.ToAffine()
		got := msm(terms)
		samePoint(t, &got, &want)
	}
}

func BenchmarkMSM(b *testing.B) {
	rng := rand.New(rand.NewSource(13))
	for _, n := range []int{30, 300, 3000} {
		var terms []msmTerm
		for i := 0; i < n/2; i++ {
			k, kk := randScalar(rng), randScalar(rng)
			var a secp.JacobianPoint
			secp.ScalarBaseMultNonConst(&kk, &a)
			ag := geFromSecp(&a)
			terms, _ = appendTerms(terms, &ag, &k)
		}
		b.Run(itoa(n), func(b *testing.B) {
			ts := make([]msmTerm, len(terms))
			for i := 0; i < b.N; i++ {
				copy(ts, terms)
				msm(ts)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/
				float64(b.N)/float64(n)*3, "ns/sig")
		})
	}
}

func itoa(n int) string {
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}
