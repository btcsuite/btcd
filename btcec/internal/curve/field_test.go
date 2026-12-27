package curve

import (
	"math/big"
	"math/rand"
	"testing"
)

var (
	pBig = mustBig("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f")
	nBig = mustBig("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141")
)

func mustBig(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 16)
	if !ok {
		panic(s)
	}
	return v
}

// feBig returns the integer held in the limbs of a (not reduced mod p).
func feBig(a *fe) *big.Int {
	v := new(big.Int)
	for i := 3; i >= 0; i-- {
		v.Lsh(v, 64)
		v.Add(v, new(big.Int).SetUint64(a.n[i]))
	}
	return v
}

func feFromBig(v *big.Int) fe {
	var b [32]byte
	new(big.Int).Mod(v, pBig).FillBytes(b[:])
	var r fe
	r.setB32(&b)
	return r
}

// randFe returns a random value below 2^256 whose limbs are biased towards
// their extremes and towards p, so that carries, folds and the [p, 2^256)
// range are exercised.
func randFe(rng *rand.Rand) fe {
	var r fe
	switch rng.Intn(6) {
	case 0: // p + small or p - small
		r.n = [4]uint64{feP0, feP1, feP1, feP1}
		d := uint64(rng.Intn(1 << 12))
		if rng.Intn(2) == 0 {
			r.n[0] += d
			if r.n[0] < feP0 {
				r.n = [4]uint64{^uint64(0), ^uint64(0), ^uint64(0),
					^uint64(0)}
			}
		} else {
			r.n[0] -= d
		}
		return r
	case 1: // 2^256 - small
		r.n = [4]uint64{^uint64(0) - uint64(rng.Int63n(1<<34)), ^uint64(0),
			^uint64(0), ^uint64(0)}
		return r
	}
	for i := 0; i < 4; i++ {
		switch rng.Intn(4) {
		case 0:
			r.n[i] = ^uint64(0)
		case 1:
			r.n[i] = ^uint64(0) - uint64(rng.Intn(16))
		case 2:
			r.n[i] = uint64(rng.Intn(16))
		default:
			r.n[i] = rng.Uint64()
		}
	}
	return r
}

func checkNorm(t *testing.T, a *fe, want *big.Int, what string) {
	t.Helper()
	got := feBig(a)
	if got.Cmp(pBig) >= 0 {
		t.Fatalf("%s: not normalized: %x", what, a.n)
	}
	if got.Cmp(new(big.Int).Mod(want, pBig)) != 0 {
		t.Fatalf("%s: got %x want %x", what, got, new(big.Int).Mod(want,
			pBig))
	}
}

// checkVal checks that a (any representation below 2^256) is want mod p.
func checkVal(t *testing.T, a *fe, want *big.Int, what string) {
	t.Helper()
	if modP(feBig(a)).Cmp(modP(want)) != 0 {
		t.Fatalf("%s: got %x want %x", what, feBig(a), modP(want))
	}
	n := *a
	checkNorm(t, n.normalize(), want, what+" normalized")
}

func modP(v *big.Int) *big.Int { return new(big.Int).Mod(v, pBig) }

