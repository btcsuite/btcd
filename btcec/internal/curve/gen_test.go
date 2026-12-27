// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package curve

import (
	"math/big"
	"math/rand"
	"sync"
	"testing"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// TestCombDigits checks that the signed digits are in range and sum back to
// the scalar, including at the carry boundaries.
func TestCombDigits(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	check := func(k *Scalar) {
		d := combDigitsOf(k)
		sum := new(big.Int)
		for i := combWindows - 1; i >= 0; i-- {
			if d[i] <= -combDigits || d[i] > combDigits {
				t.Fatalf("digit %d out of range: %d", i, d[i])
			}
			sum.Lsh(sum, 8)
			sum.Add(sum, big.NewInt(int64(d[i])))
		}
		b := k.Bytes()
		if sum.Cmp(new(big.Int).SetBytes(b[:])) != 0 {
			t.Fatalf("digits of %x sum to %x", b, sum)
		}
	}
	for _, fill := range []byte{0x00, 0x7f, 0x80, 0x81, 0xff} {
		var b [32]byte
		for i := range b {
			b[i] = fill
		}
		var k Scalar
		k.SetBytes(&b)
		check(&k)
	}
	for i := 0; i < 20000; i++ {
		k := randScalar(rng)
		check(&k)
	}
}

// TestTweakAddMatchesReference compares p + k*G with dcrd, including k = 0,
// p = k*G (a doubling) and p = -k*G (infinity).
func TestTweakAddMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(12))
	for i := 0; i < 3000; i++ {
		k := randScalar(rng)
		var pk Scalar
		var pj secp.JacobianPoint
		switch i % 10 {
		case 0:
			pk = k
		case 1:
			pk.NegateVal(&k)
		default:
			pk = randScalar(rng)
		}
		if pk.IsZero() {
			pk.SetInt(1)
		}
		secp.ScalarBaseMultNonConst(&pk, &pj)
		pj.ToAffine()
		p := Point{p: geFromSecp(&pj)}

		var kg, want secp.JacobianPoint
		secp.ScalarBaseMultNonConst(&k, &kg)
		secp.AddNonConst(&pj, &kg, &want)
		want.ToAffine()

		got, ok := TweakAdd(&p, &k)
		wantInf := (want.X.IsZero() && want.Y.IsZero()) || want.Z.IsZero()
		if ok == wantInf {
			t.Fatalf("case %d: ok=%v, reference infinity=%v", i, ok,
				wantInf)
		}
		if !ok {
			continue
		}
		var wx, wy [32]byte
		want.X.PutBytes(&wx)
		want.Y.PutBytes(&wy)
		gx, gy := got.XY()
		if gx != wx || gy != wy {
			t.Fatalf("case %d: point mismatch", i)
		}
	}
}

func BenchmarkTweakAdd(b *testing.B) {
	var kb [32]byte
	rand.New(rand.NewSource(13)).Read(kb[:])
	var k Scalar
	k.SetBytes(&kb)
	p := Point{p: gen}
	combTable()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		TweakAdd(&p, &k)
	}
}

func BenchmarkCombTable(b *testing.B) {
	for i := 0; i < b.N; i++ {
		combOnce = sync.Once{}
		combTable()
	}
}
