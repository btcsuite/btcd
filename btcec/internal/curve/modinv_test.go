package curve

import (
	"math/big"
	"math/rand"
	"testing"
)

func TestModInvVar(t *testing.T) {
	rng := rand.New(rand.NewSource(19))
	for _, tc := range []struct {
		name string
		m    *big.Int
		mi   *modInfo
	}{{"p", pBig, &feModInfo}, {"n", nBig, &scModInfo}} {
		check := func(x *big.Int) {
			var b [32]byte
			x.FillBytes(b[:])
			var f fe
			f.setB32(&b)
			got := modInvVar(&f.n, tc.mi)
			want := new(big.Int).ModInverse(x, tc.m)
			if want == nil {
				want = new(big.Int)
			}
			if limbsBig(got).Cmp(want) != 0 {
				t.Fatalf("%s: inverse of %x: got %x want %x", tc.name, x,
					limbsBig(got), want)
			}
		}
		one := big.NewInt(1)
		for _, x := range []*big.Int{one, big.NewInt(2), big.NewInt(3),
			new(big.Int).Sub(tc.m, one), new(big.Int).Sub(tc.m,
				big.NewInt(2)), new(big.Int).Rsh(tc.m, 1),
			new(big.Int).Lsh(one, 255), new(big.Int).Lsh(one, 128)} {
			check(x)
		}
		iters := 200000
		if testing.Short() {
			iters = 20000
		}
		for i := 0; i < iters; i++ {
			x := new(big.Int).Rand(rng, tc.m)
			if i%4 == 0 {
				x.Rsh(x, uint(rng.Intn(256)))
			}
			if x.Sign() == 0 {
				continue
			}
			check(x)
		}
		// Zero maps to zero.
		var z [4]uint64
		if modInvVar(&z, tc.mi) != z {
			t.Fatal("inverse of zero")
		}
	}
}

func TestInvVarFe(t *testing.T) {
	rng := rand.New(rand.NewSource(20))
	for i := 0; i < 20000; i++ {
		a := randFe(rng)
		var x, y fe
		x.invVar(&a).normalize()
		y.inv(&a).normalize()
		if x != y {
			t.Fatalf("invVar(%x)", a.n)
		}
	}
}

func BenchmarkFeInvVar(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	x := randFe(rng)
	for i := 0; i < b.N; i++ {
		x.invVar(&x)
	}
}

func BenchmarkScalarInvVar(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	s := randScalar(rng)
	for i := 0; i < b.N; i++ {
		s = scalarInvVar(&s)
	}
}

func BenchmarkScalarInvBig(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	s := randScalar(rng)
	for i := 0; i < b.N; i++ {
		s.InverseValNonConst(&s)
	}
}