func TestFieldArith(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	iters := 300000
	if testing.Short() {
		iters = 30000
	}
	for i := 0; i < iters; i++ {
		a, b := randFe(rng), randFe(rng)
		A, B := feBig(&a), feBig(&b)

		var r fe
		r.mul(&a, &b)
		checkVal(t, &r, new(big.Int).Mul(A, B), "mul")
		feMul(&r, &a, &b)
		checkVal(t, &r, new(big.Int).Mul(A, B), "feMul")
		r.sqr(&a)
		checkVal(t, &r, new(big.Int).Mul(A, A), "sqr")

		r = a
		r.mul(&r, &b)
		checkVal(t, &r, new(big.Int).Mul(A, B), "mul alias")

		r = a
		r.add(&b)
		checkVal(t, &r, new(big.Int).Add(A, B), "add")

		r.sub(&a, &b)
		checkVal(t, &r, new(big.Int).Sub(A, B), "sub")
		r = b
		r.sub(&a, &r)
		checkVal(t, &r, new(big.Int).Sub(A, B), "sub alias")

		r = a
		k := uint64(rng.Int63n(1 << 31))
		if i%3 == 0 {
			k = 3
		}
		r.mulInt(k)
		checkVal(t, &r, new(big.Int).Mul(A, new(big.Int).SetUint64(k)),
			"mulInt")

		r.negate(&a, 0)
		checkVal(t, &r, new(big.Int).Neg(A), "negate")

		r = a
		r.half(&r)
		twice := new(big.Int).Lsh(feBig(&r), 1)
		if modP(twice).Cmp(modP(A)) != 0 {
			t.Fatal("half")
		}

		if a.normalizesToZero() != (modP(A).Sign() == 0) {
			t.Fatalf("normalizesToZero(%x)", a.n)
		}
		if a.equalVar(&b) != (modP(A).Cmp(modP(B)) == 0) {
			t.Fatal("equalVar")
		}
		n := a
		checkNorm(t, n.normalize(), A, "normalize")
	}
}

func TestFieldZeroAndP(t *testing.T) {
	var p fe
	p.n = [4]uint64{feP0, feP1, feP1, feP1}
	for _, v := range []fe{{}, p} {
		v := v
		if !v.normalizesToZero() {
			t.Fatalf("%x should normalize to zero", v.n)
		}
		v.normalize()
		if !v.isZero() {
			t.Fatalf("normalized to %x", v.n)
		}
	}
	var one fe
	one.setInt(1)
	if one.normalizesToZero() {
		t.Fatal("one")
	}
	// -0 and -p are 0.
	var z fe
	z.negate(&p, 0)
	if !z.normalizesToZero() {
		t.Fatal("-p")
	}
}

func TestFieldBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 10000; i++ {
		var b [32]byte
		rng.Read(b[:])
		if i%7 == 0 {
			for j := 0; j < 32; j++ {
				b[j] = 0xff
			}
			b[31] -= byte(rng.Intn(0xe0))
		}
		v := new(big.Int).SetBytes(b[:])
		var r fe
		over := r.setB32(&b)
		if over != (v.Cmp(pBig) >= 0) {
			t.Fatalf("overflow mismatch for %x", b)
		}
		if feBig(&r).Cmp(v) != 0 {
			t.Fatalf("setB32 value")
		}
		if !over {
			var out [32]byte
			r.putB32(&out)
			if out != b {
				t.Fatalf("round trip")
			}
		}
	}
}

func TestFieldInvSqrt(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for i := 0; i < 2000; i++ {
		a := randFe(rng)
		A := modP(feBig(&a))
		var r fe
		r.inv(&a)
		r.normalize()
		want := new(big.Int).ModInverse(A, pBig)
		if want == nil {
			want = new(big.Int)
		}
		checkNorm(t, &r, want, "inv")

		var s fe
		ok := s.sqrt(&a)
		isSquare := big.Jacobi(A, pBig) >= 0
		if ok != isSquare {
			t.Fatalf("sqrt square mismatch")
		}
		if ok {
			s.normalize()
			sq := new(big.Int).Mul(feBig(&s), feBig(&s))
			if modP(sq).Cmp(A) != 0 {
				t.Fatal("sqrt value")
			}
		}
	}
}

// TestAdditionChainExponents proves that the inversion and square root
// addition chains raise their input to exactly p-2 and (p+1)/4. It runs the
// chains on a primitive root g of GF(p): g^x = g^y implies x = y mod p-1, so
// agreement on g alone pins down the exponent of the chain (mod p-1).
func TestAdditionChainExponents(t *testing.T) {
	// Factorisation of p-1; each factor is checked to be prime.
	pm1 := new(big.Int).Sub(pBig, big.NewInt(1))
	fs := primeFactors(t, pm1)

	g := big.NewInt(2)
	for ; ; g.Add(g, big.NewInt(1)) {
		ok := true
		for _, q := range fs {
			e := new(big.Int).Div(pm1, q)
			if new(big.Int).Exp(g, e, pBig).Cmp(big.NewInt(1)) == 0 {
				ok = false
				break
			}
		}
		if ok {
			break
		}
	}
	t.Logf("primitive root %v; p-1 factors %v", g, fs)

	gf := feFromBig(g)
	var r fe
	r.inv(&gf)
	r.normalize()
	want := new(big.Int).Exp(g, new(big.Int).Sub(pBig, big.NewInt(2)), pBig)
	checkNorm(t, &r, want, "inv chain")

	var s fe
	s.sqrt(&gf) // g is a non-residue, so the check fails; the value is what we test.
	s.normalize()
	e := new(big.Int).Rsh(new(big.Int).Add(pBig, big.NewInt(1)), 2)
	checkNorm(t, &s, new(big.Int).Exp(g, e, pBig), "sqrt chain")
}

// primeFactors factors p-1 by trial division of the small factors and checks
// the remaining cofactor is prime.
func primeFactors(t *testing.T, v *big.Int) []*big.Int {
	v = new(big.Int).Set(v)
	var fs []*big.Int
	for d := int64(2); d < 1<<20; d++ {
		bd := big.NewInt(d)
		if new(big.Int).Mod(v, bd).Sign() == 0 {
			fs = append(fs, bd)
			for new(big.Int).Mod(v, bd).Sign() == 0 {
				v.Div(v, bd)
			}
		}
	}
	if v.Cmp(big.NewInt(1)) != 0 {
		if !v.ProbablyPrime(64) {
			t.Fatalf("cofactor %v of p-1 is not prime; factor further", v)
		}
		fs = append(fs, v)
	}
	return fs
}

func BenchmarkFeMul(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	x, y := randFe(rng), randFe(rng)
	for i := 0; i < b.N; i++ {
		x.mul(&x, &y)
	}
}

func BenchmarkFeSqr(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	x := randFe(rng)
	for i := 0; i < b.N; i++ {
		x.sqr(&x)
	}
}

func BenchmarkFeInv(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	x := randFe(rng)
	for i := 0; i < b.N; i++ {
		x.inv(&x)
	}
}

// TestFieldAsmMatchesGo compares the assembly multiply and square with the
// checked Go code, limb for limb.
func TestFieldAsmMatchesGo(t *testing.T) {
	if !hasADX {
		t.Skip("no assembly on this platform or CPU")
	}
	rng := rand.New(rand.NewSource(10))
	iters := 3000000
	if testing.Short() {
		iters = 300000
	}
	for i := 0; i < iters; i++ {
		a, b := randFe(rng), randFe(rng)
		var x, y fe
		feMul(&x, &a, &b)
		y.mul(&a, &b)
		if x != y {
			t.Fatalf("mul %x * %x: go %x asm %x", a.n, b.n, x.n, y.n)
		}
		feMul(&x, &a, &a)
		y.sqr(&a)
		if x != y {
			t.Fatalf("sqr %x: go %x asm %x", a.n, x.n, y.n)
		}
		y = a
		y.mul(&y, &b)
		feMul(&x, &a, &b)
		if x != y {
			t.Fatal("mul alias")
		}
		y = a
		y.sqr(&y)
		feMul(&x, &a, &a)
		if x != y {
			t.Fatal("sqr alias")
		}
	}
}

func FuzzFieldMulSqr(f *testing.F) {
	f.Add(make([]byte, 64))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) < 64 {
			return
		}
		mk := func(off int) fe {
			var r fe
			for i := 0; i < 4; i++ {
				for j := 0; j < 8; j++ {
					r.n[i] = r.n[i]<<8 | uint64(b[off+8*i+j])
				}
			}
			return r
		}
		a, c := mk(0), mk(32)
		var x, y fe
		x.mul(&a, &c)
		feMul(&y, &a, &c)
		if x != y {
			t.Fatal("asm and Go mul differ")
		}
		want := modP(new(big.Int).Mul(feBig(&a), feBig(&c)))
		if modP(feBig(&x)).Cmp(want) != 0 {
			t.Fatal("mul value")
		}
		x.sqr(&a)
		feMul(&y, &a, &a)
		if x != y {
			t.Fatal("sqr")
		}
	})
}
